package agentimport

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v6"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cp "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// fakeImporter is the minimal Importer needed to exercise writeSessionState.
type fakeImporter struct{}

func (fakeImporter) Name() string               { return string(agent.AgentNameClaudeCode) }
func (fakeImporter) AgentType() types.AgentType { return agent.AgentTypeClaudeCode }
func (fakeImporter) Discover(_, _ string, _ time.Time, _ []string) ([]SessionFile, error) {
	return nil, nil
}
func (fakeImporter) SplitTurns(_ SessionFile, _ []byte) ([]Turn, error) { return nil, nil }

// runFakeImporter feeds canned Discover/SplitTurns results so Run's full
// per-session path (including the writeSessionState call site) can be exercised.
type runFakeImporter struct {
	files []SessionFile
	turns []Turn
}

func (runFakeImporter) Name() string               { return string(agent.AgentNameClaudeCode) }
func (runFakeImporter) AgentType() types.AgentType { return agent.AgentTypeClaudeCode }
func (f runFakeImporter) Discover(_, _ string, _ time.Time, _ []string) ([]SessionFile, error) {
	return f.files, nil
}
func (f runFakeImporter) SplitTurns(_ SessionFile, _ []byte) ([]Turn, error) { return f.turns, nil }

// importRepo creates an isolated git repo and chdirs into it so session-state
// resolution (git common dir from cwd) targets it. Callers must not use
// t.Parallel (t.Chdir).
func importRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	return dir
}

// loadState reads a session state by id from the current repo's store.
func loadState(t *testing.T, sid string) *session.State {
	t.Helper()
	ctx := context.Background()
	store, err := session.NewStateStore(ctx)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	st, err := store.Load(ctx, sid)
	if err != nil {
		t.Fatalf("Load %s: %v", sid, err)
	}
	return st
}

func TestRun_WritesSessionStateExceptDryRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dryRun    bool
		wantState bool
	}{
		{"writes imported session state", false, true},
		{"dry-run writes nothing", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := importRepo(t)
			testutil.WriteFile(t, dir, "f.txt", "x")
			testutil.GitAdd(t, dir, "f.txt")
			testutil.GitCommit(t, dir, "init")
			transcript := filepath.Join(dir, "session.jsonl")
			if err := os.WriteFile(transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
				t.Fatalf("write transcript: %v", err)
			}
			repo, err := git.PlainOpen(dir)
			if err != nil {
				t.Fatalf("open repo: %v", err)
			}

			ctx := context.Background()
			const sid = "claude-run-session"
			imp := runFakeImporter{
				files: []SessionFile{{Path: transcript, SessionID: sid}},
				turns: []Turn{{UUID: "a", Prompt: "hello", CreatedAt: time.Now().Add(-time.Hour)}},
			}
			if _, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now(), DryRun: tc.dryRun}); err != nil {
				t.Fatalf("Run: %v", err)
			}

			st := loadState(t, sid)
			switch {
			case tc.wantState && (st == nil || st.Kind != session.KindImported):
				t.Fatalf("want imported session state, got %+v", st)
			case !tc.wantState && st != nil:
				t.Fatalf("dry-run must not write session state, got %+v", st)
			}
		})
	}
}

func TestWriteSessionState_CreatesListableImportedState(t *testing.T) {
	dir := importRepo(t)
	ctx := context.Background()
	started := time.Now().Add(-48 * time.Hour)
	ended := started.Add(30 * time.Minute)
	sf := SessionFile{Path: "session.jsonl", SessionID: "claude-basic-session"}
	turns := []Turn{
		{UUID: "a", Prompt: "opening prompt", Model: "claude-x", CreatedAt: started, Tokens: &types.TokenUsage{InputTokens: 10, OutputTokens: 5}},
		{UUID: "b", Prompt: "latest prompt", Model: "claude-x", CreatedAt: ended, Tokens: &types.TokenUsage{InputTokens: 3, OutputTokens: 2}},
	}

	if err := writeSessionState(ctx, fakeImporter{}, sf, turns, true, []id.CheckpointID{DeriveCheckpointID(sf.SessionID, "a"), DeriveCheckpointID(sf.SessionID, "b")}, dir); err != nil {
		t.Fatalf("writeSessionState: %v", err)
	}

	st := loadState(t, sf.SessionID)
	if st == nil {
		t.Fatal("no session state written")
	}
	if st.Kind != session.KindImported {
		t.Errorf("Kind = %q, want %q", st.Kind, session.KindImported)
	}
	if st.BaseCommit != "" {
		t.Errorf("BaseCommit = %q, want empty (never HEAD-pinned)", st.BaseCommit)
	}
	if st.AgentType != agent.AgentTypeClaudeCode {
		t.Errorf("AgentType = %q, want %q", st.AgentType, agent.AgentTypeClaudeCode)
	}
	if !st.StartedAt.Equal(started) || st.EndedAt == nil || !st.EndedAt.Equal(ended) {
		t.Errorf("timestamps = [%v, %v], want [%v, %v] (earliest/latest turn)", st.StartedAt, st.EndedAt, started, ended)
	}
	if st.StepCount != 2 {
		t.Errorf("StepCount = %d, want 2", st.StepCount)
	}
	if got := sessionTokenTotal(st); got != 20 {
		t.Errorf("token total = %d, want 20", got)
	}
	if st.LastPrompt != "latest prompt" {
		t.Errorf("LastPrompt = %q, want the most recent turn's prompt", st.LastPrompt)
	}
}

