package zcode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

const (
	sqliteQueryTimeout = 15 * time.Second
	exportStagePrefix  = ".zcode-export-"
	stageNameAttempts  = 100
	renameRetries      = 5
	renameBackoff      = 40 * time.Millisecond
)

var (
	entireTmpName     = entiredir.MustName(paths.EntireTmpDir)
	zcodeCacheDirName = entireTmpName + "/zcode"
)

// ResolveSessionDBPath resolves ZCode's SQLite session store path, honoring:
//  1. ENTIRE_TEST_ZCODE_SESSION_DB (test isolation override)
//  2. ZCODE_SESSION_DB_PATH (ZCode primary override, via agent.LookupOverride)
//  3. ZCODE_SESSION_DB (ZCode legacy synonym, via agent.LookupOverride)
//  4. ~/.zcode/cli/db/db.sqlite (ZCode default)
func ResolveSessionDBPath() (string, error) {
	if testDB := os.Getenv("ENTIRE_TEST_ZCODE_SESSION_DB"); strings.TrimSpace(testDB) != "" {
		return testDB, nil
	}
	if override, ok, err := agent.LookupOverride("ZCODE_SESSION_DB_PATH"); err != nil {
		return "", err
	} else if ok {
		return override, nil
	}
	if override, ok, err := agent.LookupOverride("ZCODE_SESSION_DB"); err != nil {
		return "", err
	} else if ok {
		return override, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("zcode: failed to get home directory: %w", err)
	}
	return filepath.Join(home, ".zcode", "cli", "db", "db.sqlite"), nil
}

// sessionTranscriptPath returns the worktree-scoped cache path `.entire/tmp/zcode/<sessionID>.jsonl`.
func sessionTranscriptPath(ctx context.Context, sessionID string) (string, error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return "", fmt.Errorf("invalid session ID for zcode transcript path: %w", err)
	}
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		repoRoot = "."
	}
	return filepath.Join(repoRoot, paths.EntireTmpDir, "zcode", sessionID+".jsonl"), nil
}

// exportAndCacheSession queries ZCode's SQLite store for sessionID and atomically
// writes the full JSONL snapshot to `.entire/tmp/zcode/<sessionID>.jsonl`.
func (a *ZCodeAgent) exportAndCacheSession(ctx context.Context, sessionID string) (string, error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return "", fmt.Errorf("invalid session ID for zcode export: %w", err)
	}
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		repoRoot = "."
	}
	root, err := entiredir.OpenAt(repoRoot)
	if err != nil {
		return "", fmt.Errorf("open %s for zcode transcript cache: %w", paths.EntireDir, err)
	}
	entireDirAbs := filepath.Join(repoRoot, paths.EntireDir)
	destName := zcodeCacheDirName + "/" + sessionID + ".jsonl"
	destAbs := filepath.Join(entireDirAbs, filepath.FromSlash(destName))

	if os.Getenv("ENTIRE_TEST_ZCODE_MOCK_EXPORT") != "" {
		if _, err := entiredir.ReadFile(root, destName); err != nil {
			return "", fmt.Errorf("mock zcode transcript not found at %s: %w", destAbs, err)
		}
		return destAbs, nil
	}

	dbPath, err := ResolveSessionDBPath()
	if err != nil {
		return "", err
	}

	payload, err := querySessionJSONLFromSQLite(ctx, dbPath, sessionID)
	if err != nil {
		// Graceful degradation: if a previous cached snapshot exists and SQLite is
		// temporarily unavailable, keep the existing snapshot rather than clobbering it.
		if _, statErr := osroot.LstatNoSymlinks(root, destName); statErr == nil {
			logging.Warn(ctx, "zcode sqlite export failed; retaining cached transcript snapshot",
				slog.String("session_id", sessionID),
				slog.String("error", err.Error()),
			)
			return destAbs, nil
		}
		return "", err
	}

	if err := osroot.MkdirAllNoSymlink(root, zcodeCacheDirName, 0o750); err != nil {
		return "", fmt.Errorf("create zcode transcript cache dir: %w", err)
	}

	staged, err := stageExportFile(root, zcodeCacheDirName, sessionID, payload)
	if err != nil {
		return "", err
	}
	keepStaged := false
	defer func() {
		if !keepStaged {
			_ = root.Remove(staged) //nolint:errcheck // best-effort cleanup of staging file
		}
	}()

	if err := renameStagedFile(root, staged, destName); err != nil {
		keepStaged = true
		return "", err
	}
	keepStaged = true
	return destAbs, nil
}

