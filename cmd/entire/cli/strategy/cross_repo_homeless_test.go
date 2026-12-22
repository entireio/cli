package strategy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func allAlive(proclive.Identity) proclive.Liveness { return proclive.LivenessAlive }

// globalOn points the user config at a fresh directory with global enable on
// and returns it.
func globalOn(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, dir)
	if err := os.WriteFile(filepath.Join(dir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readHomeless(t *testing.T) []crossRepoPointer {
	t.Helper()
	root, err := openCrossRepoPointers(crossRepoHomelessDir, false)
	if err != nil {
		return nil
	}
	defer root.Close()
	return readCrossRepoPointersIn(root)
}

func record(ctx context.Context, kind HomelessEventKind, owner proclive.Identity, at time.Time) {
	RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: kind, AgentType: agent.AgentTypeClaudeCode, Owner: owner, Now: at})
}

// Homeless pointers go to their own directory, which the homed pointer reader
// (and v0.13.7 and older) skip, and record the session end.
func TestHomelessPointer_SeparateDir(t *testing.T) {
	cfg := globalOn(t)
	ctx := context.Background()
	record(ctx, HomelessSessionStart, ownerA, t0)
	record(ctx, HomelessTurnStart, ownerA, t0.Add(time.Minute))

	if _, err := os.Stat(filepath.Join(cfg, crossRepoPointersDir)); !os.IsNotExist(err) {
		t.Fatalf("homed pointer directory touched: %v", err)
	}
	if got := readCrossRepoPointers(); len(got) != 0 {
		t.Fatalf("homed pointer reader returns homeless pointers: %+v", got)
	}
	got := readHomeless(t)
	if len(got) != 1 {
		t.Fatalf("got %d homeless pointers, want 1", len(got))
	}
	p := got[0]
	if p.Worktree != "" || !p.UpdatedAt.Equal(t0.Add(time.Minute)) || p.Ended {
		t.Fatalf("pointer = %+v", p)
	}

	record(ctx, HomelessTurnEnd, ownerA, t0.Add(2*time.Minute))
	record(ctx, HomelessSessionEnd, ownerA, t0.Add(3*time.Minute))
	p = readHomeless(t)[0]
	if !p.Ended || !p.UpdatedAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("after session end: %+v", p)
	}
}

// Without global enable nothing is written.
func TestHomelessPointer_GlobalOffWritesNothing(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, cfg)
	record(context.Background(), HomelessTurnStart, ownerA, t0)
	if entries, _ := os.ReadDir(cfg); len(entries) != 0 { //nolint:errcheck // empty on error
		t.Fatalf("config dir written: %v", entries)
	}
}

// v0.13.7's pointer, as its writer encodes it.
type v0137Pointer struct {
	SessionID string            `json:"session_id"`
	AgentType types.AgentType   `json:"agent,omitempty"`
	Owner     proclive.Identity `json:"owner"`
	Worktree  string            `json:"worktree"`
}

