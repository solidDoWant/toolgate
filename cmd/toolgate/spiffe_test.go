package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spiffe/go-spiffe/v2/proto/spiffe/workload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/solidDoWant/toolgate/internal/client/login"
)

// fakeWorkloadAPI is a Workload API server that hands out JWT-SVIDs.
type fakeWorkloadAPI struct {
	workload.UnimplementedSpiffeWorkloadAPIServer

	key       *ecdsa.PrivateKey
	counter   atomic.Int64
	fail      bool
	mu        sync.Mutex
	audiences [][]string
}

func (f *fakeWorkloadAPI) FetchJWTSVID(ctx context.Context, request *workload.JWTSVIDRequest) (*workload.JWTSVIDResponse, error) {
	metadata.FromIncomingContext(ctx) //nolint:errcheck // only the call matters

	f.mu.Lock()
	f.audiences = append(f.audiences, request.GetAudience())
	f.mu.Unlock()

	if f.fail {
		return nil, context.DeadlineExceeded
	}

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return nil, err
	}

	const id = "spiffe://allowed.test/workspace/dev"

	token, err := jwt.Signed(signer).Claims(jwt.Claims{
		Subject:  id,
		Audience: request.GetAudience(),
		Expiry:   jwt.NewNumericDate(time.Now().Add(time.Hour)),
		ID:       "svid-" + strconv.FormatInt(f.counter.Add(1), 10),
	}).Serialize()
	if err != nil {
		return nil, err
	}

	return &workload.JWTSVIDResponse{Svids: []*workload.JWTSVID{{SpiffeId: id, Svid: token}}}, nil
}

// startWorkloadAPI serves the fake on a Unix socket and returns its address.
func startWorkloadAPI(t *testing.T, fail bool) (string, *fakeWorkloadAPI) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	fake := &fakeWorkloadAPI{key: key, fail: fail}
	server := grpc.NewServer()
	workload.RegisterSpiffeWorkloadAPIServer(server, fake)

	shortDir, err := os.MkdirTemp("", "wl")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	socket := filepath.Join(shortDir, "a.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	require.NoError(t, err)

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(server.Stop)

	return "unix://" + socket, fake
}

