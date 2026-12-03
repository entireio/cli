package strategy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// Cross-repository linking (global enable only). A session lives in the
// repository its agent started in (its home, A). When that agent commits in
// another repository B whose Entire git hooks run and whose settings record
// it, B's commit hooks stamp a trailer and store a marker checkpoint in B
// naming the home session. Linking happens only at commit time; the home
// repository is read, never written. A commit in a repository without
// Entire's hooks is not linked.
//
// A session can also start outside any repository (a folder of repositories,
// say). It then has no home: its pointer names no worktree but its
// transcript, and a commit its agent makes in a recorded repository gets a
// normal checkpoint there holding the transcript, since no other repository
// keeps it. `entire enable --global` installs the git hooks in the recorded
// repositories it finds so those commits run them.

// crossRepoPointersDir holds one pointer per agent process that started a turn
// with global enable on, named by the hash of its proclive identity.
const crossRepoPointersDir = "session-owners"

// crossRepoPointer is what a commit hook in another repository needs to find
// the session its committing agent belongs to.
type crossRepoPointer struct {
	SessionID string            `json:"session_id"`
	AgentType types.AgentType   `json:"agent,omitempty"`
	Owner     proclive.Identity `json:"owner"`
	Worktree  string            `json:"worktree"`
	TurnStart time.Time         `json:"turn_start"`
	// Transcript is the agent's transcript, for a session with no home
	// (Worktree empty), checked to lie in the agent's session store.
	Transcript string `json:"transcript,omitempty"`
	// Ended is set when a session with no home ended; it then links nothing.
	Ended bool `json:"ended,omitempty"`
}

// crossRepoPointerName is the pointer file name for an owner: a hash of every
// identity field Depth matches on, so a recycled PID files elsewhere.
func crossRepoPointerName(owner proclive.Identity) string {
	sum := sha256.Sum256([]byte(owner.Host + "\x00" + owner.Boot + "\x00" + strconv.Itoa(owner.PID) + "\x00" + owner.Start))
	return hex.EncodeToString(sum[:16]) + ".json"
}

// openCrossRepoPointers opens the pointer directory under the user config
// root, creating both when create is set.
func openCrossRepoPointers(create bool) (*os.Root, error) {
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
		if err := osroot.MkdirAllNoSymlink(parent, crossRepoPointersDir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", crossRepoPointersDir, err)
		}
	}
	return osroot.OpenChild(parent, crossRepoPointersDir) //nolint:wrapcheck // callers classify IsNotExist
}

// RecordCrossRepoOwner files this turn's pointer for sessionID, the session
// whose turn just started in this repository, and drops pointers of exited
// owners. Only with global enable on, and only for a session with a recorded
// owner (none on platforms proclive cannot introspect). Best effort.
func RecordCrossRepoOwner(ctx context.Context, sessionID string) {
	if !settings.UserTierEnablesEverywhere(ctx) {
		return
	}
	state, err := LoadSessionState(ctx, sessionID)
	if err != nil || state == nil || state.Owner == nil {
		return
	}
	worktree, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return
	}
	err = writeCrossRepoPointer(crossRepoPointer{
		SessionID: sessionID, AgentType: state.AgentType,
		Owner: *state.Owner, Worktree: worktree, TurnStart: time.Now().UTC(),
	})
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "cross-repo"), "could not record the session owner pointer",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	gcCrossRepoPointers()
}

func writeCrossRepoPointer(p crossRepoPointer) error {
	root, err := openCrossRepoPointers(true)
	if err != nil {
		return err
	}
	defer root.Close()
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode pointer: %w", err)
	}
	return jsonutil.WriteFileAtomicIn(root, crossRepoPointerName(p.Owner), data, 0o600) //nolint:wrapcheck // callers log it
}

// readCrossRepoPointers returns every readable pointer.
func readCrossRepoPointers() []crossRepoPointer {
	root, err := openCrossRepoPointers(false)
	if err != nil {
		return nil
	}
	defer root.Close()
	return readCrossRepoPointersIn(root)
}

func readCrossRepoPointersIn(root *os.Root) []crossRepoPointer {
	entries, err := osroot.ReadDirNoSymlinks(root, ".")
	if err != nil {
		return nil
	}
	pointers := make([]crossRepoPointer, 0, len(entries))
	for _, entry := range entries {
		var p crossRepoPointer
		data, err := osroot.ReadFileNoFollow(root, entry.Name())
		if err == nil && json.Unmarshal(data, &p) == nil && p.SessionID != "" {
			pointers = append(pointers, p)
		}
	}
	return pointers
}

