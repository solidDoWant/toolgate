package runtime

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/solidDoWant/toolgate/internal/embeddings"
)

func TestSearchRebuilderEmbedBackoff(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rebuilder := &SearchRebuilder{Now: func() time.Time { return now }}
	boom := errors.New("endpoint timed out")

	assert.False(t, rebuilder.shouldSkipEmbed("uid-a"))

	// First failure backs off for embedBackoffInitial (30s).
	rebuilder.recordEmbedResult("uid-a", boom)
	assert.True(t, rebuilder.shouldSkipEmbed("uid-a"))
	assert.False(t, rebuilder.shouldSkipEmbed("uid-b"), "backoff is per template")

	now = now.Add(29 * time.Second)

	assert.True(t, rebuilder.shouldSkipEmbed("uid-a"))

	now = now.Add(1 * time.Second)

	assert.False(t, rebuilder.shouldSkipEmbed("uid-a"))

	// Second failure doubles to 60s.
	rebuilder.recordEmbedResult("uid-a", boom)

	now = now.Add(59 * time.Second)

	assert.True(t, rebuilder.shouldSkipEmbed("uid-a"))

	now = now.Add(1 * time.Second)

	assert.False(t, rebuilder.shouldSkipEmbed("uid-a"))

	// Circuit-open and scaled-down errors do not escalate backoff.
	rebuilder.recordEmbedResult("uid-b", embeddings.ErrCircuitOpen)
	rebuilder.recordEmbedResult("uid-b", embeddings.ErrScaledDown)
	assert.False(t, rebuilder.shouldSkipEmbed("uid-b"))

	// Repeated failures cap at embedBackoffMax (30m).
	for range 10 {
		rebuilder.recordEmbedResult("uid-a", boom)
	}

	now = now.Add(embedBackoffMax - time.Second)

	assert.True(t, rebuilder.shouldSkipEmbed("uid-a"))

	now = now.Add(time.Second)

	assert.False(t, rebuilder.shouldSkipEmbed("uid-a"))

	// Success clears backoff.
	rebuilder.recordEmbedResult("uid-a", boom)
	assert.True(t, rebuilder.shouldSkipEmbed("uid-a"))
	rebuilder.recordEmbedResult("uid-a", nil)
	assert.False(t, rebuilder.shouldSkipEmbed("uid-a"))
}
