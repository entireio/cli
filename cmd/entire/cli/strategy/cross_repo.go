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
// repository its agent started in (its home, A), or in none: a session
// started outside any repository (homeless) is kept only as a session ref in
// its owner's personal store. When the agent commits in another repository B
// whose Entire git hooks run and whose settings record it, B's commit hooks
// stamp a trailer and store, under it, a marker checkpoint per such session
// naming it. Linking happens only at commit time; the home repository and the
// personal store are read, never written. A commit in a repository without
// Entire's hooks is not linked.
//
// Which sessions: every session an agent names in the committing process's
// environment (agent.CallerSessionCandidates) that is known, so nested agents
// each get theirs. One with live state in B links the normal way; one with a
// pointer naming its home gets a marker; one with a session ref in the
// personal store gets a marker with no home; any other is skipped. Only when
// no agent names a session (an agent that publishes no variable), or none it
// names is known (an OpenCode subagent names its own session, which Entire
// tracks under its parent), does the committing process's ancestry pick a
// homed session (selectCrossRepoPointer).

// crossRepoPointersDir holds one pointer per session and agent process that
// started a turn with global enable on, named by a hash of both: one process
// (OpenCode) may host several sessions.
const crossRepoPointersDir = "session-owners"

// legacyHomelessPointersDir held pointers of sessions started outside any
// repository, written by binaries before session refs replaced them. Nothing
// reads it; it is removed (RemoveLegacyHomelessPointers).
const legacyHomelessPointersDir = "session-owners-homeless"

// crossRepoGCMaxFiles bounds the pointers one GC pass examines, so a hook
// never pays for an arbitrarily large directory.
const crossRepoGCMaxFiles = 256

// crossRepoPointer is what a commit hook in another repository needs to find
// the session its committing agent belongs to.
type crossRepoPointer struct {
	SessionID string            `json:"session_id"`
	AgentType types.AgentType   `json:"agent,omitempty"`
	Owner     proclive.Identity `json:"owner"`
	Worktree  string            `json:"worktree"`
}

// crossRepoPointerName is the pointer file name for a session and its owner: a
// hash of the session ID and every identity field Depth matches on, so a
// recycled PID files elsewhere.
func crossRepoPointerName(p crossRepoPointer) string {
	owner := p.Owner
	sum := sha256.Sum256([]byte(p.SessionID + "\x00" + owner.Host + "\x00" + owner.Boot + "\x00" + strconv.Itoa(owner.PID) + "\x00" + owner.Start))
	return hex.EncodeToString(sum[:16]) + ".json"
}