// gcCrossRepoPointers removes the pointers of owners proclive reports exited.
// An owner it cannot judge (another host, no introspection) stays.
func gcCrossRepoPointers() {
	root, err := openCrossRepoPointers(false)
	if err != nil {
		return
	}
	defer root.Close()
	check := proclive.NewChecker()
	for _, p := range readCrossRepoPointersIn(root) {
		if check(p.Owner) == proclive.LivenessDead {
			_ = osroot.RemoveNoSymlinks(root, crossRepoPointerName(p.Owner)) //nolint:errcheck // the next turn start retries
		}
	}
}

// ClearCrossRepoPointers removes every pointer (`entire disable --global`).
func ClearCrossRepoPointers() error {
	parent, err := userdirs.ConfigRootForRead()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err //nolint:wrapcheck // userdirs names the directory
	}
	if err := osroot.RemoveAllNoSymlinks(parent, crossRepoPointersDir); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", crossRepoPointersDir, err)
	}
	return nil
}

// crossRepoEvidence is what identifies the session behind a commit: the
// caller-session IDs agents published in the environment and the owner's
// position in the committing process's ancestry (-1 when it is not an
// ancestor).
type crossRepoEvidence struct {
	envSessionIDs []string
	depth         func(proclive.Identity) int
}

// selectCrossRepoPointer picks the pointer of the session making this commit,
// or nil. Only a pointer whose owner is an ancestor of the commit counts: a
// caller-session variable alone may be inherited from an outer agent. Among
// those, the pointers a caller-session variable names decide when they name
// one session; otherwise all of them must name one session. Nested agents, or
// an owner that hands over to another session, leave the commit unlinked
// rather than guessed.
func selectCrossRepoPointer(pointers []crossRepoPointer, ev crossRepoEvidence) *crossRepoPointer {
	isAncestor := func(p crossRepoPointer) bool {
		if p.Ended || ev.depth(p.Owner) < 0 {
			return false
		}
		// A session with no home has nothing like ownedByRepoSession to
		// keep a commit from another session of the same process (an IDE
		// running several chats, whose pointers overwrite each other) off
		// it, so its agent must publish its session ID and name this one.
		return p.Worktree != "" || (publishesSessionID(p.AgentType) && slices.Contains(ev.envSessionIDs, p.SessionID))
	}
	if p := uniqueSession(pointers, func(p crossRepoPointer) bool {
		return isAncestor(p) && slices.Contains(ev.envSessionIDs, p.SessionID)
	}); p != nil {
		return p
	}
	return uniqueSession(pointers, isAncestor)
}

// publishesSessionID reports whether agentType's agent puts its session ID in
// the environment of the commands it runs (agent.CallerSessionIdentifier).
func publishesSessionID(agentType types.AgentType) bool {
	ag, err := agent.GetByAgentType(agentType)
	if err != nil {
		return false
	}
	_, ok := agent.AsCallerSessionIdentifier(ag)
	return ok
}

// uniqueSession returns the first pointer matching keep when every match names
// the same session, else nil.
func uniqueSession(pointers []crossRepoPointer, keep func(crossRepoPointer) bool) *crossRepoPointer {
	var found *crossRepoPointer
	for i := range pointers {
		if !keep(pointers[i]) {
			continue
		}
		if found != nil && found.SessionID != pointers[i].SessionID {
			return nil
		}
		if found == nil {
			found = &pointers[i]
		}
	}
	return found
}

// commitEvidence gathers the evidence of the process making this commit.
func commitEvidence(ctx context.Context) crossRepoEvidence {
	var envIDs []string
	for _, c := range agent.CallerSessionCandidates() {
		envIDs = append(envIDs, c.SessionID)
	}
	ancestry, ok := commitAncestry(ctx)
	depth := func(proclive.Identity) int { return -1 }
	if ok {
		depth = ancestry.Depth
	}
	return crossRepoEvidence{envSessionIDs: envIDs, depth: depth}
}

// crossRepoHome is a session homed in another repository, as a commit here
// sees it: its state, read without changing it.
type crossRepoHome struct {
	state *SessionState
}

// errNotCrossRepo: the session is this repository's own, or not there.
var errNotCrossRepo = errors.New("no session homed in another repository")

