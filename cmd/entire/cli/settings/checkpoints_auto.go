package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// CheckpointsSource names where the checkpoint backend in effect came from,
// highest precedence first. `entire status` shows it.
type CheckpointsSource string

const (
	// CheckpointsSourceEnv is ENTIRE_CHECKPOINTS_PRIMARY.
	CheckpointsSourceEnv CheckpointsSource = "env"
	// CheckpointsSourceLocal is a checkpoints block in .entire/settings.local.json.
	CheckpointsSourceLocal CheckpointsSource = "local"
	// CheckpointsSourceProject is a checkpoints block in .entire/settings.json.
	CheckpointsSourceProject CheckpointsSource = "project"
	// CheckpointsSourceUser is `preferences.checkpoints` in the user settings
	// file (`entire enable --global --checkpoint-backend`).
	CheckpointsSourceUser CheckpointsSource = "user"
	// CheckpointsSourceAuto is the per-repository decision recorded in the git
	// common directory the first time Entire prepared to write a checkpoint.
	CheckpointsSourceAuto CheckpointsSource = "auto"
	// CheckpointsSourceAutoV1Branch is the legacy branch found among this
	// clone's refs, not yet recorded.
	CheckpointsSourceAutoV1Branch CheckpointsSource = "auto-v1-branch"
	// CheckpointsSourceAutoUndecided is git-refs because this clone has no
	// legacy branch, not yet recorded.
	CheckpointsSourceAutoUndecided CheckpointsSource = "auto-undecided"
	// CheckpointsSourceAutoUnresolved is git-refs because the legacy-branch
	// lookup failed. Nothing is recorded, so the next write decides again, and
	// the v1 branch is never created on a guess.
	CheckpointsSourceAutoUnresolved CheckpointsSource = "auto-unresolved"
	// CheckpointsSourceClaudeCloud is git-branch in place of a git-refs block
	// in settings.json or settings.local.json, for a process in a Claude Code
	// cloud session: that environment's GitHub proxy rejects pushes to
	// refs/entire/*. It is never recorded or written to a file.
	CheckpointsSourceClaudeCloud CheckpointsSource = "claude-cloud"
	// CheckpointsSourceDefault is the legacy git-branch fallback: a repository
	// with its own settings file and no checkpoints block, or no repository.
	CheckpointsSourceDefault CheckpointsSource = "default"
)

// Backend type names, spelled here because settings cannot import the
// checkpoint registry that owns them (checkpoint.BackendTypeGitBranch/Refs).
const (
	autoBackendGitBranch = "git-branch"
	autoBackendGitRefs   = "git-refs"
)

// checkpointBackendDecisionFile is the per-clone auto decision, in the git
// common directory so every worktree shares it.
const checkpointBackendDecisionFile = "entire-checkpoint-backend.json"

// checkpointBackendDecisionLock serializes first-use claims across processes.
const checkpointBackendDecisionLock = "entire-checkpoint-backend.lock"

type checkpointBackendDecision struct {
	Primary string `json:"primary"`
}

// autoBackendCache memoizes the auto answer per git common directory for the
// process lifetime: LoadCheckpointsConfig runs several times per hook (and on
// every checkpoint ID mint), and the undecided answer costs a git subprocess.
// commonDirCache and recordedCache do the same for the common-dir lookup (a
// git subprocess) and the recorded decision file ("" = none recorded).
// Recording a decision replaces the entries, so it is seen at once.
var (
	autoBackendMu    sync.Mutex
	autoBackendCache = map[string]autoBackendAnswer{}
	commonDirCache   = map[string]string{}
	recordedCache    = map[string]string{}
)

type autoBackendAnswer struct {
	primary string
	source  CheckpointsSource
}

// ClearCheckpointBackendCache drops the memoized auto answers. Tests that
// change a repository's refs or decision file within one process call it.
func ClearCheckpointBackendCache() {
	autoBackendMu.Lock()
	defer autoBackendMu.Unlock()
	clear(autoBackendCache)
	clear(commonDirCache)
	clear(recordedCache)
}

