package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/solidDoWant/toolgate/internal/auth"
	"github.com/solidDoWant/toolgate/internal/client/login"
)

const (
	defaultOTLPProxyListen  = "127.0.0.1:4318"
	maxOTLPProxyBodyBytes   = 4 << 20
	otlpProxyForwardTimeout = 30 * time.Second
	otlpProxyReadTimeout    = 15 * time.Second
	otlpProxyWriteTimeout   = 30 * time.Second
	otlpProxyIdleTimeout    = 60 * time.Second
)

var allowedOTLPProxyPaths = map[string]bool{
	"/v1/traces": true,
	"/v1/logs":   true,
}

type otlpProxy struct {
	gateway string
	client  *http.Client
	stderr  io.Writer
	headers func(ctx context.Context) (map[string]string, error)
	refresh func(ctx context.Context) (string, error)
}

func newOTLPProxy(gateway string, stderr io.Writer, getenv func(string) string) *otlpProxy {
	client := &http.Client{
		Timeout: otlpProxyForwardTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &otlpProxy{
		gateway: strings.TrimRight(gateway, "/"),
		client:  client,
		stderr:  stderr,
		headers: func(ctx context.Context) (map[string]string, error) {
			return credentialHeaders(ctx, getenv, stderr)
		},
		refresh: func(ctx context.Context) (string, error) {
			return refreshedToken(ctx, getenv)
		},
	}
}

func validateLoopbackListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --listen address %q: %w", addr, err)
	}

	if port == "" {
		return fmt.Errorf("invalid --listen address %q: port is required", addr)
	}

	ip := net.ParseIP(host)
	if ip == nil || !ip.Equal(net.IPv4(127, 0, 0, 1)) {
		return fmt.Errorf("refusing to listen on %q: otlp-proxy only binds to 127.0.0.1", addr)
	}

	return nil
}

func (p *otlpProxy) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if !allowedOTLPProxyPaths[request.URL.Path] {
		http.Error(writer, "Not found. Only /v1/traces and /v1/logs are proxied.", http.StatusNotFound)

		return
	}

	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		http.Error(writer, "Method not allowed. Use POST.", http.StatusMethodNotAllowed)

		return
	}

	limited := http.MaxBytesReader(writer, request.Body, maxOTLPProxyBodyBytes)

	body, err := io.ReadAll(io.LimitReader(limited, maxOTLPProxyBodyBytes+1))
	if err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			http.Error(writer, "The OTLP request body is larger than 4 MiB.", http.StatusRequestEntityTooLarge)

			return
		}

		http.Error(writer, "The OTLP request body cannot be read.", http.StatusBadRequest)

		return
	}

	if len(body) > maxOTLPProxyBodyBytes {
		http.Error(writer, "The OTLP request body is larger than 4 MiB.", http.StatusRequestEntityTooLarge)

		return
	}

	authHeaders, err := p.headers(request.Context())
	if err != nil {
		_, _ = fmt.Fprintf(p.stderr, "toolgate otlp-proxy: failed to obtain credentials: %v\n", err)

		http.Error(writer, "Failed to obtain gateway credentials.", http.StatusBadGateway)

		return
	}

	response, err := p.forward(request.Context(), request, body, authHeaders)
	if err != nil {
		_, _ = fmt.Fprintf(p.stderr, "toolgate otlp-proxy: forward failed: %v\n", err)

		http.Error(writer, "Failed to reach the gateway.", http.StatusBadGateway)

		return
	}

	if response.StatusCode == http.StatusUnauthorized {
		_ = response.Body.Close()

		refreshed := p.refreshedHeaders(request.Context(), authHeaders)

		response, err = p.forward(request.Context(), request, body, refreshed)
		if err != nil {
			_, _ = fmt.Fprintf(p.stderr, "toolgate otlp-proxy: retry forward failed: %v\n", err)

			http.Error(writer, "Failed to reach the gateway.", http.StatusBadGateway)

			return
		}
	}

	defer func() { _ = response.Body.Close() }()

	copyResponse(writer, response)
}

