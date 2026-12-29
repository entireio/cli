package pi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/internal/transcript/pidurable/pidurabletest"
)

const (
	piHeaderLine = `{"type":"session","version":3,"id":"abc-123"}` + "\n"
	sqliteBytes  = "SQLite format 3\x00\x10\x00\x01\x01\x00\n\x00binary\n"
)

// sessionFileCase is a session file and the reason it is refused, nil when it
// is accepted. A nil content means the file does not exist.
type sessionFileCase struct {
	name    string
	file    string
	content []byte
	want    error
}

func sessionFileCases() []sessionFileCase {
	return []sessionFileCase{
		{"valid header", "t_abc-123.jsonl", []byte(piHeaderLine + `{"type":"message"}` + "\n"), nil},
		{"valid header after blank lines", "t_abc-123.jsonl", []byte("\n \r\n" + piHeaderLine), nil},
		{"valid header without a newline", "t_abc-123.jsonl", []byte(strings.TrimSpace(piHeaderLine)), nil},
		{"valid header under a database extension", "abc-123.db", []byte(piHeaderLine), nil},
		{"missing jsonl", "t_abc-123.jsonl", nil, nil},
		{"empty jsonl", "t_abc-123.jsonl", []byte{}, nil},
		{"SQLite magic", "abc-123.sqlite", []byte(sqliteBytes), errSessionFileSQLite},
		{"SQLite magic under a jsonl name", "t_abc-123.jsonl", []byte(sqliteBytes), errSessionFileSQLite},
		{"missing sqlite", "abc-123.sqlite", nil, errSessionFileExtension},
		{"empty sqlite", "abc-123.SQLite", []byte{}, errSessionFileExtension},
		{"missing db", "abc-123.db", nil, errSessionFileExtension},
		{"garbage", "t_abc-123.jsonl", []byte("\x01\x02 not json\n" + piHeaderLine), errSessionFileNoHeader},
		{"JSON without a session header", "t_abc-123.jsonl", []byte(`{"type":"message","id":"m1"}` + "\n" + piHeaderLine), errSessionFileNoHeader},
		{"JSON that is not an object", "t_abc-123.jsonl", []byte(`["session"]` + "\n"), errSessionFileNoHeader},
		{"first line over the read limit", "t_abc-123.jsonl", []byte(`{"type":"session","x":"` + strings.Repeat("a", agent.TranscriptHeadSize) + `"}`), errSessionFileNoHeader},
	}
}

func (c sessionFileCase) write(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, c.file)
	if c.content != nil {
		require.NoError(t, os.WriteFile(path, c.content, 0o600))
	}
	return path
}

func hookPayload(t *testing.T, hook, sessionFile string) *bytes.Reader {
	t.Helper()
	data, err := json.Marshal(map[string]string{"type": hook, "session_id": "abc-123", "session_file": sessionFile, "prompt": "hi"})
	require.NoError(t, err)
	return bytes.NewReader(data)
}

func TestCheckSessionFile(t *testing.T) {
	t.Parallel()
	for _, tt := range sessionFileCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, checkSessionFile(tt.write(t, t.TempDir())), tt.want)
		})
	}
}

func TestParseHookEvent_BeforeAgentStartChecksSessionFile(t *testing.T) {
	t.Parallel()
	for _, tt := range sessionFileCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := tt.write(t, t.TempDir())
			ev, err := (&PiAgent{}).ParseHookEvent(context.Background(), HookNameBeforeAgentStart, hookPayload(t, HookNameBeforeAgentStart, path))
			require.NoError(t, err)
			require.Equal(t, agent.TurnStart, ev.Type)
			require.Equal(t, "hi", ev.Prompt)
			require.Equal(t, tt.want != nil, ev.TranscriptRefused)
			if tt.want != nil {
				path = ""
			}
			require.Equal(t, path, ev.SessionRef)
		})
	}
}

func TestParseHookEvent_AgentEndChecksSessionFile(t *testing.T) {
	// Cannot use t.Parallel — t.Chdir.
	for _, tt := range sessionFileCases() {
		t.Run(tt.name, func(t *testing.T) {
			dir := chdirRepo(t)
			path := tt.write(t, t.TempDir())
			ev, err := (&PiAgent{}).ParseHookEvent(context.Background(), HookNameAgentEnd, hookPayload(t, HookNameAgentEnd, path))
			require.NoError(t, err)
			require.Equal(t, agent.TurnEnd, ev.Type)
			require.Equal(t, tt.want != nil, ev.TranscriptRefused)

			captured, readErr := os.ReadFile(filepath.Join(dir, ".entire", "tmp", "pi", "abc-123.json"))
			if tt.want != nil || tt.content == nil {
				require.Empty(t, ev.SessionRef)
				require.ErrorIs(t, readErr, os.ErrNotExist, "nothing may be captured")
				return
			}
			require.NotEmpty(t, ev.SessionRef)
			require.NoError(t, readErr)
			require.Equal(t, tt.content, captured)
		})
	}
}

