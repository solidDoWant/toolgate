package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/solidDoWant/toolgate/internal/mcprequest"
	"github.com/solidDoWant/toolgate/internal/version"
)

const (
	// defaultUpstreamProtocol is negotiated with the gateway when no earlier
	// stateful version is selected by the downstream client.
	defaultUpstreamProtocol = "2025-11-25"

	// rootsListTimeout bounds the client roots/list query sent after
	// initialize completes.
	rootsListTimeout = 5 * time.Second

	// maxToolListPages bounds pagination when syncing tools from the gateway.
	maxToolListPages = 100

	// maxUpstreamEventSize caps a single SSE event from the gateway at the
	// 16 MiB tool result limit plus 1 MiB for JSON-RPC and SSE framing.
	maxUpstreamEventSize = 17 << 20
)

// Options configures a stdio-to-Streamable-HTTP MCP bridge.
type Options struct {
	// Endpoint is the gateway's Streamable HTTP /mcp URL.
	Endpoint string
	// BaseTransport is the underlying http.RoundTripper wrapped by
	// RoundTripper. Nil uses http.DefaultTransport.
	BaseTransport http.RoundTripper
	// Provider supplies dynamic credentials and refreshes them on HTTP 401.
	Provider Provider
	// SetWorkspace is called once with the resolved workspace directory
	// (from MCP roots/list or FallbackDir) before the upstream initialize
	// request is sent.
	SetWorkspace func(dir string)
	// ExplicitWorkspace skips roots/list when true because the caller pinned
	// the workspace explicitly.
	ExplicitWorkspace bool
	// FallbackDir is used when roots/list is unsupported, fails, or returns
	// no file:// URIs. Empty defaults to os.Getwd().
	FallbackDir string
	// ClientTransport is the downstream MCP transport. Nil uses
	// &mcp.StdioTransport{}.
	ClientTransport mcp.Transport
	// Logger receives diagnostic logs. It must write to stderr or discard so
	// stdout stays pure JSON-RPC.
	Logger *slog.Logger
}

// Bridge runs a local MCP server over stdio and forwards protocol traffic to
// a remote toolgate gateway over Streamable HTTP.
type Bridge struct {
	options Options
	logger  *slog.Logger
	server  *mcp.Server

	upstreamMu sync.Mutex
	runCtx     context.Context
	closed     bool
	upstream   *mcp.ClientSession
	downstream *mcp.ServerSession

	toolsMu    sync.Mutex
	knownTools map[string][]byte
}

// New constructs a Bridge from options.
func New(options Options) (*Bridge, error) {
	if options.Endpoint == "" {
		return nil, errors.New("mcpbridge: endpoint is required")
	}

	if options.Provider == nil {
		return nil, errors.New("mcpbridge: credential provider is required")
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	bridge := &Bridge{
		options:    options,
		logger:     logger,
		knownTools: make(map[string][]byte),
	}

	serverOpts := &mcp.ServerOptions{
		Logger:                    logger,
		SupportedProtocolVersions: statefulProtocolVersions(),
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			// Run outside the receiving loop so querying roots/list on the
			// downstream session cannot deadlock waiting for its own reply.
			// Use the bridge's run context because the notification context
			// is cancelled when this handler returns.
			bridge.upstreamMu.Lock()
			runCtx := bridge.runCtx
			bridge.upstreamMu.Unlock()

			if runCtx == nil {
				return
			}

			go func() {
				if _, err := bridge.ensureUpstream(runCtx, req.Session); err != nil && runCtx.Err() == nil {
					bridge.logger.Warn("initial gateway connection failed", "error", err)
				}
			}()
		},
	}

	bridge.server = mcp.NewServer(&mcp.Implementation{
		Name:    "toolgate",
		Version: version.Get(),
	}, serverOpts)

	bridge.server.AddReceivingMiddleware(bridge.connectBeforeToolRequests)

	return bridge, nil
}