// A v0.13.7 binary reads pointers only from session-owners and needs a
// worktree to use one. Homeless pointers stay out of that directory, and
// decoded with v0.13.7's struct they carry no worktree, so that binary never
// treats a homeless session as one of its own.
func TestHomelessPointer_InvisibleToV0137(t *testing.T) {
	cfg := globalOn(t)
	ctx := context.Background()
	for i, kind := range []HomelessEventKind{HomelessSessionStart, HomelessTurnStart, HomelessTurnEnd} {
		record(ctx, kind, ownerA, t0.Add(time.Duration(i)*time.Minute))
	}

	if entries, err := os.ReadDir(filepath.Join(cfg, crossRepoPointersDir)); err == nil && len(entries) > 0 {
		t.Fatalf("homeless events wrote %d pointer(s) where v0.13.7 reads", len(entries))
	}
	homeless := filepath.Join(cfg, crossRepoHomelessDir)
	entries, err := os.ReadDir(homeless)
	entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool { return e.Name() == homelessLockName })
	if err != nil || len(entries) != 1 {
		t.Fatalf("homeless pointers: %v, %v", entries, err)
	}
	raw, err := os.ReadFile(filepath.Join(homeless, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var old v0137Pointer
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.SessionID != "s1" || old.Worktree != "" {
		t.Fatalf("decoded as v0.13.7: %+v", old)
	}
}

// One owner process can run several sessions at once (Cursor IDE chats), so
// a newer session of the same owner ends nothing: GC keeps both until one
// records its end or the owner exits.
func TestHomelessGC_KeepsConcurrentSessionsOfOneOwner(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	first := crossRepoPointer{SessionID: "conv-1", AgentType: agent.AgentTypeCursor, Owner: ownerA, UpdatedAt: t0}
	second := crossRepoPointer{SessionID: "conv-2", AgentType: agent.AgentTypeCursor, Owner: ownerA, UpdatedAt: t0.Add(time.Minute)}
	for _, p := range []crossRepoPointer{first, second} {
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	gcHomelessPointers(context.Background(), root, second, second.UpdatedAt, allAlive)
	if got := len(readCrossRepoPointersIn(root)); got != 2 {
		t.Fatalf("%d pointers remain, want both sessions of the owner", got)
	}

	if homelessPointerEnded(first, allAlive) {
		t.Fatal("a live session with no recorded end is ended")
	}
	first.Ended = true
	if !homelessPointerEnded(first, allAlive) {
		t.Fatal("a recorded session end is ignored")
	}
	dead := func(proclive.Identity) proclive.Liveness { return proclive.LivenessDead }
	if !homelessPointerEnded(second, dead) {
		t.Fatal("a session of an exited owner is not ended")
	}
}

// GC removes only the pointer state it judged: a pointer rewritten between
// GC's read and its removal (a resume here) stays, while an untouched
// candidate goes.
func TestHomelessGC_KeepsAPointerRewrittenAfterJudging(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	resumed := crossRepoPointer{SessionID: "resumed", Owner: ownerA, Ended: true, UpdatedAt: t0}
	ended := crossRepoPointer{SessionID: "ended", Owner: ownerB, Ended: true, UpdatedAt: t0}
	for _, p := range []crossRepoPointer{resumed, ended} {
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	current := crossRepoPointer{SessionID: "current", Owner: ownerC, UpdatedAt: t0}
	candidates := homelessGCCandidates(root, current, t0, allAlive)
	if len(candidates) != 2 {
		t.Fatalf("%d candidates, want both ended pointers", len(candidates))
	}
	resumed.Ended, resumed.UpdatedAt = false, t0.Add(time.Second)
	if err := writeCrossRepoPointerIn(root, resumed); err != nil {
		t.Fatal(err)
	}
	removeUnchangedHomeless(context.Background(), root, candidates)
	got := readCrossRepoPointersIn(root)
	if len(got) != 1 || got[0].SessionID != "resumed" || got[0].Ended {
		t.Fatalf("pointers after GC = %+v, want only the resumed one", got)
	}
}

// GC never removes the lock file, however old, and removes nothing while
// another process holds the lock (it does not wait past
// homelessLockTimeout).
func TestHomelessGC_LockFile(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	prev := homelessLockTimeout
	homelessLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { homelessLockTimeout = prev })

	ended := crossRepoPointer{SessionID: "ended", Owner: ownerB, Ended: true, UpdatedAt: t0}
	if err := writeCrossRepoPointerIn(root, ended); err != nil {
		t.Fatal(err)
	}
	held, err := flock.AcquireIn(root, homelessLockName)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-homelessPointerMaxAge - time.Hour)
	if err := root.Chtimes(homelessLockName, old, old); err != nil {
		t.Fatal(err)
	}
	current := crossRepoPointer{SessionID: "current", Owner: ownerA, UpdatedAt: now}
	gcHomelessPointers(context.Background(), root, current, now, allAlive)
	if got := len(readCrossRepoPointersIn(root)); got != 1 {
		t.Fatalf("%d pointers after GC with the lock held, want 1 (nothing removed)", got)
	}
	held()

	gcHomelessPointers(context.Background(), root, current, now, allAlive)
	if got := len(readCrossRepoPointersIn(root)); got != 0 {
		t.Fatalf("%d pointers after GC, want 0", got)
	}
	if _, err := root.Lstat(homelessLockName); err != nil {
		t.Fatalf("lock file removed: %v", err)
	}
}

// A record that cannot take the lock within homelessLockTimeout still writes
// its pointer: losing a session start or turn is worse than racing GC.
func TestHomelessPointer_RecordsWhenLockTimesOut(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	prev := homelessLockTimeout
	homelessLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { homelessLockTimeout = prev })
	held, err := flock.AcquireIn(root, homelessLockName)
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	record(context.Background(), HomelessTurnStart, ownerA, t0)
	if got := readHomeless(t); len(got) != 1 || got[0].SessionID != "s1" {
		t.Fatalf("pointers = %+v, want the session's pointer", got)
	}
}

