package pi

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// sessionHeaderType is the "type" of the line every Pi session file starts with.
const sessionHeaderType = "session"

// sqliteMagic starts every SQLite 3 database file.
var sqliteMagic = []byte("SQLite format 3\x00")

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
// the extensions refused before the file has content.
func checkSessionHead(head []byte) error {
	head = head[:min(len(head), agent.TranscriptHeadSize)]
	if bytes.HasPrefix(head, sqliteMagic) {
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
// cannot be read is not refused: whoever reads it reports that error.
func checkSessionFile(path string) error {
	head, err := agent.ReadTranscriptHead(path)
	if err != nil && !os.IsNotExist(err) {
		return nil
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
