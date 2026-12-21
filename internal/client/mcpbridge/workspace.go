package mcpbridge

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/solidDoWant/toolgate/internal/client/login"
)

// NormalizeGatewayEndpoint converts a gateway root URL into the gateway's
// Streamable HTTP /mcp endpoint.
func NormalizeGatewayEndpoint(rawURL string) (string, error) {
	normalized, err := login.NormalizeGatewayURL(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}

	return strings.TrimSuffix(normalized, "/") + "/mcp", nil
}

// WorkspaceDirFromRoots returns the local filesystem directory of the first
// file:// root advertised by the MCP client, or fallbackDir when no usable
// root is present. If fallbackDir is empty, os.Getwd is used.
func WorkspaceDirFromRoots(roots []*mcp.Root, fallbackDir string) (string, error) { //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
	for _, root := range roots {
		if root == nil || root.URI == "" {
			continue
		}

		if dir, ok := parseFileURI(root.URI); ok {
			return dir, nil
		}
	}

	if fallbackDir != "" {
		return fallbackDir, nil
	}

	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("read working directory: %w", err)
	}

	return dir, nil
}

func parseFileURI(raw string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "file" {
		return "", false
	}

	if parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost") {
		return "", false
	}

	if parsed.Path == "" {
		return "", false
	}

	return filepath.FromSlash(filepath.Clean(parsed.Path)), true
}
