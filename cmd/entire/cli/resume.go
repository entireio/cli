package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/cmd/entire/cli/validation"

	"charm.land/huh/v2"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/spf13/cobra"
)

func newResumeCmd() *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   "resume [branch]",
		Short: "Resume a stopped session (interactive picker, or by branch)",
		Long: `Resume an agent session.

With no argument, opens an interactive picker of stopped sessions across all
worktrees so you don't have to remember which branch you left work on. Picking
a session checks out its branch, restores its checkpoint session log, and asks
whether Entire should start the agent. If the branch is already checked out in
another worktree, you'll be pointed there instead.

With a branch argument, switches to that branch and resumes its session directly:
1. Checks out the specified branch
2. Finds the session ID from commits unique to this branch (not on main)
3. Restores the session log if it doesn't exist locally (an existing local log
   is kept as-is; use --force to overwrite it from the checkpoint)
4. In an interactive terminal, asks whether to start the agent; otherwise prints
   the command to resume the session

If the branch doesn't exist locally but exists on origin, you'll be prompted
to fetch it.

If newer commits without checkpoints exist on the branch (e.g., after merging main
or cherry-picking from elsewhere), this operation will reset your Git status to the
most recent commit with a checkpoint.  You'll be prompted to confirm resuming in this case.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if checkDisabledGuard(cmd.Context(), cmd.OutOrStdout()) {
				return nil
			}

			// Discover external agents so checkpoints from external agents can be resolved.
			external.DiscoverAndRegister(cmd.Context())

			if len(args) == 0 {
				return runResumePicker(cmd.Context(), cmd, force)
			}

			return runResume(cmd.Context(), cmd, args[0], force)
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Resume from older checkpoint without confirmation")

	return cmd
}

func runResume(ctx context.Context, cmd *cobra.Command, branchName string, force bool) error {
	// Restores and looks up agent transcripts from the user's shell, where a
	// home an agent reads from its own settings is invisible to the environment.
	agent.EnableHomeProbes()
	w := cmd.OutOrStdout()
	errW := cmd.ErrOrStderr()

	proceed, err := switchToBranchForResume(ctx, w, errW, branchName, force)
	if err != nil || !proceed {
		return err
	}

	return resumeFromCurrentBranch(ctx, w, errW, branchName, force)
}

// switchToBranchForResume ensures the working tree is on branchName, checking it
// out (or fetching it from origin) as needed. It returns proceed=false with a nil
// error when the user declined to fetch a remote-only branch, so callers should
// stop without treating that as a failure.
func switchToBranchForResume(ctx context.Context, w, errW io.Writer, branchName string, force bool) (bool, error) {
	// Check if we're already on this branch
	currentBranch, err := GetCurrentBranch(ctx)
	if err == nil && currentBranch == branchName {
		return true, nil
	}

	// Check if branch exists locally
	exists, err := BranchExistsLocally(ctx, branchName)
	if err != nil {
		return false, fmt.Errorf("failed to check branch: %w", err)
	}

	if !exists {
		// Branch doesn't exist locally, check if it exists on remote
		remoteExists, err := BranchExistsOnRemote(ctx, branchName)
		if err != nil {
			return false, fmt.Errorf("failed to check remote branch: %w", err)
		}

		if !remoteExists {
			return false, fmt.Errorf("branch '%s' not found locally or on origin", branchName)
		}

		// Ask user if they want to fetch from remote (--force skips the prompt)
		if !force {
			shouldFetch, err := promptFetchFromRemote(branchName)
			if err != nil {
				return false, err
			}
			if !shouldFetch {
				return false, nil
			}
		}

		// Fetch and checkout the remote branch
		fmt.Fprintf(w, "Fetching branch '%s' from origin...\n", branchName)
		if err := FetchAndCheckoutRemoteBranch(ctx, branchName); err != nil {
			return false, printSilentErrorf(errW, errors.New("failed to checkout branch"), "Error: failed to checkout branch: %v\n", err)
		}
		fmt.Fprintf(w, "✓ Switched to branch %s\n", branchName)
		return true, nil
	}

	// Branch exists locally, check for uncommitted changes before checkout
	hasChanges, err := HasUncommittedChanges(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check for uncommitted changes: %w", err)
	}
	if hasChanges {
		return false, errors.New("you have uncommitted changes. Please commit or stash them first")
	}

	// Checkout the branch
	if err := CheckoutBranch(ctx, branchName); err != nil {
		return false, printSilentErrorf(errW, errors.New("failed to checkout branch"), "Error: failed to checkout branch: %v\n", err)
	}
	fmt.Fprintf(w, "✓ Switched to branch %s\n", branchName)
	return true, nil
}

// resumeSessionOnBranch switches to branchName and resumes the specific session
// identified by checkpointID, instead of re-deriving the latest checkpoint on the
// branch. The interactive picker uses this so that selecting one of several
// sessions on the same branch resumes exactly that session.
func resumeSessionOnBranch(ctx context.Context, cmd *cobra.Command, branchName string, checkpointID id.CheckpointID, force bool) error {
	w := cmd.OutOrStdout()
	errW := cmd.ErrOrStderr()

	proceed, err := switchToBranchForResume(ctx, w, errW, branchName, force)
	if err != nil || !proceed {
		return err
	}

	return resumeByCheckpointID(ctx, w, errW, checkpointID, force)
}

// resumeByCheckpointID restores the session(s) recorded in a specific committed
// checkpoint and prints the resume command(s). Unlike resumeFromCurrentBranch it
// does not search branch history — the caller already knows which checkpoint to
// resume, so two sessions on the same branch resume independently.
func resumeByCheckpointID(ctx context.Context, w, errW io.Writer, checkpointID id.CheckpointID, force bool) error {
	sessions, err := restoreByCheckpointID(ctx, w, errW, checkpointID, force)
	if err != nil || len(sessions) == 0 {
		return err
	}
	return continueSessionRestoredSessions(ctx, w, sessions)
}

func restoreByCheckpointID(ctx context.Context, w, errW io.Writer, checkpointID id.CheckpointID, force bool) ([]strategy.RestoredSession, error) {
	if checkpointID.IsEmpty() {
		return nil, errors.New("no checkpoint to resume")
	}

	repo, err := openRepository(ctx)
	if err != nil {
		return nil, fmt.Errorf("not a git repository: %w", err)
	}
	defer repo.Close()

	stores, err := checkpoint.Open(ctx, repo, checkpoint.OpenOptions{BlobFetcher: FetchBlobsByHash, RefFetcher: FetchCheckpointRef, ReadRemotes: strategy.CheckpointReadRemotes(ctx)})
	if err != nil {
		return nil, fmt.Errorf("open checkpoint store: %w", err)
	}
	store := stores.Persistent
	refs := stores.Refs()
	promoteRemoteTrackingPrimary(ctx, repo, refs)

	metadata, err := readCheckpointInfoFromStore(ctx, store, checkpointID)
	if err != nil {
		logging.Debug(ctx, "resume by checkpoint: metadata read failed, checking remote",
			slog.String("checkpoint_id", checkpointID.String()),
			slog.String("error", err.Error()),
		)
		return checkRemoteMetadata(ctx, w, errW, checkpointID, stores.Refs())
	}

	return restoreResumeSessions(ctx, w, errW, metadata, force)
}

func resumeFromCurrentBranch(ctx context.Context, w, errW io.Writer, branchName string, force bool) error {
	sessions, err := restoreFromCurrentBranch(ctx, w, errW, branchName, force)
	if err != nil || len(sessions) == 0 {
		return err
	}
	return continueSessionRestoredSessions(ctx, w, sessions)
}

func continueSessionRestoredSessions(ctx context.Context, w io.Writer, sessions []strategy.RestoredSession) error {
	return continueRestoredSessions(ctx, w, sessions, restoredSessionContinueOptions{
		CanPrompt:     interactive.CanPromptInteractively(),
		PromptSession: promptTrailRestoredSession,
		Launch:        launchTrailRestoredSession,
		Display:       displayRestoredSessions,
	})
}

func restoreFromCurrentBranch(ctx context.Context, w, errW io.Writer, branchName string, force bool) ([]strategy.RestoredSession, error) {
	logCtx := logging.WithComponent(ctx, "resume")

	repo, err := openRepository(ctx)
	if err != nil {
		return nil, fmt.Errorf("not a git repository: %w", err)
	}
	defer repo.Close()

	// Find a commit with an Entire-Checkpoint trailer, looking at branch-only commits
	result, err := findBranchCheckpoints(repo, branchName)
	if err != nil {
		return nil, err
	}
	if len(result.checkpointIDs) == 0 {
		fmt.Fprintf(w, "No Entire checkpoint found on branch '%s'\n", branchName)
		return nil, nil
	}

	logging.Debug(logCtx, "found checkpoint(s) on branch",
		slog.String("branch", branchName),
		slog.Int("checkpoint_count", len(result.checkpointIDs)),
		slog.String("commit", result.commitHash[:7]),
		slog.Bool("newer_commits_exist", result.newerCommitsExist),
	)

	// If there are newer commits without checkpoints, ask for confirmation.
	// Merge commits (e.g., from merging main) don't count as "work" and are skipped silently.
	if result.newerCommitsExist && !force {
		fmt.Fprintf(w, "Found checkpoint in an older commit.\n")
		fmt.Fprintf(w, "There are %d newer commit(s) on this branch without checkpoints.\n", result.newerCommitCount)
		fmt.Fprintf(w, "Checkpoint from: %s %s\n\n", result.commitHash[:7], firstLine(result.commitMessage))

		shouldResume, err := promptResumeFromOlderCheckpoint()
		if err != nil {
			return nil, err
		}
		if !shouldResume {
			fmt.Fprintf(w, "Resume cancelled.\n")
			return nil, nil
		}
	}

	checkpointID := result.checkpointIDs[0]
	var metadata *strategy.CheckpointInfo

	stores, err := checkpoint.Open(ctx, repo, checkpoint.OpenOptions{BlobFetcher: FetchBlobsByHash, RefFetcher: FetchCheckpointRef, ReadRemotes: strategy.CheckpointReadRemotes(ctx)})
	if err != nil {
		return nil, fmt.Errorf("open checkpoint store: %w", err)
	}
	store := stores.Persistent

	refs := stores.Refs()
	promoteRemoteTrackingPrimary(ctx, repo, refs)

	// Multiple checkpoints (squash merge): resolve latest by CreatedAt timestamp.
	if len(result.checkpointIDs) > 1 {
		latestMetadata, found, err := resolveLatestCheckpoint(ctx, store, result.checkpointIDs)
		if err != nil {
			return nil, err
		}
		if !found {
			// No metadata available — nothing to resume from
			logging.Warn(logCtx, "no checkpoint metadata resolved",
				slog.Int("checkpoint_count", len(result.checkpointIDs)),
			)
			fmt.Fprintf(w, "Found %d checkpoints for commit %s but metadata is not available\n",
				len(result.checkpointIDs), result.commitHash[:7])
			return checkRemoteMetadata(ctx, w, errW, result.checkpointIDs[0], stores.Refs())
		}
		olderSkipped := len(result.checkpointIDs) - 1
		fmt.Fprintf(w, "Found %d checkpoints for commit %s, resuming from the latest checkpoint (%d older checkpoint(s) skipped)\n",
			len(result.checkpointIDs), result.commitHash[:7], olderSkipped)
		checkpointID = latestMetadata.CheckpointID
		metadata = latestMetadata
	}

	if metadata == nil {
		storeInfo, storeErr := readCheckpointInfoFromStore(ctx, store, checkpointID)
		if storeErr == nil {
			metadata = storeInfo
		} else {
			logging.Debug(ctx, "checkpoint store metadata read failed",
				slog.String("checkpoint_id", checkpointID.String()),
				slog.String("error", storeErr.Error()),
			)
			logging.Warn(logCtx, "checkpoint metadata read failed, checking remote",
				slog.String("checkpoint_id", checkpointID.String()),
				slog.String("error", storeErr.Error()),
			)
			return checkRemoteMetadata(ctx, w, errW, checkpointID, stores.Refs())
		}
	}

	logging.Debug(logCtx, "checkpoint metadata read successfully",
		slog.String("checkpoint_id", checkpointID.String()),
		slog.String("session_id", metadata.SessionID),
		slog.Int("session_count", metadata.SessionCount),
	)

	return restoreResumeSessions(ctx, w, errW, metadata, force)
}

// resolveLatestCheckpoint reads metadata for each checkpoint ID and returns the
// checkpoint with the latest CreatedAt.
func resolveLatestCheckpoint(ctx context.Context, store checkpointInfoReader, checkpointIDs []id.CheckpointID) (*strategy.CheckpointInfo, bool, error) {
	infoMap := make(map[id.CheckpointID]strategy.CheckpointInfo, len(checkpointIDs))
	for _, cpID := range checkpointIDs {
		metadata, readErr := readCheckpointInfoFromStore(ctx, store, cpID)
		if readErr != nil {
			logging.Debug(ctx, "resolveLatestCheckpoint: checkpoint metadata read failed",
				slog.String("checkpoint_id", cpID.String()),
				slog.String("error", readErr.Error()),
			)
			return nil, false, readErr
		}
		infoMap[cpID] = *metadata
	}
	latest, found := strategy.ResolveLatestCheckpointFromMap(checkpointIDs, infoMap)
	if !found {
		return nil, false, nil
	}
	return &latest, true, nil
}

type checkpointInfoReader interface {
	checkpoint.CheckpointReader
	checkpoint.SessionsMetadataReader
	ReadSessionMetadata(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*checkpoint.Metadata, error)
}

func readCheckpointInfoFromStore(ctx context.Context, store checkpointInfoReader, checkpointID id.CheckpointID) (*strategy.CheckpointInfo, error) {
	summary, err := checkpoint.ReadCheckpoint(ctx, store, checkpointID)
	if err != nil {
		return nil, fmt.Errorf("read checkpoint: %w", err)
	}
	info := &strategy.CheckpointInfo{
		CheckpointID:     checkpointID,
		CheckpointsCount: summary.CheckpointsCount,
		FilesTouched:     summary.FilesTouched,
		SessionCount:     len(summary.Sessions),
	}
	sessions, err := store.ReadSessionsMetadata(ctx, checkpointID)
	if err != nil {
		return nil, fmt.Errorf("read session metadata: %w", err)
	}
	for i, session := range sessions {
		metadata, metaErr := session.Metadata, session.Err
		if metaErr != nil {
			logging.Debug(ctx, "read checkpoint metadata: session metadata read failed",
				slog.String("checkpoint_id", checkpointID.String()),
				slog.Int("session_index", i),
				slog.String("error", metaErr.Error()),
			)
			continue
		}
		info.SessionIDs = append(info.SessionIDs, metadata.SessionID)
		if metadata.SessionID != "" {
			info.SessionID = metadata.SessionID
			info.CreatedAt = metadata.CreatedAt
			info.Agent = metadata.Agent
			info.IsTask = metadata.IsTask
			info.ToolUseID = metadata.ToolUseID
		}
	}
	if info.SessionID == "" {
		return nil, checkpoint.ErrCheckpointNotFound
	}
	return info, nil
}

func readCheckpointInfoFromRef(
	ctx context.Context,
	repo *git.Repository,
	refs checkpoint.PersistentRefs,
	checkpointID id.CheckpointID,
) (*strategy.CheckpointInfo, error) {
	stores, err := checkpoint.Open(ctx, repo, checkpoint.OpenOptions{Refs: &refs, BlobFetcher: FetchBlobsByHash, RefFetcher: FetchCheckpointRef, ReadRemotes: strategy.CheckpointReadRemotes(ctx)})
	if err != nil {
		return nil, fmt.Errorf("open checkpoint store: %w", err)
	}
	return readCheckpointInfoFromStore(ctx, stores.Persistent, checkpointID)
}

// getMetadataTree returns the metadata branch tree and a fresh repo handle.
// See readMetadataTree for the fallback order.
func getMetadataTree(ctx context.Context) (*object.Tree, *git.Repository, error) {
	read, err := readMetadataTree(ctx)
	return read.tree, read.repo, err
}

// metadataTreeRead is what readMetadataTree found. fetchErr is a fetch that
// failed for a reason other than the remote lacking the branch and that no
// later fetch of the same remotes made up for: when it is set, the tree may be
// stale or missing because a remote could not be read. It is set whether or
// not readMetadataTree also returns an error.
type metadataTreeRead struct {
	tree     *object.Tree
	repo     *git.Repository
	fetchErr error
}

// readMetadataTree returns the metadata branch tree and a fresh repo handle.
// After a fetch, go-git's storer cache may be stale (new packfiles on disk
// are invisible to the repo opened before the fetch). To avoid this, each
// attempt opens a fresh repo after the fetch succeeds.
//
// Fallback order: checkpoint_remote (if configured) → read-candidates
// tree-only fetch → local → read-candidates full fetch → read-candidates
// remote-tracking tree. The final remote-tracking tier is load-bearing for
// legacy data on the read-only origin tier: candidate fetches deliberately
// never advance the local primary from a non-elected remote, so origin-only
// metadata is served through its tracking ref here.
func readMetadataTree(ctx context.Context) (metadataTreeRead, error) {
	logCtx := logging.WithComponent(ctx, "resume.getMetadataTree")

	refs := checkpoint.ResolveRefs(ctx)
	// The checkpoint remote and the read candidates are different remotes, so
	// a candidate tier in which every remote was read clears only an earlier
	// candidate failure. A tier that fetched from one candidate while another
	// could not be read does not clear it: the unread remote may hold the
	// checkpoint.
	var checkpointRemoteErr, candidateErr error
	isFailure := func(err error) bool {
		return err != nil && !errors.Is(err, errNoCheckpointRemote) && !errors.Is(err, plumbing.ErrReferenceNotFound)
	}
	noteCandidateFetch := func(unreadable, err error) {
		switch {
		case unreadable != nil:
			candidateErr = unreadable
		case err == nil:
			candidateErr = nil
		case candidateErr == nil && isFailure(err):
			candidateErr = err
		}
	}
	fetchFailure := func() error {
		if checkpointRemoteErr != nil {
			return checkpointRemoteErr
		}
		return candidateErr
	}
	found := func(tree *object.Tree, repo *git.Repository) (metadataTreeRead, error) {
		return metadataTreeRead{tree: tree, repo: repo, fetchErr: fetchFailure()}, nil
	}

	// When checkpoint_remote is configured, try it first — that's where
	// checkpoint data lives. Avoids a wasted fetch from the read candidates
	// (which may not have the metadata branch at all).
	if tierErr := FetchMetadataFromCheckpointRemote(ctx); tierErr == nil {
		if tree, repo := fetchedPrimaryTree(ctx, logCtx, refs.Primary, "checkpoint-remote", "checkpoint remote fetch"); tree != nil {
			return found(tree, repo)
		}
	} else {
		if isFailure(tierErr) {
			checkpointRemoteErr = tierErr
		}
		logging.Debug(logCtx, "checkpoint remote fetch skipped or failed",
			slog.String("error", tierErr.Error()),
		)
	}

	// Tip-only fetch (--depth=1) is cheap and always runs so the local lookup
	// below doesn't return stale data.
	unreadable, tierErr := fetchMetadataFromReadRemotes(ctx, false /* noFilter */)
	noteCandidateFetch(unreadable, tierErr)
	// Every candidate answered without the branch (or there is none to ask), so
	// the full fetch below would only ask the same remotes the same question.
	branchAbsent := errors.Is(tierErr, plumbing.ErrReferenceNotFound)
	if tierErr == nil {
		if tree, repo := fetchedPrimaryTree(ctx, logCtx, refs.Primary, "treeless-fetch", "treeless fetch"); tree != nil {
			return found(tree, repo)
		}
	} else {
		logging.Debug(logCtx, "treeless fetch failed, trying local",
			slog.String("error", tierErr.Error()),
		)
	}

	// Try local (may have been set by a prior fetch or push)
	localRepo, repoErr := openRepository(ctx)
	if repoErr == nil {
		logPrimaryRefHash(logCtx, localRepo, refs.Primary, "local")
		metadataTree, err := strategy.GetMetadataRefTree(localRepo, refs.Primary)
		if err == nil {
			logging.Debug(logCtx, "metadata tree obtained from local branch",
				slog.String("tree_hash", metadataTree.Hash.String()),
			)
			return found(metadataTree, localRepo)
		}
		logging.Debug(logCtx, "local metadata branch not available",
			slog.String("error", err.Error()),
		)
		_ = localRepo.Close()
	}

	// Fallback: full fetch from the read candidates
	if !branchAbsent {
		unreadable, tierErr = fetchMetadataFromReadRemotes(ctx, true /* noFilter */)
		noteCandidateFetch(unreadable, tierErr)
		if tierErr == nil {
			if tree, repo := fetchedPrimaryTree(ctx, logCtx, refs.Primary, "full-fetch", "full fetch"); tree != nil {
				return found(tree, repo)
			}
		} else {
			logging.Debug(logCtx, "full fetch failed",
				slog.String("error", tierErr.Error()),
			)
		}
	}

	// Try the remote-tracking tree directly (the read candidates' tracking
	// refs for Primary, first hit wins — pure read, both tiers legal). This
	// tier must not be dropped: it is the only way origin-only legacy
	// metadata is served, since candidate fetches never advance the local
	// primary from the read-only origin tier.
	remoteRepo, repoErr := openRepository(ctx)
	if repoErr != nil {
		return metadataTreeRead{fetchErr: fetchFailure()}, fmt.Errorf("failed to open repository: %w", repoErr)
	}
	logPrimaryRefHash(logCtx, remoteRepo, refs.Primary, "remote-tracking")
	remoteTree, remoteErr := strategy.GetRemotePrimaryTree(ctx, remoteRepo)
	if remoteErr == nil {
		logging.Debug(logCtx, "metadata tree obtained from remote-tracking branch")
		return found(remoteTree, remoteRepo)
	}
	logging.Debug(logCtx, "remote metadata tree also not available",
		slog.String("error", remoteErr.Error()),
	)
	_ = remoteRepo.Close()

	return metadataTreeRead{fetchErr: fetchFailure()}, fmt.Errorf("metadata branch not available: %w", remoteErr)
}

// fetchedPrimaryTree reads the primary metadata tree from a freshly opened
// repo after a fetch tier succeeded; a repo opened before the fetch may not
// see its new packfiles. It returns a nil tree when the read fails.
func fetchedPrimaryTree(ctx, logCtx context.Context, primary plumbing.ReferenceName, source, tier string) (*object.Tree, *git.Repository) {
	freshRepo, err := openRepository(ctx)
	if err != nil {
		return nil, nil
	}
	logPrimaryRefHash(logCtx, freshRepo, primary, source)
	tree, err := strategy.GetMetadataRefTree(freshRepo, primary)
	if err != nil {
		logging.Debug(logCtx, tier+" succeeded but tree read failed",
			slog.String("error", err.Error()),
		)
		_ = freshRepo.Close()
		return nil, nil
	}
	logging.Debug(logCtx, "metadata tree obtained via "+tier,
		slog.String("tree_hash", tree.Hash.String()),
	)
	return tree, freshRepo
}

func logPrimaryRefHash(logCtx context.Context, repo *git.Repository, primary plumbing.ReferenceName, source string) {
	ref, err := repo.Reference(primary, true)
	if err != nil {
		logging.Debug(logCtx, "primary metadata ref not found",
			slog.String("source", source),
			slog.String("error", err.Error()),
		)
		return
	}
	logging.Debug(logCtx, "primary metadata ref resolved",
		slog.String("source", source),
		slog.String("ref_hash", ref.Hash().String()),
	)
}

// branchCheckpointsResult contains the result of searching for checkpoints on a branch.
type branchCheckpointsResult struct {
	checkpointIDs     []id.CheckpointID
	commitHash        string
	commitMessage     string
	newerCommitsExist bool // true if there are branch-only commits (not merge commits) without checkpoints
	newerCommitCount  int  // count of branch-only commits without checkpoints
}

// findBranchCheckpoints finds the most recent commit with an Entire-Checkpoint trailer
// among commits that are unique to this branch (not reachable from the default branch).
// This handles the case where main has been merged into the feature branch.
func findBranchCheckpoints(repo *git.Repository, branchName string) (*branchCheckpointsResult, error) {
	// Get HEAD commit
	head, err := repo.Head()
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD: %w", err)
	}

	headCommit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD commit: %w", err)
	}

	return findBranchCheckpointsFromCommit(repo, branchName, headCommit), nil
}

func findBranchCheckpointsForBranchRef(repo *git.Repository, branchName string) (*branchCheckpointsResult, error) {
	commit, err := branchCommit(repo, branchName)
	if err != nil {
		return nil, err
	}
	return findBranchCheckpointsFromCommit(repo, branchName, commit), nil
}

func branchCommit(repo *git.Repository, branchName string) (*object.Commit, error) {
	for _, refName := range []plumbing.ReferenceName{
		plumbing.NewBranchReferenceName(branchName),
		plumbing.NewRemoteReferenceName("origin", branchName),
	} {
		ref, err := repo.Reference(refName, true)
		if err != nil {
			continue
		}
		commit, commitErr := repo.CommitObject(ref.Hash())
		if commitErr != nil {
			return nil, fmt.Errorf("failed to get branch commit for %s: %w", refName, commitErr)
		}
		return commit, nil
	}
	// Neither ref existing means the branch was never fetched here, not that
	// origin lacks it: this lookup does not ask the remote. trail resume offers
	// to fetch it next.
	return nil, fmt.Errorf("branch '%s' has not been fetched yet", branchName)
}

func findBranchCheckpointsFromCommit(repo *git.Repository, branchName string, startCommit *object.Commit) *branchCheckpointsResult {
	result := &branchCheckpointsResult{}

	// First, check if the branch tip itself has a checkpoint (most common case).
	if cpIDs := trailers.ParseAllCheckpoints(startCommit.Message); len(cpIDs) > 0 {
		result.checkpointIDs = cpIDs
		result.commitHash = startCommit.Hash.String()
		result.commitMessage = startCommit.Message
		result.newerCommitsExist = false
		return result
	}

	// The branch tip doesn't have a checkpoint - find branch-only commits.
	// Get the default branch name
	defaultBranch := getDefaultBranchFromRemote(repo)
	if defaultBranch == "" {
		// Fallback: try common names
		for _, name := range []string{defaultBaseBranch, masterBaseBranch} {
			if _, err := repo.Reference(plumbing.NewBranchReferenceName(name), true); err == nil {
				defaultBranch = name
				break
			}
		}
	}

	// If we can't find a default branch, or we're on it, just walk all commits
	if defaultBranch == "" || defaultBranch == branchName {
		return findCheckpointInHistory(startCommit, nil)
	}

	// Get the default branch reference
	defaultRef, err := repo.Reference(plumbing.NewBranchReferenceName(defaultBranch), true)
	if err != nil {
		// Default branch doesn't exist locally, fall back to walking all commits
		return findCheckpointInHistory(startCommit, nil)
	}

	defaultCommit, err := repo.CommitObject(defaultRef.Hash())
	if err != nil {
		// Can't get default commit, fall back to walking all commits
		return findCheckpointInHistory(startCommit, nil)
	}

	// Find merge base
	mergeBase, err := startCommit.MergeBase(defaultCommit)
	if err != nil || len(mergeBase) == 0 {
		// No common ancestor, fall back to walking all commits
		return findCheckpointInHistory(startCommit, nil)
	}

	// Walk from HEAD to merge base, looking for checkpoint
	return findCheckpointInHistory(startCommit, &mergeBase[0].Hash)
}

// findCheckpointInHistory walks commit history from start looking for a checkpoint trailer.
// If stopAt is provided, stops when reaching that commit (exclusive).
// Returns the first checkpoint found and info about commits between HEAD and the checkpoint.
// It distinguishes between merge commits (bringing in other branches) and regular commits
// (actual branch work) to avoid false warnings after merging main.
func findCheckpointInHistory(start *object.Commit, stopAt *plumbing.Hash) *branchCheckpointsResult {
	result := &branchCheckpointsResult{}
	branchWorkCommits := 0 // Regular commits without checkpoints (actual work)
	const maxCommits = 100 // Limit search depth
	totalChecked := 0

	current := start
	for current != nil && totalChecked < maxCommits {
		// Stop if we've reached the boundary
		if stopAt != nil && current.Hash.Equal(*stopAt) {
			break
		}

		// Check for checkpoint trailer
		if cpIDs := trailers.ParseAllCheckpoints(current.Message); len(cpIDs) > 0 {
			result.checkpointIDs = cpIDs
			result.commitHash = current.Hash.String()
			result.commitMessage = current.Message
			// Only warn about branch work commits, not merge commits
			result.newerCommitsExist = branchWorkCommits > 0
			result.newerCommitCount = branchWorkCommits
			return result
		}

		// Only count regular commits (not merge commits) as "branch work"
		if current.NumParents() <= 1 {
			branchWorkCommits++
		}

		totalChecked++

		// Move to parent (first parent for merge commits - follows the main line)
		if current.NumParents() == 0 {
			break
		}
		parent, err := current.Parent(0)
		if err != nil {
			// Can't get parent, treat as end of history
			break
		}
		current = parent
	}

	// No checkpoint found
	return result
}

// promptResumeFromOlderCheckpoint asks the user if they want to resume from an older checkpoint.
func promptResumeFromOlderCheckpoint() (bool, error) {
	var confirmed bool

	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title("Resume from this older checkpoint?").
				Value(&confirmed),
		),
	)

	if err := form.Run(); err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get confirmation: %w", err)
	}

	return confirmed, nil
}

// checkRemoteMetadata checks if checkpoint metadata exists on a remote and
// fetches it if available.
func checkRemoteMetadata(
	ctx context.Context,
	w, errW io.Writer,
	checkpointID id.CheckpointID,
	refs checkpoint.PersistentRefs,
) ([]strategy.RestoredSession, error) {
	logCtx := logging.WithComponent(ctx, "resume.checkRemoteMetadata")

	// Open a fresh repo to avoid stale packfile index issues
	repo, repoErr := openRepository(ctx)
	if repoErr != nil {
		logging.Warn(logCtx, "failed to open repository for remote check",
			slog.String("error", repoErr.Error()),
		)
		fmt.Fprintf(errW, "Checkpoint '%s' found in commit but session metadata not available\n", checkpointID)
		return nil, nil
	}
	defer repo.Close()

	// Resolve checkpoint remote URL once; reuse for both fetch and error message.
	hasCheckpointRemote := remote.Configured(ctx)

	// Try checkpoint_remote first if configured and resolved (that's where checkpoints are stored)
	var checkpointURL string
	var resolveErr error
	if hasCheckpointRemote {
		// The elected remote joins FetchURL's ownership vote (see
		// strategy.LeadCheckpointReadRemote); guarded by hasCheckpointRemote.
		checkpointURL, resolveErr = remote.FetchURL(ctx, remote.FetchURLOptions{LeadReadRemote: strategy.LeadCheckpointReadRemote(ctx)})
		if resolveErr == nil {
			if fetchErr := strategy.FetchMetadataBranch(ctx, checkpointURL); fetchErr == nil {
				freshRepo, freshErr := openRepository(ctx)
				if freshErr != nil {
					logging.Debug(logCtx, "checkpoint remote: open repository failed after fetch",
						slog.String("error", freshErr.Error()),
					)
				} else {
					defer freshRepo.Close()
					metadata, err := readCheckpointInfoFromRef(ctx, freshRepo, refs, checkpointID)
					if err != nil {
						logging.Debug(logCtx, "checkpoint remote: fetch succeeded but checkpoint metadata read failed",
							slog.String("checkpoint_id", checkpointID.String()),
							slog.String("error", err.Error()),
						)
					} else {
						return restoreResumeSessions(ctx, w, errW, metadata, false)
					}
				}
			} else {
				logging.Debug(logCtx, "checkpoint remote fetch failed",
					slog.String("error", fetchErr.Error()),
				)
			}
		}
	}

	// Fall back to the local/tracking-ref state: promotion is confined to the
	// elected remote's tracking ref, while the store read underneath consults
	// the full read-candidate chain.
	promoteRemoteTrackingPrimary(ctx, repo, refs)
	metadata, metadataErr := readCheckpointInfoFromRef(ctx, repo, refs, checkpointID)
	if metadataErr == nil {
		return restoreResumeSessions(ctx, w, errW, metadata, false)
	}
	logging.Debug(logCtx, "remote-tracking metadata read failed",
		slog.String("checkpoint_id", checkpointID.String()),
		slog.String("error", metadataErr.Error()),
	)

	if fetchErr := FetchMetadataBranch(ctx); fetchErr == nil {
		freshRepo, freshErr := openRepository(ctx)
		if freshErr != nil {
			logging.Debug(logCtx, "metadata branch fetch succeeded but repository reopen failed",
				slog.String("error", freshErr.Error()),
			)
		} else {
			defer freshRepo.Close()
			metadata, err := readCheckpointInfoFromRef(ctx, freshRepo, refs, checkpointID)
			if err != nil {
				logging.Debug(logCtx, "metadata branch fetch succeeded but checkpoint metadata read failed",
					slog.String("checkpoint_id", checkpointID.String()),
					slog.String("error", err.Error()),
				)
			} else {
				return restoreResumeSessions(ctx, w, errW, metadata, false)
			}
		}
	} else {
		logging.Debug(logCtx, "metadata branch fetch failed",
			slog.String("error", fetchErr.Error()),
		)
	}
	// Nothing worked — print helpful error message
	if hasCheckpointRemote {
		if resolveErr != nil {
			fmt.Fprintf(errW, "Checkpoint '%s' found in commit but the checkpoint remote URL could not be resolved: %s\n", checkpointID, resolveErr)
		} else {
			fmt.Fprintf(errW, "Checkpoint '%s' found in commit but its metadata could not be fetched from the checkpoint remote.\n", checkpointID)
		}
		fmt.Fprintf(errW, "Ensure you have access to the checkpoint remote configured in .entire/settings.json.\n")
	} else {
		// Name where this checkpoint actually lives: a git-refs checkpoint is
		// its own ref, and the v1 branch existing says nothing about it.
		storage := checkpointStorageRefs(ctx, checkpointID)
		fmt.Fprintf(errW, "Checkpoint '%s' found in commit but its metadata is not in the local or remote %s.\n", checkpointID, describeCheckpointStorage(storage, "or"))
		fmt.Fprintf(errW, "This can happen if the checkpoint metadata was not pushed.\n")
		// The pasteable hint names the first read candidate — the elected
		// sync remote, or the fail-open origin when the election errored
		// (then origin is also the only place left to fetch from). A
		// remoteless repo has nothing to fetch from, so no hint is printed.
		if candidates := strategy.CheckpointReadRemotes(ctx); len(candidates) > 0 {
			fmt.Fprintf(errW, "Try:\n")
			for _, ref := range storage {
				fmt.Fprintf(errW, "  git fetch %s %s:%s\n", candidates[0], ref, ref)
			}
		}
	}
	return nil, nil
}

// promoteRemoteTrackingPrimary advances the local primary ref to match the
// ELECTED checkpoint sync remote's remote-tracking ref. Without this, callers
// reading checkpoint metadata via the local ref miss checkpoints already
// fetched into refs/remotes/<elected>/...: the committed-checkpoint store only
// falls back to tracking refs when the local ref is *missing*, not when it's
// behind.
//
// Confined to the elected remote — resolved explicitly, never the read chain's
// first entry (which can be the fail-open origin): the promotion feeds
// SafelyAdvanceLocalRef, which on divergence replays local commits onto the
// given tip, so a stale legacy-tier origin driving it is the #1374-class
// hazard. Legacy origin data stays readable through the candidate-aware
// tracking-ref readers without promotion. No-op when the election fails,
// elects nothing, or Primary isn't in Push (no remote-tracking ref exists).
func promoteRemoteTrackingPrimary(ctx context.Context, repo *git.Repository, refs checkpoint.PersistentRefs) {
	if !refs.PrimaryFetchableFromRemote() {
		return
	}
	elected, err := strategy.ResolveCheckpointSyncRemote(ctx)
	if err != nil || elected.Name == "" {
		return
	}
	remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName(elected.Name, refs.Primary.Short()), true)
	if err != nil {
		return
	}

	if err := strategy.SafelyAdvanceLocalRef(ctx, repo, refs.Primary, remoteRef.Hash()); err != nil {
		logging.Debug(ctx, "failed to promote remote-tracking primary ref",
			slog.String("error", err.Error()),
		)
	}
}

func restoreResumeSessions(ctx context.Context, w, errW io.Writer, metadata *strategy.CheckpointInfo, force bool) ([]strategy.RestoredSession, error) {
	checkpointID := metadata.CheckpointID
	sessionID := metadata.SessionID

	logCtx := logging.WithComponent(ctx, "resume")

	logging.Debug(logCtx, "resume session started",
		slog.String("checkpoint_id", checkpointID.String()),
		slog.String("session_id", sessionID),
	)

	// Get strategy and restore sessions using full checkpoint data
	strat := GetStrategy(ctx)

	// Use RestoreLogsOnly via LogsOnlyRestorer interface for multi-session support
	// Create a logs-only pending checkpoint with Agent populated
	point := strategy.PendingCheckpoint{
		IsLogsOnly:   true,
		CheckpointID: checkpointID,
		Agent:        metadata.Agent,
	}

	sessions, restoreErr := strat.RestoreLogsOnly(ctx, w, errW, point, force)
	sessionIDErr := validation.ValidateSessionID(sessionID)

	// Nothing was restored. Two different situations reach this point and only
	// one of them may fall back, so they are told apart here rather than by the
	// session count, which says nothing about either.
	//
	// A checkpoint carrying an unsafe session ID was tampered with, and falling
	// back would quietly restore the top-level session instead of reporting
	// that. An ordinary skip — an unreadable shard, an empty transcript, no
	// per-session agent metadata — is the case the fallback has always existed
	// for, and suppressing it for every multi-session checkpoint made `entire
	// resume` exit 0 having printed "Restoring N sessions from checkpoint:" and
	// nothing else.
	if restoreErr == nil && len(sessions) == 0 {
		for _, storedSessionID := range metadata.SessionIDs {
			// An absent ID is an ordinary skip, not evidence of tampering.
			// readCheckpointInfoFromStore appends every session's ID and guards
			// `!= ""` on the next line, and fsstore does the same, so an empty
			// entry is a shape legacy checkpoints actually have. Treating it as
			// unsafe accused an untouched checkpoint of tampering and killed the
			// very fallback this scan exists to protect.
			if storedSessionID == "" {
				continue
			}
			if err := validation.ValidateSessionID(storedSessionID); err != nil {
				return nil, fmt.Errorf("unsafe checkpoint session ID %q: %w", storedSessionID, err)
			}
		}
		if sessionIDErr != nil {
			return nil, fmt.Errorf("unsafe checkpoint session ID %q: %w", sessionID, sessionIDErr)
		}
	}

	if sessionIDErr == nil && (restoreErr != nil || len(sessions) == 0) {
		// The single-session fallback, for missing logs and for older
		// checkpoints without per-session agent metadata.
		ag, err := strategy.ResolveAgentForResume(metadata.Agent)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve agent: %w", err)
		}
		repoRoot, err := paths.WorktreeRoot(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get worktree root: %w", err)
		}
		session, ok, err := restoreSingleSession(ctx, w, ag, sessionID, checkpointID, repoRoot, force)
		if err != nil || !ok {
			return nil, err
		}
		return []strategy.RestoredSession{session}, nil
	}
	if restoreErr != nil {
		return nil, fmt.Errorf("failed to restore session logs: %w", restoreErr)
	}

	logging.Debug(logCtx, "resume session completed",
		slog.String("checkpoint_id", checkpointID.String()),
		slog.Int("session_count", len(sessions)),
	)

	return sessions, nil
}

