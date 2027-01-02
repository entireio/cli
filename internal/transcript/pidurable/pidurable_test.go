package pidurable

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/internal/transcript/pidurable/pidurabletest"
	"github.com/entireio/cli/internal/transcript/pijsonl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadFixture writes the pi-durable fixture session (pidurabletest) to
// dir/name in journalMode and returns its path.
func loadFixture(t *testing.T, dir, name, journalMode string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	pidurabletest.WriteSession(t, path, journalMode)
	return path
}

// requireOnlyFile fails unless dir holds exactly the one file name.
func requireOnlyFile(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.Equal(t, []string{name}, names, "nothing may be created beside the session file")
}

// line is a decoded output line: the union of the fields of every entry type
// the converter writes.
type line struct {
	Type             string  `json:"type"`
	Version          int     `json:"version"`
	ID               string  `json:"id"`
	ParentID         *string `json:"parentId"`
	Timestamp        string  `json:"timestamp"`
	Cwd              string  `json:"cwd"`
	Summary          string  `json:"summary"`
	FirstKeptEntryID string  `json:"firstKeptEntryId"`
	Message          struct {
		Role string `json:"role"`
	} `json:"message"`
}

func decodeLines(t *testing.T, data []byte) []line {
	t.Helper()
	var out []line
	for _, raw := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		var l line
		require.NoError(t, json.Unmarshal([]byte(raw), &l), raw)
		out = append(out, l)
	}
	return out
}

// want is the expected shape of one transcript entry after the header.
type want struct {
	typ, id, parent, roleOrSummary, firstKept, timestamp string
}

// fixtureWant is the root conversation of the fixture as Pi JSONL: the system
// entry (7) and the plain reset (16) are skipped; the compaction (12) and the
// handoff reset (17) become compaction entries.
var fixtureWant = []want{
	{"message", "8", "", "user", "", "2026-12-26T07:00:02.000Z"},
	{"message", "9", "8", "assistant", "", "2026-12-26T07:00:03.000Z"},
	{"message", "10", "9", "toolResult", "", "2026-12-26T07:00:04.000Z"},
	{"message", "11", "10", "assistant", "", "2026-12-26T07:00:05.000Z"},
	{"compaction", "12", "11", "The user asked for hello() in main.go; it was written.", "11", "2026-12-26T07:00:06.000Z"},
	{"message", "13", "12", "user", "", "2026-12-26T07:00:07.000Z"},
	{"message", "14", "13", "assistant", "", "2026-12-26T07:00:08.000Z"},
	{"message", "15", "14", "toolResult", "", "2026-12-26T07:00:09.000Z"},
	{"compaction", "17", "15", "Continue from: hello() and its test exist.", "17", "2026-12-26T07:00:10.000Z"},
	{"message", "18", "17", "user", "", "2026-12-26T07:00:11.000Z"},
	{"message", "19", "18", "assistant", "", "2026-12-26T07:00:12.000Z"},
}

func assertFixtureTranscript(t *testing.T, data []byte) {
	t.Helper()
	lines := decodeLines(t, data)
	require.Len(t, lines, len(fixtureWant)+1)

	header := lines[0]
	assert.Equal(t, "session", header.Type)
	assert.Equal(t, sessionVersion, header.Version)
	assert.Equal(t, "sess-1", header.ID)
	assert.Empty(t, header.Cwd)
	assert.Equal(t, "2026-12-26T07:00:02.000Z", header.Timestamp)

	for i, w := range fixtureWant {
		got := lines[i+1]
		assert.Equal(t, w.typ, got.Type, "entry %d type", i)
		assert.Equal(t, w.id, got.ID, "entry %d id", i)
		if w.parent == "" {
			assert.Nil(t, got.ParentID, "entry %d parent", i)
		} else if assert.NotNil(t, got.ParentID, "entry %d parent", i) {
			assert.Equal(t, w.parent, *got.ParentID, "entry %d parent", i)
		}
		if w.typ == "message" {
			assert.Equal(t, w.roleOrSummary, got.Message.Role, "entry %d role", i)
		} else {
			assert.Equal(t, w.roleOrSummary, got.Summary, "entry %d summary", i)
			assert.Equal(t, w.firstKept, got.FirstKeptEntryID, "entry %d firstKept", i)
		}
		assert.Equal(t, w.timestamp, got.Timestamp, "entry %d timestamp", i)
	}

	assert.Contains(t, string(data), pidurabletest.FirstPrompt)
	assert.Contains(t, string(data), pidurabletest.LastPrompt)
	assert.NotContains(t, string(data), pidurabletest.SidePrompt)
	assert.NotContains(t, string(data), pidurabletest.ForkedPrompt)
}

