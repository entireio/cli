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

// Homeless pointers go to their own directory, which selection (and binaries
// that predate it) never read, and record the session end.
func TestHomelessPointer_SeparateDir(t *testing.T) {
	cfg := globalOn(t)
	ctx := context.Background()
	record(ctx, HomelessSessionStart, ownerA, t0)
	record(ctx, HomelessTurnStart, ownerA, t0.Add(time.Minute))

	if _, err := os.Stat(filepath.Join(cfg, crossRepoPointersDir)); !os.IsNotExist(err) {
		t.Fatalf("homed pointer directory touched: %v", err)
	}
	if got := readCrossRepoPointers(); len(got) != 0 {
		t.Fatalf("selection reads homeless pointers: %+v", got)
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

// A v0.13.7 binary writes its pointers (same file name scheme, older struct)
// only to session-owners: a homeless pointer of the same session and owner
// keeps its fields, and v0.13.7's reader of that directory sees no
// homeless session.
func TestHomelessPointer_V0137WriterDoesNotClobber(t *testing.T) {
	cfg := globalOn(t)
	ctx := context.Background()
	record(ctx, HomelessTurnStart, ownerA, t0)

	old := v0137Pointer{SessionID: "s1", Owner: ownerA, Worktree: "/repo"}
	name := crossRepoPointerName(crossRepoPointer{SessionID: old.SessionID, Owner: old.Owner})
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	homed := filepath.Join(cfg, crossRepoPointersDir)
	if err := os.MkdirAll(homed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homed, name), data, 0o600); err != nil {
		t.Fatal(err)
	}

	got := readHomeless(t)
	if len(got) != 1 || !got[0].UpdatedAt.Equal(t0) || got[0].Worktree != "" {
		t.Fatalf("homeless pointer changed: %+v", got)
	}
	entries, err := os.ReadDir(homed)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(homed, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var p v0137Pointer
		if err := json.Unmarshal(raw, &p); err != nil || p.Worktree == "" {
			t.Fatalf("v0.13.7 would read a homeless pointer: %s", raw)
		}
	}
}

// Claude Code's /clear starts a new session in the same process without a
// session end: the older session ends when its owner records the new one.
func TestHomelessEnded_ClearWithoutSessionEnd(t *testing.T) {
	t.Parallel()
	old := crossRepoPointer{SessionID: "s1", AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, UpdatedAt: t0}
	cleared := crossRepoPointer{SessionID: "s2", AgentType: agent.AgentTypeClaudeCode, Owner: ownerA, UpdatedAt: t0.Add(time.Minute)}
	other := crossRepoPointer{SessionID: "s3", AgentType: agent.AgentTypeClaudeCode, Owner: ownerB, UpdatedAt: t0.Add(time.Hour)}
	all := []crossRepoPointer{old, cleared, other}
	if !homelessPointerEnded(old, all, allAlive) {
		t.Fatal("the session before /clear is still live")
	}
	if homelessPointerEnded(cleared, all, allAlive) {
		t.Fatal("the new session ended")
	}
	// Another owner's newer session ends nothing.
	if homelessPointerEnded(old, []crossRepoPointer{old, other}, allAlive) {
		t.Fatal("another owner's session ended this one")
	}
	old.Ended = true
	if !homelessPointerEnded(old, []crossRepoPointer{old}, allAlive) {
		t.Fatal("a recorded session end is ignored")
	}
	dead := func(proclive.Identity) proclive.Liveness { return proclive.LivenessDead }
	if !homelessPointerEnded(cleared, all, dead) {
		t.Fatal("a session of an exited owner is not ended")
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
	gcHomelessPointers(root, crossRepoPointer{SessionID: "current", Owner: ownerA}, now, allAlive)
	if got := len(readNamedCrossRepoPointersIn(root, 0)); got != total-crossRepoGCMaxFiles {
		t.Fatalf("after a bounded pass %d pointers remain, want %d", got, total-crossRepoGCMaxFiles)
	}
	gcHomelessPointers(root, crossRepoPointer{SessionID: "current", Owner: ownerA}, now, allAlive)
	if got := len(readNamedCrossRepoPointersIn(root, 0)); got != 0 {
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
	gcHomelessPointers(root, current, now, allAlive)
	var kept []string
	for _, p := range readNamedCrossRepoPointersIn(root, 0) {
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
		gcHomelessPointers(root, crossRepoPointer{SessionID: "current", Owner: ownerA}, now, allAlive)
	}
	if got := len(readNamedCrossRepoPointersIn(root, 0)); got != retained {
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