// displayRestoredSessions sorts sessions by CreatedAt and prints resume commands.
func displayRestoredSessions(w io.Writer, sessions []strategy.RestoredSession) error {
	sort.SliceStable(sessions, func(i, j int) bool {
		return sessions[i].CreatedAt.Before(sessions[j].CreatedAt)
	})

	if len(sessions) > 1 {
		fmt.Fprintf(w, "\n✓ Restored %d sessions. To continue:\n", len(sessions))
	} else if len(sessions) == 1 {
		fmt.Fprintf(w, "✓ Restored session %s.\n", tuiutil.SanitizeDisplayLine(sessions[0].SessionID))
		fmt.Fprintf(w, "\nTo continue this session:\n")
	}

	isMulti := len(sessions) > 1
	for i, sess := range sessions {
		sessionAgent, err := strategy.ResolveAgentForResume(sess.Agent)
		if err != nil {
			return fmt.Errorf("failed to resolve agent for session %s: %w", sess.SessionID, err)
		}
		printSessionCommand(w, sessionAgent.FormatResumeCommand(sess.SessionID), sess.Prompt, isMulti, i == len(sessions)-1)
	}

	return nil
}

func restoreSingleSession(ctx context.Context, w io.Writer, ag agent.Agent, sessionID string, checkpointID id.CheckpointID, repoRoot string, force bool) (strategy.RestoredSession, bool, error) {
	restored := strategy.RestoredSession{
		SessionID:    sessionID,
		CheckpointID: checkpointID.String(),
		Agent:        ag.Type(),
	}

	sessionLogPath, err := resolveTranscriptPath(ctx, sessionID, ag)
	if err != nil {
		return strategy.RestoredSession{}, false, fmt.Errorf("failed to resolve transcript path: %w", err)
	}

	if checkpointID.IsEmpty() {
		logging.Debug(ctx, "resume session: empty checkpoint ID",
			slog.String("checkpoint_id", checkpointID.String()),
		)
		return unavailableSessionLogResult(w, ag, restored, sessionLogPath, force)
	}

	repo, repoErr := openRepository(ctx)
	if repoErr != nil {
		return strategy.RestoredSession{}, false, fmt.Errorf("failed to open repository: %w", repoErr)
	}
	defer repo.Close()
	stores, err := checkpoint.Open(ctx, repo, checkpoint.OpenOptions{BlobFetcher: FetchBlobsByHash, RefFetcher: FetchCheckpointRef, ReadRemotes: strategy.CheckpointReadRemotes(ctx)})
	if err != nil {
		return strategy.RestoredSession{}, false, fmt.Errorf("open checkpoint store: %w", err)
	}
	logContent, _, err := checkpoint.ReadRawSessionLogForCheckpoint(ctx, stores.Persistent, checkpointID)
	if err != nil {
		if errors.Is(err, checkpoint.ErrCheckpointNotFound) || errors.Is(err, checkpoint.ErrNoTranscript) {
			logging.Debug(ctx, "resume session completed (no metadata)",
				slog.String("checkpoint_id", checkpointID.String()),
				slog.String("session_id", sessionID),
			)
			return unavailableSessionLogResult(w, ag, restored, sessionLogPath, force)
		}
		logging.Error(ctx, "resume session failed",
			slog.String("checkpoint_id", checkpointID.String()),
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()),
		)
		return strategy.RestoredSession{}, false, fmt.Errorf("failed to get session log: %w", err)
	}

	// By default, never overwrite a session log that already exists locally: the
	// on-disk transcript is the live session the user is resuming, so we keep it
	// and just print the resume command. --force overwrites it from the checkpoint.
	if !force && sessionLogExists(ag, repoRoot, sessionLogPath) {
		fmt.Fprintf(w, "Keeping existing local session log for '%s' (use --force to overwrite from checkpoint).\n", tuiutil.SanitizeDisplayLine(sessionID))
		return restored, true, nil
	}

	// No MkdirAll here: WriteSession routes through agent.WriteSessionFile,
	// which creates the parent as part of the write.

	agentSession := &agent.AgentSession{
		SessionID:  sessionID,
		AgentName:  ag.Name(),
		RepoPath:   repoRoot,
		SessionRef: sessionLogPath,
		NativeData: logContent,
	}

	// Write the session using the agent's WriteSession method
	if err := ag.WriteSession(ctx, agentSession); err != nil {
		logging.Error(ctx, "resume session failed during write",
			slog.String("checkpoint_id", checkpointID.String()),
			slog.String("session_id", sessionID),
			slog.String("error", err.Error()),
		)
		return strategy.RestoredSession{}, false, fmt.Errorf("failed to write session: %w", err)
	}

	logging.Debug(ctx, "resume session completed",
		slog.String("checkpoint_id", checkpointID.String()),
		slog.String("session_id", sessionID),
	)

	fmt.Fprintf(w, "✓ Session restored to: %s\n", sessionLogPath)
	fmt.Fprintf(w, "  Session: %s\n", tuiutil.SanitizeDisplayLine(sessionID))

	return restored, true, nil
}

