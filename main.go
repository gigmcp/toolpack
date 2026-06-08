// Command toolpack is the generic gigmcp tool engine: a static MCP stdio
// server driven entirely by a baked-in manifest + toolspec pair
// (manifests/<name>/<version>.toolspec.yaml in the registry). One binary serves any
// registry service whose tools are declarative HTTP calls — the Composio
// model under gigmcp's trust chain.
//
// The gateway runs this binary inside a bubblewrap sandbox: outbound HTTP
// goes through the MITM egress proxy (HTTPS_PROXY + SSL_CERT_FILE are set by
// the sandbox), and sealed-tier credentials are injected by the proxy when it
// sees the GIG_PLACEHOLDER sentinel in the manifest's inject header.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gigmcp/registry/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.1.0"

func main() {
	manifestPath := envOr("GIG_TOOLPACK_MANIFEST", "/app/manifest.yaml")
	specPath := envOr("GIG_TOOLPACK_SPEC", "/app/toolspec.yaml")

	m, s, err := loadPair(manifestPath, specPath)
	if err != nil {
		log.Fatal(err)
	}
	srv := buildServer(m, s, &http.Client{Timeout: 60 * time.Second}, os.Getenv)
	if err := srv.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadPair reads and revalidates the baked-in manifest + toolspec. CI already
// linted them; revalidating catches image corruption and version skew between
// the engine and the registry schema.
func loadPair(manifestPath, specPath string) (*schema.Manifest, *schema.ToolSpec, error) {
	rawM, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, nil, err
	}
	m, err := schema.Parse(rawM)
	if err != nil {
		return nil, nil, err
	}
	rawS, err := os.ReadFile(specPath)
	if err != nil {
		return nil, nil, err
	}
	s, err := schema.ParseToolSpec(rawS)
	if err != nil {
		return nil, nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, nil, err
	}
	if err := s.CheckAgainstManifest(m); err != nil {
		return nil, nil, err
	}
	return m, s, nil
}