// loadCrossRepoHome reads the state of sessionID in the repository whose
// worktree is homeWorktree, read-only. It returns errNotCrossRepo when that is
// this repository (its own sessions link the normal way) or the session is
// not there.
func loadCrossRepoHome(ctx context.Context, sessionID, homeWorktree string) (*crossRepoHome, error) {
	if !filepath.IsAbs(homeWorktree) {
		return nil, fmt.Errorf("home worktree %q is not absolute", homeWorktree)
	}
	here, err := gitdir.CommonDir(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve this repository: %w", err)
	}
	// CommonDirForPath, not CommonDirForWorktree: in a linked worktree git
	// exports GIT_DIR to the commit hooks, and an inherited GIT_DIR would
	// answer with this repository, so the home would look like here.
	home, err := gitdir.CommonDirForPath(ctx, homeWorktree)
	if err != nil {
		return nil, fmt.Errorf("resolve the home repository: %w", err)
	}
	if sameDir(here, home) {
		return nil, errNotCrossRepo
	}
	store, err := session.NewStateStoreForCommonDir(home)
	if err != nil {
		return nil, err //nolint:wrapcheck // names the directory
	}
	state, err := store.LoadReadOnly(ctx, sessionID)
	if err != nil {
		return nil, err //nolint:wrapcheck // names the session
	}
	if state == nil {
		return nil, errNotCrossRepo
	}
	return &crossRepoHome{state: state}, nil
}

// crossRepoSession is the session a commit here belongs to when that session
// is not this repository's own: homed in another repository (home set), or
// started outside any repository (home nil, pointer.Worktree empty).
type crossRepoSession struct {
	pointer crossRepoPointer
	home    *crossRepoHome
}

func (c *crossRepoSession) sessionID() string { return c.pointer.SessionID }

// resolveCrossRepoSession turns the pointer p into its session, or nil. A
// session with no home never reaches loadPointerHome, which would reject its
// empty worktree.
func resolveCrossRepoSession(ctx context.Context, p *crossRepoPointer) *crossRepoSession {
	if p == nil || p.Ended {
		return nil
	}
	if p.Worktree == "" {
		// Without a transcript in its agent's store there is nothing to
		// write, and a stamped commit would name a checkpoint never stored.
		if !transcriptInAgentStore(p.AgentType, p.Transcript) {
			return nil
		}
		return &crossRepoSession{pointer: *p}
	}
	home := loadPointerHome(ctx, p)
	if home == nil {
		return nil
	}
	return &crossRepoSession{pointer: *p, home: home}
}

// crossRepoCommitSession returns the session whose agent is making this
// commit when it is not this repository's own, or nil. Only with global
// enable on and this repository recorded.
func crossRepoCommitSession(ctx context.Context) *crossRepoSession {
	if !settings.UserTierEnablesEverywhere(ctx) || !settings.IsSetUpAndEnabled(ctx) {
		return nil
	}
	return resolveCrossRepoSession(ctx, selectCrossRepoPointer(readCrossRepoPointers(), commitEvidence(ctx)))
}

// loadPointerHome is loadCrossRepoHome for p, logging what is not errNotCrossRepo.
func loadPointerHome(ctx context.Context, p *crossRepoPointer) *crossRepoHome {
	home, err := loadCrossRepoHome(ctx, p.SessionID, p.Worktree)
	if err != nil {
		if !errors.Is(err, errNotCrossRepo) {
			logging.Debug(logging.WithComponent(ctx, "cross-repo"), "could not read the committing session's home state",
				slog.String("session_id", p.SessionID), slog.String("error", err.Error()))
		}
		return nil
	}
	return home
}

// ownedByRepoSession reports whether one of this repository's sessions made
// the commit: its owner is an ancestor of the committing process. Idle,
// ended or sibling-worktree sessions whose agent is not committing do not
// keep a session homed elsewhere from linking it.
func ownedByRepoSession(ctx context.Context, sessions []*SessionState) bool {
	ancestry, ok := commitAncestry(ctx)
	if !ok {
		return false
	}
	return slices.ContainsFunc(sessions, func(state *SessionState) bool {
		return state.Owner != nil && ancestry.Depth(*state.Owner) >= 0
	})
}

// prepareCrossRepoCommitMsg stamps a trailer when the committing agent's
// session is homed in another repository (crossRepoCommitSession) and none of
// this repository's sessions made the commit, and reports whether the commit
// is that session's, so this repository's sessions are not linked to it. The
// session is recorded with the stamp (recordStampedTrailer), and post-commit
// links that session instead of resolving the committer again.
func (s *ManualCommitStrategy) prepareCrossRepoCommitMsg(ctx context.Context, commitMsgFile string, sessions []*SessionState) bool {
	if ownedByRepoSession(ctx, sessions) {
		return false
	}
	linked := crossRepoCommitSession(ctx)
	if linked == nil {
		return false
	}
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // path from the git hook
	if err != nil {
		return true
	}
	message := string(content)
	rules := messageCommentRules(ctx, message)
	if _, found := stampedTrailer(ctx, message, rules, nil); found {
		return true
	}
	cpID, err := id.Generate()
	if err != nil || !recordStampedTrailer(withLinkedSessions(ctx, []string{linked.sessionID()}), cpID) {
		return true
	}
	message = addCheckpointTrailerAboveComments(message, cpID, rules)
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from the git hook
		return true
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "prepare-commit-msg: trailer added for a session not this repository's own",
		slog.String("session_id", linked.sessionID()), slog.String("checkpoint_id", cpID.String()))
	return true
}