const fixtureSession = "sess-1"

func TestConvertFile_RootConversation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := loadFixture(t, dir, "s.sqlite", "delete")

	data, skipped, err := ConvertFile(t.Context(), path, fixtureSession)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	assertFixtureTranscript(t, data)
	requireOnlyFile(t, dir, "s.sqlite")
}

// The output is read by the same code as Pi's own JSONL: every message is on
// the active branch, and usage and models come through.
func TestConvertFile_ReadableAsPiJSONL(t *testing.T) {
	t.Parallel()
	path := loadFixture(t, t.TempDir(), "s.sqlite", "delete")
	data, skipped, err := ConvertFile(t.Context(), path, fixtureSession)
	require.NoError(t, err)
	assert.Zero(t, skipped)

	var roles []string
	input, models := 0, map[string]bool{}
	require.NoError(t, pijsonl.ForEachActiveMessage(data, 0, func(e pijsonl.Entry) {
		roles = append(roles, e.Message.Role)
		if e.Message.Usage != nil {
			input += e.Message.Usage.Input
		}
		if e.Message.Model != "" {
			models[e.Message.Model] = true
		}
	}))
	assert.Equal(t, []string{
		"user", "assistant", "toolResult", "assistant",
		"user", "assistant", "toolResult",
		"user", "assistant",
	}, roles)
	assert.Equal(t, 120+30+50+10, input)
	assert.Equal(t, map[string]bool{pidurabletest.Model: true}, models)

	// Messages are copied as stored: the tool call's arguments survive, with
	// no HTML escaping of the Go source in them.
	assert.Contains(t, string(data), `"arguments":{"path":"main.go","content":"package main\n\nfunc hello() string { return \"hello\" }\n"}`)
}

// A harness that is running holds the database open in WAL mode. The read
// sees committed entries that are still only in the -wal, and leaves the
// database as it was.
func TestConvertFile_LiveWALWriter(t *testing.T) {
	t.Parallel()
	path := loadFixture(t, t.TempDir(), "s.sqlite", "wal")

	writer, err := sql.Open("sqlite", path+"?_pragma=wal_autocheckpoint(0)")
	require.NoError(t, err)
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO entries (id, conversation_id, head, commit_seq, record) VALUES
		(40, 1, NULL, 16, '{"model":[{"role":"user","content":"LIVE PROMPT","timestamp":1798268500000}],"kind":"pi.user","id":40,"conversationId":1}')`)
	require.NoError(t, err)
	require.FileExists(t, path+"-shm")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	data, skipped, err := ConvertFile(t.Context(), path, fixtureSession)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	assert.Contains(t, string(data), "LIVE PROMPT")

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the database file must not be written")
}

// Once the harness has closed, a WAL database has no -shm and a read-only
// connection cannot open it. The reader falls back to a private copy and
// creates nothing beside the session file.
func TestConvertFile_ClosedWALDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := loadFixture(t, dir, "s.sqlite", "wal")
	require.NoFileExists(t, path+"-shm")

	data, skipped, err := ConvertFile(t.Context(), path, fixtureSession)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	assertFixtureTranscript(t, data)

	requireOnlyFile(t, dir, "s.sqlite")
}

// A writer that died leaves committed entries in a -wal with no usable -shm.
// The copy carries the -wal, so those entries are read.
func TestConvertFile_OrphanedWAL(t *testing.T) {
	t.Parallel()
	src := loadFixture(t, t.TempDir(), "s.sqlite", "wal")
	writer, err := sql.Open("sqlite", src+"?_pragma=wal_autocheckpoint(0)")
	require.NoError(t, err)
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO entries (id, conversation_id, head, commit_seq, record) VALUES
		(40, 1, NULL, 16, '{"model":[{"role":"user","content":"WAL ONLY PROMPT","timestamp":1798268500000}],"kind":"pi.user","id":40,"conversationId":1}')`)
	require.NoError(t, err)

	// Snapshot the database and its -wal while the writer still has them,
	// as a crash would leave them.
	crashed := filepath.Join(t.TempDir(), "s.sqlite")
	require.NoError(t, copyFile(src, crashed))
	require.NoError(t, copyFile(src+"-wal", crashed+"-wal"))

	data, _, err := ConvertFile(t.Context(), crashed, fixtureSession)
	require.NoError(t, err)
	assert.Contains(t, string(data), "WAL ONLY PROMPT")
}