func TestWriteSessionState_CollapsesAndTruncatesLastPrompt(t *testing.T) {
	dir := importRepo(t)
	ctx := context.Background()

	longPrompt := "please   fix\n\n\tthe   login   bug " + strings.Repeat("x", 300)
	sf := SessionFile{Path: "session.jsonl", SessionID: "claude-long-prompt-session"}
	if err := writeSessionState(ctx, fakeImporter{}, sf, []Turn{{UUID: "a", Prompt: longPrompt, CreatedAt: time.Now()}}, true, []id.CheckpointID{DeriveCheckpointID(sf.SessionID, "a")}, dir); err != nil {
		t.Fatalf("writeSessionState: %v", err)
	}

	got := loadState(t, sf.SessionID).LastPrompt
	if n := utf8.RuneCountInString(got); n > session.MaxLastPromptRunes {
		t.Errorf("LastPrompt rune count = %d, want <= %d", n, session.MaxLastPromptRunes)
	}
	if strings.ContainsAny(got, "\n\t") || strings.Contains(got, "  ") {
		t.Errorf("LastPrompt not whitespace-collapsed: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("LastPrompt should be truncated with ellipsis: %q", got)
	}
}

func TestWriteSessionState_DoesNotClobberLiveSession(t *testing.T) {
	dir := importRepo(t)
	ctx := context.Background()

	const sid = "claude-live-session"
	store, err := session.NewStateStore(ctx)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	live := id.MustCheckpointID("1e1e1e1e1e1e")
	if err := store.Save(ctx, &session.State{SessionID: sid, Phase: session.PhaseActive, StartedAt: time.Now(), LastCheckpointID: live, CheckpointIDs: []id.CheckpointID{live}}); err != nil {
		t.Fatalf("seed live state: %v", err)
	}

	sf := SessionFile{Path: "session.jsonl", SessionID: sid}
	merged := []id.CheckpointID{live, DeriveCheckpointID(sf.SessionID, "a")}
	if err := writeSessionState(ctx, fakeImporter{}, sf, []Turn{{UUID: "a", Prompt: "p", CreatedAt: time.Now()}}, true, merged, dir); err != nil {
		t.Fatalf("writeSessionState: %v", err)
	}

	got := loadState(t, sid)
	if got == nil || got.Kind == session.KindImported || got.Phase != session.PhaseActive || got.LastCheckpointID != live {
		t.Fatalf("import clobbered a live session: %+v", got)
	}
	// Not even the list: imported turns would follow checkpoints of later
	// turns.
	if !slices.Equal(got.CheckpointIDs, []id.CheckpointID{live}) {
		t.Errorf("live session lists %v, want only its own %v", got.CheckpointIDs, live)
	}
}

// A session Entire captured into a checkpoint of its own (its state is not an
// imported one, and lists one) is left out of the import: its first checkpoint
// holds its transcript from the start, and imported turns chained after its
// checkpoints would point back from turn 1 to a checkpoint of a later turn.
func TestRun_SkipsSessionsCapturedLive(t *testing.T) {
	dir, transcript, repo := importFixture(t)
	ctx := context.Background()
	const sid = "claude-captured-session"
	store, err := session.NewStateStoreForWorktree(ctx, dir)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	attached := id.MustCheckpointID("a77ac4ed0001")
	if err := store.Save(ctx, &session.State{SessionID: sid, Phase: session.PhaseEnded, StartedAt: time.Now(), AttachedManually: true, CheckpointIDs: []id.CheckpointID{attached}}); err != nil {
		t.Fatalf("seed attached state: %v", err)
	}
	imp := runFakeImporter{
		files: []SessionFile{{Path: transcript, SessionID: sid}},
		turns: []Turn{{UUID: "a", Prompt: "one", CreatedAt: time.Now().Add(-2 * time.Hour)}, {UUID: "b", Prompt: "two", CreatedAt: time.Now().Add(-time.Hour)}},
	}
	for _, dryRun := range []bool{true, false} {
		res, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now(), DryRun: dryRun})
		if err != nil {
			t.Fatalf("Run (dry run %v): %v", dryRun, err)
		}
		if res.SessionsCaptured != 1 || res.TurnsImported != 0 || res.TurnsSkipped != 0 {
			t.Errorf("dry run %v: result %+v, want the session counted as captured and no turns", dryRun, res)
		}
	}
	stores, err := cp.Open(ctx, repo, cp.OpenOptions{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if infos, err := stores.Persistent.List(ctx); err != nil || len(infos) != 0 {
		t.Errorf("checkpoints = %v (err %v), want none written", infos, err)
	}
	if st := loadState(t, sid); st == nil || st.Kind.IsImported() || !slices.Equal(st.CheckpointIDs, []id.CheckpointID{attached}) {
		t.Errorf("state = %+v, want the attached state untouched", st)
	}
}

// A live session that has no checkpoint yet (it changed no file, say) holds
// its turns nowhere else, so import still writes them, and the live state's
// list takes them: its next checkpoint then follows the imported turns.
func TestRun_ImportsALiveSessionWithoutACheckpoint(t *testing.T) {
	dir, transcript, repo := importFixture(t)
	ctx := context.Background()
	const sid = "claude-uncaptured-session"
	store, err := session.NewStateStoreForWorktree(ctx, dir)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	if err := store.Save(ctx, &session.State{SessionID: sid, Phase: session.PhaseIdle, StartedAt: time.Now()}); err != nil {
		t.Fatalf("seed live state: %v", err)
	}
	imp := runFakeImporter{
		files: []SessionFile{{Path: transcript, SessionID: sid}},
		turns: []Turn{{UUID: "a", Prompt: "one", CreatedAt: time.Now().Add(-2 * time.Hour)}, {UUID: "b", Prompt: "two", CreatedAt: time.Now().Add(-time.Hour)}},
	}
	res, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now()})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.SessionsCaptured != 0 || res.TurnsImported != 2 {
		t.Errorf("result %+v, want both turns imported", res)
	}
	st := loadState(t, sid)
	if st == nil || st.Kind.IsImported() || st.Phase != session.PhaseIdle {
		t.Fatalf("state = %+v, want the live state kept", st)
	}
	if want := []id.CheckpointID{DeriveCheckpointID(sid, "a"), DeriveCheckpointID(sid, "b")}; !slices.Equal(st.CheckpointIDs, want) {
		t.Errorf("live state lists %v, want the imported turns %v", st.CheckpointIDs, want)
	}
}

