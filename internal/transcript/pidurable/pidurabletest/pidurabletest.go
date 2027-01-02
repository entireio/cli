// Package pidurabletest writes pi-durable session databases for tests.
//
// The fixture, session.sql, is a dump of a session that
// @earendil-works/pi-durable 1.12.0 wrote through its own SQLite storage
// (gen-durable-fixture.mjs), so tests read the schema and records pi-durable
// really produces. Its root conversation holds entries 7-19; a side
// conversation (20) and a fork of the root (27) hold one prompt each, which a
// transcript of the session must not contain.
package pidurabletest

import (
	"database/sql"
	_ "embed"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite" // the "sqlite" database/sql driver
)

//go:embed session.sql
var sessionSQL string

// Prompts in the fixture's root conversation, first and last.
const (
	FirstPrompt = "Add a hello function to main.go"
	LastPrompt  = "Thanks, that's all"
)

// Prompts in conversations of the fixture other than the root.
const (
	SidePrompt   = "SIDE CONVERSATION PROMPT"
	ForkedPrompt = "FORKED CONVERSATION PROMPT"
)

// Model is the model of every assistant message in the fixture.
const Model = "claude-sonnet-5-5"

// WriteSession writes the fixture session to path, with journalMode ("wal"
// or "delete") set. The database is closed, so a WAL database has no -wal or
// -shm beside it, as when the harness that wrote it has exited.
func WriteSession(tb testing.TB, path, journalMode string) {
	tb.Helper()
	// Built elsewhere and copied: the driver reads a "?" in a bare path as
	// the start of its options, and path may hold one.
	built := filepath.Join(tb.TempDir(), "fixture.sqlite")
	db, err := sql.Open("sqlite", built)
	if err != nil {
		tb.Fatal(err)
	}
	for _, stmt := range []string{sessionSQL, "PRAGMA journal_mode = " + journalMode} {
		if _, err := db.ExecContext(tb.Context(), stmt); err != nil {
			_ = db.Close()
			tb.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		tb.Fatal(err)
	}
	data, err := os.ReadFile(built) //nolint:gosec // G304: built is in the test's own TempDir
	if err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil { //nolint:gosec // G703: path is the calling test's own fixture path
		tb.Fatal(err)
	}
}

// AppendEntry commits a root-conversation entry to the database at path, as a
// running harness does: kind is the entry kind ("pi.user", "pi.assistant",
// ...) and message one pi-ai message as JSON. id must exceed every entry ID
// in the database. path must not contain "?".
func AppendEntry(tb testing.TB, path string, id int64, kind, message string) {
	tb.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	record := `{"model":[` + message + `],"kind":"` + kind + `","conversationId":1}`
	if _, err := db.ExecContext(tb.Context(),
		`INSERT INTO entries (id, conversation_id, head, commit_seq, record) VALUES (?, 1, NULL, ?, json(?))`,
		id, id, record); err != nil {
		tb.Fatal(err)
	}
}
