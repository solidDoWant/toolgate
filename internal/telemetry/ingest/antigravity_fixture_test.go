package ingest_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"

	"github.com/solidDoWant/toolgate/internal/telemetry/ingest"
)

const antigravityFixtureDirectory = "../../../test/fixtures/otlp/antigravity"

var genAIContentAttributeNames = []string{
	"gen_ai.prompt",
	"gen_ai.completion",
	"gen_ai.input.messages",
	"gen_ai.output.messages",
	"gen_ai.system_instructions",
	"gen_ai.tool.call.arguments",
	"gen_ai.tool.call.result",
	"gen_ai.tool.definitions",
	"gen_ai.choice.message",
	"gen_ai.evaluation.explanation",
	"content",
}

func assertVerifiedIdentity(t *testing.T, where string, attributes pcommon.Map) {
	t.Helper()

	userID, found := attributes.Get("user.id")
	assert.True(t, found, "%s missing user.id", where)
	assert.Equal(t, testSubject, userID.Str(), "%s user.id", where)

	endUserID, found := attributes.Get("enduser.id")
	assert.True(t, found, "%s missing enduser.id", where)
	assert.Equal(t, testSubject, endUserID.Str(), "%s enduser.id", where)

	userEmail, found := attributes.Get("user.email")
	assert.True(t, found, "%s missing user.email", where)
	assert.Equal(t, testEmail, userEmail.Str(), "%s user.email", where)

	workspaceID, found := attributes.Get("workspace.id")
	assert.True(t, found, "%s missing workspace.id", where)
	assert.Equal(t, testWorkspace, workspaceID.Str(), "%s workspace.id", where)

	_, spoofed := attributes.Get("User-Email")
	assert.False(t, spoofed, "%s kept spoofed User-Email", where)
}

func countGenAIContent(traces []ptrace.Traces, logs []plog.Logs) map[string]int {
	counts := map[string]int{}

	countAttributes := func(attributes pcommon.Map) {
		for _, name := range genAIContentAttributeNames {
			if _, found := attributes.Get(name); found {
				counts[name]++
			}
		}
	}

	for _, export := range traces {
		for _, resource := range export.ResourceSpans().All() {
			for _, scope := range resource.ScopeSpans().All() {
				for _, span := range scope.Spans().All() {
					countAttributes(span.Attributes())

					for _, event := range span.Events().All() {
						countAttributes(event.Attributes())
						counts["span_event:"+event.Name()]++
					}
				}
			}
		}
	}

	for _, export := range logs {
		for _, resource := range export.ResourceLogs().All() {
			for _, scope := range resource.ScopeLogs().All() {
				for _, record := range scope.LogRecords().All() {
					countAttributes(record.Attributes())

					name := record.EventName()
					if name == "" {
						if eventAttr, ok := record.Attributes().Get("event.name"); ok {
							name = eventAttr.Str()
						}
					}

					counts["log_event:"+name]++
				}
			}
		}
	}

	return counts
}

