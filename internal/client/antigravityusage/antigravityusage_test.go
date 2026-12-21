package antigravityusage

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
)

const testConversationID = "6f72b890-f15e-43b8-8374-db1aa6310649"

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))

	return path
}

func TestScanCountsNewPlannerResponsesPastWatermark(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	transcript := writeTranscript(t,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":100,"output_tokens":20,"cache_read_tokens":50}`,
		`{"step_index":1,"type":"USER_INPUT","content":"hi"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":200,"output_tokens":30,"cache_read_tokens":100}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":999,"output_tokens":999,"cache_read_tokens":999}`,
	)

	first, updated := Scan(transcript, "", newState(), now)
	require.True(t, updated)
	assert.Equal(t, 2, first.LastStepIndex)
	assert.Equal(t, now, first.StartedAt)
	assert.Equal(t, map[string]map[string]int64{
		"gemini-4-carbon-low": {
			antigravitymetric.TypeInput:     300,
			antigravitymetric.TypeOutput:    50,
			antigravitymetric.TypeCacheRead: 150,
		},
	}, first.Totals)

	// Re-scanning the unchanged transcript produces no new usage.
	again, updated := Scan(transcript, "", first, now.Add(time.Minute))
	assert.False(t, updated)
	assert.Equal(t, first, again)

	// Appending a new step adds only the new step's counts.
	file, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString(`{"step_index":3,"type":"PLANNER_RESPONSE","model":"gemini-4-helium","input_tokens":400,"output_tokens":40,"cache_read_tokens":0}` + "\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())

	later := now.Add(2 * time.Minute)
	second, updated := Scan(transcript, "", first, later)
	require.True(t, updated)
	assert.Equal(t, 3, second.LastStepIndex)
	assert.Equal(t, now, second.StartedAt)
	assert.Equal(t, map[string]map[string]int64{
		"gemini-4-carbon-low": {
			antigravitymetric.TypeInput:     300,
			antigravitymetric.TypeOutput:    50,
			antigravitymetric.TypeCacheRead: 150,
		},
		"gemini-4-helium": {
			antigravitymetric.TypeInput:  400,
			antigravitymetric.TypeOutput: 40,
		},
	}, second.Totals)
}

func TestScanFallsBackToDefaultModelAndSkipsMalformedOrNegativeEntries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	transcript := writeTranscript(t,
		`not json "PLANNER_RESPONSE"`,
		`{"type":"PLANNER_RESPONSE","input_tokens":100}`,
		`{"step_index":-1,"type":"PLANNER_RESPONSE","input_tokens":100}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","input_tokens":-10,"output_tokens":25,"cache_read_tokens":0}`,
	)

	state, updated := Scan(transcript, "gemini-4-carbon-low", newState(), now)
	require.True(t, updated)
	assert.Equal(t, 1, state.LastStepIndex)
	assert.Equal(t, map[string]map[string]int64{
		"gemini-4-carbon-low": {
			antigravitymetric.TypeOutput: 25,
		},
	}, state.Totals)
}

func TestScanHandlesLongPlannerResponseLines(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	padding := strings.Repeat("a", 128<<10)
	transcript := writeTranscript(t,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":55,"output_tokens":11,"cache_read_tokens":22,"content":"`+padding+`"}`,
	)

	state, updated := Scan(transcript, "", newState(), now)
	require.True(t, updated)
	assert.Equal(t, int64(55), state.Totals["gemini-4-carbon-low"][antigravitymetric.TypeInput])
	assert.Equal(t, int64(11), state.Totals["gemini-4-carbon-low"][antigravitymetric.TypeOutput])
	assert.Equal(t, int64(22), state.Totals["gemini-4-carbon-low"][antigravitymetric.TypeCacheRead])
}

func TestScanFailsOpenForMissingOrUnreadableTranscript(t *testing.T) {
	t.Parallel()

	state, updated := Scan(filepath.Join(t.TempDir(), "missing.jsonl"), "", newState(), time.Now())
	assert.False(t, updated)
	assert.Equal(t, newState(), state)
}

func TestStoreSaveLoadAndPrune(t *testing.T) {
	t.Parallel()

	store := Store{Dir: t.TempDir()}
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)

	state := State{
		LastStepIndex: 4,
		StartedAt:     now.Add(-time.Hour),
		Totals: map[string]map[string]int64{
			"gemini-4-carbon-low": {antigravitymetric.TypeInput: 1000},
		},
	}

	require.NoError(t, store.Save(testConversationID, state, now))

	loaded, found := store.Load(testConversationID)
	require.True(t, found)
	assert.Equal(t, state, loaded)

	// An expired sibling file is pruned on the next Save.
	oldID := "a3d76d3a-1111-2222-3333-444444444444"
	oldPath := filepath.Join(store.Dir, oldID)
	require.NoError(t, os.WriteFile(oldPath, []byte(`{}`), 0o600))

	oldTime := now.Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(oldPath, oldTime, oldTime))

	require.NoError(t, store.Save(testConversationID, state, now))

	_, err := os.Stat(oldPath)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// Non-UUID IDs are rejected.
	require.Error(t, store.Save("../escape", state, now))
	_, found = store.Load("../escape")
	assert.False(t, found)
}

func TestReadBoundedLineSmallLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "line exceeds limit within reader buffer",
			input: "0123456789\nok\n",
		},
		{
			name:  "line exceeds both limit and reader buffer",
			input: strings.Repeat("x", 80) + "\nok\n",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			reader := bufio.NewReaderSize(strings.NewReader(testCase.input), 32)

			line, tooLong, err := readBoundedLine(reader, 8)
			require.NoError(t, err)
			assert.True(t, tooLong)
			assert.Nil(t, line)

			next, tooLong, err := readBoundedLine(reader, 8)
			require.NoError(t, err)
			assert.False(t, tooLong)
			assert.Equal(t, "ok\n", string(next))
		})
	}
}