// Run serves the downstream transport until the client disconnects or ctx is
// cancelled, then closes the upstream gateway session if one was opened.
func (b *Bridge) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	b.upstreamMu.Lock()
	b.runCtx = runCtx
	b.closed = false
	b.upstreamMu.Unlock()

	transport := b.options.ClientTransport
	if transport == nil {
		transport = &mcp.StdioTransport{}
	}

	session, err := b.server.Connect(runCtx, transport, nil)
	if err != nil {
		return fmt.Errorf("connect downstream transport: %w", err)
	}

	waitErr := session.Wait()

	cancel()

	b.upstreamMu.Lock()
	b.closed = true
	upstream := b.upstream
	b.upstream = nil
	b.upstreamMu.Unlock()

	if upstream != nil {
		_ = upstream.Close()
	}

	return waitErr
}

// statefulProtocolVersions returns the SDK's supported protocol versions
// older than the stateless revision so clients such as Antigravity fall back
// from server/discover to initialize and receive a gateway-assigned session.
func statefulProtocolVersions() []string {
	var versions []string

	for _, v := range mcp.SupportedProtocolVersions() {
		if v < mcprequest.StatelessRevision {
			versions = append(versions, v)
		}
	}

	if len(versions) == 0 {
		return []string{defaultUpstreamProtocol}
	}

	return versions
}

func (b *Bridge) connectBeforeToolRequests(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == "tools/list" || method == "tools/call" {
			ss, ok := req.GetSession().(*mcp.ServerSession)
			if ok && ss != nil {
				if _, err := b.ensureUpstream(ctx, ss); err != nil {
					return nil, err
				}
			}
		}

		return next(ctx, method, req)
	}
}

func (b *Bridge) ensureUpstream(ctx context.Context, downstream *mcp.ServerSession) (*mcp.ClientSession, error) {
	b.upstreamMu.Lock()
	defer b.upstreamMu.Unlock()

	if b.closed {
		return nil, errors.New("bridge is closed")
	}

	if b.upstream != nil {
		return b.upstream, nil
	}

	b.downstream = downstream

	if !b.options.ExplicitWorkspace && b.options.SetWorkspace != nil {
		dir := b.resolveWorkspaceDir(ctx, downstream)
		b.options.SetWorkspace(dir)
	}

	initParams := downstream.InitializeParams()
	clientInfo := forwardClientInfo(initParams)
	clientCaps := forwardClientCapabilities(initParams)
	protocolVersion := selectUpstreamProtocol(initParams)

	clientOpts := &mcp.ClientOptions{
		Logger:       b.logger,
		Capabilities: clientCaps,
		ToolListChangedHandler: func(notifyCtx context.Context, _ *mcp.ToolListChangedRequest) {
			b.upstreamMu.Lock()
			upstream := b.upstream
			b.upstreamMu.Unlock()

			if upstream == nil {
				return
			}

			if err := b.syncTools(notifyCtx, upstream); err != nil {
				b.logger.Warn("sync tools after list_changed failed", "error", err)
			}
		},
		ProgressNotificationHandler: func(notifyCtx context.Context, req *mcp.ProgressNotificationClientRequest) {
			if err := downstream.NotifyProgress(notifyCtx, req.Params); err != nil {
				b.logger.Debug("forward progress notification failed", "error", err)
			}
		},
	}

	if clientCaps != nil && clientCaps.Elicitation != nil {
		clientOpts.ElicitationHandler = func(elicitCtx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return downstream.Elicit(elicitCtx, req.Params)
		}
	}

	client := mcp.NewClient(clientInfo, clientOpts)

	httpClient := &http.Client{
		Transport: &RoundTripper{
			Base:     b.options.BaseTransport,
			Provider: b.options.Provider,
			Log:      b.logger,
		},
	}

	upstream, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:     b.options.Endpoint,
		HTTPClient:   httpClient,
		MaxEventSize: maxUpstreamEventSize,
	}, &mcp.ClientSessionOptions{
		ProtocolVersion: protocolVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to gateway MCP endpoint: %w", err)
	}

	if err := b.syncTools(ctx, upstream); err != nil {
		_ = upstream.Close()

		return nil, fmt.Errorf("list tools from gateway: %w", err)
	}

	b.upstream = upstream

	return upstream, nil
}

