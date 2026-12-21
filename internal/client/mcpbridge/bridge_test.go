package mcpbridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/toolgate/internal/auth"
)

func TestBridgeForwardsClientInfoRootsToolsProgressAndRetries401(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		capturedInfo    *mcp.Implementation
		capturedHeaders http.Header
		workspaceDir    string
		firstCall       atomic.Bool
		progressSeen    = make(chan float64, 1)
		toolsChanged    = make(chan struct{}, 1)
	)

	firstCall.Store(true)

	upstreamServer := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
	})

	upstreamServer.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "Echoes text",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"msg": map[string]any{"type": "string"}}},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		mu.Lock()
		capturedInfo = req.Session.InitializeParams().ClientInfo
		mu.Unlock()

		if token := req.Params.GetProgressToken(); token != nil {
			_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
				ProgressToken: token,
				Progress:      1,
				Total:         1,
				Message:       "done",
			})
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "echoed"}},
		}, nil
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return upstreamServer
	}, nil)

	httpServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// Reject the very first HTTP request with 401 to verify automatic
		// credential refresh and retry without restarting the bridge.
		if firstCall.CompareAndSwap(true, false) {
			writer.WriteHeader(http.StatusUnauthorized)

			return
		}

		mu.Lock()
		capturedHeaders = request.Header.Clone()
		mu.Unlock()

		mcpHandler.ServeHTTP(writer, request)
	}))
	defer httpServer.Close()

	var tokenVersion atomic.Int32
	tokenVersion.Store(1)

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			mu.Lock()
			dir := workspaceDir
			mu.Unlock()

			if tokenVersion.Load() > 1 {
				return Credentials{
					AccessToken: "refreshed-token",
					Attestation: "refreshed-att",
					Workspace:   "host-" + dir,
				}, nil
			}

			return Credentials{
				AccessToken: "initial-token",
				Attestation: "initial-att",
				Workspace:   "host-" + dir,
			}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			tokenVersion.Store(2)

			mu.Lock()
			dir := workspaceDir
			mu.Unlock()

			return Credentials{
				AccessToken: "refreshed-token",
				Attestation: "refreshed-att",
				Workspace:   "host-" + dir,
			}, nil
		},
	}

	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	bridge, err := New(Options{
		Endpoint: httpServer.URL,
		Provider: provider,
		SetWorkspace: func(dir string) {
			mu.Lock()
			workspaceDir = dir
			mu.Unlock()
		},
		FallbackDir:     "/tmp/fallback",
		ClientTransport: serverTransport,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	bridgeDone := make(chan error, 1)

	go func() {
		bridgeDone <- bridge.Run(ctx)
	}()

	downstreamClient := mcp.NewClient(&mcp.Implementation{
		Name:    "antigravity-client",
		Version: "v1.0.0",
	}, &mcp.ClientOptions{
		ToolListChangedHandler: func(_ context.Context, _ *mcp.ToolListChangedRequest) {
			select {
			case toolsChanged <- struct{}{}:
			default:
			}
		},
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			select {
			case progressSeen <- req.Params.Progress:
			default:
			}
		},
	})
	downstreamClient.AddRoots(&mcp.Root{URI: "file:///tmp/my-workspace"}) //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list

	session, err := downstreamClient.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)

	defer func() { _ = session.Close() }()

	tools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	assert.Equal(t, "echo", tools.Tools[0].Name)

	callParams := &mcp.CallToolParams{
		Name:      "echo",
		Arguments: map[string]any{"msg": "hello"},
	}
	callParams.SetProgressToken("prog-1")

	result, err := session.CallTool(ctx, callParams)
	require.NoError(t, err)
	require.Len(t, result.Content, 1)

	textContent, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Equal(t, "echoed", textContent.Text)

	select {
	case got := <-progressSeen:
		assert.InDelta(t, 1.0, got, 0.001)
	case <-ctx.Done():
		t.Fatal("timed out waiting for progress notification")
	}

	mu.Lock()
	assert.Equal(t, "antigravity-client", capturedInfo.Name)
	assert.Equal(t, "v1.0.0", capturedInfo.Version)
	assert.Equal(t, "Bearer refreshed-token", capturedHeaders.Get("Authorization"))
	assert.Equal(t, "refreshed-att", capturedHeaders.Get(auth.AttestationHeader))
	assert.Equal(t, "host-/tmp/my-workspace", capturedHeaders.Get(auth.WorkspaceHeader))
	assert.Empty(t, capturedHeaders.Get(auth.SessionHeader), "X-Toolgate-Session should be omitted by default")
	mu.Unlock()

	assert.Equal(t, int32(1), provider.refreshCall.Load())

	// Wait for the debounced startup list_changed notification from the initial
	// tool registration before testing dynamic tool updates.
	select {
	case <-toolsChanged:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial tools/list_changed notification")
	}

	// Adding a tool upstream triggers notifications/tools/list_changed and
	// updates the downstream client's tool list.
	upstreamServer.AddTool(&mcp.Tool{
		Name:        "dynamic_tool",
		Description: "Added dynamically",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	require.Eventually(t, func() bool {
		updatedTools, listErr := session.ListTools(ctx, &mcp.ListToolsParams{})
		if listErr != nil {
			return false
		}

		for _, tool := range updatedTools.Tools {
			if tool.Name == "dynamic_tool" {
				return true
			}
		}

		return false
	}, 5e9, 10e6, "dynamic_tool should appear after upstream list_changed")

	select {
	case <-toolsChanged:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tools/list_changed notification")
	case <-ctx.Done():
		t.Fatal("context cancelled waiting for tools/list_changed notification")
	}

	updatedTools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)

	var names []string
	for _, tool := range updatedTools.Tools {
		names = append(names, tool.Name)
	}

	assert.ElementsMatch(t, []string{"echo", "dynamic_tool"}, names)

	require.NoError(t, session.Close())
	cancel()
	assert.NoError(t, <-bridgeDone)
}

