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

// crossRepoGCMaxFiles bounds the pointers one GC pass examines, homed or
// homeless, so a hook never pays for an arbitrarily large directory.
const crossRepoGCMaxFiles = 256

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

	// The fields below are set on homeless pointers only. They are
	// provisional: they may change shape before a session store reads them.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// StartedAt is the session's first recorded event, kept by every later
	// one: its session ref's started_at.
	StartedAt time.Time `json:"started_at,omitzero"`
	Ended     bool      `json:"ended,omitempty"`
	// TurnID, TurnState and TurnStartedAt describe the latest turn: a commit
	// links only while it is in progress (homelessLinkable).
	TurnID        string    `json:"turn_id,omitempty"`
	TurnState     string    `json:"turn_state,omitempty"`
	TurnStartedAt time.Time `json:"turn_started_at,omitzero"`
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
// a repository (readHomelessPointers reads the others).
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

// firstDirNames returns at most limit entry names of root itself, listed in
// batches so no full listing is materialized. Each file is later read with
// ReadFileNoFollow, so a symlinked entry is skipped there.
func firstDirNames(root *os.Root, limit int) []string {
	dir, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer dir.Close()
	names := make([]string, 0, min(limit, crossRepoGCMaxFiles))
	for len(names) < limit {
		batch, err := dir.ReadDir(min(limit-len(names), crossRepoGCMaxFiles))
		for _, entry := range batch {
			names = append(names, entry.Name())
		}
		if err != nil || len(batch) == 0 {
			break
		}
	}
	return names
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
	pointers, _ := readCrossRepoDirIn(root, crossRepoGCMaxFiles)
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
// caller sessions agents published in the environment, the owner's position
// in the committing process's ancestry (-1 when it is not an ancestor),
// consulted only when one owner hosts several sessions, whether a session is
// active, and whether a homeless pointer may be linked (homelessLinkable).
type crossRepoEvidence struct {
	envClaims []agent.CallerSessionCandidate
	depth     func(proclive.Identity) int
	active    func(crossRepoPointer) bool
	linkable  func(crossRepoPointer) bool
}

// claims reports whether the environment names p's session, by ID and, when
// both are known, by agent.
func (ev crossRepoEvidence) claims(p crossRepoPointer) bool {
	return slices.ContainsFunc(ev.envClaims, func(c agent.CallerSessionCandidate) bool {
		return c.SessionID == p.SessionID && (c.AgentType == "" || p.AgentType == "" || c.AgentType == p.AgentType)
	})
}

// selectCrossRepoPointer picks the pointer of the session making this commit,
// or nil, on rules derived from newCommitProvenance but stricter: a wrong
// link is worse than none. Only a pointer whose owner is an ancestor of the commit
// counts: a caller-session variable alone may be inherited from an outer
// agent.
//
// Claimed: when a caller-session variable is present, only the ancestor
// pointers it names (session and agent) count, and they must name one
// session, even when one owner hosts several; a variable naming
// no ancestor pointer leaves the commit unlinked. A nested agent inherits its
// parent's variable (Claude runs OpenCode, which exports none), so the claim
// also fails when another session's owner is nearer the commit than the
// claimed session's owner.
//
// Unclaimed: the ancestor pointers must name one session. An owner that hosts
// the user's terminals (an IDE) proves nothing by ancestry, so its pointers do
// not count. When one owner hosts several sessions (OpenCode), only its active
// sessions count, and more than one leaves the commit unlinked.
//
// A homeless pointer (its session started outside any repository) is only
// ever claimed, never picked by ancestry alone, and only when linkable says
// so. Unclaimed, it still competes, so it leaves the commit unlinked rather
// than let another session take it: with several sessions on one owner and
// no claim, the commit stays unlinked.
func selectCrossRepoPointer(pointers []crossRepoPointer, ev crossRepoEvidence) *crossRepoPointer {
	var ancestors []crossRepoPointer
	for _, p := range pointers {
		if ev.depth(p.Owner) >= 0 {
			ancestors = append(ancestors, p)
		}
	}
	if len(ev.envClaims) > 0 {
		claimed := uniqueSession(ancestors, func(p crossRepoPointer) bool {
			if !ev.claims(p) {
				return false
			}
			return p.Worktree != "" || (ev.linkable != nil && ev.linkable(p))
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
		if found.Worktree == "" {
			return nil
		}
		return found
	}
	if !oneOwner(unclaimed) || ev.active == nil || slices.ContainsFunc(unclaimed, isHomeless) {
		return nil
	}
	return uniqueSession(unclaimed, ev.active)
}

// isHomeless reports whether p is a homeless pointer: its session started
// outside any repository.
func isHomeless(p crossRepoPointer) bool { return p.Worktree == "" }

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
	ancestry, ok := commitAncestry(ctx)
	depth := func(proclive.Identity) int { return -1 }
	if ok {
		depth = ancestry.Depth
	}
	active := func(p crossRepoPointer) bool {
		if p.Worktree == "" {
			return false
		}
		state := loadPointerHome(ctx, &p)
		return state != nil && state.Phase.IsActive()
	}
	return crossRepoEvidence{envClaims: agent.CallerSessionCandidates(), depth: depth, active: active}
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

// crossRepoSource is the session a commit is linked to from another
// repository: one homed in another repository, or one started outside any
// (HomeWorktree "").
type crossRepoSource struct {
	SessionID    string
	Agent        types.AgentType
	TurnID       string
	HomeWorktree string
}

// crossRepoCommitSession returns the session whose agent is making this
// commit when it lives outside this repository (homed in another one or in
// none), or nil. Only with global enable on and this repository recorded.
func crossRepoCommitSession(ctx context.Context) *crossRepoSource {
	if !settings.UserTierEnablesEverywhere(ctx) || !settings.IsSetUpAndEnabled(ctx) {
		return nil
	}
	pointers := append(readCrossRepoPointers(), readHomelessPointers()...)
	ev := commitEvidence(ctx)
	now, check := time.Now(), proclive.NewChecker()
	ev.linkable = func(p crossRepoPointer) bool { return homelessLinkable(p, now, check) }
	p := selectCrossRepoPointer(pointers, ev)
	if p == nil {
		return nil
	}
	return pointerSource(ctx, p)
}

// pointerSource is the session p names: read from its home, or from p itself
// when it is homeless.
func pointerSource(ctx context.Context, p *crossRepoPointer) *crossRepoSource {
	if p.Worktree == "" {
		return &crossRepoSource{SessionID: p.SessionID, Agent: p.AgentType, TurnID: p.TurnID}
	}
	home := loadPointerHome(ctx, p)
	if home == nil {
		return nil
	}
	return &crossRepoSource{SessionID: home.SessionID, Agent: home.AgentType, TurnID: home.TurnID, HomeWorktree: home.WorktreePath}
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
	src := crossRepoCommitSession(ctx)
	if src == nil {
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
	if err != nil || !recordStampedTrailer(withLinkedSessions(ctx, []string{src.SessionID}), cpID) {
		return true
	}
	recordCrossRepoTurn(ctx, cpID, src.TurnID)
	message = addCheckpointTrailerAboveComments(message, cpID, rules)
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from the git hook
		return true
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "prepare-commit-msg: trailer added for a session from outside this repository",
		slog.String("session_id", src.SessionID), slog.String("checkpoint_id", cpID.String()))
	return true
}

// stampedCrossRepoSource returns the session prepare-commit-msg stamped the
// commit for as one from outside this repository, from the sessions it
// recorded with the stamp, or nil. A session with state in this repository
// was stamped by the normal path (its pointer may name another repository
// only because a later turn started there), so it is not cross-repo here.
// stampedTurn, when prepare recorded one, is the turn it chose: a commit
// whose hooks span a turn boundary links the turn it was prepared in.
func stampedCrossRepoSource(ctx context.Context, stampedSessionIDs []string, stampedTurn *string) *crossRepoSource {
	if len(stampedSessionIDs) != 1 || !settings.UserTierEnablesEverywhere(ctx) {
		return nil
	}
	sessionID := stampedSessionIDs[0]
	if hasLiveLocalSession(ctx, sessionID) {
		return nil
	}
	p := stampedPointer(readCrossRepoPointers(), readHomelessPointers(), sessionID, commitEvidence(ctx).depth)
	if p == nil {
		return nil
	}
	src := pointerSource(ctx, p)
	if src != nil && stampedTurn != nil {
		src.TurnID = *stampedTurn
	}
	return src
}

// stampedPointer returns the pointer of sessionID that selection chose at
// prepare-commit-msg: like selection, only a pointer whose owner is in the
// committing process's ancestry, the first such homed one (selection reads
// homed pointers first), else the nearest such homeless one. A session's
// homed pointer outlives its owner until a homed turn start collects it, so
// without the ancestry rule a session resumed outside any repository would
// link through that stale pointer's home and turn.
func stampedPointer(homed, homeless []crossRepoPointer, sessionID string, depth func(proclive.Identity) int) *crossRepoPointer {
	for i := range homed {
		if homed[i].SessionID == sessionID && depth(homed[i].Owner) >= 0 {
			return &homed[i]
		}
	}
	return stampedHomelessPointer(homeless, sessionID, depth)
}

// stampedHomelessPointer returns the homeless pointer of sessionID that
// selection chose at prepare-commit-msg: the one whose owner is in the
// committing process's ancestry (several owners may have recorded a resumed
// session), the nearest if more than one is, or nil.
func stampedHomelessPointer(pointers []crossRepoPointer, sessionID string, depth func(proclive.Identity) int) *crossRepoPointer {
	var chosen *crossRepoPointer
	for i := range pointers {
		p := &pointers[i]
		if p.SessionID != sessionID || depth(p.Owner) < 0 {
			continue
		}
		if chosen == nil || depth(p.Owner) < depth(chosen.Owner) {
			chosen = p
		}
	}
	return chosen
}

// stampedTurnFor is the turn prepare recorded for cpID, or nil.
func stampedTurnFor(turns map[id.CheckpointID]string, cpID id.CheckpointID) *string {
	if turn, ok := turns[cpID]; ok {
		return &turn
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
// stamped the commit for, and reports whether it handled the commit. A
// marker that cannot be written leaves the trailer, which readers treat as a
// commit with no checkpoint.
func (s *ManualCommitStrategy) postCommitCrossRepo(ctx context.Context, repo *git.Repository, commit *object.Commit, cpID id.CheckpointID, worktreePath string, stampedSessionIDs []string, stampedTurn *string) bool {
	src := stampedCrossRepoSource(ctx, stampedSessionIDs, stampedTurn)
	if src == nil {
		return false
	}
	if err := s.writeCrossRepoMarker(ctx, repo, cpID, src, commit, worktreePath); err != nil {
		logging.Warn(logging.WithComponent(ctx, "cross-repo"), "post-commit: could not link a session from outside this repository",
			slog.String("session_id", src.SessionID), slog.String("error", err.Error()))
		return true
	}
	linkSessionCopy(ctx, worktreePath, src, cpID)
	return true
}

// writeCrossRepoMarker stores, on this repository's checkpoint ref, a marker
// checkpoint saying src's session made commit here: no transcript, prompts
// or tokens, which stay with the session's home (or, for a session started
// outside any repository, in its owner's personal store).
func (s *ManualCommitStrategy) writeCrossRepoMarker(ctx context.Context, repo *git.Repository, cpID id.CheckpointID, src *crossRepoSource, commit *object.Commit, worktreePath string) error {
	repoKey := publicRepoKey(ctx, worktreePath)
	// Empty for a homeless session: publicRepoKey("") is "".
	homeID := crossRepoHomeID(publicRepoKey(ctx, src.HomeWorktree))
	store, err := s.getPersistentStore(ctx, repo)
	if err != nil {
		return err
	}
	authorName, authorEmail := GetGitAuthorFromRepo(repo)
	headTree, parentTree := commitAndParentTrees(commit)
	opts := cpkg.WriteOptions{
		CheckpointID: cpID, SessionID: src.SessionID, Strategy: StrategyNameManualCommit,
		Branch: GetCurrentBranchName(repo), FilesTouched: committedFilesExcludingMetadata(filesChangedInCommit(ctx, worktreePath, commit, headTree, parentTree)),
		Agent: src.Agent, AuthorName: authorName, AuthorEmail: authorEmail,
		// The commit's post-commit writes the marker, so it is recorded like
		// any other: the server reads one field for every checkpoint.
		WrittenByCommits: []string{commit.Hash.String()},
		CrossRepo: &cpkg.CrossRepoMarker{
			CommitSHA: commit.Hash.String(), Repo: repoKey, HomeRepoID: homeID,
			SessionID: src.SessionID, Agent: src.Agent, TurnID: src.TurnID,
		},
	}
	if err := store.Write(ctx, condensationSessionWriteRequest(opts)); err != nil {
		return fmt.Errorf("write the marker checkpoint: %w", err)
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "linked a commit to a session from outside this repository",
		slog.String("session_id", src.SessionID), slog.String("checkpoint_id", cpID.String()),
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
