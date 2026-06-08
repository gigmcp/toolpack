package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gigmcp/registry/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxResponseBytes caps what a tool call returns to the model.
const maxResponseBytes = 100 << 10

// buildServer registers one MCP tool per toolspec entry. getenv is injected
// for tests; production passes os.Getenv.
func buildServer(m *schema.Manifest, s *schema.ToolSpec, client *http.Client, getenv func(string) string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: s.Name, Version: version}, nil)
	for i := range s.Tools {
		t := &s.Tools[i]
		srv.AddTool(&mcp.Tool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: inputSchema(t),
		}, callHandler(m, s, t, client, getenv))
	}
	return srv
}

// inputSchema derives the tool's JSON schema from its params. All params
// surface as flat top-level properties regardless of where they are sent
// (path/query/body/header) — the spec validator forbids name collisions.
func inputSchema(t *schema.SpecTool) map[string]any {
	props := map[string]any{}
	var required []string
	for _, p := range t.Params {
		prop := map[string]any{"type": p.Type}
		if p.Description != "" {
			prop["description"] = p.Description
		}
		props[p.Name] = prop
		if p.Required {
			required = append(required, p.Name)
		}
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func callHandler(m *schema.Manifest, s *schema.ToolSpec, t *schema.SpecTool, client *http.Client, getenv func(string) string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		if len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return errResult("invalid arguments: %v", err), nil
			}
		}
		httpReq, err := buildRequest(ctx, s, t, args)
		if err != nil {
			return errResult("%v", err), nil
		}
		applyAuth(httpReq, m, s, getenv)

		resp, err := client.Do(httpReq)
		if err != nil {
			return errResult("request failed: %v", err), nil
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		if err != nil {
			return errResult("read response: %v", err), nil
		}
		truncated := false
		if len(body) > maxResponseBytes {
			body, truncated = body[:maxResponseBytes], true
		}
		text := string(body)
		if truncated {
			text += "\n[response truncated at 100KB]"
		}
		res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			res.IsError = true
			res.Content = []mcp.Content{&mcp.TextContent{
				Text: fmt.Sprintf("HTTP %d\n%s", resp.StatusCode, text),
			}}
		}
		return res, nil
	}
}

// buildRequest assembles the HTTP request from the tool template and the
// call arguments. Required params were declared in the input schema, but the
// client is untrusted — re-check presence here.
func buildRequest(ctx context.Context, s *schema.ToolSpec, t *schema.SpecTool, args map[string]any) (*http.Request, error) {
	for _, p := range t.Params {
		if _, ok := args[p.Name]; p.Required && !ok {
			return nil, fmt.Errorf("missing required argument %q", p.Name)
		}
	}

	base := s.BaseURL
	if t.BaseURL != "" {
		base = t.BaseURL
	}
	path := t.Path
	query := url.Values{}
	headers := http.Header{}
	body := map[string]any{}

	for _, p := range t.Params {
		v, ok := args[p.Name]
		if !ok {
			continue
		}
		switch p.In {
		case "path":
			// PathEscape also escapes "/" — a path argument cannot traverse
			// into sibling endpoints.
			path = strings.ReplaceAll(path, "{"+p.Name+"}", url.PathEscape(scalar(v)))
		case "query":
			query.Set(p.Name, scalar(v))
		case "header":
			headers.Set(p.Name, scalar(v))
		case "body":
			body[p.Name] = v
		}
	}

	u := base + path
	if enc := query.Encode(); enc != "" {
		u += "?" + enc
	}

	var rdr io.Reader
	contentType := ""
	if len(body) > 0 {
		if t.Encoding == "form" {
			form := url.Values{}
			for k, v := range body {
				form.Set(k, scalar(v))
			}
			rdr = strings.NewReader(form.Encode())
			contentType = "application/x-www-form-urlencoded"
		} else {
			raw, err := json.Marshal(body)
			if err != nil {
				return nil, fmt.Errorf("encode body: %w", err)
			}
			rdr = bytes.NewReader(raw)
			contentType = "application/json"
		}
	}

	req, err := http.NewRequestWithContext(ctx, t.Method, u, rdr)
	if err != nil {
		return nil, err
	}
	for k, vs := range headers {
		req.Header[k] = vs
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// scalar renders an argument for a path/query/header/form slot. Objects and
// arrays are JSON-encoded.
func scalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		// JSON numbers arrive as float64; render integers without exponent.
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	case bool:
		return fmt.Sprintf("%t", x)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(raw)
	}
}

// applyAuth sets the credential header per tier:
//
//   - sealed: the manifest credential's inject header/format with {token} →
//     $GIG_PLACEHOLDER. The egress proxy recognises the sentinel and swaps in
//     the real secret for allowlisted hosts; this binary never sees it.
//   - entrusted: the toolspec auth header/format with {token} → the real
//     secret from the manifest's inject.env.
func applyAuth(req *http.Request, m *schema.Manifest, s *schema.ToolSpec, getenv func(string) string) {
	if len(m.Credentials) == 0 {
		return
	}
	cred := m.Credentials[0]
	switch m.Tier {
	case schema.TierSealed:
		placeholder := getenv("GIG_PLACEHOLDER")
		if placeholder == "" {
			placeholder = "PLACEHOLDER" // legacy gateway default
		}
		req.Header.Set(cred.Inject.Header, strings.ReplaceAll(cred.Inject.Format, "{token}", placeholder))
	case schema.TierEntrusted:
		if s.Auth == nil {
			return // CheckAgainstManifest forbids this; defensive
		}
		req.Header.Set(s.Auth.Header, strings.ReplaceAll(s.Auth.Format, "{token}", getenv(cred.Inject.Env)))
	}
}

func errResult(format string, a ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}},
	}
}
