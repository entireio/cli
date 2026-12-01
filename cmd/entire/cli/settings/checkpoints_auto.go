package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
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

type checkpointBackendDecision struct {
	Primary string `json:"primary"`
}

// autoBackendCache memoizes the auto answer per git common directory for the
// process lifetime: LoadCheckpointsConfig runs several times per hook, and the
// undecided answer costs a git subprocess. RecordCheckpointBackendDecision
// replaces an entry, so a decision made mid-process is seen at once.
var (
	autoBackendMu    sync.Mutex
	autoBackendCache = map[string]autoBackendAnswer{}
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
}

// autoCheckpointBackend is the backend for a repository with no backend
// setting anywhere: the recorded decision, else the legacy git-branch when
// this clone already has the v1 branch (locally or as a remote-tracking ref),
// else git-refs, undecided. Local refs only, never the network; the write-time
// decision records the same answer (see strategy.EnsureCheckpointBackendDecided).
func autoCheckpointBackend(ctx context.Context, worktreeRoot string) (autoBackendAnswer, error) {
	commonDir, err := gitdir.CommonDirForWorktree(ctx, worktreeRoot)
	if err != nil {
		return autoBackendAnswer{}, err //nolint:wrapcheck // gitdir names the failure
	}
	autoBackendMu.Lock()
	cached, ok := autoBackendCache[commonDir]
	autoBackendMu.Unlock()
	if ok {
		return cached, nil
	}

	answer := autoBackendAnswer{primary: autoBackendGitRefs, source: CheckpointsSourceAutoUndecided}
	if recorded := readCheckpointBackendDecision(ctx, commonDir); recorded != "" {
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

// RecordedCheckpointBackend is recordedCheckpointBackend for callers outside
// settings.
func RecordedCheckpointBackend(ctx context.Context, worktreeRoot string) string {
	return recordedCheckpointBackend(ctx, worktreeRoot)
}

// recordedCheckpointBackend is the decision recorded for the clone at
// worktreeRoot, or "" when there is none or it cannot be read. Unlike
// autoCheckpointBackend it never decides.
func recordedCheckpointBackend(ctx context.Context, worktreeRoot string) string {
	if worktreeRoot == "" {
		return ""
	}
	commonDir, err := gitdir.CommonDirForWorktree(ctx, worktreeRoot)
	if err != nil {
		return ""
	}
	autoBackendMu.Lock()
	cached, ok := autoBackendCache[commonDir]
	autoBackendMu.Unlock()
	if ok && cached.source == CheckpointsSourceAuto {
		return cached.primary
	}
	return readCheckpointBackendDecision(ctx, commonDir)
}

// RecordCheckpointBackendDecision records the auto decision for the clone at
// worktreeRoot, so later hooks reuse it and it never changes on its own.
func RecordCheckpointBackendDecision(ctx context.Context, worktreeRoot string, useV1Branch bool) error {
	primary := autoBackendGitRefs
	if useV1Branch {
		primary = autoBackendGitBranch
	}
	commonDir, err := gitdir.CommonDirForWorktree(ctx, worktreeRoot)
	if err != nil {
		return fmt.Errorf("resolve git common dir: %w", err)
	}
	root, err := gitdir.OpenAt(commonDir)
	if err != nil {
		return fmt.Errorf("open git common dir: %w", err)
	}
	data, err := json.Marshal(checkpointBackendDecision{Primary: primary})
	if err != nil {
		return fmt.Errorf("encode checkpoint backend decision: %w", err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, checkpointBackendDecisionFile, data, 0o600); err != nil {
		return fmt.Errorf("write checkpoint backend decision: %w", err)
	}
	autoBackendMu.Lock()
	autoBackendCache[commonDir] = autoBackendAnswer{primary: primary, source: CheckpointsSourceAuto}
	autoBackendMu.Unlock()
	return nil
}

// localV1RefTimeout bounds the local ref lookup; it reads no network.
const localV1RefTimeout = 5 * time.Second

// LocalV1BranchExists reports whether the clone at worktreeRoot has the legacy
// checkpoints branch, as a local branch or a remote-tracking ref of any
// remote.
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

// settingsFilesAbsent reports whether neither settings file exists. A
// repository with a settings file but no checkpoints block was set up by an
// older CLI whose default was the legacy branch, and keeps it unless this
// clone already recorded a decision.
func settingsFilesAbsent(base, local string) bool {
	for _, p := range []string{base, local} {
		if _, err := readConfined(p); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}
