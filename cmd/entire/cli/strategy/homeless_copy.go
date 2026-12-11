package strategy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/transcript/imageextract"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"
)

// The local copy of a homeless session's transcript. A session started
// outside any repository has nowhere to keep its transcript: its markers in
// the repositories it committed to carry none. So at each marker the
// post-commit hook writes a redacted copy of the transcript so far under the
// per-user config directory, for a future session store to upload. It is
// never pushed and never expires; `entire clean --all` removes it.
//
// Layout: <config>/homeless-transcripts/<session ID>/<revision>.jsonl, one
// file per marker, and meta.json describing them. Directories 0700, files
// 0600, every write atomic.

// homelessCopiesDir is the local copies' directory under the user config root.
// Not the cache root: the OS may purge caches, and these copies are the only
// record of the session's content.
const homelessCopiesDir = "homeless-transcripts"

// homelessCopyMetaName names each session's metadata file.
const homelessCopyMetaName = "meta.json"

// homelessCopyLockName serializes writers of the copies.
const homelessCopyLockName = "copies.lock"

// homelessCopyRuleSet names the rule set the copies are redacted with.
const homelessCopyRuleSet = "builtin+user_redaction.all"

// homelessCopyMeta is meta.json, schema 1. CheckpointIDs is stable; the
// revision records are provisional.
type homelessCopyMeta struct {
	Schema          int             `json:"schema"`
	EntireSessionID string          `json:"entire_session_id"`
	Agent           types.AgentType `json:"agent,omitempty"`
	// CheckpointIDs lists the marker checkpoints the copies were written for.
	CheckpointIDs []string               `json:"checkpoint_ids"`
	Revisions     []homelessCopyRevision `json:"revisions"`
}

// homelessCopyRevision describes one copy. Provisional.
type homelessCopyRevision struct {
	LogRevision int    `json:"log_revision"`
	File        string `json:"file"`
	// TranscriptLines is the copy's half-open line range of the transcript.
	TranscriptLines      [2]int    `json:"transcript_lines"`
	CheckpointID         string    `json:"checkpoint_id"`
	RedactionRuleSet     string    `json:"redaction_rule_set"`
	RedactionFingerprint string    `json:"redaction_fingerprint"`
	CreatedAt            time.Time `json:"created_at"`
}

// homelessCopyTimeout bounds the child process that writes one copy.
const homelessCopyTimeout = time.Minute

// HomelessCopyCommand is the hidden command that writes one local copy
// (WriteHomelessCopy) in a child process.
const HomelessCopyCommand = "__homeless_copy"

// writeHomelessLocalCopy writes the redacted local copy of src's transcript
// for the marker cpID. It runs in a child process started outside any
// repository, so redaction uses the repository-independent rule set (the
// built-ins plus user_redaction.all): the redact package holds one
// configuration per process, and this process's is the committing
// repository's, which must neither apply to the transcript nor be switched
// away from. Best effort: errors are logged.
func writeHomelessLocalCopy(ctx context.Context, src *crossRepoSource, cpID id.CheckpointID) {
	if err := spawnHomelessCopy(ctx, src, cpID); err != nil {
		logging.Debug(logging.WithComponent(ctx, "cross-repo"), "no local transcript copy written",
			slog.String("session_id", src.SessionID), slog.String("checkpoint_id", cpID.String()),
			slog.String("error", err.Error()))
	}
}

// spawnHomelessCopy runs HomelessCopyCommand for src and cpID in the local
// copies' directory, without the hook's repository selectors. Swappable in
// tests.
var spawnHomelessCopy = func(ctx context.Context, src *crossRepoSource, cpID id.CheckpointID) error {
	if src.TranscriptPath == "" {
		return errors.New("no transcript recorded")
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find the entire binary: %w", err)
	}
	root, err := openHomelessCopies(true)
	if err != nil {
		return err
	}
	dir := root.Name()
	_ = root.Close()
	ctx, cancel := context.WithTimeout(ctx, homelessCopyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, HomelessCopyCommand,
		"--session", src.SessionID, "--agent", string(src.Agent), "--transcript", src.TranscriptPath, "--checkpoint", cpID.String())
	cmd.Dir = dir
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", HomelessCopyCommand, err, bytes.TrimSpace(out))
	}
	return nil
}

// WriteHomelessCopy is HomelessCopyCommand's work: it redacts the transcript
// at transcriptPath with the redact package as configured (the caller has
// configured the repository-independent set and checked it loaded) and
// stores it as the session's next revision. Any error writes nothing.
func WriteHomelessCopy(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath string, cpID id.CheckpointID) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return err //nolint:wrapcheck // names the session ID
	}
	raw, err := agent.ReadTranscriptFile(transcriptPath)
	if err != nil {
		return fmt.Errorf("read the transcript: %w", err)
	}
	// Sanitize, then drop images (redaction cannot see into them), then
	// redact. No prefix cache: it would live in some repository's .git.
	content := imageextract.DropImages(cpkg.SanitizeTranscriptForAgentType(agentType, raw))
	redacted, err := redactSessionJSONLBytes(ctx, content)
	if err != nil {
		return fmt.Errorf("redact the transcript: %w", err)
	}
	if len(redacted.Bytes()) == 0 {
		return errors.New("empty transcript")
	}
	src := &crossRepoSource{SessionID: sessionID, Agent: agentType}
	return storeHomelessCopy(src, cpID, redacted.Bytes(), redact.ConfigFingerprint(), time.Now().UTC())
}