// openWALWriter opens path as a harness would: WAL mode, no automatic
// checkpoints, so commits stay in the -wal.
func openWALWriter(t *testing.T, path string) *sql.DB {
	t.Helper()
	writer, err := sql.Open("sqlite", path+"?_pragma=wal_autocheckpoint(0)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	writer.SetMaxOpenConns(1)
	return writer
}

func insertPrompt(t *testing.T, writer *sql.DB, id int, prompt string) {
	t.Helper()
	_, err := writer.ExecContext(t.Context(),
		`INSERT INTO entries (id, conversation_id, head, commit_seq, record) VALUES (?, 1, NULL, ?, ?)`,
		id, id, `{"model":[{"role":"user","content":"`+prompt+`","timestamp":1798268500000}],"kind":"pi.user","id":1,"conversationId":1}`)
	require.NoError(t, err)
}

// A commit between copying the database and copying its -wal would pair two
// states of the database. The copy notices and leaves nothing behind.
func TestCopySnapshot_SourceChangedDuringCopy(t *testing.T) {
	t.Parallel()
	src := loadFixture(t, t.TempDir(), "s.sqlite", "wal")
	writer := openWALWriter(t, src)
	insertPrompt(t, writer, 40, "BEFORE COPY")

	dst := filepath.Join(t.TempDir(), "copy.sqlite")
	err := copySnapshot(src, dst, func() { insertPrompt(t, writer, 41, "DURING COPY") })
	require.ErrorIs(t, err, errSourceChanged)
	assert.NoFileExists(t, dst)
	assert.NoFileExists(t, dst+"-wal")

	require.NoError(t, copySnapshot(src, dst, nil), "an unchanged source copies")
	entries, err := readEntries(t.Context(), dst, false)
	require.NoError(t, err)
	assert.Equal(t, int64(41), entries[len(entries)-1].id)
}

// When the database looks held open but cannot be read in place (here its
// -shm cannot be opened), the read falls back to a copy, which needs no -shm.
func TestConvertFile_LiveReadFailsFallsBackToCopy(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file the test user cannot open")
	}
	src := loadFixture(t, t.TempDir(), "s.sqlite", "wal")
	insertPrompt(t, openWALWriter(t, src), 40, "WAL ONLY PROMPT")

	path := filepath.Join(t.TempDir(), "s.sqlite")
	require.NoError(t, copyFile(src, path))
	require.NoError(t, copyFile(src+"-wal", path+"-wal"))
	require.NoError(t, os.WriteFile(path+"-shm", nil, 0o000))
	require.True(t, hasLiveWriter(path))
	_, err := readLive(t.Context(), path)
	require.Error(t, err, "the in-place read must fail for this test to reach the fallback")

	data, skipped, err := ConvertFile(t.Context(), path, fixtureSession)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	assert.Contains(t, string(data), "WAL ONLY PROMPT")
}

func TestConvertFile_NotDurableSession(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "other.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, _, err = ConvertFile(t.Context(), path, fixtureSession)
	require.ErrorIs(t, err, ErrNotDurableSession)
}

// Another application's database with an entries table of the same shape,
// holding a record pi-durable could have written, is still not a session.
func TestConvertFile_EntriesTableAloneIsNotDurableSession(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "other.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`CREATE TABLE entries (id INTEGER PRIMARY KEY, conversation_id INTEGER, record TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO entries VALUES (1, 1, ?)`,
		`{"kind":"pi.user","model":[{"role":"user","content":"OTHER APP ROW"}]}`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	data, _, err := ConvertFile(t.Context(), path, fixtureSession)
	require.ErrorIs(t, err, ErrNotDurableSession)
	assert.Empty(t, data)
}

// A file with a SQLite header that SQLite cannot read is not a session: a
// retry would read it the same way.
func TestConvertFile_UnreadableDatabaseIsNotDurableSession(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.sqlite")
	require.NoError(t, os.WriteFile(path, []byte(sqliteMagic+"\x10\x00\x01\x01\x00\n\x00binary\n"), 0o600))

	_, _, err := ConvertFile(t.Context(), path, fixtureSession)
	require.ErrorIs(t, err, ErrNotDurableSession)
}

