// Package pidurable reads a pi-durable session database
// (@earendil-works/pi-durable's SQLite storage) and renders its root
// conversation as Pi session JSONL, the format the rest of Entire reads for
// Pi (see internal/transcript/pijsonl).
//
// A pi-durable session keeps its transcript as immutable entries in an
// `entries` table, one JSON record per row. Each record's `model` holds the
// pi-ai messages it contributed to model context, which are the same message
// objects Pi's own JSONL stores under `message`. The conversion is therefore a
// re-framing, not a translation: every user, assistant and tool-result
// message is copied verbatim into a Pi `message` entry, chained by parentId in
// entry order.
//
// Only the root conversation (ID 1) is the session's transcript. Forks,
// subagents and other conversations in the same file are left out; their
// entries carry other conversation IDs.
package pidurable

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite" // also registers the pure-Go "sqlite" database/sql driver
	sqlite3 "modernc.org/sqlite/lib"
)

// sqliteMagic is the 16-byte header every SQLite 3 database file starts with.
const sqliteMagic = "SQLite format 3\x00"

// rootConversationID is pi-durable's reserved ID for a session's root
// conversation (ROOT_CONVERSATION_ID).
const rootConversationID = 1

// sessionVersion is the Pi session JSONL version the output declares. Pi's
// readers, and Entire's (transcript.isPiFormat), require a positive version.
const sessionVersion = 3

// Entry kinds pi-durable core writes (pi-durable/src/entries.ts).
const (
	kindSystem     = "pi.system"
	kindUser       = "pi.user"
	kindAssistant  = "pi.assistant"
	kindToolResult = "pi.tool-result"
	kindCompaction = "pi.compaction"
	kindReset      = "pi.reset"
)

// Compaction summaries are stored wrapped in this text
// (pi-durable/src/harness/compaction.ts); the wrapper is stripped so the Pi
// compaction entry holds only the summary, as Pi's own does.
const (
	summaryPrefix = "The conversation history before this point was compacted into the following summary:\n\n<summary>\n"
	summarySuffix = "\n</summary>"
)

// openBusyTimeout bounds how long a read waits for a writer's lock.
const openBusyTimeout = 5 * time.Second

// copyAttempts is how many times a copy is retried when the database changes
// while it is being copied.
const copyAttempts = 3

// errSourceChanged reports a database or -wal that changed while it was being
// copied, so the copy may be no single state of the database.
var errSourceChanged = errors.New("pi-durable session changed while it was copied")

// ErrNotDurableSession reports a file that is not a pi-durable session
// database: SQLite cannot read it as a database, or it lacks the tables
// pi-durable's storage creates. Reading it again gives the same answer, unlike
// ConvertFile's other errors (a lock held too long, a copy that kept changing,
// an I/O error, a cancelled context).
var ErrNotDurableSession = errors.New("not a pi-durable session database")

// durableTables are tables pi-durable's storage creates besides entries, whose
// columns checkSchema checks one by one. Requiring them keeps another
// application's database with an entries table of its own from being read as a
// session.
var durableTables = []string{"durable_schema", "conversations"}

// IsSQLite reports whether header, the first bytes of a file, is a SQLite 3
// database header.
func IsSQLite(header []byte) bool {
	return bytes.HasPrefix(header, []byte(sqliteMagic))
}

// ConvertFile reads the pi-durable session database at path and returns its
// root conversation as Pi session JSONL: a session header line with id
// sessionID, then one line per entry. The database records no working
// directory, so the header's cwd is empty. The database is never written.
//
// A database that a live harness holds open (WAL mode, so its -wal and -shm
// both exist) is read in place, read-only: SQLite's locks give the read one
// consistent committed snapshot while the harness keeps writing. Any other
// database is copied, with its -wal if there is one, to a temporary directory
// and the copy is read. A read-only connection is not used there because
// SQLite still creates a -wal and -shm beside a WAL database it opens and,
// being read-only, never removes them; nothing is created beside the session
// file. A live read that fails falls back to the copy too; a copy taken while
// the database changes is retried, then refused (copySnapshot).
//
// skipped counts the entries and messages that may hold conversation but could
// not be rendered: records that do not parse, and kinds or roles this
// conversion does not know. Entries that are not conversation (system entries,
// plain resets, entries without messages) are not counted. A non-zero count
// usually means pi-durable's format moved on; the transcript is still returned.
//
// Returns ErrNotDurableSession for a file SQLite cannot read as a database
// and for a database without pi-durable's tables; any other error may not
// recur.
func ConvertFile(ctx context.Context, path, sessionID string) (data []byte, skipped int, err error) {
	live := hasLiveWriter(path)
	var entries []storedEntry
	if live {
		entries, err = readLive(ctx, path)
	}
	if !live || (err != nil && !errors.Is(err, ErrNotDurableSession) && ctx.Err() == nil) {
		entries, err = readCopy(ctx, path)
	}
	if err != nil {
		return nil, 0, classify(err)
	}
	return render(entries, sessionID, fileTime(path))
}

