package strategy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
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

// crossRepoPointersDir holds one pointer per session and agent process that
// started a turn with global enable on, named by a hash of both: one process
// (OpenCode) may host several sessions.
const crossRepoPointersDir = "session-owners"

// crossRepoPointer is what a commit hook in another repository needs to find
// the session its committing agent belongs to.
//
// A pointer with no Worktree is homeless: its session started outside any
// repository (see cross_repo_homeless.go). Homeless pointers live in
// crossRepoHomelessDir.
type crossRepoPointer struct {
	SessionID string            `json:"session_id"`
	AgentType types.AgentType   `json:"agent,omitempty"`
	Owner     proclive.Identity `json:"owner"`
	Worktree  string            `json:"worktree"`

	// UpdatedAt and Ended are set on homeless pointers only.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	Ended     bool      `json:"ended,omitempty"`
}

// crossRepoPointerName is the pointer file name for a session and its owner: a
// hash of the session ID and every identity field Depth matches on, so a
// recycled PID files elsewhere.
func crossRepoPointerName(p crossRepoPointer) string {
	owner := p.Owner
	sum := sha256.Sum256([]byte(p.SessionID + "\x00" + owner.Host + "\x00" + owner.Boot + "\x00" + strconv.Itoa(owner.PID) + "\x00" + owner.Start))
	return hex.EncodeToString(sum[:16]) + ".json"
}

// openCrossRepoPointers opens the pointer directory dir (crossRepoPointersDir
// or crossRepoHomelessDir) under the user config root, creating both when
// create is set.
func openCrossRepoPointers(dir string, create bool) (*os.Root, error) {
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
		if err := osroot.MkdirAllNoSymlink(parent, dir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}
	return osroot.OpenChild(parent, dir) //nolint:wrapcheck // callers classify IsNotExist
}

// RecordCrossRepoOwner files this turn's pointer for sessionID, the session
// whose turn just started in this repository, and drops pointers of exited
// owners. Only with global enable on, and only for a session with a recorded
// owner (none on platforms proclive cannot introspect). Best effort.
func RecordCrossRepoOwner(ctx context.Context, sessionID string) {
	if !crossRepoRecording(ctx, sessionID) {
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
	current := crossRepoPointer{
		SessionID: sessionID, AgentType: state.AgentType,
		Owner: *state.Owner, Worktree: worktree,
	}
	err = writeCrossRepoPointer(current)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "cross-repo"), "could not record the session owner pointer",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	gcCrossRepoPointers(ctx, current)
}

// crossRepoRecording reports whether a pointer is recorded for sessionID:
// global enable is on and the session has an ID.
func crossRepoRecording(ctx context.Context, sessionID string) bool {
	return sessionID != "" && settings.UserTierEnablesEverywhere(ctx)
}

func writeCrossRepoPointer(p crossRepoPointer) error {
	root, err := openCrossRepoPointers(crossRepoPointersDir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeCrossRepoPointerIn(root, p)
}

func writeCrossRepoPointerIn(root *os.Root, p crossRepoPointer) error {
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode pointer: %w", err)
	}
	return jsonutil.WriteFileAtomicIn(root, crossRepoPointerName(p), data, 0o600) //nolint:wrapcheck // callers log it
}

// readCrossRepoPointers returns every readable pointer of a session homed in
// a repository. Homeless pointers are not read: nothing links them yet.
func readCrossRepoPointers() []crossRepoPointer {
	root, err := openCrossRepoPointers(crossRepoPointersDir, false)
	if err != nil {
		return nil
	}
	defer root.Close()
	return readCrossRepoPointersIn(root)
}

func readCrossRepoPointersIn(root *os.Root) []crossRepoPointer {
	named, _ := readCrossRepoDirIn(root, 0)
	return plainPointers(named)
}

func plainPointers(named []namedCrossRepoPointer) []crossRepoPointer {
	pointers := make([]crossRepoPointer, 0, len(named))
	for _, p := range named {
		pointers = append(pointers, p.crossRepoPointer)
	}
	return pointers
}

// namedCrossRepoPointer is a pointer with the file name it was read from.
type namedCrossRepoPointer struct {
	crossRepoPointer

	name string
}

// readCrossRepoDirIn reads the pointers in root, at most limit files when
// limit is positive, and returns the names it read that hold no pointer (a
// temp file left by a killed write, a file that does not parse), for GC.
func readCrossRepoDirIn(root *os.Root, limit int) (pointers []namedCrossRepoPointer, unreadable []string) {
	var names []string
	if limit > 0 {
		names = sampleDirNames(root, limit)
	} else {
		entries, err := osroot.ReadDirNoSymlinks(root, ".")
		if err != nil {
			return nil, nil
		}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
	}
	pointers = make([]namedCrossRepoPointer, 0, len(names))
	for _, name := range names {
		if p, ok := readCrossRepoPointerIn(root, name); ok {
			pointers = append(pointers, namedCrossRepoPointer{crossRepoPointer: p, name: name})
		} else {
			unreadable = append(unreadable, name)
		}
	}
	return pointers, unreadable
}