// A read that fails for a reason that can pass is not reported as
// ErrNotDurableSession, so callers do not refuse the session for it.
func TestConvertFile_CancelledIsNotNotDurableSession(t *testing.T) {
	t.Parallel()
	path := loadFixture(t, t.TempDir(), "s.sqlite", "delete")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := ConvertFile(ctx, path, fixtureSession)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrNotDurableSession)
}

func TestConvertFile_NotSQLite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session","version":3}`+"\n"), 0o600))

	_, _, err := ConvertFile(t.Context(), path, fixtureSession)
	require.Error(t, err)
}

func TestConvertFile_Missing(t *testing.T) {
	t.Parallel()
	_, _, err := ConvertFile(t.Context(), filepath.Join(t.TempDir(), "absent.sqlite"), fixtureSession)
	require.Error(t, err)
}

// A path with characters that mean something in a URI still opens.
func TestConvertFile_PathNeedingEscape(t *testing.T) {
	t.Parallel()
	path := loadFixture(t, t.TempDir(), "a b?c#d%20.sqlite", "delete")

	data, skipped, err := ConvertFile(t.Context(), path, fixtureSession)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	assertFixtureTranscript(t, data)
}

func TestIsSQLite(t *testing.T) {
	t.Parallel()
	assert.True(t, IsSQLite([]byte("SQLite format 3\x00\x10\x00")))
	assert.False(t, IsSQLite([]byte("SQLite format 3")), "header is 16 bytes including the NUL")
	assert.False(t, IsSQLite([]byte(`{"type":"session"}`)))
	assert.False(t, IsSQLite(nil))
}

func TestRender_EmptyConversation(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.FixedZone("x", 3600))
	data, skipped, err := render(nil, fixtureSession, at)
	require.NoError(t, err)
	assert.Zero(t, skipped)
	require.True(t, strings.HasSuffix(string(data), "}\n"), "one line, newline-terminated")
	assert.JSONEq(t, `{"type":"session","version":3,"id":"sess-1","timestamp":"2026-12-01T07:00:00.000Z","cwd":""}`, string(data))
}

func TestRender_SkipsWhatIsNotConversation(t *testing.T) {
	t.Parallel()
	entries := []storedEntry{
		{1, []byte(`not json`)},
		{2, []byte(`{"kind":"app.custom","data":{"x":1}}`)},
		{3, []byte(`{"kind":"pi.system","model":[{"role":"system","content":"","timestamp":1}]}`)},
		{4, []byte(`{"kind":"pi.reset","head":4}`)},
		{5, []byte(`{"kind":"pi.user","model":[{"role":"user","content":"hi"}]}`)},
		{6, []byte(`{"kind":"pi.future","model":[{"role":"user","content":"x"}]}`)},
		{7, []byte(`{"kind":"pi.user","model":["not a message"]}`)},
		{8, []byte(`{"kind":"pi.user","model":[{"role":"developer","content":"x"}]}`)},
		{9, []byte(`{"kind":"pi.compaction","head":5,"model":[42]}`)},
	}
	data, skipped, err := render(entries, fixtureSession, time.Unix(0, 0))
	require.NoError(t, err)
	lines := decodeLines(t, data)
	require.Len(t, lines, 2)
	assert.Equal(t, "5", lines[1].ID)
	assert.Nil(t, lines[1].ParentID)
	// Counted: the record that does not parse (1), the unknown kind with a
	// message (6), the message that does not parse (7), the unknown role (8)
	// and the unreadable summary (9). Not counted: an app entry without
	// messages (2), the system entry (3) and the plain reset (4).
	assert.Equal(t, 5, skipped)
}

// pi-durable core writes one message per entry; a second still gets an id of
// its own, stable across reads.
func TestRender_EntryWithTwoMessages(t *testing.T) {
	t.Parallel()
	entries := []storedEntry{
		{9, []byte(`{"kind":"pi.user","model":[{"role":"user","content":"a","timestamp":1000},{"role":"user","content":"b","timestamp":2000}]}`)},
	}
	data, skipped, err := render(entries, fixtureSession, time.Unix(0, 0))
	require.NoError(t, err)
	assert.Zero(t, skipped)
	lines := decodeLines(t, data)
	require.Len(t, lines, 3)
	assert.Equal(t, "9", lines[1].ID)
	assert.Equal(t, "9.1", lines[2].ID)
	require.NotNil(t, lines[2].ParentID)
	assert.Equal(t, "9", *lines[2].ParentID)
}
