package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// spyEnv is stubEnv recording the session ref writes the hook starts.
func spyEnv(t *testing.T, start string) (homelessHookEnv, *[]strategy.SessionRefRequest) {
	t.Helper()
	var spawned []strategy.SessionRefRequest
	env := stubEnv(t, start, false)
	env.spawnSessionRef = func(req strategy.SessionRefRequest) { spawned = append(spawned, req) }
	return env, &spawned
}

// Turn end and session end start the session ref write, with the session's
// start time from its pointer and paths and IDs only; the other events start
// none.
func TestHomelessGate_TurnEndStartsSessionRefWrite(t *testing.T) {
	_, _, start := homelessDirs(t, `{"global_enable": true}`)
	env, spawned := spyEnv(t, start)
	for _, hook := range []string{claudecode.HookNameSessionStart, claudecode.HookNameUserPromptSubmit} {
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, hook, env)
	}
	if len(*spawned) != 0 {
		t.Fatalf("session start and prompt submit started writes: %+v", *spawned)
	}
	recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameStop, env)
	recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameSessionEnd, env)
	if len(*spawned) != 2 {
		t.Fatalf("writes = %+v, want turn end and session end", *spawned)
	}
	turn, end := (*spawned)[0], (*spawned)[1]
	if turn.SessionID != "s1" || turn.Agent != agent.AgentNameClaudeCode || turn.TranscriptPath != "/nowhere/s1.jsonl" ||
		turn.StartDir != start || turn.StartedAt.IsZero() || turn.Ended {
		t.Errorf("turn end request = %+v", turn)
	}
	if !end.Ended || !end.StartedAt.Equal(turn.StartedAt) {
		t.Errorf("session end request = %+v, want ended with the same start", end)
	}
}

// A turn end that lands after the session end (hooks run in separate
// processes) keeps the session ended in its write.
func TestHomelessGate_TurnEndAfterSessionEndStaysEnded(t *testing.T) {
	_, _, start := homelessDirs(t, `{"global_enable": true}`)
	env, spawned := spyEnv(t, start)
	for _, hook := range []string{claudecode.HookNameSessionStart, claudecode.HookNameSessionEnd, claudecode.HookNameStop} {
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, hook, env)
	}
	if len(*spawned) != 2 {
		t.Fatalf("writes = %+v, want session end and turn end", *spawned)
	}
	if late := (*spawned)[1]; !late.Ended {
		t.Errorf("late turn end request = %+v, want ended", late)
	}
}

// A session that is not recorded starts no write: global enable off, or a
// folder rule turning its start directory off.
func TestHomelessGate_UnrecordedSessionStartsNoSessionRefWrite(t *testing.T) {
	t.Run("global enable off", func(t *testing.T) {
		_, _, start := homelessDirs(t, `{"global_enable": false}`)
		env, spawned := spyEnv(t, start)
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameStop, env)
		if len(*spawned) != 0 {
			t.Fatalf("writes started: %+v", *spawned)
		}
	})
	t.Run("folder rule off", func(t *testing.T) {
		cfg, _, start := homelessDirs(t, "")
		folder := filepath.Dir(start) + string(filepath.Separator)
		rule, err := json.Marshal(map[string]any{"global_enable": true, "repos": map[string]any{folder: map[string]any{"enabled": false}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg, usersettings.FileName), rule, 0o600); err != nil {
			t.Fatal(err)
		}
		env, spawned := spyEnv(t, start)
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameStop, env)
		if len(*spawned) != 0 {
			t.Fatalf("writes started: %+v", *spawned)
		}
	})
	t.Run("org rule", func(t *testing.T) {
		_, _, start := homelessDirs(t, `{"global_enable": true, "record_orgs": ["acme"]}`)
		env, spawned := spyEnv(t, start)
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameStop, env)
		if len(*spawned) != 0 {
			t.Fatalf("writes started: %+v", *spawned)
		}
	})
}

var t0Ref = time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)

// An ended child waits out every run queued before it (each bounded by
// sessionRefTimeout) and still has a whole budget for its own write.
func TestSessionRefBudget(t *testing.T) {
	t.Parallel()
	if got := sessionRefBudget(false); got != sessionRefTimeout {
		t.Fatalf("turn-end budget = %v, want %v", got, sessionRefTimeout)
	}
	if got := sessionRefBudget(true); got < 2*sessionRefTimeout {
		t.Fatalf("ended budget = %v, want at least %v", got, 2*sessionRefTimeout)
	}
}

// The child's arguments carry paths and IDs, never transcript or prompt
// content.
func TestSessionRefArgs(t *testing.T) {
	t.Parallel()
	req := strategy.SessionRefRequest{
		SessionID: "s1", Agent: agent.AgentNameClaudeCode, TranscriptPath: "/t/s1.jsonl", StartDir: "/start",
		StartedAt: t0Ref, Ended: true,
	}
	got := sessionRefArgs(req)
	want := []string{sessionRefCmdName, "--session", "s1", "--agent", "claude-code", "--transcript", "/t/s1.jsonl",
		"--start-dir", "/start", "--started", "2026-11-30T23:00:00Z", "--ended"}
	if len(got) != len(want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args = %q, want %q", got, want)
		}
	}
	var flags sessionRefFlags
	cmd := &cobra.Command{}
	flags.bind(cmd)
	if err := cmd.ParseFlags(got[1:]); err != nil {
		t.Fatal(err)
	}
	parsed, err := flags.request()
	if err != nil {
		t.Fatal(err)
	}
	if parsed != req {
		t.Fatalf("round trip = %+v, want %+v", parsed, req)
	}
}