func TestBridgeSkipsRootsWhenWorkspaceExplicit(t *testing.T) {
	t.Parallel()

	workspaceSet := false

	upstreamServer := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
	})

	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return upstreamServer
	}, nil))
	defer httpServer.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok", Workspace: "pinned/ws"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok", Workspace: "pinned/ws"}, nil
		},
	}

	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	bridge, err := New(Options{
		Endpoint: httpServer.URL,
		Provider: provider,
		SetWorkspace: func(_ string) {
			workspaceSet = true
		},
		ExplicitWorkspace: true,
		ClientTransport:   serverTransport,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- bridge.Run(ctx)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "antigravity-client", Version: "v1.0.0"}, nil)
	client.AddRoots(&mcp.Root{URI: "file:///tmp/ignored"}) //nolint:staticcheck // Antigravity exposes workspace paths through MCP roots/list

	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)

	_, err = session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)

	assert.False(t, workspaceSet, "SetWorkspace must not be called when ExplicitWorkspace is true")

	require.NoError(t, session.Close())
	cancel()
	assert.NoError(t, <-done)
}

func TestBridgeSyncToolsSkipsUnchangedDefinitions(t *testing.T) {
	t.Parallel()

	var (
		listChangedCount atomic.Int32
		listChangedCh    = make(chan struct{}, 1)
	)

	upstreamServer := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
	})
	upstreamServer.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "Echoes text",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return upstreamServer
	}, nil))
	defer httpServer.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok", Workspace: "pinned-ws"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok", Workspace: "pinned-ws"}, nil
		},
	}

	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	bridge, err := New(Options{
		Endpoint:          httpServer.URL,
		Provider:          provider,
		ExplicitWorkspace: true,
		ClientTransport:   serverTransport,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- bridge.Run(ctx)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "antigravity-client", Version: "v1.0.0"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(_ context.Context, _ *mcp.ToolListChangedRequest) {
			listChangedCount.Add(1)

			select {
			case listChangedCh <- struct{}{}:
			default:
			}
		},
	})

	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)

	initialTools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Len(t, initialTools.Tools, 1)
	assert.Equal(t, "Echoes text", initialTools.Tools[0].Description)

	// Wait for the debounced startup list_changed notification from the
	// initial tool registration before asserting subsequent syncs are silent.
	select {
	case <-listChangedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial tools/list_changed")
	}

	listChangedCount.Store(0)

	bridge.upstreamMu.Lock()
	upstream := bridge.upstream
	bridge.upstreamMu.Unlock()
	require.NotNil(t, upstream)

	require.NoError(t, bridge.syncTools(ctx, upstream))
	require.NoError(t, bridge.syncTools(ctx, upstream))

	// Round-trip on the downstream session so any queued notification would have arrived.
	_, err = session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Never(t, func() bool {
		return listChangedCount.Load() != 0
	}, 100*time.Millisecond, 10*time.Millisecond, "unchanged tool syncs must not emit list_changed")

	upstreamServer.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "Echoes text v2",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	require.NoError(t, bridge.syncTools(ctx, upstream))

	select {
	case <-listChangedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tools/list_changed after definition update")
	case <-ctx.Done():
		t.Fatal("context cancelled waiting for tools/list_changed after definition update")
	}

	assert.GreaterOrEqual(t, listChangedCount.Load(), int32(1))

	updatedTools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Len(t, updatedTools.Tools, 1)
	assert.Equal(t, "Echoes text v2", updatedTools.Tools[0].Description)

	require.NoError(t, session.Close())
	cancel()
	assert.NoError(t, <-done)
}

func TestBridgeSyncToolsReturnsErrorOnPageLimit(t *testing.T) {
	t.Parallel()

	var infinitePages atomic.Bool

	upstreamServer := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: true},
		},
	})
	upstreamServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" && infinitePages.Load() {
				return &mcp.ListToolsResult{
					Tools: []*mcp.Tool{{
						Name:        "page_tool",
						InputSchema: map[string]any{"type": "object"},
					}},
					NextCursor: "next",
				}, nil
			}

			return next(ctx, method, req)
		}
	})
	upstreamServer.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "Echoes text",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return upstreamServer
	}, nil))
	defer httpServer.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok", Workspace: "pinned-ws"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok", Workspace: "pinned-ws"}, nil
		},
	}

	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	bridge, err := New(Options{
		Endpoint:          httpServer.URL,
		Provider:          provider,
		ExplicitWorkspace: true,
		ClientTransport:   serverTransport,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- bridge.Run(ctx)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "antigravity-client", Version: "v1.0.0"}, nil)

	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)

	initialTools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Len(t, initialTools.Tools, 1)
	assert.Equal(t, "echo", initialTools.Tools[0].Name)

	bridge.upstreamMu.Lock()
	upstream := bridge.upstream
	bridge.upstreamMu.Unlock()
	require.NotNil(t, upstream)

	infinitePages.Store(true)

	err = bridge.syncTools(ctx, upstream)
	require.ErrorContains(t, err, "exceeded 100 pages")

	afterTools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	require.NoError(t, err)
	require.Len(t, afterTools.Tools, 1)
	assert.Equal(t, "echo", afterTools.Tools[0].Name)

	require.NoError(t, session.Close())
	cancel()
	assert.NoError(t, <-done)
}