// cachedCommonDir is gitdir.CommonDirForWorktree memoized per worktree root.
// gitdir.CommonDir caches by cwd only, and these lookups are keyed by the
// settings file's worktree.
func cachedCommonDir(ctx context.Context, worktreeRoot string) (string, error) {
	autoBackendMu.Lock()
	dir, ok := commonDirCache[worktreeRoot]
	autoBackendMu.Unlock()
	if ok {
		return dir, nil
	}
	dir, err := gitdir.CommonDirForWorktree(ctx, worktreeRoot)
	if err != nil {
		return "", err //nolint:wrapcheck // gitdir names the failure
	}
	autoBackendMu.Lock()
	commonDirCache[worktreeRoot] = dir
	autoBackendMu.Unlock()
	return dir, nil
}

// cachedRecordedDecision is readCheckpointBackendDecision memoized per common
// dir, including "none recorded".
func cachedRecordedDecision(ctx context.Context, commonDir string) string {
	autoBackendMu.Lock()
	recorded, ok := recordedCache[commonDir]
	autoBackendMu.Unlock()
	if ok {
		return recorded
	}
	recorded = readCheckpointBackendDecision(ctx, commonDir)
	autoBackendMu.Lock()
	recordedCache[commonDir] = recorded
	autoBackendMu.Unlock()
	return recorded
}

// autoCheckpointBackend is the backend for a repository with no backend
// setting anywhere: the recorded decision, else the legacy git-branch when
// this clone already has the v1 branch (locally or as a remote-tracking ref),
// else git-refs, undecided. Local refs only, never the network; the write-time
// decision records the same answer (see strategy.EnsureCheckpointBackendDecided).
//
// Only refs already fetched count: a fresh clone that has not fetched
// entire/checkpoints/v1 yet is decided (and recorded) as git-refs. That is
// intended: the decision never touches the network, and a team on the legacy
// branch pins it with a checkpoints block in .entire/settings.json.
func autoCheckpointBackend(ctx context.Context, worktreeRoot string) (autoBackendAnswer, error) {
	commonDir, err := cachedCommonDir(ctx, worktreeRoot)
	if err != nil {
		return autoBackendAnswer{}, err
	}
	autoBackendMu.Lock()
	cached, ok := autoBackendCache[commonDir]
	autoBackendMu.Unlock()
	if ok {
		return cached, nil
	}

	answer := autoBackendAnswer{primary: autoBackendGitRefs, source: CheckpointsSourceAutoUndecided}
	if recorded := cachedRecordedDecision(ctx, commonDir); recorded != "" {
		answer = autoBackendAnswer{primary: recorded, source: CheckpointsSourceAuto}
	} else if hasV1, refErr := LocalV1BranchExists(ctx, worktreeRoot); refErr != nil {
		return autoBackendAnswer{}, refErr
	} else if hasV1 {
		answer = autoBackendAnswer{primary: autoBackendGitBranch, source: CheckpointsSourceAutoV1Branch}
	}

	autoBackendMu.Lock()
	autoBackendCache[commonDir] = answer
	autoBackendMu.Unlock()
	return answer, nil
}

// readCheckpointBackendDecision returns the recorded backend, or "" when there
// is none or it is unreadable (fail-soft: the next write decides again).
func readCheckpointBackendDecision(ctx context.Context, commonDir string) string {
	root, err := gitdir.OpenAt(commonDir)
	if err != nil {
		return ""
	}
	data, err := osroot.ReadFileNoFollow(root, checkpointBackendDecisionFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logging.Debug(ctx, "checkpoint backend decision unreadable; deciding again",
				slog.String("error", err.Error()))
		}
		return ""
	}
	var decision checkpointBackendDecision
	if err := json.Unmarshal(data, &decision); err != nil {
		return ""
	}
	switch decision.Primary {
	case autoBackendGitBranch, autoBackendGitRefs:
		return decision.Primary
	default:
		return ""
	}
}

// RecordedCheckpointBackend is the decision recorded for the clone at
// worktreeRoot, or "" when there is none or it cannot be read. Unlike
// autoCheckpointBackend it never decides.
func RecordedCheckpointBackend(ctx context.Context, worktreeRoot string) string {
	if worktreeRoot == "" {
		return ""
	}
	commonDir, err := cachedCommonDir(ctx, worktreeRoot)
	if err != nil {
		return ""
	}
	return cachedRecordedDecision(ctx, commonDir)
}

