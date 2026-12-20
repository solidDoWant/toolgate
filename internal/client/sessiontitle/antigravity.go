package sessiontitle

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"time"

	// Pure-Go SQLite driver for Antigravity's conversation_summaries.db.
	_ "modernc.org/sqlite"
)

const (
	// antigravityDBName is the SQLite file where Google Antigravity stores
	// conversation metadata including titles.
	antigravityDBName = "conversation_summaries.db"
	// antigravityTitleQueryTimeout bounds a single title lookup so a busy or
	// unexpected database never stalls the Stop hook.
	antigravityTitleQueryTimeout = time.Second
)

// AntigravityDBPath returns the path to Antigravity's conversation summary
// database. When artifactDir matches <app_data_dir>/brain/<conversationId>,
// it resolves <app_data_dir>/conversation_summaries.db; otherwise it falls
// back to ~/.gemini/antigravity-cli/conversation_summaries.db.
func AntigravityDBPath(artifactDir, homeDir string) string {
	if artifactDir != "" {
		clean := filepath.Clean(artifactDir)

		brainDir := filepath.Dir(clean)
		if filepath.Base(brainDir) == "brain" {
			return filepath.Join(filepath.Dir(brainDir), antigravityDBName)
		}
	}

	if homeDir != "" {
		return filepath.Join(homeDir, ".gemini", "antigravity-cli", antigravityDBName)
	}

	return ""
}

// ReadAntigravity returns the cleaned title for conversationID from the
// Antigravity SQLite summary database at dbPath. It opens the database
// read-only and returns "" whenever the database is missing, unreadable,
// has an unexpected schema, or holds no title for the conversation.
func ReadAntigravity(ctx context.Context, dbPath, conversationID string) string {
	if dbPath == "" || !ValidSessionID(conversationID) {
		return ""
	}

	info, err := os.Stat(dbPath)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}

	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return ""
	}

	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "mode=ro&_pragma=busy_timeout(1000)&_pragma=query_only(1)",
	}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()

	db.SetMaxOpenConns(1)

	queryCtx, cancel := context.WithTimeout(ctx, antigravityTitleQueryTimeout)
	defer cancel()

	var title string
	if err := db.QueryRowContext(
		queryCtx,
		"SELECT title FROM conversation_summaries WHERE conversation_id = ? LIMIT 1",
		conversationID,
	).Scan(&title); err != nil {
		return ""
	}

	return Clean(title)
}