// querySessionJSONLFromSQLite reads session, message, and part rows for sessionID
// from dbPath using `sqlite3 -readonly` (WAL-safe, zero temp copy of large multi-project DBs).
func querySessionJSONLFromSQLite(ctx context.Context, dbPath, sessionID string) ([]byte, error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return nil, fmt.Errorf("invalid session ID: %w", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("zcode session database not found at %s", dbPath)
		}
		return nil, fmt.Errorf("stat zcode session database %s: %w", dbPath, err)
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		return nil, errors.New("sqlite3 binary not found on PATH; required to export ZCode sessions")
	}

	quotedID := sqlQuoteLiteral(sessionID)
	cols := detectSQLiteExportColumns(ctx, dbPath)
	query := buildSessionExportSQL(quotedID, cols)

	qctx, cancel := context.WithTimeout(ctx, sqliteQueryTimeout)
	defer cancel()

	//nolint:gosec // dbPath comes from trusted home/override resolver; query uses validated + SQL-quoted sessionID.
	cmd := exec.CommandContext(qctx, "sqlite3", "-readonly", "-cmd", ".timeout 5000", dbPath, query)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("zcode sqlite3 export failed for session %q: %w (%s)", sessionID, err, detail)
		}
		return nil, fmt.Errorf("zcode sqlite3 export failed for session %q: %w", sessionID, err)
	}

	var out bytes.Buffer
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !json.Valid([]byte(trimmed)) {
			return nil, fmt.Errorf("zcode sqlite3 export produced invalid JSON line for session %q", sessionID)
		}
		out.WriteString(trimmed)
		out.WriteByte('\n')
	}

	if out.Len() == 0 {
		return nil, fmt.Errorf("zcode session %q not found in %s", sessionID, dbPath)
	}
	return out.Bytes(), nil
}

type sqliteExportColumns struct {
	sessionWorkspaceID bool
	sessionPath        bool
	messageSequence    bool
	partSequence       bool
	partSortOrder      bool
}

func detectSQLiteExportColumns(ctx context.Context, dbPath string) sqliteExportColumns {
	const pragmaSQL = `
SELECT 'session.' || name FROM pragma_table_info('session')
UNION ALL
SELECT 'message.' || name FROM pragma_table_info('message')
UNION ALL
SELECT 'part.' || name FROM pragma_table_info('part');`
	qctx, cancel := context.WithTimeout(ctx, sqliteQueryTimeout)
	defer cancel()

	//nolint:gosec // dbPath is resolved from trusted home/override; query is static literal SQL.
	cmd := exec.CommandContext(qctx, "sqlite3", "-readonly", "-cmd", ".timeout 5000", dbPath, pragmaSQL)
	out, err := cmd.Output()
	if err != nil {
		return sqliteExportColumns{
			sessionWorkspaceID: true,
			sessionPath:        true,
			messageSequence:    true,
			partSequence:       true,
		}
	}
	present := make(map[string]bool)
	for line := range strings.SplitSeq(string(out), "\n") {
		present[strings.TrimSpace(line)] = true
	}
	return sqliteExportColumns{
		sessionWorkspaceID: present["session.workspace_id"],
		sessionPath:        present["session.path"],
		messageSequence:    present["message.sequence"],
		partSequence:       present["part.sequence"],
		partSortOrder:      present["part.sort_order"],
	}
}

