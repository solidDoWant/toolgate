// Package antigravityusage reads per-step token counts from a Google
// Antigravity transcript and persists each conversation's watermark and
// cumulative totals.
//
// Antigravity's transcript schema is internal and undocumented, so unexpected
// or missing data means "no new usage", never an error.
package antigravityusage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/solidDoWant/toolgate/internal/client/atomicfile"
	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
)

const (
	// keepFor is how long a per-conversation state file is kept after its
	// last write.
	keepFor = 7 * 24 * time.Hour
	// lineBuffer is the initial read buffer size for scanning JSONL lines.
	lineBuffer = 64 << 10
	// maxLineBytes bounds a single JSONL line held in memory.
	maxLineBytes = 16 << 20
	// noStep indicates that no step index has been recorded yet.
	noStep = -1
)

// plannerMarker filters out non-planner lines before JSON decoding.
var plannerMarker = []byte(`"PLANNER_RESPONSE"`)

// conversationIDPattern matches UUID conversation IDs so an ID cannot name
// another path inside the state directory.
var conversationIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidConversationID reports whether id is a UUID.
func ValidConversationID(id string) bool {
	return conversationIDPattern.MatchString(id)
}

// State records the highest processed step index and cumulative token totals
// for one Antigravity conversation.
type State struct {
	LastStepIndex int                         `json:"last_step_index"`
	StartedAt     time.Time                   `json:"started_at"`
	Totals        map[string]map[string]int64 `json:"totals"`
}

func newState() State {
	return State{
		LastStepIndex: noStep,
		Totals:        map[string]map[string]int64{},
	}
}

func cloneState(state State) State {
	next := State{
		LastStepIndex: max(state.LastStepIndex, noStep),
		StartedAt:     state.StartedAt,
		Totals:        make(map[string]map[string]int64, len(state.Totals)),
	}

	for model, byType := range state.Totals {
		next.Totals[model] = maps.Clone(byType)
	}

	return next
}

// record is the subset of fields read from a transcript JSONL line.
type record struct {
	StepIndex       *int   `json:"step_index"`
	Type            string `json:"type"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
}

// Scan reads new PLANNER_RESPONSE entries past prev.LastStepIndex from the
// transcript at path and returns the updated cumulative state. The boolean
// result is true only when at least one positive token count was added.
func Scan(path, defaultModel string, prev State, now time.Time) (State, bool) {
	file, err := os.Open(path) //nolint:gosec // The path is the transcript Antigravity names in the hook input.
	if err != nil {
		return prev, false
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return prev, false
	}

	next := cloneState(prev)
	reader := bufio.NewReaderSize(file, lineBuffer)
	seenSteps := map[int]bool{}
	updated := false
	maxStep := next.LastStepIndex

	for {
		line, tooLong, readErr := readBoundedLine(reader, maxLineBytes)
		if !tooLong && bytes.Contains(line, plannerMarker) {
			var entry record
			if json.Unmarshal(line, &entry) == nil &&
				entry.Type == "PLANNER_RESPONSE" &&
				entry.StepIndex != nil &&
				*entry.StepIndex >= 0 &&
				*entry.StepIndex > next.LastStepIndex &&
				!seenSteps[*entry.StepIndex] {
				step := *entry.StepIndex
				seenSteps[step] = true

				if step > maxStep {
					maxStep = step
				}

				model := strings.TrimSpace(entry.Model)
				if model == "" {
					model = strings.TrimSpace(defaultModel)
				}

				if model == "" {
					model = "unknown"
				}

				if addToken(next.Totals, model, antigravitymetric.TypeInput, entry.InputTokens) {
					updated = true
				}

				if addToken(next.Totals, model, antigravitymetric.TypeOutput, entry.OutputTokens) {
					updated = true
				}

				if addToken(next.Totals, model, antigravitymetric.TypeCacheRead, entry.CacheReadTokens) {
					updated = true
				}
			}
		}

		if readErr != nil {
			break
		}
	}

	if !updated {
		return prev, false
	}

	next.LastStepIndex = maxStep
	if next.StartedAt.IsZero() {
		next.StartedAt = now
	}

	return next, true
}

func addToken(totals map[string]map[string]int64, model, tokenType string, count int64) bool {
	if count <= 0 {
		return false
	}

	byType := totals[model]
	if byType == nil {
		byType = map[string]int64{}
		totals[model] = byType
	}

	byType[tokenType] += count

	return true
}

// readBoundedLine reads one newline-terminated line up to limit bytes. Lines
// longer than limit are drained and flagged with tooLong=true.
func readBoundedLine(reader *bufio.Reader, limit int) ([]byte, bool, error) {
	fragment, err := reader.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		if len(fragment) > limit {
			return nil, true, err
		}

		return fragment, false, err
	}

	var (
		buf     []byte
		tooLong = len(fragment) > limit
	)

	if !tooLong {
		buf = make([]byte, len(fragment), min(len(fragment)*2, limit))
		copy(buf, fragment)
	}

	for {
		fragment, err = reader.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(fragment) > limit {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, fragment...)
			}
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf, tooLong, err
		}
	}
}

// Store persists one State JSON file per conversation ID.
type Store struct {
	Dir string
}

// Load returns the saved state for conversationID, or an empty initial state
// when none exists or the file cannot be read.
func (s Store) Load(conversationID string) (State, bool) {
	if !ValidConversationID(conversationID) {
		return newState(), false
	}

	content, err := os.ReadFile(filepath.Join(s.Dir, conversationID))
	if err != nil {
		return newState(), false
	}

	var state State
	if json.Unmarshal(content, &state) != nil {
		return newState(), false
	}

	if state.LastStepIndex < noStep {
		state.LastStepIndex = noStep
	}

	if state.Totals == nil {
		state.Totals = map[string]map[string]int64{}
	}

	return state, true
}

// Save writes state atomically for conversationID and prunes files older than
// keepFor.
func (s Store) Save(conversationID string, state State, now time.Time) error {
	if !ValidConversationID(conversationID) {
		return errors.New("the conversation ID is not a UUID")
	}

	content, err := json.Marshal(state)
	if err != nil {
		return err
	}

	if err := atomicfile.Write(filepath.Join(s.Dir, conversationID), content, 0o600); err != nil {
		return err
	}

	s.prune(now)

	return nil
}

// prune removes conversation state files that have not been updated for keepFor.
func (s Store) prune(now time.Time) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !ValidConversationID(entry.Name()) {
			continue
		}

		info, err := entry.Info()
		if err == nil && now.Sub(info.ModTime()) > keepFor {
			_ = os.Remove(filepath.Join(s.Dir, entry.Name()))
		}
	}
}