// Import builds a session's checkpoint list from its stored state, writes the
// turns, and saves the list back: all of it under the session's state lock, or
// a checkpoint attach records meanwhile is dropped from the list. Probed from
// inside the import: another writer trying to take the lock then must time
// out.
func TestRun_ImportsUnderTheSessionLock(t *testing.T) {
	dir := importRepo(t)
	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	transcript := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	ctx := context.Background()
	const sid = "claude-lock-session"
	store, err := session.NewStateStoreForWorktree(ctx, dir)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	if err := store.Save(ctx, &session.State{SessionID: sid, Kind: session.KindImported, Phase: session.PhaseEnded, StartedAt: time.Now()}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	var probed, otherWriterGotLock bool
	var probeErr error
	progress := &Progress{TurnWritten: func(int, int, int) {
		if probed {
			return
		}
		probed = true
		// A separate goroutine: the in-process gate is reentrant per goroutine.
		done := make(chan error, 1)
		go func() {
			probeCtx := strategy.WithSessionLockWait(context.Background(), 200*time.Millisecond)
			done <- strategy.MutateSessionState(probeCtx, sid, func(*strategy.SessionState) error {
				otherWriterGotLock = true
				return strategy.ErrMutationSkip
			})
		}()
		probeErr = <-done
	}}
	imp := runFakeImporter{
		files: []SessionFile{{Path: transcript, SessionID: sid}},
		turns: []Turn{{UUID: "a", Prompt: "hello", CreatedAt: time.Now().Add(-time.Hour)}},
	}
	if _, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now(), Progress: progress}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !probed {
		t.Fatal("no turn was written, so the probe proves nothing")
	}
	if otherWriterGotLock {
		t.Error("another writer took the session lock while import was writing")
	}
	if probeErr == nil || !strings.Contains(probeErr.Error(), "acquire state lock") {
		t.Errorf("probe error = %v, want a lock timeout", probeErr)
	}
}