func TestIngestAntigravityFixtures(t *testing.T) {
	tracesBody, err := os.ReadFile(filepath.Join(antigravityFixtureDirectory, "001-traces.json"))
	require.NoError(t, err)

	logsBody, err := os.ReadFile(filepath.Join(antigravityFixtureDirectory, "002-logs.json"))
	require.NoError(t, err)

	inTracesReq := ptraceotlp.NewExportRequest()
	require.NoError(t, inTracesReq.UnmarshalJSON(tracesBody))

	inLogsReq := plogotlp.NewExportRequest()
	require.NoError(t, inLogsReq.UnmarshalJSON(logsBody))

	before := countGenAIContent([]ptrace.Traces{inTracesReq.Traces()}, []plog.Logs{inLogsReq.Logs()})
	require.NotZero(t, before["gen_ai.prompt"])
	require.NotZero(t, before["gen_ai.completion"])
	require.NotZero(t, before["gen_ai.input.messages"])
	require.NotZero(t, before["gen_ai.output.messages"])
	require.NotZero(t, before["gen_ai.system_instructions"])
	require.NotZero(t, before["gen_ai.tool.call.arguments"])
	require.NotZero(t, before["gen_ai.tool.call.result"])
	require.NotZero(t, before["span_event:gen_ai.content.prompt"])
	require.NotZero(t, before["log_event:gen_ai.client.inference.operation.details"])
	require.NotZero(t, before["log_event:gen_ai.user.message"])

	for _, allowContent := range []bool{false, true} {
		name := "content removed"
		if allowContent {
			name = "content allowed"
		}

		t.Run(name, func(t *testing.T) {
			fake := newBackend(t)
			gateway := newGateway(t, ingest.Options{Endpoint: fake.server.URL, AllowContent: allowContent})
			token := gateway.token(t, true)

			response, body := gateway.post(t, post{
				signal: "traces", body: tracesBody, contentType: "application/json", token: token,
			})
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))

			response, body = gateway.post(t, post{
				signal: "logs", body: logsBody, contentType: "application/json", token: token,
			})
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))

			tracesOut := ptraceotlp.NewExportRequest()
			require.NoError(t, tracesOut.UnmarshalProto(fake.only(t, "/v1/traces")))

			logsOut := plogotlp.NewExportRequest()
			require.NoError(t, logsOut.UnmarshalProto(fake.only(t, "/v1/logs")))

			after := countGenAIContent([]ptrace.Traces{tracesOut.Traces()}, []plog.Logs{logsOut.Logs()})

			// Check content attributes.
			for _, attrName := range genAIContentAttributeNames {
				if allowContent {
					assert.Equal(t, before[attrName], after[attrName], "%s count", attrName)
				} else {
					assert.Zero(t, after[attrName], "%s reached the backend", attrName)
				}
			}

			// Check content span and log events.
			removedSpanEvents := []string{"span_event:gen_ai.content.prompt", "span_event:gen_ai.content.completion", "span_event:gen_ai.user.message"}
			for _, eventKey := range removedSpanEvents {
				if allowContent {
					assert.Equal(t, before[eventKey], after[eventKey], "%s count", eventKey)
				} else {
					assert.Zero(t, after[eventKey], "%s reached the backend", eventKey)
				}
			}

			assert.Equal(t, 1, after["span_event:gen_ai.client.request"])

			removedLogEvents := []string{"log_event:gen_ai.client.inference.operation.details", "log_event:gen_ai.user.message"}
			for _, eventKey := range removedLogEvents {
				if allowContent {
					assert.Equal(t, before[eventKey], after[eventKey], "%s count", eventKey)
				} else {
					assert.Zero(t, after[eventKey], "%s reached the backend", eventKey)
				}
			}

			assert.Equal(t, 1, after["log_event:antigravity.gen_ai.usage"])
			assert.Equal(t, 1, after["log_event:antigravity.step.completed"])

			// Resource identity must be removed even when content is allowed.
			resourceAttrs := tracesOut.Traces().ResourceSpans().At(0).Resource().Attributes()
			_, hasResourceUser := resourceAttrs.Get("user.id")
			assert.False(t, hasResourceUser, "resource kept spoofed user.id")

			// Span attributes preserve models, latency, tokens, and verified identity.
			spanAttrs := tracesOut.Traces().ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes()
			assertVerifiedIdentity(t, "gen_ai.chat span", spanAttrs)

			for key, want := range map[string]string{
				"gen_ai.request.model":                 "gemini-4-carbon",
				"gen_ai.response.model":                "gemini-4-carbon",
				"gen_ai.provider.name":                 "google",
				"gen_ai.usage.input_tokens":            "11768",
				"gen_ai.usage.output_tokens":           "42",
				"gen_ai.server.time_to_first_token_ms": "1752",
			} {
				val, ok := spanAttrs.Get(key)
				assert.True(t, ok, "span missing %s", key)

				if ok {
					assert.Equal(t, want, val.AsString(), "span attribute %s", key)
				}
			}

			// Usage log record preserves models, latency, tokens, and verified identity.
			usageAttrs := logsOut.Logs().ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).Attributes()
			assertVerifiedIdentity(t, "antigravity.gen_ai.usage log", usageAttrs)

			for _, kept := range []string{
				"gen_ai.request.model",
				"gen_ai.response.model",
				"gen_ai.provider.name",
				"gen_ai.usage.input_tokens",
				"gen_ai.usage.output_tokens",
				"gen_ai.usage.cache_read.input_tokens",
				"gen_ai.usage.cache_creation.input_tokens",
				"antigravity.usage.response_output_tokens",
				"antigravity.usage.thinking_output_tokens",
				"gen_ai.server.time_to_first_token_ms",
			} {
				_, ok := usageAttrs.Get(kept)
				assert.True(t, ok, "usage log missing %s", kept)
			}
		})
	}
}