func (p *otlpProxy) refreshedHeaders(ctx context.Context, current map[string]string) map[string]string {
	updated := make(map[string]string, len(current))
	for key, value := range current {
		updated[key] = value
	}

	if token, err := p.refresh(ctx); err == nil && token != "" {
		updated["Authorization"] = "Bearer " + token

		return updated
	}

	if fresh, err := p.headers(ctx); err == nil && len(fresh) > 0 {
		return fresh
	}

	return updated
}

func (p *otlpProxy) forward(ctx context.Context, incoming *http.Request, body []byte, authHeaders map[string]string) (*http.Response, error) {
	target := p.gateway + incoming.URL.Path
	if incoming.URL.RawQuery != "" {
		target += "?" + incoming.URL.RawQuery
	}

	outgoing, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	if contentType := incoming.Header.Get("Content-Type"); contentType != "" {
		outgoing.Header.Set("Content-Type", contentType)
	}

	if encoding := incoming.Header.Get("Content-Encoding"); encoding != "" {
		outgoing.Header.Set("Content-Encoding", encoding)
	}

	if accept := incoming.Header.Get("Accept"); accept != "" {
		outgoing.Header.Set("Accept", accept)
	}

	// Never forward client-supplied identity or auth headers.
	outgoing.Header.Del("Authorization")
	outgoing.Header.Del(auth.WorkspaceHeader)
	outgoing.Header.Del(auth.AttestationHeader)

	for key, value := range authHeaders {
		outgoing.Header.Set(key, value)
	}

	return p.client.Do(outgoing)
}

func copyResponse(writer http.ResponseWriter, response *http.Response) {
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		writer.Header().Set("Content-Type", contentType)
	}

	if retryAfter := response.Header.Get("Retry-After"); retryAfter != "" {
		writer.Header().Set("Retry-After", retryAfter)
	}

	writer.WriteHeader(response.StatusCode)
	_, _ = io.Copy(writer, io.LimitReader(response.Body, maxOTLPProxyBodyBytes))
}

func resolveOTLPProxyGateway(getenv func(string) string, flagValue string) (string, error) {
	if strings.TrimSpace(flagValue) != "" {
		return login.NormalizeGatewayURL(strings.TrimSpace(flagValue))
	}

	return spiffeGatewayURL(getenv)
}

// runOTLPProxy runs `toolgate otlp-proxy`: a local loopback-only HTTP proxy
// that attaches fresh gateway credentials and forwards /v1/traces and
// /v1/logs requests to the configured toolgate gateway.
func runOTLPProxy(ctx context.Context, getenv func(string) string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("otlp-proxy", flag.ContinueOnError)
	flags.SetOutput(stderr)

	listen := flags.String("listen", defaultOTLPProxyListen, "loopback address to listen on (must be 127.0.0.1:<port>)")
	gatewayFlag := flags.String("gateway", "", "gateway base URL (defaults to saved config or TOOLGATE_GATEWAY)")

	if err := flags.Parse(args); err != nil {
		return 2
	}

	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "toolgate otlp-proxy: unexpected argument %q\n", flags.Arg(0))

		return 2
	}

	if err := validateLoopbackListenAddr(*listen); err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate otlp-proxy: %v\n", err)

		return 2
	}

	gateway, err := resolveOTLPProxyGateway(getenv, *gatewayFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate otlp-proxy: %v\n", err)

		return 1
	}

	listener, err := net.Listen("tcp4", *listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate otlp-proxy: listen %s: %v\n", *listen, err)

		return 1
	}

	defer func() { _ = listener.Close() }()

	server := &http.Server{
		Handler:      newOTLPProxy(gateway, stderr, getenv),
		ReadTimeout:  otlpProxyReadTimeout,
		WriteTimeout: otlpProxyWriteTimeout,
		IdleTimeout:  otlpProxyIdleTimeout,
	}

	_, _ = fmt.Fprintf(stdout, "http://%s\n", listener.Addr().String())

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(listener)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = server.Shutdown(shutdownCtx)

		return 0
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(stderr, "toolgate otlp-proxy: %v\n", err)

			return 1
		}

		return 0
	}
}