func buildSessionExportSQL(quotedSessionID string, cols sqliteExportColumns) string {
	workspaceExpr := "NULL"
	if cols.sessionWorkspaceID {
		workspaceExpr = "s.workspace_id"
	}
	pathExpr := "NULL"
	if cols.sessionPath {
		pathExpr = "s.path"
	}
	msgSeqExpr := "NULL"
	msgOrderExpr := "m.time_created, m.rowid"
	if cols.messageSequence {
		msgSeqExpr = "m.sequence"
		msgOrderExpr = "m.sequence IS NULL, m.sequence, m.time_created, m.rowid"
	}
	partSeqExpr := "NULL"
	partOrderExpr := "p.time_created, p.id"
	switch {
	case cols.partSequence:
		partSeqExpr = "p.sequence"
		partOrderExpr = "p.sequence IS NULL, p.sequence, p.time_created, p.id"
	case cols.partSortOrder:
		partSeqExpr = "p.sort_order"
		partOrderExpr = "p.sort_order IS NULL, p.sort_order, p.time_created, p.id"
	}

	return fmt.Sprintf(`
SELECT json_object(
  'type', 'session',
  'id', s.id,
  'project_id', s.project_id,
  'workspace_id', %[2]s,
  'parent_id', s.parent_id,
  'slug', s.slug,
  'directory', s.directory,
  'path', %[3]s,
  'title', s.title,
  'version', s.version,
  'revert', CASE WHEN s.revert IS NOT NULL AND json_valid(s.revert) THEN json(s.revert) ELSE NULL END,
  'time_created', s.time_created,
  'time_updated', s.time_updated
)
FROM session s
WHERE s.id = %[1]s;

SELECT json_object(
  'type', 'message',
  'id', m.id,
  'session_id', m.session_id,
  'time_created', m.time_created,
  'time_updated', m.time_updated,
  'sequence', %[4]s,
  'data', CASE WHEN json_valid(m.data) THEN json(m.data) ELSE m.data END,
  'parts', COALESCE((
    SELECT json_group_array(json(p_obj))
    FROM (
      SELECT json_object(
        'id', p.id,
        'message_id', p.message_id,
        'session_id', p.session_id,
        'time_created', p.time_created,
        'time_updated', p.time_updated,
        'sequence', %[6]s,
        'data', CASE WHEN json_valid(p.data) THEN json(p.data) ELSE p.data END
      ) AS p_obj
      FROM part p
      WHERE p.message_id = m.id AND p.session_id = m.session_id
      ORDER BY %[7]s
    )
  ), json('[]'))
)
FROM message m
WHERE m.session_id = %[1]s
ORDER BY %[5]s;
`, quotedSessionID, workspaceExpr, pathExpr, msgSeqExpr, msgOrderExpr, partSeqExpr, partOrderExpr)
}

func sqlQuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func sqlNullableText(p *string) string {
	if p == nil {
		return "NULL"
	}
	return sqlQuoteLiteral(*p)
}

func sqlNullableInt(p *int64) string {
	if p == nil {
		return "NULL"
	}
	return strconv.FormatInt(*p, 10)
}

func sqlNullableRawJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "NULL"
	}
	return sqlQuoteLiteral(string(trimmed))
}

func stageExportFile(root *os.Root, dirName, sessionID string, content []byte) (string, error) {
	var suffix [8]byte
	for range stageNameAttempts {
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", fmt.Errorf("generate staging suffix: %w", err)
		}
		name := dirName + "/" + exportStagePrefix + sessionID + "-" + hex.EncodeToString(suffix[:])
		file, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create zcode staging file: %w", err)
		}
		_, writeErr := file.Write(content)
		syncErr := file.Sync()
		closeErr := file.Close()
		if writeErr != nil || syncErr != nil || closeErr != nil {
			_ = root.Remove(name) //nolint:errcheck // best-effort cleanup on write failure
			if writeErr != nil {
				return "", fmt.Errorf("write zcode staging file: %w", writeErr)
			}
			if syncErr != nil {
				return "", fmt.Errorf("sync zcode staging file: %w", syncErr)
			}
			return "", fmt.Errorf("close zcode staging file: %w", closeErr)
		}
		return name, nil
	}
	return "", fmt.Errorf("exhausted %d staging file attempts", stageNameAttempts)
}

func renameStagedFile(root *os.Root, staged, dest string) error {
	var err error
	for range renameRetries {
		if err = root.Rename(staged, dest); err == nil {
			if d, openErr := root.Open(path.Dir(dest)); openErr == nil {
				_ = d.Sync()  //nolint:errcheck // best-effort directory fsync
				_ = d.Close() //nolint:errcheck // read-only directory handle
			}
			return nil
		}
		time.Sleep(renameBackoff)
	}
	return fmt.Errorf("install zcode transcript file %s: %w", path.Base(dest), err)
}

