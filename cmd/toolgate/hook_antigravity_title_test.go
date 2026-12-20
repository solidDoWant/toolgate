//go:build !windows

package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/solidDoWant/toolgate/internal/auth"
	"github.com/solidDoWant/toolgate/internal/telemetry/titlemetric"
)

func setupAntigravityTitleDB(t *testing.T, appDataDir, conversationID, title string) (string, string) {
	t.Helper()

	dbPath := filepath.Join(appDataDir, "conversation_summaries.db")
	require.NoError(t, os.MkdirAll(appDataDir, 0o700))

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)

	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT "");`)
	require.NoError(t, err)
	_, err = db.ExecContext(
		t.Context(),
		`INSERT INTO conversation_summaries (conversation_id, title) VALUES (?, ?)
		 ON CONFLICT(conversation_id) DO UPDATE SET title = excluded.title`,
		conversationID,
		title,
	)
	require.NoError(t, err)

	return dbPath, filepath.Join(appDataDir, "brain", conversationID)
}

func antigravityStopWithArtifactsStdin(conversationID, transcript, artifactDir, cwd string) string {
	payload := map[string]string{
		"conversationId":        conversationID,
		"rootConversationId":    conversationID,
		"transcriptPath":        transcript,
		"artifactDirectoryPath": artifactDir,
		"cwd":                   cwd,
		"hookEventName":         "Stop",
	}
	encoded, _ := json.Marshal(payload)

	return string(encoded)
}

func TestAntigravityStopHookSendsSessionTitle(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, transcript := antigravityHookSetup(t, env)
	appDataDir := filepath.Join(t.TempDir(), "antigravity-cli")
	_, artifactDir := setupAntigravityTitleDB(t, appDataDir, antigravityRootConv, "Debug billing query")

	runAntigravityStopHook(t, env, antigravityStopWithArtifactsStdin(antigravityRootConv, transcript, artifactDir, t.TempDir()))

	requests, bodies := gateway.seen()
	require.Len(t, requests, 1)
	assert.Equal(t, http.MethodPost, requests[0].Method)
	assert.Equal(t, "/v1/metrics", requests[0].URL.Path)
	assert.Equal(t, "application/x-protobuf", requests[0].Header.Get("Content-Type"))
	assert.Equal(t, "dev-box", requests[0].Header.Get(auth.WorkspaceHeader))
	assert.True(t, strings.HasPrefix(requests[0].Header.Get("Authorization"), "Bearer "))

	request := pmetricotlp.NewExportRequest()
	require.NoError(t, request.UnmarshalProto(bodies[0]))

	resource := request.Metrics().ResourceMetrics()
	require.Equal(t, 1, resource.Len())

	service, _ := resource.At(0).Resource().Attributes().Get("service.name")
	assert.Equal(t, titlemetric.ServiceName, service.Str())

	metrics := resource.At(0).ScopeMetrics().At(0).Metrics()
	require.Equal(t, 1, metrics.Len())
	assert.Equal(t, titlemetric.Name, metrics.At(0).Name())

	points := metrics.At(0).Gauge().DataPoints()
	require.Equal(t, 1, points.Len())
	assert.EqualValues(t, 1, points.At(0).IntValue())
	assert.Equal(t, map[string]any{
		titlemetric.AttributeSessionID: antigravityRootConv,
		titlemetric.AttributeTitle:     "Debug billing query",
	}, points.At(0).Attributes().AsRaw())
}

func TestAntigravityStopHookResendsTitleOnRenameOrAfterOneHour(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, _ := antigravityHookSetup(t, env)
	appDataDir := filepath.Join(t.TempDir(), "antigravity-cli")
	_, artifactDir := setupAntigravityTitleDB(t, appDataDir, antigravityRootConv, "Initial title")

	input := antigravityStopInput{
		ConversationID:        antigravityRootConv,
		ArtifactDirectoryPath: artifactDir,
		Cwd:                   t.TempDir(),
	}
	start := time.Now()

	sendAntigravityTitle(t.Context(), env.get, input, start)
	sendAntigravityTitle(t.Context(), env.get, input, start.Add(30*time.Minute))

	requests, _ := gateway.seen()
	assert.Len(t, requests, 1, "unchanged title is not resent within one hour")

	// Renaming sends immediately.
	setupAntigravityTitleDB(t, appDataDir, antigravityRootConv, "Renamed title")
	sendAntigravityTitle(t.Context(), env.get, input, start.Add(35*time.Minute))

	requests, bodies := gateway.seen()
	require.Len(t, requests, 2)

	request := pmetricotlp.NewExportRequest()
	require.NoError(t, request.UnmarshalProto(bodies[1]))
	title, _ := request.Metrics().ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints().At(0).Attributes().Get(titlemetric.AttributeTitle)
	assert.Equal(t, "Renamed title", title.Str())

	// Same title after one hour resends.
	sendAntigravityTitle(t.Context(), env.get, input, start.Add(96*time.Minute))

	requests, _ = gateway.seen()
	assert.Len(t, requests, 3, "same title resends after one hour")
}

func TestAntigravityStopHookSendsUsageAndTitleFromOneStdin(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, transcript := antigravityHookSetup(t, env,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":500,"output_tokens":50,"cache_read_tokens":0}`,
	)
	appDataDir := filepath.Join(t.TempDir(), "antigravity-cli")
	_, artifactDir := setupAntigravityTitleDB(t, appDataDir, antigravityRootConv, "Combined turn")

	runAntigravityStopHook(t, env, antigravityStopWithArtifactsStdin(antigravityRootConv, transcript, artifactDir, t.TempDir()))

	requests, bodies := gateway.seen()
	require.Len(t, requests, 2)

	var names []string

	for _, body := range bodies {
		req := pmetricotlp.NewExportRequest()
		require.NoError(t, req.UnmarshalProto(body))
		names = append(names, req.Metrics().ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Name())
	}

	assert.Equal(t, []string{"antigravity.token.usage", titlemetric.Name}, names)
}

func TestAntigravityStopHookFailsOpenWhenTitleMissingOrGatewayErrors(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	gateway, transcript := antigravityHookSetup(t, env)
	appDataDir := filepath.Join(t.TempDir(), "antigravity-cli")
	artifactDir := filepath.Join(appDataDir, "brain", antigravityRootConv)

	// Missing database fails open without sending anything.
	runAntigravityStopHook(t, env, antigravityStopWithArtifactsStdin(antigravityRootConv, transcript, artifactDir, t.TempDir()))

	requests, _ := gateway.seen()
	assert.Empty(t, requests)

	// Create DB with title, simulate failed send, then verify retry succeeds.
	setupAntigravityTitleDB(t, appDataDir, antigravityRootConv, "Retry title")
	gateway.status.Store(http.StatusServiceUnavailable)
	runAntigravityStopHook(t, env, antigravityStopWithArtifactsStdin(antigravityRootConv, transcript, artifactDir, t.TempDir()))

	gateway.status.Store(http.StatusOK)
	runAntigravityStopHook(t, env, antigravityStopWithArtifactsStdin(antigravityRootConv, transcript, artifactDir, t.TempDir()))
	runAntigravityStopHook(t, env, antigravityStopWithArtifactsStdin(antigravityRootConv, transcript, artifactDir, t.TempDir()))

	requests, _ = gateway.seen()
	assert.Len(t, requests, 2, "failed send retries once; succeeded send is not repeated")
}
