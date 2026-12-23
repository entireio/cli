package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/pi"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/spf13/cobra"
)

// readSpy is hook stdin that records whether anything read it.
type readSpy struct {
	r     *strings.Reader
	reads int
}

func (s *readSpy) Read(p []byte) (int, error) {
	s.reads++
	return s.r.Read(p)
}

func newReadSpy() *readSpy {
	const sessionID = "s1"
	payload, _ := json.Marshal(map[string]string{"session_id": sessionID, "transcript_path": "/nowhere/" + sessionID + ".jsonl", "prompt": "hi"}) //nolint:errcheck,errchkjson // fixed map
	return &readSpy{r: strings.NewReader(string(payload))}
}

// homelessDirs isolates the user config and cache and returns them with an
// empty start directory outside any repository.
func homelessDirs(t *testing.T, userSettings string) (cfg, cache, start string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, cache, start = filepath.Join(base, "config"), filepath.Join(base, "cache"), filepath.Join(base, "work", "start")
	for _, d := range []string{cfg, cache, start} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(userdirs.EnvConfigDir, cfg)
	t.Setenv("XDG_CACHE_HOME", cache)
	if userSettings != "" {
		if err := os.WriteFile(filepath.Join(cfg, usersettings.FileName), []byte(userSettings), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, cache, start
}

// dirEntries lists every path under dir, relative to it.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir {
			rel, _ := filepath.Rel(dir, p) //nolint:errcheck // under dir
			got = append(got, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func hookCmd(in *readSpy) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetIn(in)
	return cmd
}

var t0Hook = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// stubEnv resolves the start directory without the host; failOn fails the
// test when the gate reaches that step or starts a write.
func stubEnv(t *testing.T, start string, failOn bool) homelessHookEnv {
	t.Helper()
	return homelessHookEnv{
		goos: "linux",
		getwd: func() (string, error) {
			if failOn {
				t.Error("start directory resolved")
			}
			return start, nil
		},
		spawnSessionRef: func(strategy.SessionRefRequest) {
			if failOn {
				t.Error("session ref write started")
			}
		},
		now: func() time.Time { return t0Hook },
	}
}

// With global enable off, a hook outside a repository reads nothing but the
// user settings file: not its stdin, and it writes nothing anywhere.
func TestHomelessGate_ZeroIOWhenGlobalOff(t *testing.T) {
	for name, file := range map[string]string{"no user settings": "", "global enable off": `{"global_enable": false}`} {
		t.Run(name, func(t *testing.T) {
			cfg, cache, start := homelessDirs(t, file)
			t.Chdir(start)
			before := dirEntries(t, cfg)
			in := newReadSpy()
			if err := executeAgentHook(hookCmd(in), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, false); err != nil {
				t.Fatal(err)
			}
			if in.reads != 0 {
				t.Error("the hook read its stdin")
			}
			if after := dirEntries(t, cfg); len(after) != len(before) {
				t.Errorf("config dir changed: %v", after)
			}
			if got := dirEntries(t, cache); len(got) != 0 {
				t.Errorf("cache written: %v", got)
			}
			if got := dirEntries(t, start); len(got) != 0 {
				t.Errorf("start directory written: %v", got)
			}
		})
	}
}

// With global enable on, the same hook run through executeAgentHook starts
// the session's ref write and logs under the user cache (logs/homeless),
// never in the start directory.
func TestHomelessGate_RecordsThroughExecuteAgentHook(t *testing.T) {
	_, cache, start := homelessDirs(t, `{"global_enable": true}`)
	t.Chdir(start)
	t.Setenv(logging.LogLevelEnvVar, "debug")
	saved := defaultHomelessHookEnv
	env, spawned := spyEnv(t, start)
	defaultHomelessHookEnv = env
	t.Cleanup(func() { defaultHomelessHookEnv = saved })

	cmd := hookCmd(newReadSpy())
	if err := executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, false); err != nil {
		t.Fatal(err)
	}
	l := logging.LoggerFromContext(cmd.Context())
	if l == nil {
		t.Fatal("no logger installed")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 1 || (*spawned)[0].Event != strategy.SessionRefTurnStart {
		t.Fatalf("writes = %+v, want the turn start's", *spawned)
	}
	logFile := filepath.Join(cache, "entire", filepath.FromSlash(homelessLogDir), logging.LogFileName)
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("no homeless log: %v (cache holds %v)", err, dirEntries(t, cache))
	}
	if !strings.Contains(string(data), "outside any repository") {
		t.Errorf("log = %s", data)
	}
	if got := dirEntries(t, start); len(got) != 0 {
		t.Errorf("start directory written: %v", got)
	}
}

// Only git's positive "not a repository" verdict means outside a repository:
// a bare repository, a missing git or a canceled context records nothing.
func TestHomelessGate_OtherResolutionFailuresRecordNothing(t *testing.T) {
	cases := map[string]func(t *testing.T, start string) context.Context{
		"bare repository": func(t *testing.T, start string) context.Context {
			gitRun(t, start, "init", "--bare", "-q", start)
			return context.Background()
		},
		"missing git": func(t *testing.T, start string) context.Context {
			t.Setenv("PATH", start)
			return context.Background()
		},
		"canceled context": func(_ *testing.T, _ string) context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, start := homelessDirs(t, `{"global_enable": true}`)
			ctx := setup(t, start)
			t.Chdir(start)
			saved := defaultHomelessHookEnv
			env, spawned := spyEnv(t, start)
			defaultHomelessHookEnv = env
			t.Cleanup(func() { defaultHomelessHookEnv = saved })

			cmd := hookCmd(newReadSpy())
			cmd.SetContext(ctx)
			if err := executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, false); err != nil {
				t.Fatal(err)
			}
			if len(*spawned) != 0 {
				t.Errorf("session ref write started: %+v", *spawned)
			}
		})
	}
}