func TestWriteSessionState_SurvivesListingWhenOld(t *testing.T) {
	dir := importRepo(t)
	ctx := context.Background()

	old := time.Now().Add(-30 * 24 * time.Hour) // 30 days > 7-day stale threshold
	sf := SessionFile{Path: "session.jsonl", SessionID: "claude-old-session"}
	if err := writeSessionState(ctx, fakeImporter{}, sf, []Turn{{UUID: "a", Prompt: "p", CreatedAt: old}}, true, []id.CheckpointID{DeriveCheckpointID(sf.SessionID, "a")}, dir); err != nil {
		t.Fatalf("writeSessionState: %v", err)
	}

	states, err := strategy.ListSessionStates(ctx)
	if err != nil {
		t.Fatalf("ListSessionStates: %v", err)
	}
	for _, s := range states {
		if s.SessionID == sf.SessionID {
			return
		}
	}
	t.Fatal("30-day-old imported session was not returned by ListSessionStates")
}

func sessionTokenTotal(s *session.State) int {
	if s.TokenUsage == nil {
		return 0
	}
	return s.TokenUsage.InputTokens + s.TokenUsage.OutputTokens +
		s.TokenUsage.CacheCreationTokens + s.TokenUsage.CacheReadTokens
}

// Import writes a session's turns in order, so each turn's checkpoint records
// the turn before it as its previous checkpoint (the first records ""), and
// the imported state lists them all as a complete history. A re-import that
// adds a turn chains it to the last existing one.
func TestRun_RecordsCheckpointHistory(t *testing.T) {
	dir := importRepo(t)
	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	transcript := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	ctx := context.Background()
	const sid = "claude-history-session"
	base := time.Now().Add(-time.Hour)
	turns := []Turn{
		{UUID: "a", Prompt: "one", CreatedAt: base},
		{UUID: "b", Prompt: "two", CreatedAt: base.Add(time.Minute)},
	}
	run := func(turns []Turn) {
		t.Helper()
		imp := runFakeImporter{files: []SessionFile{{Path: transcript, SessionID: sid}}, turns: turns}
		if _, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now()}); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}
	previousOf := func(cid id.CheckpointID) *id.CheckpointID {
		t.Helper()
		stores, err := cp.Open(ctx, repo, cp.OpenOptions{})
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		meta, err := stores.Persistent.ReadSessionMetadata(ctx, cid, 0)
		if err != nil {
			t.Fatalf("read %s: %v", cid, err)
		}
		return meta.PreviousCheckpointID
	}

	run(turns)
	st := loadState(t, sid)
	if len(st.CheckpointIDs) != 2 {
		t.Fatalf("imported state lists %v, want both turns", st.CheckpointIDs)
	}
	if st.LastCheckpointID != st.CheckpointIDs[1] {
		t.Errorf("LastCheckpointID = %s, want the last turn's %s", st.LastCheckpointID, st.CheckpointIDs[1])
	}
	if prev := previousOf(st.CheckpointIDs[0]); prev == nil || !prev.IsEmpty() {
		t.Errorf("first turn's previous checkpoint = %v, want recorded empty", prev)
	}
	if prev := previousOf(st.CheckpointIDs[1]); prev == nil || *prev != st.CheckpointIDs[0] {
		t.Errorf("second turn's previous checkpoint = %v, want %s", prev, st.CheckpointIDs[0])
	}

	// A checkpoint added to the session since (attach, say) stays listed
	// across a re-import, and a newly imported turn follows it.
	attached := id.MustCheckpointID("c0c0c0c0c0c0")
	store, err := session.NewStateStoreForWorktree(ctx, dir)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	st.RecordCheckpointID(attached)
	if err := store.Save(ctx, st); err != nil {
		t.Fatalf("save state: %v", err)
	}
	imported := slices.Clone(st.CheckpointIDs[:2])

	run(append(turns, Turn{UUID: "c", Prompt: "three", CreatedAt: base.Add(2 * time.Minute)}))
	st = loadState(t, sid)
	if len(st.CheckpointIDs) != 4 || !slices.Equal(st.CheckpointIDs[:3], append(imported, attached)) {
		t.Fatalf("re-imported state lists %v, want %v, %s, then the new turn", st.CheckpointIDs, imported, attached)
	}
	if prev := previousOf(st.CheckpointIDs[3]); prev == nil || *prev != attached {
		t.Errorf("added turn's previous checkpoint = %v, want %s", prev, attached)
	}
}

