//go:build !windows

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/solidDoWant/toolgate/internal/auth"
	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
)

const (
	antigravityRootConv     = "6f72b890-f15e-43b8-8374-db1aa6310649"
	antigravitySubagentConv = "a3d76d3a-1111-2222-3333-444444444444"
)

func antigravityHookSetup(t *testing.T, env environment, transcriptLines ...string) (*titleGateway, string) {
	t.Helper()

	isolateUserConfig(t, env)
	env.set("XDG_RUNTIME_DIR", t.TempDir())

	gateway := &titleGateway{}
	gateway.status.Store(http.StatusOK)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body []byte

		if request.Body != nil {
			buf := make([]byte, 0, 1024)

			tmp := make([]byte, 4096)
			for {
				n, err := request.Body.Read(tmp)
				if n > 0 {
					buf = append(buf, tmp[:n]...)
				}

				if err != nil {
					break
				}
			}

			body = buf
		}

		gateway.mu.Lock()
		gateway.requests = append(gateway.requests, request)
		gateway.bodies = append(gateway.bodies, body)
		gateway.mu.Unlock()

		writer.WriteHeader(int(gateway.status.Load()))
	}))
	t.Cleanup(server.Close)

	env.set("TOOLGATE_GATEWAY", server.URL)
	env.set("TOOLGATE_TOKEN_COMMAND", "echo "+commandJWT("agy-hook", time.Now().Add(time.Hour)))
	env.set("TOOLGATE_WORKSPACE", "dev-box")

	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(transcriptLines, "\n")+"\n"), 0o600))

	return gateway, path
}

func antigravityStopStdin(conversationID, rootConversationID, transcript, modelName, cwd string) string {
	payload := map[string]string{
		"conversationId":     conversationID,
		"rootConversationId": rootConversationID,
		"transcriptPath":     transcript,
		"modelName":          modelName,
		"cwd":                cwd,
		"hookEventName":      "Stop",
	}
	encoded, _ := json.Marshal(payload)

	return string(encoded)
}

func runAntigravityStopHook(t *testing.T, env environment, input string) {
	t.Helper()

	var stdout, stderr strings.Builder

	code := runWithInput(env.get, []string{"hook", "stop", "--client", "antigravity"}, strings.NewReader(input), &stdout, &stderr)
	assert.Equal(t, 0, code)
	assert.Equal(t, "{}\n", stdout.String())
	assert.Empty(t, stderr.String())
}

func decodeAntigravityTokenPoints(t *testing.T, body []byte) map[string]int64 {
	t.Helper()

	request := pmetricotlp.NewExportRequest()
	require.NoError(t, request.UnmarshalProto(body))

	resource := request.Metrics().ResourceMetrics()
	require.Equal(t, 1, resource.Len())

	service, _ := resource.At(0).Resource().Attributes().Get("service.name")
	assert.Equal(t, antigravitymetric.ServiceName, service.Str())

	metrics := resource.At(0).ScopeMetrics().At(0).Metrics()
	require.Equal(t, 1, metrics.Len())

	metric := metrics.At(0)
	assert.Equal(t, antigravitymetric.Name, metric.Name())
	assert.Equal(t, pmetric.MetricTypeSum, metric.Type())
	assert.True(t, metric.Sum().IsMonotonic())
	assert.Equal(t, pmetric.AggregationTemporalityCumulative, metric.Sum().AggregationTemporality())

	points := metric.Sum().DataPoints()

	out := make(map[string]int64, points.Len())
	for index := range points.Len() {
		point := points.At(index)
		sessionID, _ := point.Attributes().Get(antigravitymetric.AttributeSessionID)
		model, _ := point.Attributes().Get(antigravitymetric.AttributeModel)
		kind, _ := point.Attributes().Get(antigravitymetric.AttributeType)
		out[sessionID.Str()+"|"+model.Str()+"|"+kind.Str()] = point.IntValue()
	}

	return out
}

func TestAntigravityStopHookSendsCumulativeUsageAcrossTurns(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, transcript := antigravityHookSetup(t, env,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":1000,"output_tokens":100,"cache_read_tokens":400}`,
		`{"step_index":1,"type":"GENERIC","content":"tool output"}`,
	)

	attestationFile := filepath.Join(t.TempDir(), "attestation-token")
	require.NoError(t, os.WriteFile(attestationFile, []byte("test-attestation-token\n"), 0o600))
	env.set("TOOLGATE_ATTESTATION_TOKEN_FILE", attestationFile)

	cwd := t.TempDir()
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "gemini-4-carbon-low", cwd))

	requests, bodies := gateway.seen()
	require.Len(t, requests, 1)
	assert.Equal(t, http.MethodPost, requests[0].Method)
	assert.Equal(t, "/v1/metrics", requests[0].URL.Path)
	assert.Equal(t, "application/x-protobuf", requests[0].Header.Get("Content-Type"))
	assert.Equal(t, "dev-box", requests[0].Header.Get(auth.WorkspaceHeader))
	assert.Equal(t, "test-attestation-token", requests[0].Header.Get(auth.AttestationHeader))
	assert.True(t, strings.HasPrefix(requests[0].Header.Get("Authorization"), "Bearer "))

	assert.Equal(t, map[string]int64{
		antigravityRootConv + "|gemini-4-carbon-low|input":     1000,
		antigravityRootConv + "|gemini-4-carbon-low|output":    100,
		antigravityRootConv + "|gemini-4-carbon-low|cacheRead": 400,
	}, decodeAntigravityTokenPoints(t, bodies[0]))

	// Calling Stop again with no new steps sends nothing.
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "gemini-4-carbon-low", cwd))

	requests, _ = gateway.seen()
	assert.Len(t, requests, 1)

	// Appending a second turn emits cumulative monotonic totals.
	file, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString(`{"step_index":2,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":500,"output_tokens":50,"cache_read_tokens":200}` + "\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())

	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "gemini-4-carbon-low", cwd))

	_, bodies = gateway.seen()
	require.Len(t, bodies, 2)

	assert.Equal(t, map[string]int64{
		antigravityRootConv + "|gemini-4-carbon-low|input":     1500,
		antigravityRootConv + "|gemini-4-carbon-low|output":    150,
		antigravityRootConv + "|gemini-4-carbon-low|cacheRead": 600,
	}, decodeAntigravityTokenPoints(t, bodies[1]))
}