// A folder rule that turns the start directory off records nothing there.
func TestHomelessGate_FolderRuleOff(t *testing.T) {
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
	recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, env)
	if len(*spawned) != 0 {
		t.Errorf("session ref write started: %+v", *spawned)
	}
}

// An org rule (record_orgs) narrows global enable as it does for
// repositories: a folder outside any repository is in no org, and an invalid
// rule records nothing global enable alone would have. A folder rule that
// turns the start directory on still records it.
func TestHomelessGate_OrgRule(t *testing.T) {
	for name, tc := range map[string]struct {
		orgs     any
		folderOn bool
		want     bool
	}{
		"orgs set":                {orgs: []string{"github.com/entireio"}},
		"invalid orgs":            {orgs: "bogus"},
		"orgs set, folder on":     {orgs: []string{"github.com/entireio"}, folderOn: true, want: true},
		"invalid orgs, folder on": {orgs: "bogus", folderOn: true, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, start := homelessDirs(t, "")
			userSettings := map[string]any{"global_enable": true, "record_orgs": tc.orgs}
			if tc.folderOn {
				folder := filepath.Dir(start) + string(filepath.Separator)
				userSettings["repos"] = map[string]any{folder: map[string]any{"enabled": true}}
			}
			data, err := json.Marshal(userSettings)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg, usersettings.FileName), data, 0o600); err != nil {
				t.Fatal(err)
			}
			env, spawned := spyEnv(t, start)
			recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, env)
			if got := len(*spawned) == 1; got != tc.want {
				t.Errorf("session ref write started = %v, want %v", got, tc.want)
			}
		})
	}
}

// An agent's parse warnings outside a repository (Cursor CLI resolving a
// transcript without a worktree) go to the homeless log, not the hook's
// stderr: the logger is installed before the hook's stdin is parsed.
func TestHomelessGate_ParseWarningsGoToTheHomelessLog(t *testing.T) {
	_, cache, start := homelessDirs(t, `{"global_enable": true}`)
	t.Chdir(start)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	in := &readSpy{r: strings.NewReader(`{"conversation_id":"conv-1","status":"completed"}`)}
	cmd := hookCmd(in)
	recordHomelessHook(cmd, agent.AgentNameCursor, cursor.HookNameStop, stubEnv(t, start, false))
	l := logging.LoggerFromContext(cmd.Context())
	if l == nil {
		t.Fatal("no logger installed")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(cache, "entire", filepath.FromSlash(homelessLogDir), logging.LogFileName)
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("no homeless log: %v", err)
	}
	if !strings.Contains(string(data), "failed to get worktree root") {
		t.Errorf("parse warning not in the homeless log: %s", data)
	}
}