// importFixture is a repo with one commit and a transcript file for Run.
func importFixture(t *testing.T) (dir, transcript string, repo *git.Repository) {
	t.Helper()
	dir = importRepo(t)
	testutil.WriteFile(t, dir, "f.txt", "x")
	testutil.GitAdd(t, dir, "f.txt")
	testutil.GitCommit(t, dir, "init")
	transcript = filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	return dir, transcript, repo
}

// An import stopped after some turns were written still lists those turns in
// the session's state, and not the ones it never wrote.
func TestRun_StoppedImportListsTheTurnsItWrote(t *testing.T) {
	dir, transcript, repo := importFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const sid = "claude-stopped-session"
	base := time.Now().Add(-time.Hour)
	imp := runFakeImporter{
		files: []SessionFile{{Path: transcript, SessionID: sid}},
		turns: []Turn{
			{UUID: "a", Prompt: "one", CreatedAt: base},
			{UUID: "b", Prompt: "two", CreatedAt: base.Add(time.Minute)},
		},
	}
	stopAfterFirst := &Progress{TurnWritten: func(int, int, int) { cancel() }}
	if _, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now(), Progress: stopAfterFirst}); err == nil {
		t.Fatal("Run: want the cancellation error")
	}

	st := loadState(t, sid)
	if st == nil {
		t.Fatal("the stopped import wrote no session state")
	}
	if want := []id.CheckpointID{DeriveCheckpointID(sid, "a")}; !slices.Equal(st.CheckpointIDs, want) {
		t.Errorf("state lists %v, want only the written turn %v", st.CheckpointIDs, want)
	}
}

// Re-importing an imported session and stopping before its last turn keeps
// the totals the earlier, complete import recorded: the stopped pass saw only
// a prefix of the session's turns.
func TestRun_StoppedReimportKeepsTheSessionTotals(t *testing.T) {
	dir, transcript, repo := importFixture(t)
	const sid = "claude-stopped-reimport-session"
	base := time.Now().Add(-time.Hour)
	imp := runFakeImporter{
		files: []SessionFile{{Path: transcript, SessionID: sid}},
		turns: []Turn{
			{UUID: "a", Prompt: "one", CreatedAt: base},
			{UUID: "b", Prompt: "two", CreatedAt: base.Add(time.Minute)},
		},
	}
	opts := Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now()}
	if _, err := Run(context.Background(), repo, imp, opts); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	before := loadState(t, sid)
	if before == nil || before.StepCount != 2 {
		t.Fatalf("first import state = %+v, want both turns", before)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts.Progress = &Progress{TurnSkipped: func(int, int, int) { cancel() }}
	if _, err := Run(ctx, repo, imp, opts); err == nil {
		t.Fatal("second Run: want the cancellation error")
	}

	after := loadState(t, sid)
	if after == nil {
		t.Fatal("the stopped re-import removed the session state")
	}
	if after.StepCount != 2 || after.LastPrompt != "two" || !after.EndedAt.Equal(*before.EndedAt) {
		t.Errorf("state after the stopped re-import: steps %d, last prompt %q, ended %v; want 2, %q, %v",
			after.StepCount, after.LastPrompt, after.EndedAt, "two", before.EndedAt)
	}
	if want := []id.CheckpointID{DeriveCheckpointID(sid, "a"), DeriveCheckpointID(sid, "b")}; !slices.Equal(after.CheckpointIDs, want) {
		t.Errorf("state lists %v, want %v", after.CheckpointIDs, want)
	}
}

// Without the session's lock, import could save a list over one a hook saves
// at the same time, so it fails instead; a re-run skips what was written.
func TestRun_FailsWhenTheSessionLockCannotBeTaken(t *testing.T) {
	dir, transcript, repo := importFixture(t)
	ctx := context.Background()
	// A file where the lock directory belongs: no lock can be created.
	testutil.WriteFile(t, dir, filepath.Join(".git", strategy.SessionLockDirName), "not a directory")
	const sid = "claude-no-lock-session"
	imp := runFakeImporter{
		files: []SessionFile{{Path: transcript, SessionID: sid}},
		turns: []Turn{{UUID: "a", Prompt: "hello", CreatedAt: time.Now().Add(-time.Hour)}},
	}
	res, err := Run(ctx, repo, imp, Options{LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: dir, Now: time.Now()})
	if err == nil || !strings.Contains(err.Error(), "lock session "+sid) {
		t.Fatalf("Run error = %v, want the session's lock failure", err)
	}
	if res.TurnsImported != 0 {
		t.Errorf("imported %d turns without the lock, want 0", res.TurnsImported)
	}
}
