package agentimport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeDiscover_LookbackAndFilter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repoRoot := t.TempDir()
	now := time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)
	// Every file records repoRoot as its cwd (in a Claude transcript line), so only
	// the lookback and session filters decide what is discovered.
	writeAged := func(name string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(`{"type":"user","cwd":`+fixtureCwdJSON(t, repoRoot)+`}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	writeAged("recent.jsonl", 5*24*time.Hour)
	writeAged("old.jsonl", 60*24*time.Hour)
	writeAged("skip.txt", 1*time.Hour)

	imp := claudeImporter{}
	got, err := imp.Discover(repoRoot, dir, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SessionID != "recent" {
		t.Fatalf("lookback filter wrong: %v", got)
	}

	writeAged("abc123.jsonl", 1*24*time.Hour)
	got, err = imp.Discover(repoRoot, dir, now, []string{"abc123"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SessionID != "abc123" {
		t.Fatalf("session filter wrong: %v", got)
	}
}

func TestClaudeDiscover_MissingDirIsEmpty(t *testing.T) {
	t.Parallel()
	got, err := claudeImporter{}.Discover("", filepath.Join(t.TempDir(), "nope"), time.Now(), nil)
	if err != nil {
		t.Fatalf("missing dir should not error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty, got %v", got)
	}
}

func TestClaudeSplitTurns_TwoPromptsBoundedByNext(t *testing.T) {
	t.Parallel()
	full := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":"","timestamp":"2026-06-20T00:00:00Z","message":{"role":"user","content":"first"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","model":"claude-x","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-06-20T00:01:00Z","message":{"role":"user","content":"second"}}`,
		`{"type":"assistant","uuid":"a2","message":{"id":"m2","model":"claude-x","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":20,"output_tokens":7}}}`,
	}, "\n") + "\n")

	turns, err := claudeImporter{}.SplitTurns(SessionFile{Path: filepath.Join(t.TempDir(), "s.jsonl"), SessionID: "s"}, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(turns))
	}
	if turns[0].LineStart != 0 || turns[0].LineEnd != 2 {
		t.Errorf("turn0 bounds = [%d,%d), want [0,2)", turns[0].LineStart, turns[0].LineEnd)
	}
	if turns[0].Prompt != "first" || turns[1].Prompt != "second" {
		t.Errorf("prompts = %q,%q", turns[0].Prompt, turns[1].Prompt)
	}
	if turns[0].Model != "claude-x" {
		t.Errorf("turn0 model = %q, want claude-x", turns[0].Model)
	}
	if turns[0].Tokens == nil || turns[0].Tokens.OutputTokens != 5 {
		t.Errorf("turn0 tokens not bounded to its own turn: %+v", turns[0].Tokens)
	}
	if turns[1].Tokens == nil || turns[1].Tokens.OutputTokens != 7 {
		t.Errorf("turn1 tokens wrong: %+v", turns[1].Tokens)
	}
}

// TestClaudeSplitTurns_ExtractsCommitSHAs proves gitOperation tool-result
// records are collected into Turn.CommitSHAs in transcript order, only for
// kind "committed" — a tool_result line carrying a commit is not itself a
// turn boundary (isUserPromptLine already rejects it), so it just attaches to
// the enclosing turn. A garbage (non-JSON) line between the two commit
// records proves one bad line is skipped without dropping the turn's other
// recorded SHAs.
func TestClaudeSplitTurns_ExtractsCommitSHAs(t *testing.T) {
	t.Parallel()
	full := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-06-20T00:00:00Z","message":{"role":"user","content":"first"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","model":"claude-x","content":[{"type":"text","text":"ok"}],"usage":{"output_tokens":5}}}`,
		`{"type":"user","uuid":"tr1","toolUseResult":{"gitOperation":{"commit":{"sha":"fe71aa6","kind":"committed"},"push":{"ok":true}}}}`,
		`not valid json {{{`,
		`{"type":"user","uuid":"tr2","toolUseResult":{"gitOperation":{"commit":{"sha":"aabbccd","kind":"committed"}}}}`,
		`{"type":"user","uuid":"tr3","toolUseResult":{"gitOperation":{"commit":{"sha":"ddeeff0","kind":"amended"}}}}`,
		`{"type":"user","uuid":"tr4","toolUseResult":{"gitOperation":{"push":{"ok":true}}}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-06-20T00:01:00Z","message":{"role":"user","content":"second"}}`,
	}, "\n") + "\n")

	turns, err := claudeImporter{}.SplitTurns(SessionFile{Path: filepath.Join(t.TempDir(), "s.jsonl"), SessionID: "s"}, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(turns))
	}
	wantSHAs := []string{"fe71aa6", "aabbccd"}
	if len(turns[0].CommitSHAs) != len(wantSHAs) {
		t.Fatalf("turn0 CommitSHAs = %v, want %v", turns[0].CommitSHAs, wantSHAs)
	}
	for i, want := range wantSHAs {
		if turns[0].CommitSHAs[i] != want {
			t.Errorf("turn0 CommitSHAs[%d] = %q, want %q", i, turns[0].CommitSHAs[i], want)
		}
	}
	if len(turns[1].CommitSHAs) != 0 {
		t.Errorf("turn1 CommitSHAs = %v, want empty", turns[1].CommitSHAs)
	}
}

func TestMatchesCommitCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		command string
		want    bool
	}{
		{"git commit -q -F - <<'EOF'\nfix: thing\nEOF", true},
		{"cd x && git commit -am m", true},
		{"git -C site commit", true},
		{"git -c a=b commit", true},
		{"git cherry-pick abc", true},
		{"git --no-pager rebase main", true},
		{"sudo git commit -q -m msg", true},
		{"timeout 60 git commit -q -m msg", true},
		{"bash -c 'git commit -q -m msg'", true},
		{"git rebase --abort && git commit -q -m msg", true},
		{"git commit-tree HEAD^{tree}", false},
		{"git merge-base main HEAD", false},
		{"git log --grep commit", false},
		{"git commit --dry-run -m msg", false},
		{"git commit -h", false},
		{"git commit --help", false},
		{"git rebase --abort", false},
		{"git rebase --quit", false},
		{"git merge --abort", false},
		{"git merge --quit", false},
		{"git cherry-pick --abort", false},
		{"git cherry-pick --quit", false},
		{"git revert --abort", false},
		{"git revert --quit", false},
	}
	for _, tt := range tests {
		if got := matchesCommitCommand(tt.command); got != tt.want {
			t.Errorf("matchesCommitCommand(%q) = %v, want %v", tt.command, got, tt.want)
		}
	}
}

// TestClaudeSplitTurns_SkipsFailedLoneCommitWindow proves a lone git commit
// whose tool_result reports is_error does not open a commit window, while a
// chained command like "git commit && npm test" that fails still keeps its
// window because the commit may have succeeded before the later step failed.
func TestClaudeSplitTurns_SkipsFailedLoneCommitWindow(t *testing.T) {
	t.Parallel()
	full := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-06-20T00:00:00Z","message":{"role":"user","content":"commit it"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-06-20T00:00:10.400Z","message":{"id":"m1","content":[{"type":"tool_use","id":"t_fail","name":"Bash","input":{"command":"git commit -q -m 'nothing to commit'"}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"r1","timestamp":"2026-06-20T00:00:11Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t_fail","is_error":true,"content":"nothing to commit"}]}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-06-20T00:00:15.400Z","message":{"id":"m2","content":[{"type":"tool_use","id":"t_heredoc_fail","name":"Bash","input":{"command":"git commit -q -F - <<'EOF'\nfix: hook fails\nEOF"}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"r2","timestamp":"2026-06-20T00:00:16Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t_heredoc_fail","is_error":true,"content":"pre-commit hook failed"}]}}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-06-20T00:00:20.600Z","message":{"id":"m3","content":[{"type":"tool_use","id":"t_chain_fail","name":"Bash","input":{"command":"git commit -q -m 'committed' && npm test"}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"r3","timestamp":"2026-06-20T00:00:22.250Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t_chain_fail","is_error":true,"content":"npm test failed"}]}}`,
	}, "\n") + "\n")

	turns, err := claudeImporter{}.SplitTurns(SessionFile{Path: filepath.Join(t.TempDir(), "s.jsonl"), SessionID: "s"}, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("want 1 turn, got %d", len(turns))
	}
	want := TimeWindow{
		Start: time.Date(2026, 6, 20, 0, 0, 20, 0, time.UTC),
		End:   time.Date(2026, 6, 20, 0, 0, 22, 250_000_000, time.UTC),
	}
	got := turns[0].CommitWindows
	if len(got) != 1 || !got[0].Start.Equal(want.Start) || !got[0].End.Equal(want.End) {
		t.Fatalf("turn0 CommitWindows = %v, want [%v]", got, want)
	}
}

// TestClaudeSplitTurns_ExtractsCommitWindows proves a Bash call running a
// commit-writing git command yields a window from the call, truncated to the
// second, to its paired result. A git call that writes no commit yields none,
// and so does a commit call whose result never arrives.
func TestClaudeSplitTurns_ExtractsCommitWindows(t *testing.T) {
	t.Parallel()
	full := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-06-20T00:00:00Z","message":{"role":"user","content":"commit it"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-06-20T00:00:10.600Z","message":{"id":"m1","content":[{"type":"tool_use","id":"t_log","name":"Bash","input":{"command":"git log --grep commit"}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"r1","timestamp":"2026-06-20T00:00:11Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t_log","content":""}]}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-06-20T00:00:20.600Z","message":{"id":"m2","content":[{"type":"tool_use","id":"t_commit","name":"Bash","input":{"command":"git commit -q -m 'agent: quiet commit'"}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"r2","timestamp":"2026-06-20T00:00:21.250Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t_commit","content":""}]}}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-06-20T00:00:30Z","message":{"id":"m3","content":[{"type":"tool_use","id":"t_lost","name":"Bash","input":{"command":"git commit -q -m 'interrupted'"}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-06-20T00:01:00Z","message":{"role":"user","content":"next"}}`,
	}, "\n") + "\n")

	turns, err := claudeImporter{}.SplitTurns(SessionFile{Path: filepath.Join(t.TempDir(), "s.jsonl"), SessionID: "s"}, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(turns))
	}
	want := TimeWindow{
		Start: time.Date(2026, 6, 20, 0, 0, 20, 0, time.UTC),
		End:   time.Date(2026, 6, 20, 0, 0, 21, 250_000_000, time.UTC),
	}
	got := turns[0].CommitWindows
	if len(got) != 1 || !got[0].Start.Equal(want.Start) || !got[0].End.Equal(want.End) {
		t.Fatalf("turn0 CommitWindows = %v, want [%v]", got, want)
	}
	if len(turns[1].CommitWindows) != 0 {
		t.Errorf("turn1 CommitWindows = %v, want empty", turns[1].CommitWindows)
	}
}

