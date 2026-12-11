package strategy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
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
// post-commit hook starts a detached child that brings a redacted copy of the
// transcript under the per-user config directory up to date, for a future
// session store to upload. It is never pushed and never expires;
// `entire clean --all` removes it.
//
// Why a child process: the redact package holds one configuration per
// process, and the committing process's is the repository's, which must
// neither apply to the transcript nor be switched away from. A per-call
// redaction API would let this run in-process.
//
// Layout: <config>/homeless-transcripts/<session ID>/<revision>.jsonl and
// meta.json. Each marker appends the transcript lines added since the last
// one to the current revision; a new revision starts when the agent rewrote
// the copied part of the transcript or the redaction rules changed, and old
// revisions are kept. Directories 0700, files 0600, every write atomic.
//
// Interim format: with no repository there is no checkpoint Store to write
// to, so this layout stands in until the session store exists. Its uploader
// will read and migrate these copies; nothing else should depend on the
// layout. The content pipeline is condensation's, not a copy of it: the same
// sanitize (checkpoint.SanitizeTranscriptForAgentType), image drop
// (imageextract.DropImages) and redaction (redactSessionJSONLBytes) helpers.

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

// homelessCopySchema is meta.json's schema version.
const homelessCopySchema = 1

// homelessCopyMeta is meta.json. CheckpointIDs is stable; the revision
// records are provisional.
type homelessCopyMeta struct {
	Schema          int             `json:"schema"`
	EntireSessionID string          `json:"entire_session_id"`
	Agent           types.AgentType `json:"agent,omitempty"`
	// CheckpointIDs lists the marker checkpoints the copies were written for.
	CheckpointIDs []string               `json:"checkpoint_ids"`
	Revisions     []homelessCopyRevision `json:"revisions"`
}

