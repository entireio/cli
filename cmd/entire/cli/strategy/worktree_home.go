package strategy

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
)

// homeVerdict is what a session's home marker (State.WorktreeIncarnation)
// says about whether a worktree is the session's home.
type homeVerdict int

const (
	// homeUnknown: the marker can't tell. The session is homed in the main
	// worktree, was homed before markers were kept, or the check failed;
	// callers keep their path rule.
	homeUnknown homeVerdict = iota
	// homeHere: the worktree is the home, at its recorded path.
	homeHere
	// homeMovedHere: the worktree is the home, moved here by `git worktree
	// move` from its recorded path.
	homeMovedHere
	// homeNotHere: a worktree under the home's ID that can't be confirmed as
	// the home (a marker Entire didn't write, a symlink in its place, a copy).
	// A worktree with another ID is homeUnknown: the marker says nothing about
	// it, and the path rules (the sibling fallback among them) decide.
	homeNotHere
	// homeReplaced: a worktree git added at the home's path, under the
	// home's ID, after removing the home: known not to be it.
	homeReplaced
)

// worktreeAt is a hook's worktree, with its git ID resolved once for checking
// several sessions' homes against it.
type worktreeAt struct {
	root     string
	id       string
	idErr    error
	resolved bool
}

// homeAt reports whether the worktree at root is state's home, by its marker.
// Path comparison alone can't tell: `git worktree move` takes the home to a
// new path, and git gives a removed home's path and ID to the next worktree
// added there.
func homeAt(ctx context.Context, state *SessionState, root string) homeVerdict {
	here := &worktreeAt{root: root}
	return here.home(ctx, state)
}

func (w *worktreeAt) home(ctx context.Context, state *SessionState) homeVerdict {
	if state.WorktreeID == "" || state.WorktreeIncarnation == "" || state.WorktreePath == "" || w.root == "" {
		return homeUnknown
	}
	if !w.resolved {
		w.id, w.idErr = paths.GetWorktreeID(w.root)
		w.resolved = true
	}
	if w.idErr != nil {
		return homeUnknown
	}
	if w.id != state.WorktreeID {
		return homeUnknown
	}
	admin, adminPath, closeAdmin, err := openWorktreeAdmin(ctx, w.root, w.id)
	if err != nil {
		return homeUnknown
	}
	defer closeAdmin()

	atPath := isSessionHomeWorktree(w.root, state) || paths.SameDir(w.root, state.WorktreePath)
	marker, err := readIncarnation(admin)
	switch {
	case errors.Is(err, fs.ErrNotExist), err == nil && marker != state.WorktreeIncarnation:
		// The admin directory is there and holds no marker, or another one:
		// git made it for a worktree added since the home was removed.
		if atPath {
			return homeReplaced
		}
		return homeNotHere
	case errors.Is(err, errMalformedMarker), errors.Is(err, osroot.ErrSymlinkedPath):
		return homeNotHere
	case err != nil:
		return homeUnknown
	case atPath:
		return homeHere
	case movedFrom(ctx, admin, adminPath, w.root, state.WorktreePath):
		return homeMovedHere
	default:
		return homeNotHere
	}
}

// movedFrom reports whether the worktree at root, holding the home's marker,
// is the home moved from recorded: git's record of the worktree (its admin
// directory's gitdir file) names root, which a copy of the home does not, and
// recorded is no longer the home's: git lists no worktree there, or one with
// another ID (added at the old path after the move).
func movedFrom(ctx context.Context, admin *os.Root, adminPath, root, recorded string) bool {
	data, err := osroot.ReadFileNoFollow(admin, "gitdir")
	if err != nil {
		return false
	}
	gitDir := strings.TrimSpace(string(data))
	if gitDir == "" {
		return false
	}
	if !filepath.IsAbs(gitDir) {
		// worktree.useRelativePaths records it relative to the admin directory.
		gitDir = filepath.Join(adminPath, gitDir)
	}
	if !paths.SameDir(gitDir, filepath.Join(root, ".git")) {
		return false
	}
	registered, err := gitrepo.ListWorktreePaths(ctx, root)
	if err != nil {
		return false
	}
	for _, p := range registered {
		if !paths.SameDir(p, recorded) {
			continue
		}
		id, err := paths.GetWorktreeID(p)
		return err == nil && id != filepath.Base(adminPath)
	}
	return true
}