// importSessionIntoSQLite restores a captured ZCode JSONL session snapshot into
// ZCode's SQLite database when the session does not already exist there.
func importSessionIntoSQLite(ctx context.Context, session *agent.AgentSession) error {
	if err := validation.ValidateSessionID(session.SessionID); err != nil {
		return fmt.Errorf("zcode: invalid session ID: %w", err)
	}
	lines, err := parseTranscriptLines(session.NativeData)
	if err != nil {
		return fmt.Errorf("zcode: parse session data for import: %w", err)
	}
	if len(lines) == 0 {
		return errors.New("zcode: session transcript contains no records")
	}

	dbPath, err := ResolveSessionDBPath()
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		return errors.New("sqlite3 binary not found on PATH; required to restore ZCode sessions")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return fmt.Errorf("zcode: create session database directory: %w", err)
	}

	exists, err := sqliteSessionExists(ctx, dbPath, session.SessionID)
	if err != nil {
		return err
	}
	if exists {
		logging.Debug(ctx, "zcode session already present in sqlite; skipping import",
			slog.String("session_id", session.SessionID))
		return nil
	}

	sqlScript := buildSessionImportSQL(session, lines)
	qctx, cancel := context.WithTimeout(ctx, sqliteQueryTimeout)
	defer cancel()

	//nolint:gosec // dbPath comes from trusted home/override resolver; SQL is passed via stdin.
	cmd := exec.CommandContext(qctx, "sqlite3", "-cmd", ".timeout 5000", dbPath)
	cmd.Stdin = strings.NewReader(sqlScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("zcode sqlite3 import failed: %w (%s)", err, detail)
		}
		return fmt.Errorf("zcode sqlite3 import failed: %w", err)
	}
	return nil
}

func sqliteSessionExists(ctx context.Context, dbPath, sessionID string) (bool, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("zcode: stat session database: %w", err)
	}
	query := fmt.Sprintf(
		"SELECT 1 FROM sqlite_master WHERE type='table' AND name='session' AND EXISTS (SELECT 1 FROM session WHERE id = %s) LIMIT 1;",
		sqlQuoteLiteral(sessionID),
	)
	qctx, cancel := context.WithTimeout(ctx, sqliteQueryTimeout)
	defer cancel()

	//nolint:gosec // dbPath is trusted; sessionID is validated and SQL-quoted.
	cmd := exec.CommandContext(qctx, "sqlite3", "-readonly", "-cmd", ".timeout 5000", dbPath, query)
	out, err := cmd.Output()
	if err != nil {
		// If the table doesn't exist yet on an empty database, treat as absent.
		return false, nil //nolint:nilerr // missing session table means session does not exist yet
	}
	return strings.TrimSpace(string(out)) == "1", nil
}