// A hook that is not a session lifecycle event (session intent here) stops
// once its stdin is parsed: the folder rules (which list worktrees) are
// never reached, so it spawns no git and starts no write, and nothing is
// written (the logger, installed before parsing, creates no file until a
// line is logged).
func TestHomelessGate_NonLifecycleStopsAfterParse(t *testing.T) {
	cfg, cache, start := homelessDirs(t, `{"global_enable": true}`)
	env := stubEnv(t, start, true)
	payload := `{"session_id":"s1","tool_name":"Bash","tool_input":{"command":"echo hi"}}`
	in := &readSpy{r: strings.NewReader(payload)}
	recordHomelessHook(hookCmd(in), agent.AgentNameClaudeCode, claudecode.HookNameSessionIntent, env)
	if in.reads == 0 {
		t.Error("the hook did not parse its stdin")
	}
	if got := dirEntries(t, cfg); len(got) != 1 { // settings.json only
		t.Errorf("%s written: %v", cfg, got)
	}
	if got := dirEntries(t, cache); len(got) != 0 {
		t.Errorf("%s written: %v", cache, got)
	}
}

// On Windows (not supported yet) the hook stops before anything else: global
// enable is on, yet nothing is resolved, read or written.
func TestHomelessGate_WindowsNoIO(t *testing.T) {
	cfg, cache, start := homelessDirs(t, `{"global_enable": true}`)
	env := stubEnv(t, start, true)
	env.goos = windowsGOOS
	in := newReadSpy()
	recordHomelessHook(hookCmd(in), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, env)
	if in.reads != 0 {
		t.Error("the hook read its stdin")
	}
	if got := dirEntries(t, cfg); len(got) != 1 { // settings.json only
		t.Errorf("%s written: %v", cfg, got)
	}
	for _, d := range []string{cache, start} {
		if got := dirEntries(t, d); len(got) != 0 {
			t.Errorf("%s written: %v", d, got)
		}
	}
}

// An agent that publishes no session ID (OpenCode) records nothing: no
// commit could name its session. It stops before its stdin is read.
func TestHomelessGate_SkipsAgentWithoutSessionVariable(t *testing.T) {
	_, _, start := homelessDirs(t, `{"global_enable": true}`)
	in := newReadSpy()
	recordHomelessHook(hookCmd(in), agent.AgentNameOpenCode, "session-start", stubEnv(t, start, true))
	if in.reads != 0 {
		t.Error("the hook read its stdin")
	}
}

// Each lifecycle hook starts one write carrying its event, the hook's time,
// and paths and IDs only; other hooks start none. A session start removes
// the pointers older binaries left.
func TestHomelessGate_HookSequence(t *testing.T) {
	cfg, _, start := homelessDirs(t, `{"global_enable": true}`)
	legacy := filepath.Join(cfg, "session-owners-homeless")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "old.json"), []byte(`{"session_id":"s1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env, spawned := spyEnv(t, start)
	for _, hook := range []string{
		claudecode.HookNameSessionStart, claudecode.HookNameUserPromptSubmit, claudecode.HookNameSubagentStart,
		claudecode.HookNameStop, claudecode.HookNameSessionEnd,
	} {
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, hook, env)
	}
	want := []strategy.SessionRefEvent{strategy.SessionRefSessionStart, strategy.SessionRefTurnStart, strategy.SessionRefTurnEnd, strategy.SessionRefSessionEnd}
	if len(*spawned) != len(want) {
		t.Fatalf("writes = %+v, want %v", *spawned, want)
	}
	for i, req := range *spawned {
		if req.Event != want[i] || req.SessionID != "s1" || req.Agent != agent.AgentNameClaudeCode ||
			req.TranscriptPath != "/nowhere/s1.jsonl" || req.StartDir != start || !req.StartedAt.Equal(t0Hook) {
			t.Errorf("write %d = %+v, want event %s", i, req, want[i])
		}
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("legacy homeless pointers survived the session start: %v", err)
	}
	if got := dirEntries(t, start); len(got) != 0 {
		t.Errorf("start directory written: %v", got)
	}
}

// Pi's turn end stages its transcript under <repo>/.entire/tmp in a
// repository; outside one its parse must not copy it into the start
// directory.
func TestHomelessGate_PiTurnEndStagesNothing(t *testing.T) {
	cfg, _, start := homelessDirs(t, `{"global_enable": true}`)
	t.Chdir(start)
	transcript := filepath.Join(cfg, "pi-session.jsonl")
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"session_id": "p1", "session_file": transcript})
	if err != nil {
		t.Fatal(err)
	}
	in := &readSpy{r: strings.NewReader(string(payload))}
	env, spawned := spyEnv(t, start)
	recordHomelessHook(hookCmd(in), agent.AgentNamePi, pi.HookNameAgentEnd, env)
	if got := dirEntries(t, start); len(got) != 0 {
		t.Errorf("start directory written: %v", got)
	}
	if len(*spawned) != 1 {
		t.Errorf("writes = %+v, want one", *spawned)
	}
}