// homelessCopyRevision describes one copy file. Provisional.
type homelessCopyRevision struct {
	LogRevision int    `json:"log_revision"`
	File        string `json:"file"`
	// TranscriptLines is the half-open line range of the transcript the file
	// holds. A revision always starts at line 0.
	TranscriptLines [2]int `json:"transcript_lines"`
	// TranscriptBytes and TranscriptPrefixSHA256 cover the transcript bytes
	// copied so far; a later marker appends only if they still match.
	TranscriptBytes        int64  `json:"transcript_bytes"`
	TranscriptPrefixSHA256 string `json:"transcript_prefix_sha256"`
	// CopyBytes is the length of the file's content this record vouches for.
	// An interrupted update can leave the file longer; the next one truncates
	// it back before appending.
	CopyBytes            int64     `json:"copy_bytes"`
	CheckpointIDs        []string  `json:"checkpoint_ids"`
	RedactionRuleSet     string    `json:"redaction_rule_set"`
	RedactionFingerprint string    `json:"redaction_fingerprint"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// homelessCopyLogCap caps an error message the child logs.
const homelessCopyLogCap = 4 << 10

// HomelessCopyRequest is what the detached child needs to update one
// session's local copy (WriteHomelessCopy).
type HomelessCopyRequest struct {
	SessionID      string
	Agent          types.AgentType
	TranscriptPath string
	CheckpointID   id.CheckpointID
	// Dir is the local copies' directory, created; the child runs there.
	Dir string
}

// homelessCopySpawner starts the detached child for a request. The cli
// package owns the command and registers it; see SetHomelessCopySpawner.
var homelessCopySpawner func(ctx context.Context, req HomelessCopyRequest)

// SetHomelessCopySpawner registers the function post-commit calls to start
// the detached child that writes a homeless session's local copy. Unset, no
// copy is written.
func SetHomelessCopySpawner(fn func(ctx context.Context, req HomelessCopyRequest)) {
	homelessCopySpawner = fn
}

// writeHomelessLocalCopy starts the detached child that updates the redacted
// local copy of src's transcript for the marker cpID. It runs outside any
// repository, so redaction uses the repository-independent rule set (the
// built-ins plus user_redaction.all). Best effort and non-blocking: the
// child logs its own errors to the user cache log.
func writeHomelessLocalCopy(ctx context.Context, src *crossRepoSource, cpID id.CheckpointID) {
	if err := startHomelessCopy(ctx, src, cpID); err != nil {
		logging.Debug(logging.WithComponent(ctx, "cross-repo"), "no local transcript copy started",
			slog.String("session_id", src.SessionID), slog.String("checkpoint_id", cpID.String()),
			slog.String("error", err.Error()))
	}
}

func startHomelessCopy(ctx context.Context, src *crossRepoSource, cpID id.CheckpointID) error {
	spawn := homelessCopySpawner
	if spawn == nil {
		return errors.New("no copy command registered")
	}
	if src.TranscriptPath == "" {
		return errors.New("no transcript recorded")
	}
	root, err := openHomelessCopies(true)
	if err != nil {
		return err
	}
	dir := root.Name()
	_ = root.Close()
	spawn(ctx, HomelessCopyRequest{
		SessionID: src.SessionID, Agent: src.Agent, TranscriptPath: src.TranscriptPath, CheckpointID: cpID, Dir: dir,
	})
	return nil
}

// HomelessCopyLogError truncates err's message to the cap the child logs.
func HomelessCopyLogError(err error) string {
	msg := err.Error()
	if len(msg) > homelessCopyLogCap {
		msg = msg[:homelessCopyLogCap] + "…(truncated)"
	}
	return msg
}

// ErrHomelessCopiesInRepo reports that the local copies' directory is inside
// a git repository, whose redaction rules would apply to a process there.
var ErrHomelessCopiesInRepo = errors.New("inside a git repository")

// HomelessCopiesRefusal reports why the child would refuse to write copies:
// a repository selector in its environment, or the copies' directory (the
// config directory when that does not exist yet) inside a git repository.
// Nil means copies can be written.
func HomelessCopiesRefusal(ctx context.Context) error {
	if len(gitrepo.EnvWithoutRepoOverrides()) != len(os.Environ()) {
		return errors.New("a git repository selector (GIT_DIR or similar) is set")
	}
	dir, err := homelessCopiesPath()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	if out, err := cmd.Output(); err == nil {
		return fmt.Errorf("%s is %w (%s)", dir, ErrHomelessCopiesInRepo, strings.TrimSpace(string(out)))
	}
	return nil
}

// homelessCopiesPath is the copies' directory, or the config directory when
// the copies' does not exist yet.
func homelessCopiesPath() (string, error) {
	root, err := openHomelessCopies(false)
	if err == nil {
		defer root.Close()
		return root.Name(), nil
	}
	parent, perr := userdirs.ConfigRootForRead()
	if perr != nil {
		return "", perr //nolint:wrapcheck // userdirs names the directory
	}
	// Shared root: not ours to close.
	return parent.Name(), nil
}

// homelessCopyBeforeMeta runs between writing a copy file and its meta.json.
// Tests use it to interrupt an update there.
var homelessCopyBeforeMeta = func() error { return nil }

// WriteHomelessCopy is the detached child's work: under the copies' lock it
// redacts the transcript lines added since the last copy, with the redact
// package as configured (the caller has configured the repository-independent
// set and checked it loaded), and appends them to the session's current
// revision, or starts a new revision (see the package comment). Any error
// leaves meta.json as it was.
func WriteHomelessCopy(ctx context.Context, sessionID string, agentType types.AgentType, transcriptPath string, cpID id.CheckpointID) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return err //nolint:wrapcheck // names the session ID
	}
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
	raw, err := agent.ReadTranscriptFile(transcriptPath)
	if err != nil {
		return fmt.Errorf("read the transcript: %w", err)
	}
	s := &homelessCopyStore{root: root, sessionID: sessionID, agent: agentType}
	if err := s.load(); err != nil {
		return err
	}
	return s.update(ctx, raw, cpID, redact.ConfigFingerprint(), time.Now().UTC())
}

// homelessCopyStore is one session's copies, opened under the lock.
type homelessCopyStore struct {
	root      *os.Root
	sessionID string
	agent     types.AgentType
	meta      homelessCopyMeta
}

func (s *homelessCopyStore) metaName() string { return s.sessionID + "/" + homelessCopyMetaName }

func (s *homelessCopyStore) load() error {
	s.meta = homelessCopyMeta{Schema: homelessCopySchema, EntireSessionID: s.sessionID}
	data, err := osroot.ReadFileNoFollow(s.root, s.metaName())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", homelessCopyMetaName, err)
	}
	if err := json.Unmarshal(data, &s.meta); err != nil {
		return fmt.Errorf("read %s: %w", homelessCopyMetaName, err)
	}
	if s.meta.Schema != homelessCopySchema {
		return fmt.Errorf("%s has schema %d; want %d", homelessCopyMetaName, s.meta.Schema, homelessCopySchema)
	}
	return nil
}

// update brings the copy up to date with raw, the whole transcript.
func (s *homelessCopyStore) update(ctx context.Context, raw []byte, cpID id.CheckpointID, fingerprint string, now time.Time) error {
	// Copy whole lines only: the agent may be writing the last one. A
	// transcript with no newline at all is one document, copied whole.
	upTo := bytes.LastIndexByte(raw, '\n') + 1
	if upTo == 0 {
		upTo = len(raw)
	}
	raw = raw[:upTo]
	if len(raw) == 0 {
		return errors.New("empty transcript")
	}
	cur := s.current(raw, fingerprint)
	var from int64
	var prior []byte
	if cur != nil {
		from = cur.TranscriptBytes
		data, err := osroot.ReadFileNoFollow(s.root, s.sessionID+"/"+cur.File)
		if err != nil || int64(len(data)) < cur.CopyBytes {
			return fmt.Errorf("read the current copy %s: %w", cur.File, errors.Join(err, errors.New("shorter than recorded")))
		}
		prior = data[:cur.CopyBytes]
	}
	var added []byte
	if from < int64(len(raw)) {
		// Sanitize, then drop images (redaction cannot see into them), then
		// redact. No prefix cache: it would live in some repository's .git.
		content := imageextract.DropImages(cpkg.SanitizeTranscriptForAgentType(s.agent, raw[from:]))
		redacted, err := redactSessionJSONLBytes(ctx, content)
		if err != nil {
			return fmt.Errorf("redact the transcript: %w", err)
		}
		added = redacted.Bytes()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("copy interrupted: %w", err)
	}
	if err := osroot.MkdirAllNoSymlink(s.root, s.sessionID, 0o700); err != nil {
		return fmt.Errorf("create the session's copy directory: %w", err)
	}
	if cur == nil {
		if len(added) == 0 {
			return errors.New("empty transcript")
		}
		n := len(s.meta.Revisions) + 1
		s.meta.Revisions = append(s.meta.Revisions, homelessCopyRevision{
			LogRevision: n, File: strconv.Itoa(n) + ".jsonl",
			RedactionRuleSet: homelessCopyRuleSet, RedactionFingerprint: fingerprint, CreatedAt: now,
		})
		cur = &s.meta.Revisions[len(s.meta.Revisions)-1]
	}
	if len(added) > 0 {
		data := append(slices.Clip(prior), added...)
		if err := jsonutil.WriteFileAtomicIn(s.root, s.sessionID+"/"+cur.File, data, 0o600); err != nil {
			return fmt.Errorf("write the copy: %w", err)
		}
		cur.CopyBytes = int64(len(data))
	}
	cur.TranscriptLines = [2]int{0, cur.TranscriptLines[1] + bytes.Count(raw[from:], []byte("\n"))}
	cur.TranscriptBytes = int64(len(raw))
	cur.TranscriptPrefixSHA256 = sha256Hex(raw)
	cur.UpdatedAt = now
	cur.CheckpointIDs = appendUnique(cur.CheckpointIDs, cpID.String())
	s.meta.Agent = s.agent
	s.meta.CheckpointIDs = appendUnique(s.meta.CheckpointIDs, cpID.String())
	if err := homelessCopyBeforeMeta(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.meta, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", homelessCopyMetaName, err)
	}
	return jsonutil.WriteFileAtomicIn(s.root, s.metaName(), data, 0o600) //nolint:wrapcheck // names the file
}

// current returns the revision raw extends, or nil when a new one must start:
// none yet, the rules changed, or the copied part of the transcript was
// rewritten.
func (s *homelessCopyStore) current(raw []byte, fingerprint string) *homelessCopyRevision {
	if len(s.meta.Revisions) == 0 {
		return nil
	}
	cur := &s.meta.Revisions[len(s.meta.Revisions)-1]
	if cur.RedactionFingerprint != fingerprint || cur.TranscriptBytes > int64(len(raw)) {
		return nil
	}
	if sha256Hex(raw[:cur.TranscriptBytes]) != cur.TranscriptPrefixSHA256 {
		return nil
	}
	return cur
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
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