// stampedCrossRepoSession returns the session prepare-commit-msg stamped the
// commit for as not this repository's own, from the sessions it recorded with
// the stamp, or nil.
func stampedCrossRepoSession(ctx context.Context, stampedSessionIDs []string) *crossRepoSession {
	if len(stampedSessionIDs) != 1 || !settings.UserTierEnablesEverywhere(ctx) {
		return nil
	}
	for _, p := range readCrossRepoPointers() {
		if p.SessionID == stampedSessionIDs[0] {
			return resolveCrossRepoSession(ctx, &p)
		}
	}
	return nil
}

// postCommitCrossRepo writes the checkpoint for the session
// prepareCrossRepoCommitMsg stamped the commit for, and reports whether it
// handled the commit: a marker for a session homed in another repository, a
// full checkpoint for one with no home.
func (s *ManualCommitStrategy) postCommitCrossRepo(ctx context.Context, repo *git.Repository, commit *object.Commit, cpID id.CheckpointID, worktreePath string, stampedSessionIDs []string) bool {
	linked := stampedCrossRepoSession(ctx, stampedSessionIDs)
	if linked == nil {
		return false
	}
	var err error
	if linked.home != nil {
		err = s.writeCrossRepoMarker(ctx, repo, cpID, linked.home, commit, worktreePath)
	} else {
		err = s.writeHomelessCheckpoint(ctx, repo, cpID, linked.pointer, commit, worktreePath)
	}
	if err != nil {
		logging.Warn(logging.WithComponent(ctx, "cross-repo"), "post-commit: could not link a session not this repository's own",
			slog.String("session_id", linked.sessionID()), slog.String("error", err.Error()))
	}
	return true
}

// writeCrossRepoMarker stores, on this repository's checkpoint ref, a marker
// checkpoint saying the home session made commit here: no transcript, prompts
// or tokens, which stay with the session's home.
func (s *ManualCommitStrategy) writeCrossRepoMarker(ctx context.Context, repo *git.Repository, cpID id.CheckpointID, home *crossRepoHome, commit *object.Commit, worktreePath string) error {
	repoKey := publicRepoKey(ctx, worktreePath)
	homeKey := publicRepoKey(ctx, home.state.WorktreePath)
	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		return err
	}
	authorName, authorEmail := GetGitAuthorFromRepo(repo)
	headTree, parentTree := commitAndParentTrees(commit)
	opts := cpkg.WriteOptions{
		CheckpointID: cpID, SessionID: home.state.SessionID, Strategy: StrategyNameManualCommit,
		Branch: GetCurrentBranchName(repo), FilesTouched: committedFilesExcludingMetadata(filesChangedInCommit(ctx, worktreePath, commit, headTree, parentTree)),
		Agent: home.state.AgentType, AuthorName: authorName, AuthorEmail: authorEmail,
		CrossRepo: &cpkg.CrossRepoMarker{
			CommitSHA: commit.Hash.String(), Repo: repoKey, HomeRepo: homeKey,
			SessionID: home.state.SessionID, Agent: home.state.AgentType,
		},
	}
	if err := store.Write(ctx, condensationSessionWriteRequest(opts)); err != nil {
		return fmt.Errorf("write the marker checkpoint: %w", err)
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "linked a commit to a session homed in another repository",
		slog.String("session_id", home.state.SessionID), slog.String("checkpoint_id", cpID.String()),
		slog.String("home_repo", homeKey))
	return nil
}

// publicRepoKey names the repository whose worktree is worktree in
// checkpoint metadata, which is pushed: its normalized origin, else the name
// of its directory. settings.RepoKey falls back to the local path, which
// would publish the user's directory layout.
func publicRepoKey(ctx context.Context, worktree string) string {
	if worktree == "" {
		return ""
	}
	key, err := settings.RepoKey(ctx, worktree)
	if err != nil || key == "" {
		key = worktree
	}
	if native := filepath.FromSlash(key); filepath.IsAbs(native) || filepath.VolumeName(native) != "" {
		return filepath.Base(filepath.Clean(native))
	}
	return key
}