// followMovedHome repoints state at root when root is its home moved there
// (homeMovedHere), keeping WorktreeID, which `git worktree move` keeps too,
// and returns the verdict. Only the worktree git lists as the home can claim
// it, so two hooks following the same move converge.
func followMovedHome(ctx context.Context, state *SessionState, root string) homeVerdict {
	verdict := homeAt(ctx, state, root)
	if verdict == homeMovedHere {
		logging.Info(logging.WithComponent(ctx, "session"), "following a moved home worktree",
			slog.String("session_id", state.SessionID),
			slog.String("from", state.WorktreePath),
			slog.String("to", root))
		state.WorktreePath = root
	}
	return verdict
}

// rehome makes the worktree at root, which git added at state's home path
// after removing the home (homeReplaced), the session's home: the agent
// resumed there. What the removed worktree held is gone with it: its pending
// files and their hashes, and the turns no commit carried, which would
// otherwise condense into this worktree's next commit. Tokens are cumulative
// and kept, and background tasks launched before now finish on their own but
// claim nothing here (RehomedAt). The caller moves BaseCommit to root's HEAD.
func rehome(ctx context.Context, state *SessionState, root string) {
	marker, err := MarkWorktree(ctx, root, state.WorktreeID)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "session"), "could not mark the worktree at the session's home path; not re-homing",
			slog.String("session_id", state.SessionID),
			slog.String("worktree", root),
			slog.String("error", err.Error()))
		return
	}
	logging.Info(logging.WithComponent(ctx, "session"), "re-homing session in a worktree re-added at its home path",
		slog.String("session_id", state.SessionID),
		slog.String("worktree", root),
		slog.Int("dropped_files", len(state.FilesTouched)))
	state.WorktreeIncarnation = marker
	state.FilesTouched, state.TouchedFileHashes = nil, nil
	state.LastCheckpointID = ""
	// CheckpointIDs stays: the checkpoints made from the removed worktree
	// are this session's, in this repository's store, and still come before
	// its next one.
	state.StepCount = 0
	// A turn that ended here before this one found no confirmed home and
	// left the session's stored copy here; it holds the removed home's turns.
	if entireRoot, err := entiredir.OpenAtForRead(root); err == nil {
		clearStagedFilesIn(ctx, entireRoot, state.SessionID, root)
	} else if !errors.Is(err, fs.ErrNotExist) {
		logging.Warn(logging.WithComponent(ctx, "session"), "could not open the re-added worktree's .entire; a stored copy left there stays",
			slog.String("session_id", state.SessionID),
			slog.String("worktree", root),
			slog.String("error", err.Error()))
	}
	if pos, ok := currentTranscriptPosition(state); ok {
		state.AdvanceDisplayWindow(pos)
	} else {
		// Re-homed anyway: left at the removed worktree, the session could
		// link nothing here. Its earlier turns stay in the window and go
		// with this worktree's next checkpoint.
		logging.Info(logging.WithComponent(ctx, "session"), "re-homed session's transcript position unknown; its earlier turns stay in the next checkpoint",
			slog.String("session_id", state.SessionID))
	}
	now := time.Now()
	state.RehomedAt = &now
}

// currentTranscriptPosition returns the end of state's live transcript in the
// agent's own position units, when the agent can tell.
func currentTranscriptPosition(state *SessionState) (int, bool) {
	ag, err := agent.GetByAgentType(state.AgentType)
	if err != nil {
		return 0, false
	}
	analyzer, ok := agent.AsTranscriptAnalyzer(ag)
	if !ok {
		return 0, false
	}
	transcriptPath, err := resolveTranscriptPath(state)
	if err != nil {
		return 0, false
	}
	pos, err := analyzer.GetTranscriptPosition(transcriptPath)
	if err != nil {
		return 0, false
	}
	return pos, true
}

