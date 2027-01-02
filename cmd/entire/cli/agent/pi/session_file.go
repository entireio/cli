package pi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/internal/transcript/pidurable"
)

// sessionHeaderType is the "type" of the line every Pi session file starts with.
const sessionHeaderType = "session"

// Reasons a file is refused as a Pi session. They are logged, so they never
// quote the file.
var (
	errSessionFileSQLite    = errors.New("not a Pi JSONL session: SQLite database")
	errSessionFileExtension = errors.New("not a Pi JSONL session: database file extension")
	errSessionFileNoHeader  = errors.New("not a Pi JSONL session: first line is not a session header")
)

var _ agent.TranscriptFormatChecker = (*PiAgent)(nil)

// CheckTranscriptFormat implements agent.TranscriptFormatChecker.
func (a *PiAgent) CheckTranscriptFormat(data []byte) error {
	return checkSessionHead(data)
}

// checkSessionHead decides from the start of a file whether it is a Pi JSONL
// session. Nothing but blank lines is accepted: Pi creates the file lazily.
// Pi's header line holds an ID, a timestamp and a few paths, so a first line
// longer than agent.TranscriptHeadSize is not one.
//
// It is the only place that judges content: the hooks and Pi's readers get here
// through checkSessionContent, condensation through CheckTranscriptFormat.
// Support for another session format starts here, and in checkSessionContent for
// the extensions refused before the file has content. A SQLite database is still
// refused here; the hooks then try it as a pi-durable session (loadSessionFile)
// and store its conversion, never the database.
func checkSessionHead(head []byte) error {
	head = head[:min(len(head), agent.TranscriptHeadSize)]
	if pidurable.IsSQLite(head) {
		return errSessionFileSQLite
	}
	head = bytes.TrimSpace(head)
	if len(head) == 0 {
		return nil
	}
	line, _, _ := bytes.Cut(head, []byte("\n"))
	var header struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &header) != nil || header.Type != sessionHeaderType {
		return errSessionFileNoHeader
	}
	return nil
}

// checkSessionFile returns why the file at path must not be used as a Pi
// session, or nil. A tool hosting Pi can report a session file in a format of
// its own (ENT-5059: a SQLite database), which nothing downstream can read and
// line-based redaction cannot be trusted on.
//
// At before_agent_start Pi may not have created or written the file yet, so a
// missing or empty one is refused only by a database extension. A file that
// exists but cannot be read is not refused: its read error is returned, which
// isSessionFileRefusal tells apart.
func checkSessionFile(path string) error {
	head, err := agent.ReadTranscriptHead(path)
	if err != nil && !os.IsNotExist(err) {
		return err //nolint:wrapcheck // os error carries op and path
	}
	return checkSessionContent(path, head)
}

// checkSessionContent is checkSessionFile for content already read from path,
// empty for a missing file.
func checkSessionContent(path string, content []byte) error {
	if len(content) == 0 && hasDatabaseExtension(path) {
		return errSessionFileExtension
	}
	return checkSessionHead(content)
}

func hasDatabaseExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".sqlite", ".sqlite3", ".db":
		return true
	default:
		return false
	}
}

// readSessionFile reads a Pi session file, refusing one in another format. It
// checks the bytes it returns, not an earlier read of the file. Read errors are
// returned as they are, so os.IsNotExist works on them.
func readSessionFile(path string) ([]byte, error) {
	data, err := agent.ReadTranscriptFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err //nolint:wrapcheck // callers add context
	}
	if refused := checkSessionContent(path, data); refused != nil {
		return nil, refused
	}
	return data, err //nolint:wrapcheck // callers add context and test os.IsNotExist
}

// isSessionFileRefusal reports whether err is checkSessionFile's reason for
// refusing a file, rather than a failure to read it.
func isSessionFileRefusal(err error) bool {
	return errors.Is(err, errSessionFileSQLite) ||
		errors.Is(err, errSessionFileExtension) ||
		errors.Is(err, errSessionFileNoHeader)
}

// loadSessionFile reads the session file at path for capture, as Pi JSONL.
//
// A Pi session file is returned as readSessionFile returns it. A pi-durable
// session database (@earendil-works/pi-durable's SQLite storage, which a tool
// hosting Pi names as its session file) is converted to Pi JSONL by
// pidurable.ConvertFile, so what Entire stores is a transcript its readers and
// line-based redaction can handle; the database itself is never returned. Any
// other file is refused with checkSessionContent's reason, and so is a SQLite
// file that is not a pi-durable session (pidurable.ErrNotDurableSession), with
// that error attached; test with isSessionFileRefusal. A conversion that fails
// for a reason that can pass (a lock, a copy the harness kept changing, an I/O
// error) is a read error, not a refusal: the session keeps the transcript it was
// last captured with, and the next capture tries again. Entries the conversion
// could not use are logged as a count, never quoted. Read errors are returned as
// they are.
func loadSessionFile(ctx context.Context, sessionID, path string) ([]byte, error) {
	// Only the head decides whether to convert, so a database is not read into
	// memory whole. Whatever is returned unconverted is checked again by
	// readSessionFile, on the bytes it returns.
	head, err := agent.ReadTranscriptHead(path)
	if err != nil || !pidurable.IsSQLite(head) {
		return readSessionFile(path)
	}
	data, skipped, convErr := pidurable.ConvertFile(ctx, path, sessionID)
	switch {
	case errors.Is(convErr, pidurable.ErrNotDurableSession):
		return nil, fmt.Errorf("%w: %w", errSessionFileSQLite, convErr)
	case convErr != nil:
		return nil, fmt.Errorf("convert pi-durable session: %w", convErr)
	}
	if skipped > 0 {
		logging.Warn(ctx, "pi: pi-durable session entries left out of the transcript",
			slog.String("session_id", sessionID),
			slog.Int("skipped", skipped))
	}
	return data, nil
}
