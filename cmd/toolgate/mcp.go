package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/solidDoWant/toolgate/internal/client/headers"
	"github.com/solidDoWant/toolgate/internal/client/login"
	"github.com/solidDoWant/toolgate/internal/client/mcpbridge"
	"github.com/solidDoWant/toolgate/internal/client/spiffe"
	"github.com/solidDoWant/toolgate/internal/client/tokenstore"
)

// runMCP runs `toolgate mcp [--gateway URL] [--workspace ID] [--session ID]`.
// It bridges a local stdio MCP client to the gateway's Streamable HTTP /mcp
// endpoint, keeping stdout strictly pure JSON-RPC and sending all logs to stderr.
func runMCP(ctx context.Context, getenv func(string) string, args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	flags.SetOutput(stderr)

	gatewayFlag := flags.String("gateway", "", "gateway base URL (defaults to TOOLGATE_GATEWAY or config.json)")
	workspaceFlag := flags.String("workspace", "", "override X-Toolgate-Workspace (defaults to TOOLGATE_WORKSPACE or MCP roots/list)")
	sessionFlag := flags.String("session", "", "optional X-Toolgate-Session header (omitted by default)")

	if err := flags.Parse(args); err != nil {
		return 2
	}

	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "toolgate mcp: unexpected argument %q\n", flags.Arg(0))

		return 2
	}

	rawGateway, err := resolveMCPGatewayURL(getenv, *gatewayFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate mcp: %v\n", err)

		return 1
	}

	endpoint, err := mcpbridge.NormalizeGatewayEndpoint(rawGateway)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate mcp: invalid gateway URL: %v\n", err)

		return 1
	}

	explicitWorkspace := strings.TrimSpace(*workspaceFlag)
	if explicitWorkspace == "" {
		explicitWorkspace = strings.TrimSpace(getenv(headers.WorkspaceEnv))
	}

	// Omit X-Toolgate-Session by default so the gateway assigns mcp.<Mcp-Session-Id>
	// at initialize. Only send it when explicitly requested.
	sessionID := strings.TrimSpace(*sessionFlag)
	if sessionID == "" {
		sessionID = strings.TrimSpace(getenv(headers.SessionEnv))
	}

	fallbackDir, _ := os.Getwd()

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	provider := &cliCredentialProvider{
		getenv:            getenv,
		stderr:            stderr,
		explicitWorkspace: explicitWorkspace,
		sessionID:         sessionID,
		toolSearch:        toolSearchMode(getenv(headers.ToolSearchEnv)),
		workspaceDir:      fallbackDir,
	}

	bridge, err := mcpbridge.New(mcpbridge.Options{
		Endpoint:          endpoint,
		Provider:          provider,
		SetWorkspace:      provider.setWorkspaceDir,
		ExplicitWorkspace: explicitWorkspace != "",
		FallbackDir:       fallbackDir,
		Logger:            logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate mcp: %v\n", err)

		return 1
	}

	if err := bridge.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		if errors.Is(err, headers.ErrSignInAgain) {
			_, _ = fmt.Fprintln(stderr, headers.SignInAgainMessage)

			return 1
		}

		if errors.Is(err, login.ErrNotSignedIn) || errors.Is(err, tokenstore.ErrNotFound) {
			_, _ = fmt.Fprintln(stderr, "toolgate mcp: not signed in. Run toolgate login.")

			return 1
		}

		_, _ = fmt.Fprintf(stderr, "toolgate mcp: %v\n", err)

		return 1
	}

	return 0
}

func resolveMCPGatewayURL(getenv func(string) string, flagValue string) (string, error) {
	if trimmed := strings.TrimSpace(flagValue); trimmed != "" {
		return trimmed, nil
	}

	if envValue := strings.TrimSpace(getenv(spiffe.GatewayEnv)); envValue != "" {
		return envValue, nil
	}

	if dir, err := configDir(getenv); err == nil {
		if settings, err := login.LoadSettings(dir); err == nil && strings.TrimSpace(settings.Gateway) != "" {
			return settings.Gateway, nil
		}
	}

	return "", fmt.Errorf("no gateway URL: pass --gateway, set %s, or run toolgate configure --gateway URL", spiffe.GatewayEnv)
}

type cliCredentialProvider struct {
	getenv            func(string) string
	stderr            io.Writer
	explicitWorkspace string
	sessionID         string
	toolSearch        string

	mu           sync.Mutex
	workspaceDir string
	workspace    string
	accessToken  string
	attestation  string
	loaded       bool
}

func (p *cliCredentialProvider) setWorkspaceDir(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if dir != "" {
		p.workspaceDir = dir
		p.workspace = ""
	}
}

func (p *cliCredentialProvider) Credentials(ctx context.Context) (mcpbridge.Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.loaded {
		if err := p.fetchLocked(ctx, false); err != nil {
			return mcpbridge.Credentials{}, err
		}
	}

	return p.buildLocked(ctx)
}

func (p *cliCredentialProvider) Refresh(ctx context.Context) (mcpbridge.Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.loaded = false
	p.accessToken = ""
	p.attestation = ""

	if err := p.fetchLocked(ctx, true); err != nil {
		return mcpbridge.Credentials{}, err
	}

	return p.buildLocked(ctx)
}

func (p *cliCredentialProvider) fetchLocked(ctx context.Context, invalidate bool) error {
	if invalidate {
		if source := tokenCommandSource(p.getenv); source.Command != "" {
			if err := source.Invalidate(); err != nil {
				_, _ = fmt.Fprintf(p.stderr, "toolgate mcp: clear cached token: %v\n", err)
			}
		}
	}

	token, err := bearerToken(ctx, p.getenv)
	if err != nil {
		return err
	}

	attested, err := attestationSource(p.getenv).Token(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(p.stderr, "toolgate mcp: the attestation is skipped and the session is unverified: %v\n", err)

		attested = ""
	}

	p.accessToken = token
	p.attestation = attested
	p.loaded = true

	return nil
}

func (p *cliCredentialProvider) buildLocked(ctx context.Context) (mcpbridge.Credentials, error) {
	workspace := p.explicitWorkspace
	if workspace == "" {
		if p.workspace == "" {
			resolved, err := headers.Workspace(ctx, p.getenv, p.workspaceDir)
			if err != nil {
				return mcpbridge.Credentials{}, err
			}

			p.workspace = resolved
		}

		workspace = p.workspace
	}

	return mcpbridge.Credentials{
		AccessToken: p.accessToken,
		Attestation: p.attestation,
		Workspace:   workspace,
		Session:     p.sessionID,
		ToolSearch:  p.toolSearch,
	}, nil
}
