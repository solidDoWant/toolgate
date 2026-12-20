package sessiontitle_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/toolgate/internal/client/sessiontitle"
)

func createAntigravityDB(t *testing.T, path string, schema string, rows ...[2]string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)

	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err)

	for _, row := range rows {
		_, err = db.ExecContext(
			t.Context(),
			"INSERT INTO conversation_summaries (conversation_id, title) VALUES (?, ?)",
			row[0],
			row[1],
		)
		require.NoError(t, err)
	}
}

func TestAntigravityDBPath(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "home")
	cases := []struct {
		name        string
		artifactDir string
		homeDir     string
		want        string
	}{
		{
			name:        "derives database next to brain directory",
			artifactDir: filepath.Join("/data", "antigravity-cli", "brain", session),
			homeDir:     home,
			want:        filepath.Join("/data", "antigravity-cli", "conversation_summaries.db"),
		},
		{
			name:        "handles trailing separator on artifact directory",
			artifactDir: filepath.Join("/data", "antigravity-cli", "brain", session) + string(filepath.Separator),
			homeDir:     home,
			want:        filepath.Join("/data", "antigravity-cli", "conversation_summaries.db"),
		},
		{
			name:        "falls back to home when artifact directory is empty",
			artifactDir: "",
			homeDir:     home,
			want:        filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db"),
		},
		{
			name:        "falls back to home when artifact directory is unexpected",
			artifactDir: filepath.Join("/tmp", "other", session),
			homeDir:     home,
			want:        filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db"),
		},
		{
			name:        "returns empty when both inputs are empty",
			artifactDir: "",
			homeDir:     "",
			want:        "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sessiontitle.AntigravityDBPath(tc.artifactDir, tc.homeDir))
		})
	}
}

func TestReadAntigravityReturnsCleanedTitle(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "conversation_summaries.db")
	createAntigravityDB(t, dbPath,
		`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT "");`,
		[2]string{session, "  Fix\tthe\nlogin   redirect  "},
	)

	assert.Equal(t, "Fix the login redirect", sessiontitle.ReadAntigravity(t.Context(), dbPath, session))
}

func TestReadAntigravityReadsWALDatabase(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT "");`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversation_summaries (conversation_id, title) VALUES (?, ?)`, session, "WAL title")
	require.NoError(t, err)

	assert.Equal(t, "WAL title", sessiontitle.ReadAntigravity(t.Context(), dbPath, session))
}

func TestReadAntigravityTruncatesLongTitle(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "conversation_summaries.db")
	longTitle := strings.Repeat("a", sessiontitle.MaxLength+20)
	createAntigravityDB(t, dbPath,
		`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT "");`,
		[2]string{session, longTitle},
	)

	got := sessiontitle.ReadAntigravity(t.Context(), dbPath, session)
	assert.Len(t, []rune(got), sessiontitle.MaxLength)
	assert.True(t, strings.HasSuffix(got, "…"))
}

func TestReadAntigravityFailsOpenOnMissingOrUnexpectedDatabase(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Missing file returns empty without creating it.
	missingPath := filepath.Join(dir, "missing.db")
	assert.Empty(t, sessiontitle.ReadAntigravity(t.Context(), missingPath, session))
	_, err := os.Stat(missingPath)
	assert.ErrorIs(t, err, os.ErrNotExist)

	// Corrupt non-SQLite file returns empty.
	corruptPath := filepath.Join(dir, "corrupt.db")
	require.NoError(t, os.WriteFile(corruptPath, []byte("not a sqlite database"), 0o600))
	assert.Empty(t, sessiontitle.ReadAntigravity(t.Context(), corruptPath, session))

	// Unexpected schema (no title column) returns empty.
	wrongSchemaPath := filepath.Join(dir, "wrong-schema.db")
	db, err := sql.Open("sqlite", wrongSchemaPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, name TEXT);`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	assert.Empty(t, sessiontitle.ReadAntigravity(t.Context(), wrongSchemaPath, session))

	// Unknown conversation ID or empty title returns empty.
	validPath := filepath.Join(dir, "valid.db")
	createAntigravityDB(t, validPath,
		`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT "");`,
		[2]string{session, ""},
	)
	assert.Empty(t, sessiontitle.ReadAntigravity(t.Context(), validPath, session))
	assert.Empty(t, sessiontitle.ReadAntigravity(t.Context(), validPath, "11111111-2222-3333-4444-555555555555"))

	// Invalid conversation ID returns empty.
	assert.Empty(t, sessiontitle.ReadAntigravity(t.Context(), validPath, "../not-a-uuid"))
}