// stampLinkedHome gives a linked-worktree session homed before markers were
// kept its home's marker, at a turn starting there, so it can follow the home
// from then on.
func stampLinkedHome(ctx context.Context, state *SessionState, root string) {
	if state.WorktreeID == "" || state.WorktreeIncarnation != "" || !homedAt(state, root) {
		return
	}
	if worktreeID, err := paths.GetWorktreeID(root); err != nil || worktreeID != state.WorktreeID {
		return
	}
	marker, err := MarkWorktree(ctx, root, state.WorktreeID)
	if err != nil {
		logging.Debug(logging.WithComponent(ctx, "session"), "could not mark the session's home worktree",
			slog.String("session_id", state.SessionID),
			slog.String("error", err.Error()))
		return
	}
	state.WorktreeIncarnation = marker
}

// HomeReplaced reports whether the linked worktree now at state's recorded
// home path is known not to be its home: git removed the home and added
// another worktree there. Unknown (no marker, a failed check) is false.
func HomeReplaced(ctx context.Context, state *SessionState) bool {
	return homeAt(ctx, state, state.WorktreePath) == homeReplaced
}

// ResolveSessionHomeWorktree returns the root of sessionID's home worktree in
// the repository the process is in, for a hook that fired where there is no
// work tree (a bare-clone root) and so has to act from the session's home.
//
// The home must be confirmed, not guessed, since the hook then runs there. The
// recorded path is data, so it only selects an entry from `git worktree list`
// (the path git printed is the one returned), which must be a real directory
// holding the session's marker: one git added at the path after the home was
// moved or removed has another ID or marker and is not the home. A home `git
// worktree move` took elsewhere is found by its marker instead. A session with
// no marker is not followed: git gives a removed worktree's path and ID to the
// next one added there, so nothing else tells the home from its replacement.
// A bare repository has no main worktree, so every home reached from one is a
// linked worktree, and a session saved before markers gets one at its next
// turn at home (stampLinkedHome). The list is judged by confirmedHome, and
// only a home its marker confirms (homeByMarker) is followed.
//
// Read-only: it neither locks nor changes session state, and a stale session
// counts as absent rather than being cleaned up here. ok is false whenever the
// home cannot be confirmed.
func ResolveSessionHomeWorktree(ctx context.Context, sessionID string) (string, bool) {
	logCtx := logging.WithComponent(ctx, "session")
	state, ok := loadFollowableSession(ctx, sessionID)
	if !ok {
		return "", false
	}
	// Listed from where the hook fired rather than from the common dir: under
	// safe.bareRepository=explicit git accepts a bare-clone root's .git file
	// but refuses discovery from inside the bare repository itself.
	cwd, err := os.Getwd() //nolint:forbidigo // the directory the hook fired in, which git resolved as this repository
	if err != nil {
		return "", false
	}
	registered, err := gitrepo.ListWorktreePaths(ctx, cwd)
	if err != nil {
		logging.Debug(logCtx, "session home: git worktree list failed", slog.String("error", err.Error()))
		return "", false
	}
	home, proof := confirmedHome(ctx, state, registered)
	if proof != homeByMarker {
		return "", false
	}
	return home, true
}

// homeProof is how confirmedHome confirmed a session's home.
type homeProof int

const (
	// homeNotConfirmed: no registered worktree is the home.
	homeNotConfirmed homeProof = iota
	// homeByPath: the worktree at the recorded path has the home's ID, but
	// its marker could not say: the session has none, or the check failed.
	// git gives a removed worktree's path and ID to the next one added
	// there, so this cannot tell the home from such a replacement.
	homeByPath
	// homeByMarker: the worktree holds the home's marker, at the recorded
	// path or moved from it.
	homeByMarker
)