// removeStaleUnreadable removes the entries among names (none of which holds
// a pointer) untouched for homelessPointerMaxAge, so they do not stay forever
// and take GC sample slots. A directory stays.
func removeStaleUnreadable(root *os.Root, names []string, now time.Time) {
	for _, name := range names {
		info, err := osroot.LstatNoSymlinks(root, name)
		if err != nil || info.IsDir() || now.Sub(info.ModTime()) <= homelessPointerMaxAge {
			continue
		}
		_ = osroot.RemoveNoSymlinks(root, name) //nolint:errcheck // the next pass retries
	}
}

// sampleDirNames returns a uniform random sample of at most limit entry names
// of root itself. It lists the directory in batches of limit and keeps a
// reservoir, so memory stays bounded and no full listing is materialized or
// sorted, while every entry has the same chance in every pass: retained
// pointers cannot pin a pass to the same prefix. Each file is later read with
// ReadFileNoFollow, so a symlinked entry is skipped there.
func sampleDirNames(root *os.Root, limit int) []string {
	dir, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer dir.Close()
	sample := make([]string, 0, limit)
	seen := 0
	for {
		batch, err := dir.ReadDir(limit)
		for _, entry := range batch {
			seen++
			if len(sample) < limit {
				sample = append(sample, entry.Name())
			} else if j := rand.IntN(seen); j < limit { //nolint:gosec // spreading work, not security
				sample[j] = entry.Name()
			}
		}
		if err != nil || len(batch) == 0 {
			return sample
		}
	}
}

func readCrossRepoPointerIn(root *os.Root, name string) (crossRepoPointer, bool) {
	var p crossRepoPointer
	data, err := osroot.ReadFileNoFollow(root, name)
	if err != nil || json.Unmarshal(data, &p) != nil || p.SessionID == "" {
		return crossRepoPointer{}, false
	}
	return p, true
}

// gcCrossRepoPointers removes the pointers of owners proclive reports exited
// and, for the owner of current (the pointer just recorded), its other
// sessions whose state has ended or is gone: a long-lived owner (OpenCode,
// Claude after /clear) would otherwise keep one pointer per session. An owner
// it cannot judge (another host, no introspection) stays.
// At most crossRepoGCMaxFiles pointers are examined per pass.
func gcCrossRepoPointers(ctx context.Context, current crossRepoPointer) {
	root, err := openCrossRepoPointers(crossRepoPointersDir, false)
	if err != nil {
		return
	}
	defer root.Close()
	check := proclive.NewChecker()
	pointers, unreadable := readCrossRepoDirIn(root, crossRepoGCMaxFiles)
	removeStaleUnreadable(root, unreadable, time.Now())
	for _, p := range pointers {
		dead := check(p.Owner) == proclive.LivenessDead
		if dead || (p.Owner == current.Owner && p.SessionID != current.SessionID && pointerSessionEnded(ctx, p.crossRepoPointer)) {
			_ = osroot.RemoveNoSymlinks(root, p.name) //nolint:errcheck // the next turn start retries
		}
	}
}

// pointerSessionEnded reports whether p's session state in its home is ended
// or absent. An unreadable home keeps the pointer.
func pointerSessionEnded(ctx context.Context, p crossRepoPointer) bool {
	if !filepath.IsAbs(p.Worktree) {
		return false
	}
	home, err := gitdir.CommonDirForPath(ctx, p.Worktree)
	if err != nil {
		return false
	}
	store, err := session.NewStateStoreForCommonDir(home)
	if err != nil {
		return false
	}
	state, err := store.LoadReadOnly(ctx, p.SessionID)
	if err != nil {
		return false
	}
	return state == nil || state.Phase == session.PhaseEnded
}

// ClearCrossRepoPointers removes every pointer, homed and homeless (`entire
// disable --global`).
func ClearCrossRepoPointers() error {
	parent, err := userdirs.ConfigRootForRead()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err //nolint:wrapcheck // userdirs names the directory
	}
	for _, dir := range []string{crossRepoPointersDir, crossRepoHomelessDir} {
		if err := osroot.RemoveAllNoSymlinks(parent, dir); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}
	return nil
}