// Every reader of a session file refuses it, so a path an older CLI recorded
// is not read either.
func TestSessionFileReadersRefuse(t *testing.T) {
	t.Parallel()
	a := &PiAgent{}
	readers := map[string]func(path string) error{
		"ReadTranscript": func(p string) error { _, err := a.ReadTranscript(p); return err },
		"ReadSession": func(p string) error {
			_, err := a.ReadSession(&agent.HookInput{SessionID: "abc-123", SessionRef: p})
			return err
		},
		"GetTranscriptPosition": func(p string) error { _, err := a.GetTranscriptPosition(p); return err },
		"ExtractModifiedFilesFromOffset": func(p string) error {
			_, _, err := a.ExtractModifiedFilesFromOffset(context.Background(), p, 0)
			return err
		},
		"ExtractPrompts": func(p string) error { _, err := a.ExtractPrompts(p, 0); return err },
	}
	for name, read := range readers {
		for _, tt := range sessionFileCases() {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				err := read(tt.write(t, t.TempDir()))
				switch {
				case tt.want != nil:
					require.ErrorIs(t, err, tt.want)
				case tt.content != nil:
					require.NoError(t, err)
				}
			})
		}
	}
}

// A pi-durable session database is captured as Pi JSONL at turn start and at
// turn end: SessionRef is the cached conversion, which Pi's readers and the
// format check accept, never the database.
func TestParseHookEvent_PiDurableSessionConverted(t *testing.T) {
	// Cannot use t.Parallel — t.Chdir.
	for _, hook := range []string{HookNameBeforeAgentStart, HookNameAgentEnd} {
		t.Run(hook, func(t *testing.T) {
			chdirRepo(t)
			db := filepath.Join(t.TempDir(), "abc-123.sqlite")
			pidurabletest.WriteSession(t, db, "wal")

			a := &PiAgent{}
			ev, err := a.ParseHookEvent(context.Background(), hook, hookPayload(t, hook, db))
			require.NoError(t, err)
			require.False(t, ev.TranscriptRefused)
			require.True(t, strings.HasSuffix(ev.SessionRef, filepath.Join(".entire", "tmp", "pi", "abc-123.json")), ev.SessionRef)

			captured, err := os.ReadFile(ev.SessionRef)
			require.NoError(t, err)
			require.NoError(t, a.CheckTranscriptFormat(captured))
			require.NotContains(t, string(captured), "SQLite format 3")
			require.NotContains(t, string(captured), pidurabletest.SidePrompt)

			prompts, err := a.ExtractPrompts(ev.SessionRef, 0)
			require.NoError(t, err)
			require.Equal(t, []string{pidurabletest.FirstPrompt, "Now add a test for it", pidurabletest.LastPrompt}, prompts)
			if hook == HookNameAgentEnd {
				require.Equal(t, pidurabletest.Model, ev.Model)
			}
		})
	}
}

// A SQLite database that is not a pi-durable session is refused at both hooks,
// and nothing is captured.
func TestParseHookEvent_OtherSQLiteDatabaseRefused(t *testing.T) {
	// Cannot use t.Parallel — t.Chdir.
	for _, hook := range []string{HookNameBeforeAgentStart, HookNameAgentEnd} {
		t.Run(hook, func(t *testing.T) {
			dir := chdirRepo(t)
			path := filepath.Join(t.TempDir(), "abc-123.sqlite")
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			ev, err := (&PiAgent{}).ParseHookEvent(context.Background(), hook, hookPayload(t, hook, path))
			require.NoError(t, err)
			require.True(t, ev.TranscriptRefused)
			require.Empty(t, ev.SessionRef)
			_, statErr := os.Stat(filepath.Join(dir, ".entire", "tmp", "pi", "abc-123.json"))
			require.ErrorIs(t, statErr, os.ErrNotExist, "nothing may be captured")
		})
	}
}

// A pi-durable conversion that fails for a reason that can pass (here a
// cancelled context; in use a lock, a copy the harness kept changing or an I/O
// error) is a read failure, not a refusal: refusing would drop the transcript
// captured earlier in the session.
func TestCaptureTranscript_DurableConversionFailureIsNotRefusal(t *testing.T) {
	t.Parallel()
	db := filepath.Join(t.TempDir(), "abc-123.sqlite")
	pidurabletest.WriteSession(t, db, "wal")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := loadSessionFile(ctx, "abc-123", db)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, isSessionFileRefusal(err), "a failure that can pass must not refuse the session: %v", err)

	ref, refused := captureTranscript(ctx, "abc-123", db)
	require.Empty(t, ref)
	require.False(t, refused)
}

// A session file that exists but cannot be read is not recorded at turn start,
// since nothing has checked what it holds, and is not refused either.
func TestTurnStartSessionRef_UnreadableFileNotRecorded(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "abc-123.jsonl") // a directory: it exists, and reading it fails
	require.NoError(t, os.Mkdir(dir, 0o700))

	ref, refused := turnStartSessionRef(context.Background(), "abc-123", dir)
	require.Empty(t, ref)
	require.False(t, refused)
}
