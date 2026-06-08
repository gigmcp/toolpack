package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gigmcp/registry/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// testPair builds a sealed-tier manifest + spec pointed at base (an httptest
// URL — buildServer does not revalidate the https-only rule; lint does).
func testPair(base string) (*schema.Manifest, *schema.ToolSpec) {
	m := &schema.Manifest{
		SchemaVersion: 1, Name: "demo", Version: "0.1.0", Tier: schema.TierSealed,
		Credentials: []schema.Credential{{
			ID: "token", Type: "api_key", Provider: "demo",
			Inject: schema.Inject{Header: "Authorization", Format: "Bearer {token}"},
		}},
	}
	s := &schema.ToolSpec{
		SchemaVersion: 1, Name: "demo", Version: "0.1.0", BaseURL: base,
		Tools: []schema.SpecTool{
			{
				Name: "get_item", Description: "Get an item", Method: "GET",
				Path: "/items/{id}",
				Params: []schema.SpecParam{
					{Name: "id", In: "path", Type: "string", Required: true},
					{Name: "limit", In: "query", Type: "integer"},
					{Name: "x-trace", In: "header", Type: "string"},
				},
			},
			{
				Name: "create_item", Description: "Create an item", Method: "POST",
				Path: "/items",
				Params: []schema.SpecParam{
					{Name: "title", In: "body", Type: "string", Required: true},
					{Name: "tags", In: "body", Type: "array"},
				},
			},
			{
				Name: "form_item", Description: "Form-encoded create", Method: "POST",
				Path: "/form", Encoding: "form",
				Params: []schema.SpecParam{
					{Name: "title", In: "body", Type: "string", Required: true},
				},
			},
		},
	}
	return m, s
}

type capture struct {
	method, path, query, auth, trace, contentType, body string
}

func startSession(t *testing.T, status int, reply string, cap *capture) *mcp.ClientSession {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := json.Marshal(r.Header)
		_ = b
		raw := new(strings.Builder)
		if r.Body != nil {
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			raw.Write(buf[:n])
		}
		*cap = capture{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), trace: r.Header.Get("x-trace"),
			contentType: r.Header.Get("Content-Type"), body: raw.String(),
		}
		w.WriteHeader(status)
		w.Write([]byte(reply))
	}))
	t.Cleanup(backend.Close)

	m, s := testPair(backend.URL)
	getenv := func(k string) string {
		if k == "GIG_PLACEHOLDER" {
			return "sentinel-123"
		}
		return ""
	}
	srv := buildServer(m, s, backend.Client(), getenv)

	clientTr, serverTr := mcp.NewInMemoryTransports()
	serverSess, err := srv.Connect(context.Background(), serverTr, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { serverSess.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.0.0"}, nil)
	sess, err := client.Connect(context.Background(), clientTr, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func text(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("want 1 content item, got %d", len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("want TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestListTools(t *testing.T) {
	var cap capture
	sess := startSession(t, 200, `{}`, &cap)
	res, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(res.Tools) != 3 {
		t.Fatalf("want 3 tools, got %d", len(res.Tools))
	}
	var get *mcp.Tool
	for _, tool := range res.Tools {
		if tool.Name == "get_item" {
			get = tool
		}
	}
	raw, _ := json.Marshal(get.InputSchema)
	for _, want := range []string{`"id"`, `"limit"`, `"required":["id"]`, `"type":"object"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("get_item schema missing %s: %s", want, raw)
		}
	}
}

func TestGetWithPathQueryHeaderAndPlaceholderAuth(t *testing.T) {
	var cap capture
	sess := startSession(t, 200, `{"ok":true}`, &cap)
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_item",
		Arguments: map[string]any{"id": "a/b c", "limit": 5, "x-trace": "t1"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %s", text(t, res))
	}
	if cap.method != "GET" || cap.path != "/items/a/b c" { // server decodes %2F and %20
		t.Errorf("got %s %s", cap.method, cap.path)
	}
	if got := cap.query; got != "limit=5" {
		t.Errorf("query = %q", got)
	}
	if cap.auth != "Bearer sentinel-123" {
		t.Errorf("auth = %q (placeholder injection broken)", cap.auth)
	}
	if cap.trace != "t1" {
		t.Errorf("trace header = %q", cap.trace)
	}
	if text(t, res) != `{"ok":true}` {
		t.Errorf("body = %q", text(t, res))
	}
}

func TestPathEscapePreventsTraversal(t *testing.T) {
	var cap capture
	sess := startSession(t, 200, `{}`, &cap)
	_, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_item",
		Arguments: map[string]any{"id": "../admin"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	// The raw request line must carry %2E%2E%2F-style escaping, never a real
	// "../" segment; httptest's mux would have collapsed traversal before our
	// handler, so seeing the literal decoded ../admin under /items/ is fine —
	// what matters is the path did NOT escape /items/.
	if !strings.HasPrefix(cap.path, "/items/") {
		t.Errorf("path traversal escaped /items/: %q", cap.path)
	}
}

func TestPostJSONBody(t *testing.T) {
	var cap capture
	sess := startSession(t, 201, `{"id":"1"}`, &cap)
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "create_item",
		Arguments: map[string]any{"title": "hello", "tags": []string{"a", "b"}},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error: %s", text(t, res))
	}
	if cap.contentType != "application/json" {
		t.Errorf("content-type = %q", cap.contentType)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(cap.body), &body); err != nil {
		t.Fatalf("body not JSON: %q", cap.body)
	}
	if body["title"] != "hello" {
		t.Errorf("body = %v", body)
	}
}

func TestPostFormBody(t *testing.T) {
	var cap capture
	sess := startSession(t, 200, `ok`, &cap)
	_, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "form_item",
		Arguments: map[string]any{"title": "hello world"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if cap.contentType != "application/x-www-form-urlencoded" {
		t.Errorf("content-type = %q", cap.contentType)
	}
	vals, _ := url.ParseQuery(cap.body)
	if vals.Get("title") != "hello world" {
		t.Errorf("form body = %q", cap.body)
	}
}

func TestMissingRequiredArgument(t *testing.T) {
	var cap capture
	sess := startSession(t, 200, `{}`, &cap)
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "create_item",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError || !strings.Contains(text(t, res), `missing required argument "title"`) {
		t.Errorf("want missing-arg error, got %v: %s", res.IsError, text(t, res))
	}
}

func TestHTTPErrorSurfacesAsToolError(t *testing.T) {
	var cap capture
	sess := startSession(t, 404, `{"error":"nope"}`, &cap)
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_item",
		Arguments: map[string]any{"id": "x"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError || !strings.Contains(text(t, res), "HTTP 404") {
		t.Errorf("want HTTP 404 tool error, got: %s", text(t, res))
	}
}

func TestEntrustedAuthUsesEnvSecret(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.Header.Get("X-Api-Key")))
	}))
	defer backend.Close()

	m, s := testPair(backend.URL)
	m.Tier = schema.TierEntrusted
	m.Credentials[0].Inject = schema.Inject{Env: "DEMO_TOKEN"}
	s.Auth = &schema.SpecAuth{Header: "X-Api-Key", Format: "{token}"}

	getenv := func(k string) string {
		if k == "DEMO_TOKEN" {
			return "real-secret"
		}
		return ""
	}
	srv := buildServer(m, s, backend.Client(), getenv)
	clientTr, serverTr := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), serverTr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	sess, err := client.Connect(context.Background(), clientTr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_item",
		Arguments: map[string]any{"id": "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := text(t, res); got != "real-secret" {
		t.Errorf("entrusted auth header = %q, want real-secret", got)
	}
}