func (b *Bridge) resolveWorkspaceDir(ctx context.Context, downstream *mcp.ServerSession) string {
	var roots []*mcp.Root //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list

	initParams := downstream.InitializeParams()
	if initParams != nil && initParams.Capabilities != nil && initParams.Capabilities.RootsV2 != nil { //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list
		rootsCtx, cancel := context.WithTimeout(ctx, rootsListTimeout)
		result, err := downstream.ListRoots(rootsCtx, &mcp.ListRootsParams{}) //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list

		cancel()

		if err != nil {
			b.logger.Debug("roots/list failed; falling back to working directory", "error", err)
		} else if result != nil {
			roots = result.Roots
		}
	}

	dir, err := WorkspaceDirFromRoots(roots, b.options.FallbackDir)
	if err != nil {
		b.logger.Warn("resolve workspace directory failed", "error", err)

		return ""
	}

	return dir
}

func (b *Bridge) syncTools(ctx context.Context, upstream *mcp.ClientSession) error {
	var tools []*mcp.Tool

	cursor := ""
	for range maxToolListPages {
		result, err := upstream.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return err
		}

		tools = append(tools, result.Tools...)

		cursor = result.NextCursor
		if cursor == "" {
			break
		}
	}

	if cursor != "" {
		return fmt.Errorf("mcpbridge: tool list exceeded %d pages", maxToolListPages)
	}

	wanted := make(map[string]*mcp.Tool, len(tools))
	encodedTools := make(map[string][]byte, len(tools))

	for _, tool := range tools {
		if tool == nil {
			continue
		}

		encoded, err := json.Marshal(tool)
		if err != nil {
			return fmt.Errorf("encode tool %s: %w", tool.Name, err)
		}

		wanted[tool.Name] = tool
		encodedTools[tool.Name] = encoded
	}

	b.toolsMu.Lock()
	defer b.toolsMu.Unlock()

	var removed []string

	for name := range b.knownTools {
		if _, ok := wanted[name]; !ok {
			removed = append(removed, name)
			delete(b.knownTools, name)
		}
	}

	if len(removed) > 0 {
		b.server.RemoveTools(removed...)
	}

	for name, tool := range wanted {
		encoded := encodedTools[name]
		if bytes.Equal(b.knownTools[name], encoded) {
			continue
		}

		b.server.AddTool(tool, b.makeToolHandler(name))
		b.knownTools[name] = encoded
	}

	return nil
}

func (b *Bridge) makeToolHandler(name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		b.upstreamMu.Lock()
		upstream := b.upstream
		b.upstreamMu.Unlock()

		if upstream == nil {
			return nil, errors.New("gateway MCP session is not connected")
		}

		params := &mcp.CallToolParams{
			Name:      name,
			Arguments: req.Params.Arguments,
		}
		if req.Params.Meta != nil {
			params.Meta = req.Params.Meta
		}

		return upstream.CallTool(ctx, params)
	}
}

func forwardClientInfo(initParams *mcp.InitializeParams) *mcp.Implementation {
	if initParams != nil && initParams.ClientInfo != nil && initParams.ClientInfo.Name != "" {
		return &mcp.Implementation{
			Name:    initParams.ClientInfo.Name,
			Version: initParams.ClientInfo.Version,
		}
	}

	return &mcp.Implementation{
		Name:    "toolgate",
		Version: version.Get(),
	}
}

func forwardClientCapabilities(initParams *mcp.InitializeParams) *mcp.ClientCapabilities {
	if initParams == nil || initParams.Capabilities == nil || initParams.Capabilities.Elicitation == nil {
		return nil
	}

	return &mcp.ClientCapabilities{
		Elicitation: initParams.Capabilities.Elicitation,
	}
}

func selectUpstreamProtocol(initParams *mcp.InitializeParams) string {
	if initParams != nil && initParams.ProtocolVersion != "" && initParams.ProtocolVersion < mcprequest.StatelessRevision {
		return initParams.ProtocolVersion
	}

	return defaultUpstreamProtocol
}