// crossRepoEvidence is what identifies the session behind a commit: the
// caller-session IDs agents published in the environment, the owner's position
// in the committing process's ancestry (-1 when it is not an ancestor), and,
// consulted only when one owner hosts several sessions, whether a session is
// active.
type crossRepoEvidence struct {
	envSessionIDs []string
	depth         func(proclive.Identity) int
	active        func(crossRepoPointer) bool
}

// selectCrossRepoPointer picks the pointer of the session making this commit,
// or nil, on rules derived from newCommitProvenance but stricter: a wrong
// link is worse than none. Only a pointer whose owner is an ancestor of the commit
// counts: a caller-session variable alone may be inherited from an outer
// agent.
//
// Claimed: when a caller-session variable is present, only the ancestor
// pointers it names count, and they must name one session; a variable naming
// no ancestor pointer leaves the commit unlinked. A nested agent inherits its
// parent's variable (Claude runs OpenCode, which exports none), so the claim
// also fails when another session's owner is nearer the commit than the
// claimed session's owner.
//
// Unclaimed: the ancestor pointers must name one session. An owner that hosts
// the user's terminals (an IDE) proves nothing by ancestry, so its pointers do
// not count. When one owner hosts several sessions (OpenCode), only its active
// sessions count, and more than one leaves the commit unlinked.
func selectCrossRepoPointer(pointers []crossRepoPointer, ev crossRepoEvidence) *crossRepoPointer {
	var ancestors []crossRepoPointer
	for _, p := range pointers {
		if ev.depth(p.Owner) >= 0 {
			ancestors = append(ancestors, p)
		}
	}
	if len(ev.envSessionIDs) > 0 {
		claimed := uniqueSession(ancestors, func(p crossRepoPointer) bool {
			return slices.Contains(ev.envSessionIDs, p.SessionID)
		})
		if claimed == nil || nearerOwner(ancestors, claimed, ev.depth) {
			return nil
		}
		return claimed
	}
	unclaimed := slices.DeleteFunc(slices.Clone(ancestors), func(p crossRepoPointer) bool {
		return ownerHostsUserTerminals(p.AgentType)
	})
	if found := uniqueSession(unclaimed, func(crossRepoPointer) bool { return true }); found != nil {
		return found
	}
	if !oneOwner(unclaimed) || ev.active == nil {
		return nil
	}
	return uniqueSession(unclaimed, ev.active)
}

// nearerOwner reports whether a pointer of another session has an owner
// nearer the commit than claimed's owner.
func nearerOwner(ancestors []crossRepoPointer, claimed *crossRepoPointer, depth func(proclive.Identity) int) bool {
	d := depth(claimed.Owner)
	return slices.ContainsFunc(ancestors, func(p crossRepoPointer) bool {
		return p.SessionID != claimed.SessionID && depth(p.Owner) < d
	})
}

// oneOwner reports whether pointers is non-empty and has a single owner.
func oneOwner(pointers []crossRepoPointer) bool {
	return len(pointers) > 0 && !slices.ContainsFunc(pointers, func(p crossRepoPointer) bool {
		return p.Owner != pointers[0].Owner
	})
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
	active := func(p crossRepoPointer) bool {
		state := loadPointerHome(ctx, &p)
		return state != nil && state.Phase.IsActive()
	}
	return crossRepoEvidence{envSessionIDs: envIDs, depth: depth, active: active}
}

// errNotCrossRepo: the session is this repository's own, or not there.
var errNotCrossRepo = errors.New("no session homed in another repository")