// A session end is sticky: a turn event landing after it (hooks run in
// separate processes) keeps the session ended; only a session start (resume)
// reopens it.
func TestHomelessPointer_EndedIsSticky(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	ended := func() bool {
		t.Helper()
		pointers := readHomeless(t)
		if len(pointers) != 1 {
			t.Fatalf("%d pointers, want 1", len(pointers))
		}
		return pointers[0].Ended
	}
	record(ctx, HomelessSessionStart, ownerA, t0)
	record(ctx, HomelessSessionEnd, ownerA, t0.Add(time.Minute))
	record(ctx, HomelessTurnEnd, ownerA, t0.Add(2*time.Minute))
	if !ended() {
		t.Fatal("a turn end after the session end reopened the session")
	}
	record(ctx, HomelessTurnStart, ownerA, t0.Add(3*time.Minute))
	if !ended() {
		t.Fatal("a turn start after the session end reopened the session")
	}
	record(ctx, HomelessSessionStart, ownerA, t0.Add(4*time.Minute))
	if ended() {
		t.Fatal("a resume left the session ended")
	}
}

// A file in the homeless pointer directory that holds no pointer (a temp file
// left by a killed write) is removed once untouched for homelessPointerMaxAge;
// a recent one stays, since a write may be in progress. Homed GC keeps such
// files, as before.
func TestGC_RemovesStaleUnreadableFiles(t *testing.T) {
	globalOn(t)
	now := time.Now()
	for _, dir := range []string{crossRepoHomelessDir, crossRepoPointersDir} {
		root, err := openCrossRepoPointers(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for _, name := range []string{".tmp-old", ".tmp-new"} {
			if err := root.WriteFile(name, []byte("{trunc"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		old := now.Add(-homelessPointerMaxAge - time.Hour)
		if err := root.Chtimes(".tmp-old", old, old); err != nil {
			t.Fatal(err)
		}
		current := crossRepoPointer{SessionID: "current", Owner: ownerA, UpdatedAt: now}
		if dir == crossRepoHomelessDir {
			gcHomelessPointers(context.Background(), root, current, now, allAlive)
		} else {
			gcCrossRepoPointers(context.Background(), current)
		}
		_, err = root.Lstat(".tmp-old")
		if removed := os.IsNotExist(err); removed != (dir == crossRepoHomelessDir) {
			t.Errorf("%s: stale unreadable file removed = %v", dir, removed)
		}
		if _, err := root.Lstat(".tmp-new"); err != nil {
			t.Errorf("%s: recent unreadable file removed: %v", dir, err)
		}
	}
}

// GC examines at most crossRepoGCMaxFiles pointers per pass; among them it
// removes ended and too old pointers and keeps the current and live
// ones.
func TestGC_Bounds(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	now := t0.Add(homelessPointerMaxAge + time.Hour)
	const total = crossRepoGCMaxFiles + 44
	for i := range total {
		p := crossRepoPointer{SessionID: "old-" + strconv.Itoa(i), Owner: proclive.Identity{PID: 1000 + i, Host: "h"}, UpdatedAt: t0}
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	gcHomelessPointers(context.Background(), root, crossRepoPointer{SessionID: "current", Owner: ownerA}, now, allAlive)
	if got := len(readCrossRepoPointersIn(root)); got != total-crossRepoGCMaxFiles {
		t.Fatalf("after a bounded pass %d pointers remain, want %d", got, total-crossRepoGCMaxFiles)
	}
	gcHomelessPointers(context.Background(), root, crossRepoPointer{SessionID: "current", Owner: ownerA}, now, allAlive)
	if got := len(readCrossRepoPointersIn(root)); got != 0 {
		t.Fatalf("after a second pass %d pointers remain", got)
	}

	current := crossRepoPointer{SessionID: "current", Owner: ownerA, Ended: true, UpdatedAt: now}
	live := crossRepoPointer{SessionID: "live", Owner: ownerB, UpdatedAt: now}
	ended := crossRepoPointer{SessionID: "ended", Owner: ownerC, Ended: true, UpdatedAt: now}
	for _, p := range []crossRepoPointer{current, live, ended} {
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	gcHomelessPointers(context.Background(), root, current, now, allAlive)
	var kept []string
	for _, p := range readCrossRepoPointersIn(root) {
		kept = append(kept, p.SessionID)
	}
	if len(kept) != 2 || !slices.Contains(kept, "current") || !slices.Contains(kept, "live") {
		t.Fatalf("kept %v, want current and live", kept)
	}
}

// Bounded passes sample the whole directory: with far more retained pointers
// than one pass examines, every stale pointer is still removed eventually,
// and no pass reads more than crossRepoGCMaxFiles names.
func TestGC_BoundedPassesReachEveryEntry(t *testing.T) {
	globalOn(t)
	root, err := openCrossRepoPointers(crossRepoHomelessDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	now := t0.Add(homelessPointerMaxAge + time.Hour)
	const retained, stale = 3 * crossRepoGCMaxFiles, 10
	for i := range retained {
		p := crossRepoPointer{SessionID: "live-" + strconv.Itoa(i), Owner: proclive.Identity{PID: 1000 + i, Host: "h"}, UpdatedAt: now}
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	for i := range stale {
		p := crossRepoPointer{SessionID: "old-" + strconv.Itoa(i), Owner: proclive.Identity{PID: 9000 + i, Host: "h"}, UpdatedAt: t0}
		if err := writeCrossRepoPointerIn(root, p); err != nil {
			t.Fatal(err)
		}
	}
	if got := sampleDirNames(root, crossRepoGCMaxFiles); len(got) != crossRepoGCMaxFiles {
		t.Fatalf("sample holds %d names, want %d", len(got), crossRepoGCMaxFiles)
	}
	for range 60 {
		gcHomelessPointers(context.Background(), root, crossRepoPointer{SessionID: "current", Owner: ownerA}, now, allAlive)
	}
	if got := len(readCrossRepoPointersIn(root)); got != retained {
		t.Fatalf("%d pointers remain, want the %d retained ones", got, retained)
	}
}

// `entire disable --global` removes homed and homeless pointers.
func TestClearCrossRepoPointers_RemovesBothDirs(t *testing.T) {
	cfg := globalOn(t)
	record(context.Background(), HomelessTurnStart, ownerA, t0)
	if err := writeCrossRepoPointer(crossRepoPointer{SessionID: "s2", Owner: ownerB, Worktree: "/repo"}); err != nil {
		t.Fatal(err)
	}
	if err := ClearCrossRepoPointers(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{crossRepoPointersDir, crossRepoHomelessDir} {
		if _, err := os.Stat(filepath.Join(cfg, dir)); !os.IsNotExist(err) {
			t.Errorf("%s survived: %v", dir, err)
		}
	}
}

// The session's start time is saved on its first event and kept by every
// later one, a resume included, so its session ref's month never changes.
func TestHomelessPointer_KeepsStartedAt(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	rec := func(kind HomelessEventKind, at time.Time) time.Time {
		started, _ := RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: kind, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: at})
		return started
	}
	start := time.Date(2026, 11, 30, 23, 50, 0, 0, time.UTC)
	if got := rec(HomelessSessionStart, start); !got.Equal(start) {
		t.Fatalf("session start returned %v, want %v", got, start)
	}
	if got := rec(HomelessTurnEnd, start.Add(time.Hour)); !got.Equal(start) {
		t.Fatalf("a turn end past the month boundary returned %v, want %v", got, start)
	}
	if got := rec(HomelessSessionStart, start.Add(2*time.Hour)); !got.Equal(start) {
		t.Fatalf("a resume returned %v, want %v", got, start)
	}
	pointers := readHomeless(t)
	if len(pointers) != 1 || !pointers[0].StartedAt.Equal(start) {
		t.Fatalf("pointers = %+v, want one started at %v", pointers, start)
	}
}

// Without global enable nothing is recorded, and no start time is returned,
// so the hook starts no session ref write.
func TestHomelessPointer_GlobalOffReturnsNoStart(t *testing.T) {
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	got, _ := RecordHomelessOwner(context.Background(), "s1", HomelessEvent{Kind: HomelessTurnEnd, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: t0})
	if !got.IsZero() {
		t.Fatalf("returned %v with global enable off, want zero", got)
	}
}

// The ended flag returned is the pointer's sticky one: a turn end landing
// after the session end still reports ended, and only a resume reopens it.
func TestHomelessPointer_ReturnsStickyEnded(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	rec := func(kind HomelessEventKind, at time.Time) bool {
		_, ended := RecordHomelessOwner(ctx, "s1", HomelessEvent{Kind: kind, AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, Now: at})
		return ended
	}
	if rec(HomelessSessionStart, t0) || rec(HomelessTurnEnd, t0.Add(time.Minute)) {
		t.Fatal("an open session reported ended")
	}
	if !rec(HomelessSessionEnd, t0.Add(2*time.Minute)) {
		t.Fatal("session end did not report ended")
	}
	if !rec(HomelessTurnEnd, t0.Add(3*time.Minute)) {
		t.Fatal("a turn end after the session end reported the session open")
	}
	if rec(HomelessSessionStart, t0.Add(4*time.Minute)) {
		t.Fatal("a resume reported ended")
	}
}

// A session started outside any repository that moved into one fires its
// later hooks there; they still update its homeless pointer (never create
// one), for the same owner only, and resolve the owner only when the session
// has a pointer.
func TestSyncHomelessPointerFromRepo(t *testing.T) {
	globalOn(t)
	ctx := context.Background()
	record(ctx, HomelessSessionStart, ownerA, t0)
	record(ctx, HomelessTurnStart, ownerA, t0.Add(time.Minute))
	record(ctx, HomelessSessionStart, ownerB, t0)
	record(ctx, HomelessTurnStart, ownerB, t0.Add(time.Minute))
	resolveA := func() (proclive.Identity, bool) { return ownerA, true }

	pointerOf := func(owner proclive.Identity) crossRepoPointer {
		t.Helper()
		for _, p := range readHomeless(t) {
			if p.SessionID == "s1" && p.Owner == owner {
				return p
			}
		}
		t.Fatalf("no pointer for owner %+v", owner)
		return crossRepoPointer{}
	}

	SyncHomelessPointerFromRepo(ctx, "s1", HomelessEvent{Kind: HomelessTurnEnd, AgentType: agent.AgentTypeClaudeCode, Now: t0.Add(2 * time.Minute)}, resolveA)
	if got := pointerOf(ownerA); got.TurnState != homelessTurnIdle {
		t.Fatalf("turn end in a repository: turn state %q, want idle", got.TurnState)
	}
	if got := pointerOf(ownerB); got.TurnState != homelessTurnInProgress {
		t.Fatalf("another owner's pointer changed: %q", got.TurnState)
	}

	SyncHomelessPointerFromRepo(ctx, "s1", HomelessEvent{Kind: HomelessTurnStart, AgentType: agent.AgentTypeClaudeCode, TurnID: "turn-2", Now: t0.Add(3 * time.Minute)}, resolveA)
	if got := pointerOf(ownerA); got.TurnState != homelessTurnInProgress || got.TurnID != "turn-2" || !got.TurnStartedAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("turn start in a repository not recorded: %+v", got)
	}

	SyncHomelessPointerFromRepo(ctx, "s1", HomelessEvent{Kind: HomelessSessionEnd, AgentType: agent.AgentTypeClaudeCode, Now: t0.Add(4 * time.Minute)}, resolveA)
	if got := pointerOf(ownerA); !got.Ended || got.TurnState != homelessTurnIdle {
		t.Fatalf("session end in a repository not recorded: %+v", got)
	}

	before := len(readHomeless(t))
	SyncHomelessPointerFromRepo(ctx, "other", HomelessEvent{Kind: HomelessTurnStart, AgentType: agent.AgentTypeClaudeCode}, func() (proclive.Identity, bool) {
		t.Fatal("owner resolved for a session with no homeless pointer")
		return proclive.Identity{}, false
	})
	if got := len(readHomeless(t)); got != before {
		t.Fatalf("a pointer was created: %d -> %d", before, got)
	}
}