func buildSessionImportSQL(session *agent.AgentSession, lines []TranscriptLine) string {
	var sb strings.Builder
	sb.WriteString("PRAGMA foreign_keys = ON;\nBEGIN IMMEDIATE;\n")
	sb.WriteString(`CREATE TABLE IF NOT EXISTS session (
  id text primary key,
  project_id text not null,
  workspace_id text,
  parent_id text,
  slug text not null,
  directory text not null,
  path text,
  title text not null,
  version text not null,
  share_url text,
  summary_additions integer,
  summary_deletions integer,
  summary_files integer,
  summary_diffs text,
  revert text,
  permission text,
  time_created integer not null,
  time_updated integer not null,
  time_compacting integer,
  time_archived integer,
  task_type text not null default 'interactive',
  title_source text not null default 'first_input',
  title_message_id text,
  time_title_updated integer,
  trace_id text,
  time_deleted integer,
  last_outcome text
);
CREATE TABLE IF NOT EXISTS message (
  id text primary key,
  session_id text not null references session(id) on delete cascade,
  time_created integer not null,
  time_updated integer not null,
  data text not null,
  sequence integer
);
CREATE TABLE IF NOT EXISTS part (
  id text primary key,
  message_id text not null references message(id) on delete cascade,
  session_id text not null,
  time_created integer not null,
  time_updated integer not null,
  data text not null,
  sequence integer
);
`)

	nowMs := time.Now().UnixMilli()
	wroteSession := false
	for _, line := range lines {
		if line.Type == recordTypeSession {
			sid := line.ID
			if sid == "" {
				sid = session.SessionID
			}
			projID := line.ProjectID
			if projID == "" {
				projID = "proj_" + SanitizePathForZCode(session.RepoPath)
			}
			slug := line.Slug
			if slug == "" {
				slug = sid
			}
			dir := line.Directory
			if dir == "" {
				dir = session.RepoPath
			}
			title := line.Title
			if title == "" {
				title = "Restored Entire Session"
			}
			ver := line.Version
			if ver == "" {
				ver = "0.17.1"
			}
			created := line.TimeCreated
			if created == 0 {
				created = nowMs
			}
			updated := line.TimeUpdated
			if updated == 0 {
				updated = created
			}
			fmt.Fprintf(&sb,
				"INSERT OR IGNORE INTO session (id, project_id, workspace_id, parent_id, slug, directory, path, title, version, revert, time_created, time_updated) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %d, %d);\n",
				sqlQuoteLiteral(sid),
				sqlQuoteLiteral(projID),
				sqlNullableText(line.WorkspaceID),
				sqlNullableText(line.ParentID),
				sqlQuoteLiteral(slug),
				sqlQuoteLiteral(dir),
				sqlNullableText(line.Path),
				sqlQuoteLiteral(title),
				sqlQuoteLiteral(ver),
				sqlNullableRawJSON(line.Revert),
				created,
				updated,
			)
			wroteSession = true
			break
		}
	}

	if !wroteSession {
		dir := session.RepoPath
		if dir == "" {
			dir = "."
		}
		fmt.Fprintf(&sb,
			"INSERT OR IGNORE INTO session (id, project_id, slug, directory, title, version, time_created, time_updated) VALUES (%s, %s, %s, %s, %s, %s, %d, %d);\n",
			sqlQuoteLiteral(session.SessionID),
			sqlQuoteLiteral("proj_"+SanitizePathForZCode(dir)),
			sqlQuoteLiteral(session.SessionID),
			sqlQuoteLiteral(dir),
			sqlQuoteLiteral("Restored Entire Session"),
			sqlQuoteLiteral("0.17.1"),
			nowMs,
			nowMs,
		)
	}

	for idx, line := range lines {
		if line.Type != recordTypeMessage || line.ID == "" {
			continue
		}
		created := line.TimeCreated
		if created == 0 {
			created = nowMs + int64(idx)
		}
		updated := line.TimeUpdated
		if updated == 0 {
			updated = created
		}
		dataJSON := strings.TrimSpace(string(line.Data))
		if dataJSON == "" {
			dataJSON = "{}"
		}
		fmt.Fprintf(&sb,
			"INSERT OR REPLACE INTO message (id, session_id, time_created, time_updated, data, sequence) VALUES (%s, %s, %d, %d, %s, %s);\n",
			sqlQuoteLiteral(line.ID),
			sqlQuoteLiteral(session.SessionID),
			created,
			updated,
			sqlQuoteLiteral(dataJSON),
			sqlNullableInt(line.Sequence),
		)
		for pIdx, part := range line.Parts {
			if part.ID == "" {
				continue
			}
			pCreated := part.TimeCreated
			if pCreated == 0 {
				pCreated = created + int64(pIdx)
			}
			pUpdated := part.TimeUpdated
			if pUpdated == 0 {
				pUpdated = pCreated
			}
			partJSON := strings.TrimSpace(string(part.Data))
			if partJSON == "" {
				partJSON = "{}"
			}
			fmt.Fprintf(&sb,
				"INSERT OR REPLACE INTO part (id, message_id, session_id, time_created, time_updated, data, sequence) VALUES (%s, %s, %s, %d, %d, %s, %s);\n",
				sqlQuoteLiteral(part.ID),
				sqlQuoteLiteral(line.ID),
				sqlQuoteLiteral(session.SessionID),
				pCreated,
				pUpdated,
				sqlQuoteLiteral(partJSON),
				sqlNullableInt(part.Sequence),
			)
		}
	}

	sb.WriteString("COMMIT;\n")
	return sb.String()
}
