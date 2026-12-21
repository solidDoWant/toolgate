package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/solidDoWant/toolgate/internal/client/antigravityusage"
	"github.com/solidDoWant/toolgate/internal/client/headers"
	"github.com/solidDoWant/toolgate/internal/client/sessiontitle"
	"github.com/solidDoWant/toolgate/internal/client/tokenstore"
	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
	"github.com/solidDoWant/toolgate/internal/telemetry/titlemetric"
)

// antigravityStopInput is the part of Antigravity's Stop hook input the hook
// reads.
type antigravityStopInput struct {
	ConversationID        string `json:"conversationId"`
	TranscriptPath        string `json:"transcriptPath"`
	ArtifactDirectoryPath string `json:"artifactDirectoryPath"`
	ModelName             string `json:"modelName"`
	Cwd                   string `json:"cwd"`
}

// sendAntigravityStop reads the Stop hook payload once and sends both new
// token usage and any changed conversation title to /v1/metrics. Every
// failure is dropped so the hook never blocks the turn.
func sendAntigravityStop(ctx context.Context, getenv func(string) string, stdin io.Reader, now time.Time) {
	content, err := io.ReadAll(io.LimitReader(stdin, maxHookInputBytes))
	if err != nil {
		return
	}

	var input antigravityStopInput
	if json.Unmarshal(content, &input) != nil {
		return
	}

	sendAntigravityUsage(ctx, getenv, input, now)
	sendAntigravityTitle(ctx, getenv, input, now)
}

// sendAntigravityUsage reads new PLANNER_RESPONSE token counts from the
// transcript past the saved per-conversation watermark and posts cumulative
// OTLP metrics to /v1/metrics. Every failure is dropped so the next Stop tries
// again.
func sendAntigravityUsage(ctx context.Context, getenv func(string) string, input antigravityStopInput, now time.Time) {
	if !antigravityusage.ValidConversationID(input.ConversationID) || input.TranscriptPath == "" {
		return
	}

	runtimeDir, err := headers.RuntimeDir(getenv)
	if err != nil {
		return
	}

	store := antigravityusage.Store{Dir: filepath.Join(runtimeDir, "antigravity-usage")}
	prev, _ := store.Load(input.ConversationID)

	next, updated := antigravityusage.Scan(input.TranscriptPath, input.ModelName, prev, now)
	if !updated {
		return
	}

	body, err := pmetricotlp.NewExportRequestFromMetrics(
		antigravitymetric.Metrics(input.ConversationID, next.Totals, next.StartedAt, now),
	).MarshalProto()
	if err != nil {
		return
	}

	if postAntigravityMetrics(ctx, getenv, input.Cwd, body) != nil {
		return
	}

	_ = store.Save(input.ConversationID, next, now)
}

// sendAntigravityTitle reads the conversation's title from Antigravity's
// local summary database and posts it as toolgate.session.title when it
// changed or the resend interval elapsed. Every failure is dropped so the
// next Stop tries again.
func sendAntigravityTitle(ctx context.Context, getenv func(string) string, input antigravityStopInput, now time.Time) {
	if !sessiontitle.ValidSessionID(input.ConversationID) {
		return
	}

	runtimeDir, err := headers.RuntimeDir(getenv)
	if err != nil {
		return
	}

	homeDir, _ := tokenstore.HomeDir(getenv)
	dbPath := sessiontitle.AntigravityDBPath(input.ArtifactDirectoryPath, homeDir)

	title := sessiontitle.ReadAntigravity(ctx, dbPath, input.ConversationID)
	if title == "" {
		return
	}

	store := sessiontitle.Store{Dir: filepath.Join(runtimeDir, "antigravity-titles")}

	last, found := store.Last(input.ConversationID)
	if !sessiontitle.Due(last, found, title, now) {
		return
	}

	body, err := pmetricotlp.NewExportRequestFromMetrics(
		titlemetric.Metrics(input.ConversationID, title, now),
	).MarshalProto()
	if err != nil {
		return
	}

	if postAntigravityMetrics(ctx, getenv, input.Cwd, body) != nil {
		return
	}

	_ = store.Record(input.ConversationID, title, now)
}

// postAntigravityMetrics resolves the workspace directory and posts an OTLP
// metrics payload to /v1/metrics using the caller's credentials.
func postAntigravityMetrics(ctx context.Context, getenv func(string) string, cwd string, body []byte) error {
	workingDir := cwd
	if workingDir == "" {
		var err error
		if workingDir, err = os.Getwd(); err != nil {
			return err
		}
	}

	workspace, err := headers.Workspace(ctx, getenv, workingDir)
	if err != nil {
		return err
	}

	return withAccess(ctx, getenv, func(access gatewayAccess) error {
		return postMetrics(ctx, access, workspace, body)
	})
}
