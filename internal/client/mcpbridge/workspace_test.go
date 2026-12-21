package mcpbridge

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeGatewayEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		raw       string
		want      string
		assertErr require.ErrorAssertionFunc
	}{
		{
			name:      "base https URL",
			raw:       "https://gateway.example.com",
			want:      "https://gateway.example.com/mcp",
			assertErr: require.NoError,
		},
		{
			name:      "trailing slash stripped",
			raw:       "https://gateway.example.com/",
			want:      "https://gateway.example.com/mcp",
			assertErr: require.NoError,
		},
		{
			name:      "mcp path rejected by gateway URL rule",
			raw:       "https://gateway.example.com/mcp",
			assertErr: require.Error,
		},
		{
			name:      "prefix path rejected by gateway URL rule",
			raw:       "https://gateway.example.com/toolgate/",
			assertErr: require.Error,
		},
		{
			name:      "loopback http URL",
			raw:       "http://127.0.0.1:8080",
			want:      "http://127.0.0.1:8080/mcp",
			assertErr: require.NoError,
		},
		{
			name:      "empty URL rejected",
			raw:       "",
			assertErr: require.Error,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := NormalizeGatewayEndpoint(testCase.raw)
			testCase.assertErr(t, err)

			if err == nil {
				assert.Equal(t, testCase.want, got)
			}
		})
	}
}

func TestWorkspaceDirFromRoots(t *testing.T) { //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
	t.Parallel()

	tests := []struct {
		name     string
		roots    []*mcp.Root //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
		fallback string
		want     string
	}{
		{
			name:     "first file URI wins",
			roots:    []*mcp.Root{{URI: "file:///tmp/project-a"}, {URI: "file:///tmp/project-b"}}, //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
			fallback: "/tmp/fallback",
			want:     "/tmp/project-a",
		},
		{
			name:     "localhost file URI accepted",
			roots:    []*mcp.Root{{URI: "file://localhost/tmp/project-a"}}, //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
			fallback: "/tmp/fallback",
			want:     "/tmp/project-a",
		},
		{
			name:     "percent-encoded file URI decoded",
			roots:    []*mcp.Root{{URI: "file:///tmp/my%20project"}}, //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
			fallback: "/tmp/fallback",
			want:     "/tmp/my project",
		},
		{
			name:     "non-file URI skipped",
			roots:    []*mcp.Root{{URI: "https://example.com/repo"}, {URI: "file:///tmp/local"}}, //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
			fallback: "/tmp/fallback",
			want:     "/tmp/local",
		},
		{
			name:     "empty roots falls back",
			roots:    nil,
			fallback: "/tmp/fallback",
			want:     "/tmp/fallback",
		},
		{
			name:     "remote host file URI skipped",
			roots:    []*mcp.Root{{URI: "file://otherhost/tmp/project"}}, //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
			fallback: "/tmp/fallback",
			want:     "/tmp/fallback",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := WorkspaceDirFromRoots(testCase.roots, testCase.fallback)
			require.NoError(t, err)
			assert.Equal(t, testCase.want, got)
		})
	}
}