// RecordCheckpointBackendDecision records the decision for the clone at
// worktreeRoot, replacing any earlier one. It is for an explicit choice (a
// user preference); an automatic first-use decision goes through
// ClaimCheckpointBackendDecision so concurrent first callers agree.
func RecordCheckpointBackendDecision(ctx context.Context, worktreeRoot string, useV1Branch bool) error {
	primary := backendDecisionPrimary(useV1Branch)
	commonDir, root, data, err := openBackendDecision(ctx, worktreeRoot, primary)
	if err != nil {
		return err
	}
	if err := jsonutil.WriteFileAtomicIn(root, checkpointBackendDecisionFile, data, 0o600); err != nil {
		return fmt.Errorf("write checkpoint backend decision: %w", err)
	}
	cacheBackendDecision(commonDir, primary)
	return nil
}

// ClaimCheckpointBackendDecision records the automatic decision for the clone
// at worktreeRoot only if none is recorded yet, and returns the recorded
// backend. Concurrent first-use callers (an import and a hook, say) may probe
// the refs at different moments and reach different answers; the first one
// recorded wins and every caller adopts it, so no process keeps writing to a
// backend the clone no longer uses. Claims are serialized with a lock file in
// the common dir; an unreadable existing record is replaced.
func ClaimCheckpointBackendDecision(ctx context.Context, worktreeRoot string, useV1Branch bool) (string, error) {
	primary := backendDecisionPrimary(useV1Branch)
	commonDir, root, data, err := openBackendDecision(ctx, worktreeRoot, primary)
	if err != nil {
		return "", err
	}
	release, err := flock.AcquireIn(root, checkpointBackendDecisionLock)
	if err != nil {
		return "", fmt.Errorf("lock checkpoint backend decision: %w", err)
	}
	defer release()
	if winner := readCheckpointBackendDecision(ctx, commonDir); winner != "" {
		primary = winner
	} else if err := jsonutil.WriteFileAtomicIn(root, checkpointBackendDecisionFile, data, 0o600); err != nil {
		return "", fmt.Errorf("write checkpoint backend decision: %w", err)
	}
	cacheBackendDecision(commonDir, primary)
	return primary, nil
}

func backendDecisionPrimary(useV1Branch bool) string {
	if useV1Branch {
		return autoBackendGitBranch
	}
	return autoBackendGitRefs
}

func openBackendDecision(ctx context.Context, worktreeRoot, primary string) (string, *os.Root, []byte, error) {
	commonDir, err := cachedCommonDir(ctx, worktreeRoot)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve git common dir: %w", err)
	}
	root, err := gitdir.OpenAt(commonDir)
	if err != nil {
		return "", nil, nil, fmt.Errorf("open git common dir: %w", err)
	}
	data, err := json.Marshal(checkpointBackendDecision{Primary: primary})
	if err != nil {
		return "", nil, nil, fmt.Errorf("encode checkpoint backend decision: %w", err)
	}
	return commonDir, root, data, nil
}

func cacheBackendDecision(commonDir, primary string) {
	autoBackendMu.Lock()
	autoBackendCache[commonDir] = autoBackendAnswer{primary: primary, source: CheckpointsSourceAuto}
	recordedCache[commonDir] = primary
	autoBackendMu.Unlock()
}

// localV1RefTimeout bounds the local ref lookup; it reads no network.
const localV1RefTimeout = 5 * time.Second

// LocalV1BranchExists reports whether the clone at worktreeRoot has the legacy
// checkpoints branch, as a local branch or a remote-tracking ref of any
// remote. It reads only local refs: a shallow or --single-branch clone that
// never fetched the branch answers false, and a team on the legacy branch
// pins it in .entire/settings.json instead.
func LocalV1BranchExists(ctx context.Context, worktreeRoot string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, localV1RefTimeout)
	defer cancel()
	cmd := execx.NonInteractive(ctx, "git", "for-each-ref", "--count=1", "--format=%(refname)",
		"refs/heads/"+paths.MetadataBranchName, "refs/remotes/*/"+paths.MetadataBranchName)
	cmd.Dir = worktreeRoot
	// Hooks reach this with git's repo selectors exported; cmd.Dir names the
	// repository, so they must not redirect it.
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("list checkpoint branch refs: %w", err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}