// classify wraps in ErrNotDurableSession an error that says the file is not a
// readable database (SQLITE_NOTADB) or is a damaged one (SQLITE_CORRUPT);
// neither changes on a retry. Any other error is returned as it is.
func classify(err error) error {
	var sqlErr *sqlite.Error
	if !errors.As(err, &sqlErr) {
		return err
	}
	switch sqlErr.Code() & 0xff { // the primary code, without its extended bits
	case sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT:
		return fmt.Errorf("%w: %w", ErrNotDurableSession, err)
	default:
		return err
	}
}

// storedEntry is one row of the entries table.
type storedEntry struct {
	id     int64
	record []byte
}

// hasLiveWriter reports whether path looks held open by a WAL writer: SQLite
// keeps a database's -wal and -shm for as long as a connection has it open in
// WAL mode, and removes them when the last one closes cleanly.
func hasLiveWriter(path string) bool {
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); err != nil {
			return false
		}
	}
	return true
}

func readLive(ctx context.Context, path string) ([]storedEntry, error) {
	return readEntries(ctx, path, true)
}

// readCopy reads a private copy of the database and its -wal. The -shm is not
// copied: SQLite rebuilds it from the -wal when the copy is opened.
func readCopy(ctx context.Context, path string) ([]storedEntry, error) {
	dir, err := os.MkdirTemp("", "entire-pi-durable-")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	dst := filepath.Join(dir, "session.sqlite")
	for range copyAttempts {
		if err = copySnapshot(path, dst, nil); !errors.Is(err, errSourceChanged) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return readEntries(ctx, dst, false)
}

// copySnapshot copies the database at src and its -wal, if any, to dst and
// dst-wal. The two files are copied one after the other, so a writer that
// commits or checkpoints in between would leave a pair that is no single state
// of the database: a corrupt read, or rows that do not belong together. A
// change to either file's existence, size or modification time during the copy
// is therefore reported as errSourceChanged, and the partial copy removed.
// between, if not nil, runs after the database is copied; tests use it.
func copySnapshot(src, dst string, between func()) error {
	before := statSource(src)
	if err := copyFile(src, dst); err != nil {
		return err
	}
	if between != nil {
		between()
	}
	if err := copyFile(src+"-wal", dst+"-wal"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if statSource(src) != before {
		_ = os.Remove(dst)
		_ = os.Remove(dst + "-wal")
		return errSourceChanged
	}
	return nil
}

// fileStat is what copySnapshot compares to see a file change.
type fileStat struct {
	exists      bool
	size, mtime int64
}

// statSource stats a database and its -wal.
func statSource(path string) [2]fileStat {
	var out [2]fileStat
	for i, name := range []string{path, path + "-wal"} {
		if info, err := os.Stat(name); err == nil {
			out[i] = fileStat{exists: true, size: info.Size(), mtime: info.ModTime().UnixNano()}
		}
	}
	return out
}

// readEntries returns the root conversation's entries in ID order, the order
// they were committed in.
func readEntries(ctx context.Context, path string, readOnly bool) ([]storedEntry, error) {
	db, err := sql.Open("sqlite", dsn(path, readOnly))
	if err != nil {
		return nil, fmt.Errorf("open pi-durable session: %w", err)
	}
	defer db.Close()

	if err := checkSchema(ctx, db); err != nil {
		return nil, err
	}
	// One statement, so one read transaction: the rows are a single
	// committed snapshot even while a harness keeps writing.
	rows, err := db.QueryContext(ctx,
		`SELECT id, record FROM entries WHERE conversation_id = ? ORDER BY id`, rootConversationID)
	if err != nil {
		return nil, fmt.Errorf("query pi-durable entries: %w", err)
	}
	defer rows.Close()

	var entries []storedEntry
	for rows.Next() {
		var e storedEntry
		if err := rows.Scan(&e.id, &e.record); err != nil {
			return nil, fmt.Errorf("scan pi-durable entry: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read pi-durable entries: %w", err)
	}
	return entries, nil
}

// checkSchema reports ErrNotDurableSession unless the database has
// pi-durable's durableTables and its entries table with the columns read here.
func checkSchema(ctx context.Context, db *sql.DB) error {
	for _, table := range durableTables {
		var found int
		err := db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&found)
		if err != nil {
			return fmt.Errorf("read pi-durable schema: %w", err)
		}
		if found == 0 {
			return ErrNotDurableSession
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('entries')`)
	if err != nil {
		return fmt.Errorf("read pi-durable schema: %w", err)
	}
	defer rows.Close()
	want := map[string]bool{"id": false, "conversation_id": false, "record": false}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("read pi-durable schema: %w", err)
		}
		if _, ok := want[name]; ok {
			want[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read pi-durable schema: %w", err)
	}
	for _, found := range want {
		if !found {
			return ErrNotDurableSession
		}
	}
	return nil
}

// dsn builds a file: URI for path. query_only keeps even the private copy
// from being written by this connection.
func dsn(path string, readOnly bool) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed // a Windows drive path: file:///C:/...
	}
	q := url.Values{}
	if readOnly {
		q.Set("mode", "ro")
	}
	q.Add("_pragma", "busy_timeout("+strconv.FormatInt(openBusyTimeout.Milliseconds(), 10)+")")
	q.Add("_pragma", "query_only(1)")
	u := url.URL{Scheme: "file", Path: slashed, RawQuery: q.Encode()}
	return u.String()
}

func copyFile(src, dst string) error {
	//nolint:gosec // G304: src is the agent's session file, the caller's selected input
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("copy pi-durable session: %w", err)
	}
	defer in.Close()
	//nolint:gosec // G304: dst is a fixed name in this call's own os.MkdirTemp directory
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("copy pi-durable session: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy pi-durable session: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("copy pi-durable session: %w", err)
	}
	return nil
}

// fileTime is the header timestamp of a session with no timestamped message.
func fileTime(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Unix(0, 0)
}

// record is the part of a pi-durable EntryRecord the conversion reads.
type record struct {
	Kind  string            `json:"kind"`
	Model []json.RawMessage `json:"model"`
	Head  *int64            `json:"head"`
}

// message is the part of a pi-ai message the conversion reads.
type message struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Timestamp *int64          `json:"timestamp"`
}

type sessionHeader struct {
	Type      string `json:"type"`
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
}

type messageEntry struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ParentID  *string         `json:"parentId"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

type compactionEntry struct {
	Type             string  `json:"type"`
	ID               string  `json:"id"`
	ParentID         *string `json:"parentId"`
	Timestamp        string  `json:"timestamp"`
	Summary          string  `json:"summary"`
	FirstKeptEntryID string  `json:"firstKeptEntryId"`
	TokensBefore     int     `json:"tokensBefore"`
}

// renderer chains output entries: each one's parentId is the previous one's
// id, so the whole transcript is Pi's active branch.
type renderer struct {
	lines    [][]byte
	parent   *string
	lastTime string
	skipped  int
}

func (r *renderer) emit(v any, id, timestamp string) error {
	line, err := marshal(v)
	if err != nil {
		return fmt.Errorf("encode pi entry %s: %w", id, err)
	}
	r.lines = append(r.lines, line)
	r.parent = &id
	r.lastTime = timestamp
	return nil
}

// marshal encodes v without HTML escaping, so message text and the copied
// pi-ai messages keep <, > and & as they were stored.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err //nolint:wrapcheck // callers add context
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// stamp formats a pi-ai millisecond timestamp as Pi's ISO-8601 entry
// timestamp; a message without one takes the previous entry's.
func (r *renderer) stamp(m message) string {
	if m.Timestamp == nil {
		return r.lastTime
	}
	return formatTime(time.UnixMilli(*m.Timestamp))
}

func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// render maps entries to Pi JSONL. Entries that contribute nothing a reader
// of the conversation needs are skipped: system entries (prompt and tool
// configuration, not conversation), plain resets, and kinds pi-durable core
// does not write. A record that does not parse is skipped rather than failing
// the whole transcript, and counted in skipped (see ConvertFile).
func render(entries []storedEntry, sessionID string, fallback time.Time) (data []byte, skipped int, err error) {
	r := &renderer{}
	for _, e := range entries {
		var rec record
		if json.Unmarshal(e.record, &rec) != nil {
			r.skipped++
			continue
		}
		id := strconv.FormatInt(e.id, 10)
		switch rec.Kind {
		case kindUser, kindAssistant, kindToolResult:
			err = r.emitMessages(id, rec.Model)
		case kindCompaction:
			first := id
			if rec.Head != nil {
				first = strconv.FormatInt(*rec.Head, 10)
			}
			err = r.emitSummary(id, first, rec.Model, true)
		case kindReset:
			// A reset with a handoff restarts context from that text, which is
			// what a compaction entry records; the first kept entry is the
			// reset itself (head "self").
			if len(rec.Model) > 0 {
				err = r.emitSummary(id, id, rec.Model, false)
			}
		case kindSystem:
		default:
			// A kind pi-durable core does not write; one with messages may
			// be conversation this conversion does not know yet.
			if len(rec.Model) > 0 {
				r.skipped++
			}
		}
		if err != nil {
			return nil, 0, err
		}
	}

	headerTime := formatTime(fallback)
	if first := firstTimestamp(r.lines); first != "" {
		headerTime = first
	}
	header, err := marshal(sessionHeader{
		Type: "session", Version: sessionVersion, ID: sessionID, Timestamp: headerTime,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("encode pi session header: %w", err)
	}
	var buf bytes.Buffer
	buf.Write(header)
	buf.WriteByte('\n')
	for _, line := range r.lines {
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), r.skipped, nil
}

// emitMessages writes one Pi message entry per conversation message of an
// entry. pi-durable core writes exactly one; a second gets a suffixed id so
// ids stay unique and stable.
func (r *renderer) emitMessages(id string, model []json.RawMessage) error {
	for i, raw := range model {
		var m message
		if json.Unmarshal(raw, &m) != nil {
			r.skipped++
			continue
		}
		switch m.Role {
		case "user", "assistant", "toolResult":
		default:
			r.skipped++
			continue
		}
		entryID := id
		if i > 0 {
			entryID = id + "." + strconv.Itoa(i)
		}
		ts := r.stamp(m)
		if err := r.emit(messageEntry{
			Type: "message", ID: entryID, ParentID: r.parent, Timestamp: ts, Message: raw,
		}, entryID, ts); err != nil {
			return err
		}
	}
	return nil
}

// emitSummary writes a Pi compaction entry whose summary is the text of the
// entry's user message. pi-durable does not record the token count compacted
// away, so tokensBefore is 0.
func (r *renderer) emitSummary(id, firstKept string, model []json.RawMessage, wrapped bool) error {
	if len(model) == 0 {
		return nil
	}
	var m message
	if json.Unmarshal(model[0], &m) != nil {
		r.skipped++
		return nil //nolint:nilerr // an unreadable summary is counted and skipped like any unreadable record
	}
	summary := contentText(m.Content)
	if wrapped {
		summary = strings.TrimSuffix(strings.TrimPrefix(summary, summaryPrefix), summarySuffix)
	}
	ts := r.stamp(m)
	return r.emit(compactionEntry{
		Type: "compaction", ID: id, ParentID: r.parent, Timestamp: ts,
		Summary: summary, FirstKeptEntryID: firstKept,
	}, id, ts)
}

// contentText joins the text blocks of a pi-ai message content, which is
// either a string or an array of blocks.
func contentText(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// firstTimestamp is the timestamp of the first rendered entry, "" when there
// is none.
func firstTimestamp(lines [][]byte) string {
	if len(lines) == 0 {
		return ""
	}
	var probe struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(lines[0], &probe) != nil {
		return ""
	}
	return probe.Timestamp
}