// sessionLogExists reports whether a session log is already on disk, checked
// through the agent's own session store rather than by statting the path. Lstat,
// not Stat: a present-but-dangling log still exists and must not be silently
// overwritten.
func sessionLogExists(ag agent.Agent, repoRoot, sessionLogPath string) bool {
	store, err := agent.OpenSessionStore(ag, repoRoot)
	if err != nil {
		return false
	}
	name, err := store.Name(sessionLogPath)
	if err != nil {
		return false
	}
	return store.Exists(name)
}

func unavailableSessionLogResult(w io.Writer, ag agent.Agent, restored strategy.RestoredSession, sessionLogPath string, force bool) (strategy.RestoredSession, bool, error) {
	if _, statErr := agent.StatTranscriptFile(sessionLogPath); statErr == nil {
		if force {
			fmt.Fprintf(w, "Checkpoint session log for '%s' not available; keeping existing local session log.\n", tuiutil.SanitizeDisplayLine(restored.SessionID))
		} else {
			fmt.Fprintf(w, "Keeping existing local session log for '%s' (use --force to overwrite from checkpoint).\n", tuiutil.SanitizeDisplayLine(restored.SessionID))
		}
		return restored, true, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return strategy.RestoredSession{}, false, fmt.Errorf("failed to check existing session log: %w", statErr)
	}

	fmt.Fprintf(w, "Session '%s' found in commit trailer but session log not available\n", tuiutil.SanitizeDisplayLine(restored.SessionID))
	fmt.Fprintf(w, "\nTo continue this session:\n")
	fmt.Fprintf(w, "  %s\n", tuiutil.SanitizeDisplayLine(ag.FormatResumeCommand(restored.SessionID)))
	return restored, false, nil
}

func promptFetchFromRemote(branchName string) (bool, error) {
	var confirmed bool

	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title(fmt.Sprintf("Branch '%s' not found locally. Fetch from origin?", branchName)).
				Value(&confirmed),
		),
	)

	if err := form.Run(); err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get confirmation: %w", err)
	}

	return confirmed, nil
}

// firstLine returns the first line of a string
func firstLine(s string) string {
	for i, c := range s {
		if c == '\n' {
			return s[:i]
		}
	}
	return s
}