func TestAntigravityStopHookTracksSubagentSeparately(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, parentTranscript := antigravityHookSetup(t, env,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":200,"output_tokens":20,"cache_read_tokens":0}`,
	)

	subagentTranscript := filepath.Join(t.TempDir(), "subagent.jsonl")
	require.NoError(t, os.WriteFile(subagentTranscript, []byte(
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-helium","input_tokens":300,"output_tokens":30,"cache_read_tokens":100}`+"\n",
	), 0o600))

	cwd := t.TempDir()
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, parentTranscript, "", cwd))
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravitySubagentConv, antigravityRootConv, subagentTranscript, "", cwd))

	_, bodies := gateway.seen()
	require.Len(t, bodies, 2)

	assert.Equal(t, map[string]int64{
		antigravityRootConv + "|gemini-4-carbon-low|input":  200,
		antigravityRootConv + "|gemini-4-carbon-low|output": 20,
	}, decodeAntigravityTokenPoints(t, bodies[0]))
	assert.Equal(t, map[string]int64{
		antigravitySubagentConv + "|gemini-4-helium|input":     300,
		antigravitySubagentConv + "|gemini-4-helium|output":    30,
		antigravitySubagentConv + "|gemini-4-helium|cacheRead": 100,
	}, decodeAntigravityTokenPoints(t, bodies[1]))
}

func TestAntigravityStopHookFailsOpenAndRetriesOnError(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, transcript := antigravityHookSetup(t, env,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":100,"output_tokens":10,"cache_read_tokens":0}`,
	)

	cwd := t.TempDir()

	// Invalid inputs fail open without sending anything.
	runAntigravityStopHook(t, env, "not json")
	runAntigravityStopHook(t, env, antigravityStopStdin("../bad-id", antigravityRootConv, transcript, "", cwd))
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, filepath.Join(t.TempDir(), "missing.jsonl"), "", cwd))

	requests, _ := gateway.seen()
	assert.Empty(t, requests)

	// 404 (otlpIngest disabled) fails open and does not persist watermark.
	gateway.status.Store(http.StatusNotFound)
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "", cwd))

	// Next Stop succeeds and sends the unsaved tokens.
	gateway.status.Store(http.StatusOK)
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "", cwd))
	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "", cwd))

	requests, _ = gateway.seen()
	assert.Len(t, requests, 2, "failed send retries once; succeeded send is not repeated")
}

func TestAntigravityStopHookRejectsUnsupportedClient(t *testing.T) {
	t.Parallel()

	env := testEnv{}

	var stdout, stderr strings.Builder

	code := runWithInput(env.get, []string{"hook", "stop", "--client", "unknown"}, strings.NewReader("{}"), &stdout, &stderr)
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "unsupported client")
}

func TestAntigravityStopHookGivesUpOnASlowGatewayWithinItsTimeout(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	isolateUserConfig(t, env)
	env.set("XDG_RUNTIME_DIR", t.TempDir())

	release := make(chan struct{})
	arrived := make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		select {
		case arrived <- time.Now():
		default:
		}

		<-release
	}))

	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	env.set("TOOLGATE_GATEWAY", server.URL)
	env.set("TOOLGATE_TOKEN_COMMAND", "echo "+commandJWT("agy-slow", time.Now().Add(time.Hour)))
	env.set("TOOLGATE_WORKSPACE", "dev-box")

	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte(
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":100,"output_tokens":10,"cache_read_tokens":0}`+"\n",
	), 0o600))

	runAntigravityStopHook(t, env, antigravityStopStdin(antigravityRootConv, antigravityRootConv, transcript, "", t.TempDir()))

	returned := time.Now()

	select {
	case requestAt := <-arrived:
		assert.Less(t, returned.Sub(requestAt), titleSendTimeout+2*time.Second)
	default:
		require.Fail(t, "the hook never sent the usage request")
	}

	select {
	case <-release:
		require.Fail(t, "the gateway was released before the hook returned")
	default:
	}
}