// SessionMatchesWorktree checks a read-only state snapshot against the current
// checkout, including linked worktree moves and re-used paths.
func SessionMatchesWorktree(ctx context.Context, state *SessionState, root string) bool {
	verdict := homeAt(ctx, state, root)
	return verdict == homeMovedHere || (isSessionHomeWorktree(root, state) && homeAtPath(state, root, verdict))
}

// homeAtPath reports whether the worktree at root, state's recorded home path,
// is its home, given its marker verdict (homeAt). The marker decides when it
// can; when it can't (no marker, or a failed check), the path and the
// worktree ID do, so a check that fails falls back to the path rule rather
// than to "not the home". A worktree git added at the path after the home
// moved has another ID, which homeAt also reports as unknown, so it is not
// the home.
func homeAtPath(state *SessionState, root string, verdict homeVerdict) bool {
	switch verdict {
	case homeHere:
		return true
	case homeUnknown:
		id, err := paths.GetWorktreeID(root)
		return err == nil && id == state.WorktreeID
	case homeMovedHere, homeNotHere, homeReplaced:
	}
	return false
}

// confirmedHome returns, from registered (`git worktree list` for this
// repository), the worktree that is state's home.
//
// The recorded path is data, so it only selects an entry from registered (the
// path git printed is the one returned), which must be a real directory and,
// for a session with a marker, the worktree holding it: one git added at the
// path after the home was moved or removed has another ID or marker and is not
// the home. A home `git worktree move` took elsewhere is found by its marker
// instead. A session with no marker (the main worktree, or one homed before
// markers), or one whose marker check fails, is confirmed by its path and
// worktree ID alone (homeAtPath).
//
// proof says how. A caller that runs a hook in the home (the bare-root lookup)
// needs homeByMarker, since a worktree git re-added at the home's path passes
// homeByPath. The stored transcript copy takes either: refusing a home whose
// marker can't be read would put the copy where later reads, once the marker
// reads again, never look.
func confirmedHome(ctx context.Context, state *SessionState, registered []string) (string, homeProof) {
	if !filepath.IsAbs(state.WorktreePath) {
		return "", homeNotConfirmed
	}
	want := filepath.Clean(state.WorktreePath)
	var moved []string
	for _, p := range registered {
		if !filepath.IsAbs(p) {
			continue
		}
		if info, err := os.Lstat(p); err != nil || !info.IsDir() {
			continue
		}
		verdict := homeAt(ctx, state, p)
		if verdict == homeMovedHere {
			moved = append(moved, p)
			continue
		}
		if filepath.Clean(p) != want || !homeAtPath(state, p, verdict) {
			continue
		}
		if verdict == homeHere {
			return p, homeByMarker
		}
		return p, homeByPath
	}
	if len(moved) == 1 {
		return moved[0], homeByMarker
	}
	return "", homeNotConfirmed
}

// SessionHomeAt reports whether root, the worktree a hook moved into, is
// sessionID's home by its marker: the home at its recorded path, or moved
// there by `git worktree move`. It closes the gap between resolving the home
// and moving into it, in which the home could be removed and another worktree
// added at its path. Read-only, like ResolveSessionHomeWorktree.
func SessionHomeAt(ctx context.Context, sessionID, root string) bool {
	state, ok := loadFollowableSession(ctx, sessionID)
	if !ok {
		return false
	}
	verdict := homeAt(ctx, state, root)
	return verdict == homeHere || verdict == homeMovedHere
}

// loadFollowableSession loads sessionID's state, read-only, when it names a
// home a hook from a bare repository may follow: fresh, with an absolute
// recorded path and a marker.
func loadFollowableSession(ctx context.Context, sessionID string) (*SessionState, bool) {
	store, err := session.NewStateStore(ctx)
	if err != nil {
		return nil, false
	}
	state, err := store.LoadReadOnly(ctx, sessionID)
	if err != nil || state == nil || state.IsStale() || !filepath.IsAbs(state.WorktreePath) {
		return nil, false
	}
	if state.WorktreeID == "" || state.WorktreeIncarnation == "" {
		return nil, false
	}
	return state, true
}