// openCrossRepoPointers opens crossRepoPointersDir under the user config
// root, creating both when create is set.
func openCrossRepoPointers(create bool) (*os.Root, error) {
	const dir = crossRepoPointersDir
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
	root, err := openCrossRepoPointers(true)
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
	named := readCrossRepoDirIn(root, 0)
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
// limit is positive.
func readCrossRepoDirIn(root *os.Root, limit int) []namedCrossRepoPointer {
	var names []string
	if limit > 0 {
		names = sampleDirNames(root, limit)
	} else {
		entries, err := osroot.ReadDirNoSymlinks(root, ".")
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
	}
	pointers := make([]namedCrossRepoPointer, 0, len(names))
	for _, name := range names {
		if p, ok := readCrossRepoPointerIn(root, name); ok {
			pointers = append(pointers, namedCrossRepoPointer{crossRepoPointer: p, name: name})
		}
	}
	return pointers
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
	root, err := openCrossRepoPointers(false)
	if err != nil {
		return
	}
	defer root.Close()
	check := proclive.NewChecker()
	for _, p := range readCrossRepoDirIn(root, crossRepoGCMaxFiles) {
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

// ClearCrossRepoPointers removes every pointer, and the legacy homeless
// ones (`entire disable --global`).
func ClearCrossRepoPointers() error {
	parent, err := userdirs.ConfigRootForRead()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err //nolint:wrapcheck // userdirs names the directory
	}
	for _, dir := range []string{crossRepoPointersDir, legacyHomelessPointersDir} {
		if err := osroot.RemoveAllNoSymlinks(parent, dir); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}
	return nil
}

// RemoveLegacyHomelessPointers removes the homeless pointers older binaries
// wrote (legacyHomelessPointersDir), which nothing reads. A session start
// outside any repository calls it; with nothing there it costs one lstat.
// Best effort.
func RemoveLegacyHomelessPointers(ctx context.Context) {
	parent, err := userdirs.ConfigRootForRead()
	if err != nil {
		return
	}
	if _, err := osroot.LstatNoSymlinks(parent, legacyHomelessPointersDir); err != nil {
		return
	}
	if err := osroot.RemoveAllNoSymlinks(parent, legacyHomelessPointersDir); err != nil {
		logging.Debug(logging.WithComponent(ctx, "cross-repo"), "could not remove the legacy homeless session pointers",
			slog.String("error", err.Error()))
	}
}

// crossRepoEvidence is what identifies the session behind a commit no agent
// names in the environment: the owner's position in the committing process's
// ancestry (-1 when it is not an ancestor), and, consulted only when one
// owner hosts several sessions, whether a session is active.
type crossRepoEvidence struct {
	depth  func(proclive.Identity) int
	active func(crossRepoPointer) bool
}

// selectCrossRepoPointer picks, by ancestry, the pointer of the session
// making a commit no agent names in the environment (an agent that publishes
// no session variable), or nil. A wrong link is worse than none: only a
// pointer whose owner is an ancestor of the commit counts, and the ancestor
// pointers must name one session. An owner that hosts the user's terminals
// (an IDE) proves nothing by ancestry, so its pointers do not count. When one
// owner hosts several sessions (OpenCode), only its active sessions count,
// and more than one leaves the commit unlinked.
func selectCrossRepoPointer(pointers []crossRepoPointer, ev crossRepoEvidence) *crossRepoPointer {
	var ancestors []crossRepoPointer
	for _, p := range pointers {
		if ev.depth(p.Owner) >= 0 && !ownerHostsUserTerminals(p.AgentType) {
			ancestors = append(ancestors, p)
		}
	}
	if found := uniqueSession(ancestors, func(crossRepoPointer) bool { return true }); found != nil {
		return found
	}
	if !oneOwner(ancestors) || ev.active == nil {
		return nil
	}
	return uniqueSession(ancestors, ev.active)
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

// commitEvidence gathers the ancestry evidence of the process making this
// commit.
func commitEvidence(ctx context.Context) crossRepoEvidence {
	ancestry, ok := commitAncestry(ctx)
	depth := func(proclive.Identity) int { return -1 }
	if ok {
		depth = ancestry.Depth
	}
	active := func(p crossRepoPointer) bool {
		state := loadPointerHome(ctx, &p)
		return state != nil && state.Phase.IsActive()
	}
	return crossRepoEvidence{depth: depth, active: active}
}

// crossRepoSource is a session from outside this repository that a commit
// here is linked to: one homed in another repository, or one started outside
// any (homeless, HomeWorktree ""). Prepare-commit-msg records the sources it
// resolved with its trailer (stampedSessions.CrossRepo), and post-commit
// writes their markers from that record without resolving again.
type crossRepoSource struct {
	SessionID string          `json:"session_id"`
	Agent     types.AgentType `json:"agent,omitempty"`
	// AgentName is the agent's registry name, set for a homeless session:
	// with SessionID it keys the session's ref in the personal store.
	AgentName types.AgentName `json:"agent_name,omitempty"`
	// HomeWorktree is the home repository's worktree; empty for a homeless
	// session. A local path: the record stays in this worktree's git
	// directory and never reaches checkpoint metadata (crossRepoHomeID).
	HomeWorktree string `json:"home_worktree,omitempty"`
}

// homeless reports whether the session started outside any repository.
func (s crossRepoSource) homeless() bool { return s.HomeWorktree == "" }

// claimResolver is what resolveClaims reads, swappable in tests.
type claimResolver struct {
	// local reports whether this repository holds live state for a session.
	local func(sessionID string) bool
	// pointers are the homed sessions' pointers.
	pointers []crossRepoPointer
	// home reads a pointer's session state in its home repository, or nil
	// when that is this repository or the session is not there.
	home func(*crossRepoPointer) *SessionState
	// homeless reports, by checkpoint.SessionRefKey, which claims have a
	// session ref in the personal store.
	homeless func([]agent.CallerSessionCandidate) map[string]bool
}

// resolveClaims returns a source for every session claims name that lives
// outside this repository and is known: homed in another repository (a
// pointer names it and its home holds it), or homeless (the personal store
// holds its session ref). A session with live state here is left to the
// normal path; an unknown one is skipped.
func resolveClaims(claims []agent.CallerSessionCandidate, r claimResolver) []crossRepoSource {
	var sources []crossRepoSource
	var rest []agent.CallerSessionCandidate
	seen := make(map[string]bool, len(claims))
	for _, c := range claims {
		if seen[c.SessionID] {
			continue
		}
		seen[c.SessionID] = true
		if r.local(c.SessionID) {
			continue
		}
		if src := homedClaim(c, r); src != nil {
			sources = append(sources, *src)
			continue
		}
		rest = append(rest, c)
	}
	if len(rest) == 0 {
		return sources
	}
	found := r.homeless(rest)
	for _, c := range rest {
		if key, err := cpkg.SessionRefKey(c.AgentName, c.SessionID); err == nil && found[key] {
			sources = append(sources, crossRepoSource{SessionID: c.SessionID, Agent: c.AgentType, AgentName: c.AgentName})
		}
	}
	return sources
}

// homedClaim returns the source of c's session when a pointer names it, of
// the same agent when both are known, and its home holds it.
func homedClaim(c agent.CallerSessionCandidate, r claimResolver) *crossRepoSource {
	for i := range r.pointers {
		p := &r.pointers[i]
		if p.SessionID != c.SessionID || (p.AgentType != "" && c.AgentType != "" && p.AgentType != c.AgentType) {
			continue
		}
		if home := r.home(p); home != nil {
			return homedSource(home, p)
		}
	}
	return nil
}

// homedSource is the source of home, the session p names, read from its home.
func homedSource(home *SessionState, p *crossRepoPointer) *crossRepoSource {
	worktree := home.WorktreePath
	if worktree == "" {
		worktree = p.Worktree
	}
	return &crossRepoSource{SessionID: home.SessionID, Agent: home.AgentType, HomeWorktree: worktree}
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

// crossRepoCommitSources returns the sessions from outside this repository
// whose agents are making this commit (see the package comment above), or
// none, and whether an agent named them in the environment (claimed) rather
// than ancestry picking one. Ancestry picks a homed session when no agent
// names a session, and also when every named session is unknown here and
// none is live in this repository: an OpenCode subagent names its own
// session, which Entire tracks under its parent. Only with global enable on
// and this repository recorded.
func crossRepoCommitSources(ctx context.Context) (sources []crossRepoSource, claimed bool) {
	if !settings.UserTierEnablesEverywhere(ctx) || !settings.IsSetUpAndEnabled(ctx) {
		return nil, false
	}
	pointers := readCrossRepoPointers()
	if claims := agent.CallerSessionCandidates(); len(claims) > 0 {
		liveHere := make(map[string]bool, len(claims))
		local := func(sessionID string) bool {
			live, ok := liveHere[sessionID]
			if !ok {
				live = hasLiveLocalSession(ctx, sessionID)
				liveHere[sessionID] = live
			}
			return live
		}
		sources := resolveClaims(claims, claimResolver{
			local:    local,
			pointers: pointers,
			home:     func(p *crossRepoPointer) *SessionState { return loadPointerHome(ctx, p) },
			homeless: func(rest []agent.CallerSessionCandidate) map[string]bool { return homelessSessionRefsFor(ctx, rest) },
		})
		if len(sources) > 0 || slices.ContainsFunc(claims, func(c agent.CallerSessionCandidate) bool { return local(c.SessionID) }) {
			return sources, true
		}
	}
	p := selectCrossRepoPointer(pointers, commitEvidence(ctx))
	if p == nil {
		return nil, false
	}
	home := loadPointerHome(ctx, p)
	if home == nil {
		return nil, false
	}
	return []crossRepoSource{*homedSource(home, p)}, false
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

// localSessionMakesCommit reports whether one of this repository's sessions
// made the commit: an agent names it in the environment, or its owner is an
// ancestor of the committing process. Idle, ended or sibling-worktree
// sessions whose agent is not committing do not.
func localSessionMakesCommit(ctx context.Context, sessions []*SessionState) bool {
	claimed := slices.ContainsFunc(agent.CallerSessionCandidates(), func(c agent.CallerSessionCandidate) bool {
		return slices.ContainsFunc(sessions, func(state *SessionState) bool { return state.SessionID == c.SessionID })
	})
	if claimed {
		return true
	}
	ancestry, ok := commitAncestry(ctx)
	if !ok {
		return false
	}
	return slices.ContainsFunc(sessions, func(state *SessionState) bool {
		return state.Owner != nil && ancestry.Depth(*state.Owner) >= 0
	})
}

// crossRepoPendingKey carries a *crossRepoPending through PrepareCommitMsg.
type crossRepoPendingKey struct{}

// crossRepoPending holds the sessions from outside this repository that
// share the commit with this repository's own: the normal path records them
// with its trailer (recordStampedSessions), and when it stamps none,
// finishCrossRepoCommitMsg stamps one for them alone.
type crossRepoPending struct {
	sources []crossRepoSource
	// recorded: a trailer was stamped with sources recorded.
	recorded bool
	// declined: the user declined to link the commit.
	declined bool
}

func withCrossRepoPending(ctx context.Context) context.Context {
	return context.WithValue(ctx, crossRepoPendingKey{}, &crossRepoPending{})
}

func crossRepoPendingFrom(ctx context.Context) *crossRepoPending {
	p, _ := ctx.Value(crossRepoPendingKey{}).(*crossRepoPending) //nolint:errcheck // absent outside PrepareCommitMsg
	return p
}

// markCommitLinkDeclined records that the user declined to link the commit,
// so no trailer is stamped for sessions from outside this repository either.
func markCommitLinkDeclined(ctx context.Context) {
	if p := crossRepoPendingFrom(ctx); p != nil {
		p.declined = true
	}
}

// crossRepoStampKey marks, for recordStampedSessions, the sessions from
// outside this repository a trailer is stamped for alone.
type crossRepoStampKey struct{}

// prepareCrossRepoCommitMsg resolves the sessions from outside this
// repository whose agents are making the commit (crossRepoCommitSources) and
// reports whether the commit is theirs alone, so this repository's sessions
// are not linked to it: then it stamps the trailer for them. When one of this
// repository's sessions also made the commit (localSessionMakesCommit), the
// normal path goes on: sessions an agent named are recorded with its trailer
// (crossRepoPending), and post-commit writes their markers under it beside
// this repository's sessions; a session ancestry picked is dropped, as
// ancestry cannot tell the two apart.
func (s *ManualCommitStrategy) prepareCrossRepoCommitMsg(ctx context.Context, commitMsgFile string, sessions []*SessionState) bool {
	sources, claimed := crossRepoCommitSources(ctx)
	if len(sources) == 0 {
		return false
	}
	if localSessionMakesCommit(ctx, sessions) {
		if p := crossRepoPendingFrom(ctx); p != nil && claimed {
			p.sources = sources
		}
		return false
	}
	stampCrossRepoTrailer(ctx, commitMsgFile, sources)
	return true
}

// finishCrossRepoCommitMsg stamps a trailer for the pending sessions from
// outside this repository when the normal path stamped none for them (no new
// content in this repository's sessions), unless the user declined.
func finishCrossRepoCommitMsg(ctx context.Context, commitMsgFile string) {
	p := crossRepoPendingFrom(ctx)
	if p == nil || len(p.sources) == 0 || p.recorded || p.declined {
		return
	}
	stampCrossRepoTrailer(ctx, commitMsgFile, p.sources)
}

// stampCrossRepoTrailer adds a trailer for sources alone, unless prepare
// already stamped one, recording sources with it.
func stampCrossRepoTrailer(ctx context.Context, commitMsgFile string, sources []crossRepoSource) {
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // path from the git hook
	if err != nil {
		return
	}
	message := string(content)
	rules := messageCommentRules(ctx, message)
	if _, found := stampedTrailer(ctx, message, rules, nil); found {
		return
	}
	cpID, err := id.Generate()
	if err != nil || !recordStampedTrailer(context.WithValue(ctx, crossRepoStampKey{}, sources), cpID) {
		return
	}
	message = addCheckpointTrailerAboveComments(message, cpID, rules)
	if err := os.WriteFile(commitMsgFile, []byte(message), 0o600); err != nil { //nolint:gosec // path from the git hook
		return
	}
	logCtx := logging.WithComponent(ctx, "cross-repo")
	for _, src := range sources {
		logging.Info(logCtx, "prepare-commit-msg: trailer added for a session from outside this repository",
			slog.String("session_id", src.SessionID), slog.String("checkpoint_id", cpID.String()),
			slog.Bool("homeless", src.homeless()))
	}
}

// crossRepoSourcesToRecord returns the sources recordStampedSessions records
// with a trailer, and whether they are the commit's only sessions: those
// stampCrossRepoTrailer stamps for alone, else the pending ones the normal
// path stamps with this repository's sessions, marking them recorded.
func crossRepoSourcesToRecord(ctx context.Context) (sources []crossRepoSource, only bool) {
	if sources, ok := ctx.Value(crossRepoStampKey{}).([]crossRepoSource); ok {
		return sources, true
	}
	if p := crossRepoPendingFrom(ctx); p != nil && len(p.sources) > 0 {
		p.recorded = true
		return p.sources, false
	}
	return nil, false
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

// postCommitCrossRepo writes a marker under cpID for each session from
// outside this repository prepare recorded with the trailer, and reports
// whether they are the commit's only sessions: then this repository's
// sessions are not linked to it. A marker that cannot be written leaves the
// trailer, which readers treat as a commit with no checkpoint.
func (s *ManualCommitStrategy) postCommitCrossRepo(ctx context.Context, repo *git.Repository, commit *object.Commit, cpID id.CheckpointID, worktreePath string, stamp crossRepoStamp) bool {
	if len(stamp.sources) == 0 || !settings.UserTierEnablesEverywhere(ctx) {
		return false
	}
	for i := range stamp.sources {
		src := &stamp.sources[i]
		if err := s.writeCrossRepoMarker(ctx, repo, cpID, src, commit, worktreePath); err != nil {
			logging.Warn(logging.WithComponent(ctx, "cross-repo"), "post-commit: could not link a session from outside this repository",
				slog.String("session_id", src.SessionID), slog.String("error", err.Error()))
			continue
		}
		if src.homeless() {
			linkedHomelessCommit(ctx, *src, worktreePath, cpID, commit.Hash.String())
		}
		linkSessionCopy(ctx, worktreePath, src, cpID)
	}
	return stamp.only
}

// linkedHomelessCommit is called once per homeless session a commit in the
// repository at worktree was linked to (marker cpID): the one place that
// knows which repositories such a session committed in. It only logs today.
func linkedHomelessCommit(ctx context.Context, src crossRepoSource, worktree string, cpID id.CheckpointID, commitSHA string) {
	logging.Debug(logging.WithComponent(ctx, "cross-repo"), "linked a commit to a session started outside any repository",
		slog.String("session_id", src.SessionID), slog.String("agent", string(src.AgentName)),
		slog.String("checkpoint_id", cpID.String()), slog.String("commit", commitSHA),
		slog.Bool("has_worktree", worktree != ""))
}

// writeCrossRepoMarker stores under cpID, on this repository's checkpoint
// ref, a marker session saying src's session made commit here: no
// transcript, prompts or tokens, which stay with the session's home (or, for
// a homeless session, in its owner's personal store). A checkpoint holds one
// slot per session, so several markers, and this repository's own sessions,
// share one trailer.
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
			SessionID: src.SessionID, Agent: src.Agent,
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