func TestClaudeSplitTurns_ToolResultIsNotATurn(t *testing.T) {
	t.Parallel()
	full := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"do it"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}],"usage":{"output_tokens":3}}}`,
		`{"type":"user","uuid":"r1","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"out"}]}}`,
	}, "\n") + "\n")
	turns, err := claudeImporter{}.SplitTurns(SessionFile{Path: filepath.Join(t.TempDir(), "s.jsonl"), SessionID: "s"}, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("tool_result must not start a turn; want 1 turn, got %d", len(turns))
	}
}

// TestClaudeSplitTurns_WorkflowAgentTokensLandOnTheLaunchingTurn: a Workflow
// run's agents are counted from the turn whose transcript launches the run,
// not from the first turn (#2685).
func TestClaudeSplitTurns_WorkflowAgentTokensLandOnTheLaunchingTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "s", "subagents", "workflows", "wf_1")
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "agent-a6d78754c07df829a.jsonl"),
		[]byte(`{"type":"assistant","message":{"id":"wm1","usage":{"input_tokens":30,"output_tokens":40}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	full := []byte(strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-06-20T00:00:00Z","message":{"role":"user","content":"first"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-06-20T00:01:00Z","message":{"role":"user","content":"run the workflow"}}`,
		`{"type":"assistant","uuid":"a2","message":{"id":"m2","content":[{"type":"tool_use","id":"toolu_wf","name":"Workflow","input":{}}],"usage":{"input_tokens":20,"output_tokens":7}}}`,
		`{"type":"user","uuid":"r2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_wf","content":"Workflow launched in background.\nRun ID: wf_1\n"}]}}`,
	}, "\n") + "\n")

	turns, err := claudeImporter{}.SplitTurns(SessionFile{Path: filepath.Join(dir, "s.jsonl"), SessionID: "s"}, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(turns))
	}
	if turns[0].Tokens != nil && turns[0].Tokens.SubagentTokens != nil {
		t.Errorf("turn0 must carry no workflow tokens, got %+v", turns[0].Tokens.SubagentTokens)
	}
	if turns[1].Tokens == nil || turns[1].Tokens.SubagentTokens == nil || turns[1].Tokens.SubagentTokens.OutputTokens != 40 {
		t.Errorf("turn1 must carry the workflow agent's tokens, got %+v", turns[1].Tokens)
	}
}