// recordingGateway answers every request with an empty JSON object and
// records the Authorization header of each.
func recordingGateway(t *testing.T) (string, func() []string) {
	t.Helper()

	var (
		mu      sync.Mutex
		bearers []string
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()

		bearers = append(bearers, request.Header.Get("Authorization"))
		mu.Unlock()

		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"sessions":[],"servers":[],"secrets":[],"profile":{}}`))
	}))
	t.Cleanup(server.Close)

	return server.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return append([]string(nil), bearers...)
	}
}

func TestClientCommandsSendAJWTSVID(t *testing.T) {
	t.Run("with TOOLGATE_SPIFFE_SOCKET every client command sends a fresh JWT-SVID", func(t *testing.T) {
		t.Parallel()

		env := testEnv{}

		isolateUserConfig(t, env)

		socket, fake := startWorkloadAPI(t, false)
		gatewayURL, bearers := recordingGateway(t)

		env.set("TOOLGATE_SPIFFE_SOCKET", socket)
		env.set("TOOLGATE_GATEWAY", gatewayURL)
		env.set("TOOLGATE_SESSION", "session-1")
		env.set("TOOLGATE_WORKSPACE", "dev")
		env.set("XDG_RUNTIME_DIR", t.TempDir())
		env.set("CLAUDE_CODE_SESSION_ID", "session-1")

		gatewayCommands := [][]string{
			{"servers"},
			{"secret", "list"},
			{"sessions"},
		}

		seen := map[string]bool{}
		checkRun := func(name string, got []string) {
			t.Helper()
			require.NotEmpty(t, got, "%s sends a request", name)

			first := got[0]
			assert.True(t, strings.HasPrefix(first, "Bearer ey"), "%s bearer: %q", name, first)

			for _, bearer := range got[1:] {
				assert.Equal(t, first, bearer, "%s reuses its fetched JWT-SVID", name)
			}

			seen[first] = true
		}

		for _, command := range gatewayCommands {
			before := len(bearers())
			code, _, stderr := runCLI(t, env, "", command...)
			// `servers` speaks MCP, which the plain fake gateway doesn't, so
			// only the credential it sent is checked for that one.
			if command[0] != "servers" {
				require.Equal(t, 0, code, "%v: %s", command, stderr)
			}

			checkRun(strings.Join(command, " "), bearers()[before:])
		}

		// `audit tail` reconnects until interrupted, so one stream is opened
		// directly.
		before := len(bearers())
		tail := tailer{stdout: &strings.Builder{}, stderr: &strings.Builder{}}
		require.NoError(t, tail.once(t.Context(), env.get))

		tailBearers := bearers()[before:]
		require.Len(t, tailBearers, 1)
		checkRun("audit tail", tailBearers)

		for _, command := range [][]string{{"headers"}, {"otel-headers"}} {
			code, stdout, stderr := runCLI(t, env, "", command...)
			require.Equal(t, 0, code, "%v: %s", command, stderr)

			var values map[string]string
			require.NoError(t, json.Unmarshal([]byte(stdout), &values))
			assert.True(t, strings.HasPrefix(values["Authorization"], "Bearer ey"), "%v", command)
		}

		before = len(bearers())
		code, _, stderr := runCLI(t, env, `{"session_id":"session-1"}`, "hook", "session-start")
		require.Equal(t, 0, code, stderr)
		checkRun("hook session-start", bearers()[before:])

		assert.Len(t, seen, 5, "every run fetches a fresh JWT-SVID")

		fake.mu.Lock()
		defer fake.mu.Unlock()

		assert.Len(t, fake.audiences, len(seen)+2)

		for _, audience := range fake.audiences {
			assert.Equal(t, []string{"toolgate"}, audience)
		}
	})
}

func TestSpiffeFetchFailureNeverFallsBackToTheSignIn(t *testing.T) {
	t.Parallel()

	env := testEnv{}

	isolateUserConfig(t, env)

	socket, _ := startWorkloadAPI(t, true)
	gatewayURL, bearers := recordingGateway(t)

	// A saved sign-in exists but must not be used.
	settingsDir, err := configDir(env.get)
	require.NoError(t, err)
	require.NoError(t, login.SaveSettings(settingsDir, login.Settings{Gateway: gatewayURL}))

	env.set("TOOLGATE_SPIFFE_SOCKET", socket)
	env.set("TOOLGATE_SESSION", "session-1")
	env.set("TOOLGATE_WORKSPACE", "dev")

	for _, command := range [][]string{{"servers"}, {"sessions"}, {"secret", "list"}, {"headers"}, {"otel-headers"}} {
		code, stdout, stderr := runCLI(t, env, "", command...)
		assert.Equal(t, 1, code, "%v", command)
		assert.Empty(t, stdout, "%v", command)
		assert.Contains(t, stderr, "JWT-SVID", "%v", command)
		assert.NotContains(t, stderr, "toolgate login", "%v", command)
	}

	assert.Empty(t, bearers(), "nothing reaches the gateway")
}

func TestSpiffeNeedsAGatewayURLForGatewayCommands(t *testing.T) {
	t.Parallel()

	env := testEnv{}

	isolateUserConfig(t, env)

	socket, _ := startWorkloadAPI(t, false)

	env.set("TOOLGATE_SPIFFE_SOCKET", socket)
	env.set("TOOLGATE_GATEWAY", "")

	code, _, stderr := runCLI(t, env, "", "sessions")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "TOOLGATE_GATEWAY")

	// headers works without the gateway URL.
	env.set("TOOLGATE_SESSION", "session-1")
	env.set("TOOLGATE_WORKSPACE", "dev")

	code, _, stderr = runCLI(t, env, "", "headers")
	assert.Equal(t, 0, code, stderr)
}