// storeHomelessCopy writes redacted as the session's next revision and
// records it in meta.json.
func storeHomelessCopy(src *crossRepoSource, cpID id.CheckpointID, redacted []byte, fingerprint string, now time.Time) error {
	root, err := openHomelessCopies(true)
	if err != nil {
		return err
	}
	defer root.Close()
	release, err := flock.AcquireIn(root, homelessCopyLockName)
	if err != nil {
		return fmt.Errorf("lock the local copies: %w", err)
	}
	defer release()
	if err := osroot.MkdirAllNoSymlink(root, src.SessionID, 0o700); err != nil {
		return fmt.Errorf("create the session's copy directory: %w", err)
	}
	metaName := src.SessionID + "/" + homelessCopyMetaName
	meta := homelessCopyMeta{Schema: 1, EntireSessionID: src.SessionID}
	if data, err := osroot.ReadFileNoFollow(root, metaName); err == nil {
		if err := json.Unmarshal(data, &meta); err != nil {
			return fmt.Errorf("read %s: %w", homelessCopyMetaName, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", homelessCopyMetaName, err)
	}
	rev := homelessCopyRevision{
		LogRevision: len(meta.Revisions) + 1, CheckpointID: cpID.String(),
		TranscriptLines:  [2]int{0, bytes.Count(redacted, []byte("\n"))},
		RedactionRuleSet: homelessCopyRuleSet, RedactionFingerprint: fingerprint, CreatedAt: now,
	}
	rev.File = strconv.Itoa(rev.LogRevision) + ".jsonl"
	if err := jsonutil.WriteFileAtomicIn(root, src.SessionID+"/"+rev.File, redacted, 0o600); err != nil {
		return fmt.Errorf("write the copy: %w", err)
	}
	meta.Agent = src.Agent
	meta.Revisions = append(meta.Revisions, rev)
	if !slices.Contains(meta.CheckpointIDs, rev.CheckpointID) {
		meta.CheckpointIDs = append(meta.CheckpointIDs, rev.CheckpointID)
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", homelessCopyMetaName, err)
	}
	return jsonutil.WriteFileAtomicIn(root, metaName, data, 0o600) //nolint:wrapcheck // names the file
}

// openHomelessCopies opens the local copies' directory, creating it when
// create is set.
func openHomelessCopies(create bool) (*os.Root, error) {
	var parent *os.Root
	var err error
	if create {
		parent, err = userdirs.ConfigRoot()
	} else {
		parent, err = userdirs.ConfigRootForRead()
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // userdirs names the directory; callers classify IsNotExist
	}
	if create {
		if err := osroot.MkdirAllNoSymlink(parent, homelessCopiesDir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", homelessCopiesDir, err)
		}
	}
	return osroot.OpenChild(parent, homelessCopiesDir) //nolint:wrapcheck // callers classify IsNotExist
}

// HomelessCopiesUsage reports the sessions with local transcript copies and
// the bytes their files take. No directory is zero.
func HomelessCopiesUsage() (sessions int, size int64, err error) {
	root, err := openHomelessCopies(false)
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	sessions = len(listHomelessCopySessions(root))
	err = osroot.WalkDirNoSymlinks(root, ".", func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return sessions, size, fmt.Errorf("measure %s: %w", homelessCopiesDir, err)
	}
	return sessions, size, nil
}

// listHomelessCopySessions lists the session directories in root.
func listHomelessCopySessions(root *os.Root) []string {
	entries, err := osroot.ReadDirNoSymlinks(root, ".")
	if err != nil {
		return nil
	}
	var sessions []string
	for _, e := range entries {
		if e.IsDir() {
			sessions = append(sessions, e.Name())
		}
	}
	return sessions
}

// listHomelessCopyItems returns one cleanup item per session with local
// copies.
func listHomelessCopyItems() []CleanupItem {
	root, err := openHomelessCopies(false)
	if err != nil {
		return nil
	}
	defer root.Close()
	var items []CleanupItem
	for _, sessionID := range listHomelessCopySessions(root) {
		items = append(items, CleanupItem{Type: CleanupTypeHomelessCopy, ID: sessionID, Reason: cleanAllReason})
	}
	return items
}

// deleteHomelessCopies removes the local copies of sessionIDs.
func deleteHomelessCopies(logCtx context.Context, sessionIDs []string) (deleted, failed []string) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	root, err := openHomelessCopies(false)
	if err != nil {
		return nil, sessionIDs
	}
	defer root.Close()
	for _, sessionID := range sessionIDs {
		if err := validation.ValidateSessionID(sessionID); err != nil {
			failed = append(failed, sessionID)
			continue
		}
		if err := osroot.RemoveAllNoSymlinks(root, sessionID); err != nil {
			failed = append(failed, sessionID)
			continue
		}
		deleted = append(deleted, sessionID)
		logging.Info(logCtx, "deleted local transcript copy",
			slog.String("type", string(CleanupTypeHomelessCopy)), slog.String("session_id", sessionID))
	}
	return deleted, failed
}
