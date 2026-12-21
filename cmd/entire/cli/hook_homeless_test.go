package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
	"github.com/entireio/cli/cmd/entire/cli/agent/pi"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/spf13/cobra"
)

const homelessPointersDir = "session-owners-homeless"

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

// pointerFiles lists the homeless pointer files under cfg, without the
// directory's lock file.
func pointerFiles(t *testing.T, cfg string) []string {
	t.Helper()
	return slices.DeleteFunc(dirEntries(t, filepath.Join(cfg, homelessPointersDir)), func(name string) bool { return name == ".lock" })
}

func hookCmd(in *readSpy) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetIn(in)
	return cmd
}

var testOwner = proclive.Identity{PID: 4242, Start: "s", Host: "h"}

// stubEnv resolves the start directory and owner without the host; failOn
// fails the test when the gate reaches those steps.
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
		resolveOwner: func() (proclive.Identity, bool) {
			if failOn {
				t.Error("owner resolved")
			}
			return testOwner, true
		},
		spawnSessionRef: func(strategy.SessionRefRequest) {},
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

// With global enable on, the same hook run through executeAgentHook records
// the session's pointer and logs under the user cache (logs/homeless), never
// in the start directory.
func TestHomelessGate_RecordsThroughExecuteAgentHook(t *testing.T) {
	cfg, cache, start := homelessDirs(t, `{"global_enable": true}`)
	t.Chdir(start)
	t.Setenv(logging.LogLevelEnvVar, "debug")
	saved := defaultHomelessHookEnv
	defaultHomelessHookEnv = stubEnv(t, start, false)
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
	if got := pointerFiles(t, cfg); len(got) != 1 {
		t.Fatalf("homeless pointers = %v, want one", got)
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
			cfg, _, start := homelessDirs(t, `{"global_enable": true}`)
			ctx := setup(t, start)
			t.Chdir(start)
			saved := defaultHomelessHookEnv
			defaultHomelessHookEnv = stubEnv(t, start, false)
			t.Cleanup(func() { defaultHomelessHookEnv = saved })

			cmd := hookCmd(newReadSpy())
			cmd.SetContext(ctx)
			if err := executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, false); err != nil {
				t.Fatal(err)
			}
			if got := dirEntries(t, cfg); slices.Contains(got, homelessPointersDir) {
				t.Errorf("homeless pointer recorded: %v", got)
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
	in := newReadSpy()
	env := stubEnv(t, start, false)
	env.resolveOwner = func() (proclive.Identity, bool) {
		t.Error("owner resolved under a folder rule that is off")
		return testOwner, true
	}
	recordHomelessHook(hookCmd(in), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, env)
	if _, err := os.Stat(filepath.Join(cfg, homelessPointersDir)); !os.IsNotExist(err) {
		t.Errorf("pointer directory created: %v", err)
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
			recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, claudecode.HookNameUserPromptSubmit, stubEnv(t, start, false))
			_, err = os.Stat(filepath.Join(cfg, homelessPointersDir))
			if got := err == nil; got != tc.want {
				t.Errorf("pointer directory exists = %v, want %v (%v)", got, tc.want, err)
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
// once its stdin is parsed: the folder rules (which list worktrees) and the
// owner lookup are never reached, so it spawns no git, and nothing is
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

// On Windows (no process introspection) the hook stops before anything else:
// global enable is on, yet nothing is resolved, read or written.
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

// When the agent process cannot be identified, or the agent publishes no
// session ID (OpenCode), nothing is recorded. An agent without a session ID
// stops before its stdin is read.
func TestHomelessGate_SkipsUnidentifiable(t *testing.T) {
	cases := map[string]struct {
		agent     string
		noOwner   bool
		readStdin bool
	}{
		"agent without a session ID": {agent: string(agent.AgentNameOpenCode)},
		"owner not resolvable":       {agent: string(agent.AgentNameClaudeCode), noOwner: true, readStdin: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, _, start := homelessDirs(t, `{"global_enable": true}`)
			env := stubEnv(t, start, false)
			if tc.noOwner {
				env.resolveOwner = func() (proclive.Identity, bool) { return proclive.Identity{}, false }
			}
			in := newReadSpy()
			recordHomelessHook(hookCmd(in), types.AgentName(tc.agent), "session-start", env)
			if read := in.reads != 0; read != tc.readStdin {
				t.Errorf("stdin read = %v, want %v", read, tc.readStdin)
			}
			if _, err := os.Stat(filepath.Join(cfg, homelessPointersDir)); !os.IsNotExist(err) {
				t.Errorf("pointer directory created: %v", err)
			}
		})
	}
}

// Only session end marks the pointer ended; every hook keeps one pointer per
// session.
func TestHomelessGate_HookSequence(t *testing.T) {
	cfg, _, start := homelessDirs(t, `{"global_enable": true}`)
	steps := []struct {
		hook      string
		wantEnded bool
	}{
		{claudecode.HookNameSessionStart, false},
		{claudecode.HookNameUserPromptSubmit, false},
		{claudecode.HookNameSubagentStart, false},
		{claudecode.HookNameStop, false},
		{claudecode.HookNameSessionEnd, true},
	}
	for _, step := range steps {
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, step.hook, stubEnv(t, start, false))
		files := pointerFiles(t, cfg)
		if len(files) != 1 {
			t.Fatalf("%s: pointers = %v", step.hook, files)
		}
		raw, err := os.ReadFile(filepath.Join(cfg, homelessPointersDir, files[0]))
		if err != nil {
			t.Fatal(err)
		}
		var p struct {
			Ended bool `json:"ended"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		if p.Ended != step.wantEnded {
			t.Errorf("%s: pointer %s", step.hook, raw)
		}
	}
	if got := dirEntries(t, start); len(got) != 0 {
		t.Errorf("start directory written: %v", got)
	}
}

// Claude's prompt hook carries no turn ID: the real parser's event leaves it
// empty, so turn start generates one, and turn end and session end keep it
// for the marker of a commit made in that turn.
func TestHomelessGate_ClaudeTurnIDGeneratedAndKept(t *testing.T) {
	cfg, _, start := homelessDirs(t, `{"global_enable": true}`)
	turnID := func(hook string) string {
		t.Helper()
		recordHomelessHook(hookCmd(newReadSpy()), agent.AgentNameClaudeCode, hook, stubEnv(t, start, false))
		files := pointerFiles(t, cfg)
		if len(files) != 1 {
			t.Fatalf("%s: pointers = %v", hook, files)
		}
		raw, err := os.ReadFile(filepath.Join(cfg, homelessPointersDir, files[0]))
		if err != nil {
			t.Fatal(err)
		}
		var p struct {
			TurnID string `json:"turn_id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return p.TurnID
	}
	handler, _ := agent.AsHookSupport(claudecode.NewClaudeCodeAgent())
	ev, err := handler.ParseHookEvent(context.Background(), claudecode.HookNameUserPromptSubmit, newReadSpy())
	if err != nil || ev == nil || ev.TurnID != "" {
		t.Fatalf("premise: Claude's prompt event has a turn ID or failed: %+v, %v", ev, err)
	}
	turnID(claudecode.HookNameSessionStart)
	started := turnID(claudecode.HookNameUserPromptSubmit)
	if started == "" {
		t.Fatal("turn start recorded no turn ID")
	}
	for _, hook := range []string{claudecode.HookNameStop, claudecode.HookNameSessionEnd} {
		if got := turnID(hook); got != started {
			t.Errorf("%s: turn_id = %q, want %q", hook, got, started)
		}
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
	recordHomelessHook(hookCmd(in), agent.AgentNamePi, pi.HookNameAgentEnd, stubEnv(t, start, false))
	if got := dirEntries(t, start); len(got) != 0 {
		t.Errorf("start directory written: %v", got)
	}
	if got := pointerFiles(t, cfg); len(got) != 1 {
		t.Errorf("pointers = %v, want one", got)
	}
}