// loadCrossRepoHome reads the state of sessionID in the repository whose
// worktree is homeWorktree, read-only. It returns errNotCrossRepo when that is
// this repository (its own sessions link the normal way) or the session is
// not there.
func loadCrossRepoHome(ctx context.Context, sessionID, homeWorktree string) (*SessionState, error) {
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
	if paths.SameDir(here, home) {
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
	return state, nil
}

// crossRepoCommitSession returns the home of the session whose agent is
// making this commit in a repository other than its home, or nil. Only with
// global enable on and this repository recorded.
func crossRepoCommitSession(ctx context.Context) *SessionState {
	if !settings.UserTierEnablesEverywhere(ctx) || !settings.IsSetUpAndEnabled(ctx) {
		return nil
	}
	p := selectCrossRepoPointer(readCrossRepoPointers(), commitEvidence(ctx))
	if p == nil {
		return nil
	}
	return loadPointerHome(ctx, p)
}

// loadPointerHome is loadCrossRepoHome for p, logging what is not errNotCrossRepo.
func loadPointerHome(ctx context.Context, p *crossRepoPointer) *SessionState {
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
	home := crossRepoCommitSession(ctx)
	if home == nil {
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
	if err != nil || !recordStampedTrailer(withLinkedSessions(ctx, []string{home.SessionID}), cpID) {
		return true
	}
	message = addCheckpointTrailerAboveComments(message, cpID, rules)
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from the git hook
		return true
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "prepare-commit-msg: trailer added for a session homed in another repository",
		slog.String("session_id", home.SessionID), slog.String("checkpoint_id", cpID.String()))
	return true
}

// stampedCrossRepoHome returns the home of the session prepare-commit-msg
// stamped the commit for as homed in another repository, from the sessions it
// recorded with the stamp, or nil. A session with state in this repository
// was stamped by the normal path (its pointer may name another repository
// only because a later turn started there), so it is not cross-repo here.
func stampedCrossRepoHome(ctx context.Context, stampedSessionIDs []string) *SessionState {
	if len(stampedSessionIDs) != 1 || !settings.UserTierEnablesEverywhere(ctx) {
		return nil
	}
	if hasLiveLocalSession(ctx, stampedSessionIDs[0]) {
		return nil
	}
	for _, p := range readCrossRepoPointers() {
		if p.SessionID == stampedSessionIDs[0] {
			return loadPointerHome(ctx, &p)
		}
	}
	return nil
}

// hasLiveLocalSession reports whether this repository holds a live (not
// stale) state for sessionID, read without deleting anything. An unreadable
// store counts as one: the normal path then handles the commit.
func hasLiveLocalSession(ctx context.Context, sessionID string) bool {
	store, err := session.NewStateStore(ctx)
	if err != nil {
		return true
	}
	state, err := store.LoadReadOnly(ctx, sessionID)
	if err != nil {
		return true
	}
	return state != nil && !state.IsStale()
}

// postCommitCrossRepo writes the marker for the session prepareCrossRepoCommitMsg
// stamped the commit for, and reports whether it handled the commit.
func (s *ManualCommitStrategy) postCommitCrossRepo(ctx context.Context, repo *git.Repository, commit *object.Commit, cpID id.CheckpointID, worktreePath string, stampedSessionIDs []string) bool {
	home := stampedCrossRepoHome(ctx, stampedSessionIDs)
	if home == nil {
		return false
	}
	if err := s.writeCrossRepoMarker(ctx, repo, cpID, home, commit, worktreePath); err != nil {
		logging.Warn(logging.WithComponent(ctx, "cross-repo"), "post-commit: could not link a session homed in another repository",
			slog.String("session_id", home.SessionID), slog.String("error", err.Error()))
	}
	return true
}

// writeCrossRepoMarker stores, on this repository's checkpoint ref, a marker
// checkpoint saying the home session made commit here: no transcript, prompts
// or tokens, which stay with the session's home.
func (s *ManualCommitStrategy) writeCrossRepoMarker(ctx context.Context, repo *git.Repository, cpID id.CheckpointID, home *SessionState, commit *object.Commit, worktreePath string) error {
	repoKey := publicRepoKey(ctx, worktreePath)
	homeID := crossRepoHomeID(publicRepoKey(ctx, home.WorktreePath))
	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		return err
	}
	authorName, authorEmail := GetGitAuthorFromRepo(repo)
	headTree, parentTree := commitAndParentTrees(commit)
	opts := cpkg.WriteOptions{
		CheckpointID: cpID, SessionID: home.SessionID, Strategy: StrategyNameManualCommit,
		Branch: GetCurrentBranchName(repo), FilesTouched: committedFilesExcludingMetadata(filesChangedInCommit(ctx, worktreePath, commit, headTree, parentTree)),
		Agent: home.AgentType, AuthorName: authorName, AuthorEmail: authorEmail,
		CrossRepo: &cpkg.CrossRepoMarker{
			CommitSHA: commit.Hash.String(), Repo: repoKey, HomeRepoID: homeID,
			SessionID: home.SessionID, Agent: home.AgentType,
		},
	}
	if err := store.Write(ctx, condensationSessionWriteRequest(opts)); err != nil {
		return fmt.Errorf("write the marker checkpoint: %w", err)
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "linked a commit to a session homed in another repository",
		slog.String("session_id", home.SessionID), slog.String("checkpoint_id", cpID.String()),
		slog.String("home_repo_id", homeID))
	return nil
}

// crossRepoHomeID is the marker's opaque home repository reference: a hash of
// its repo key, never the key itself, which may name a private repository.
// Unkeyed, so it obscures the name rather than hiding it: a guessed key can be
// confirmed against it.
func crossRepoHomeID(repoKey string) string {
	if repoKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("entire-cross-repo-home\x00" + repoKey))
	return hex.EncodeToString(sum[:16])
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
