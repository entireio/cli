package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	agenttestutil "github.com/entireio/cli/cmd/entire/cli/agent/testutil"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// The capability line is the token followed by every verb the plugin may
// run; each is a registered hook verb, and together they are exactly the
// verbs `entire enable` installs.
func TestPluginCapabilitiesLine(t *testing.T) {
	t.Parallel()
	line := PluginCapabilitiesLine()
	if !strings.HasPrefix(line, PluginCapabilityToken+" ") {
		t.Fatalf("line %q does not start with the token", line)
	}
	verbs := strings.Fields(strings.TrimPrefix(line, PluginCapabilityToken))
	if !slices.Equal(verbs, PluginCaptureVerbs()) {
		t.Errorf("verbs in line = %v, want %v", verbs, PluginCaptureVerbs())
	}
	registered := (&ClaudeCodeAgent{}).HookNames()
	installed := map[string]bool{}
	for _, spec := range CommittedHookSpecs() {
		if spec.Verb == "" {
			t.Errorf("committed hook %+v has no verb", spec)
		}
		installed[spec.Verb] = true
	}
	for _, verb := range verbs {
		if !slices.Contains(registered, verb) {
			t.Errorf("capability verb %q is not a registered hook verb", verb)
		}
		if !installed[verb] {
			t.Errorf("capability verb %q is not one `entire enable` installs", verb)
		}
	}
	if len(installed) != len(verbs) {
		t.Errorf("installed verbs %v differ from capability verbs %v", installed, verbs)
	}
}

// CommittedHookSpecs is the set installHookEntries writes.
func TestCommittedHookSpecs_MatchesInstall(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	if _, err := (&ClaudeCodeAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	settings, err := loadClaudeSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byEvent := map[string][]ClaudeHookMatcher{
		"SessionStart": settings.Hooks.SessionStart, "SessionEnd": settings.Hooks.SessionEnd,
		"Stop": settings.Hooks.Stop, "StopFailure": settings.Hooks.StopFailure,
		"SubagentStart": settings.Hooks.SubagentStart, "SubagentStop": settings.Hooks.SubagentStop,
		"UserPromptSubmit": settings.Hooks.UserPromptSubmit, "PreToolUse": settings.Hooks.PreToolUse,
		"PostToolUse": settings.Hooks.PostToolUse,
	}
	count := 0
	for _, matchers := range byEvent {
		for _, m := range matchers {
			count += len(m.Hooks)
		}
	}
	specs := CommittedHookSpecs()
	if count != len(specs) {
		t.Errorf("install wrote %d hooks, CommittedHookSpecs lists %d", count, len(specs))
	}
	for _, spec := range specs {
		found := false
		for _, m := range byEvent[spec.Event] {
			if m.Matcher != spec.Matcher {
				continue
			}
			for _, h := range m.Hooks {
				async := h.Async != nil && *h.Async
				if strings.Contains(h.Command, "claude-code "+spec.Verb) && h.Timeout == spec.Timeout && h.If == spec.If && async == spec.Async {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("no installed hook matches %+v", spec)
		}
	}
}

type testHook struct{ event, matcher, command string }

// writePluginTestSettings writes a Claude settings file with hooks and any extra
// top-level fields.
func writePluginTestSettings(t *testing.T, path string, extra map[string]any, hooks ...testHook) {
	t.Helper()
	doc := map[string]any{}
	for k, v := range extra {
		doc[k] = v
	}
	if len(hooks) > 0 {
		byEvent := map[string][]map[string]any{}
		for _, h := range hooks {
			byEvent[h.event] = append(byEvent[h.event], map[string]any{
				"matcher": h.matcher,
				"hooks":   []map[string]any{{"type": "command", "command": h.command}},
			})
		}
		doc["hooks"] = byEvent
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, path, data)
}

func writeRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// pluginEnv is one PluginCopySuperseded scenario's directories.
type pluginEnv struct {
	repo, userDir, entireDir, binDir string
}

// newPluginEnv isolates every input PluginCopySuperseded reads: a fresh
// repository launched at its root, an empty Claude config dir, an empty
// Entire config dir, and a PATH holding only git (and `entire` once
// putEntireOnPath runs).
func newPluginEnv(t *testing.T) pluginEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PATH fixtures use sh scripts")
	}
	env := pluginEnv{repo: t.TempDir(), userDir: t.TempDir(), entireDir: t.TempDir(), binDir: t.TempDir()}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	testutil.InitRepo(t, env.repo)
	if err := os.Symlink(git, filepath.Join(env.binDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", env.binDir)
	t.Setenv("CLAUDE_CONFIG_DIR", env.userDir)
	t.Setenv("ENTIRE_CONFIG_DIR", env.entireDir)
	t.Setenv("CLAUDE_PROJECT_DIR", env.repo)
	t.Setenv(ReviewHooksOwnSessionEnvVar, "")
	t.Setenv(PluginFreshInstallEnvVar, "")
	t.Chdir(env.repo)
	return env
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	writeRaw(t, path, []byte("#!/bin/sh\nexit 0\n"))
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func (e pluginEnv) putEntireOnPath(t *testing.T) {
	t.Helper()
	writeExecutable(t, filepath.Join(e.binDir, "entire"))
}

func (e pluginEnv) globalEnable(t *testing.T) {
	t.Helper()
	writeRaw(t, filepath.Join(e.entireDir, usersettings.FileName), []byte(`{"global_enable": true}`))
}

func (e pluginEnv) projectFile(local bool) string {
	if local {
		return filepath.Join(e.repo, ".claude", "settings.local.json")
	}
	return filepath.Join(e.repo, ".claude", ClaudeSettingsFileName)
}

func (e pluginEnv) userFile() string { return filepath.Join(e.userDir, ClaudeSettingsFileName) }

// userCmd is the user-level hook command for verb, pinned to binary ("" for
// the bare form). scoped false gives the form an earlier global enable wrote.
func userCmd(t *testing.T, verb, binary string, scoped bool) string {
	t.Helper()
	cmds, err := userHookCommands(binary)
	if err != nil {
		t.Fatal(err)
	}
	if !scoped {
		cmds.prefix = projectHookCommandPrefix
	}
	return cmds.silent(verb)
}

func projectCmd(verb string) string { return projectHookCommands.silent(verb) }

// The plugin copy captures only where Claude Code capture is opted in and
// neither the project copy nor the user-level copy will handle the event.
// Global enable pins whatever binary ran it, under its own name: user-level
// hooks pinned to one not named entire still supersede the plugin.
func TestPluginCopySuperseded_UserCopyPinnedToRenamedBinary(t *testing.T) {
	e := newPluginEnv(t)
	e.globalEnable(t)
	bin := filepath.Join(t.TempDir(), "entire-beta")
	writeExecutable(t, bin)
	writePluginTestSettings(t, e.userFile(), nil, testHook{"Stop", "", userCmd(t, HookNameStop, bin, true)})
	if !(&ClaudeCodeAgent{}).PluginCopySuperseded(context.Background(), HookNameStop, []byte(`{"session_id":"s1"}`)) {
		t.Error("the plugin records beside user-level hooks pinned to entire-beta")
	}
}

// The user-level session-intent copy steps aside only for a project
// session-intent hook that runs on every tool call (ProjectHookSupersedesVerb),
// not for any project PostToolUse hook, so the plugin defers to it otherwise.
func TestPluginCopySuperseded_UserSessionIntentCopy(t *testing.T) {
	const payload = `{"session_id":"s1","tool_name":"Read"}`

	t.Run("acts beside other project PostToolUse hooks", func(t *testing.T) {
		e := newPluginEnv(t)
		e.putEntireOnPath(t)
		writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Agent", projectCmd(HookNamePostTask)})
		writePluginTestSettings(t, e.userFile(), nil, testHook{"PostToolUse", "", userCmd(t, HookNameSessionIntent, "", true)})
		if !(&ClaudeCodeAgent{}).PluginCopySuperseded(context.Background(), HookNameSessionIntent, []byte(payload)) {
			t.Error("the plugin records session-intent beside a user copy that does not step aside")
		}
	})

	t.Run("steps aside for the project's every-tool hook", func(t *testing.T) {
		e := newPluginEnv(t)
		// No entire on PATH: the project copy cannot run, and the pinned user
		// copy steps aside for it all the same.
		bin := filepath.Join(t.TempDir(), "entire")
		writeExecutable(t, bin)
		writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "", projectCmd(HookNameSessionIntent)})
		writePluginTestSettings(t, e.userFile(), nil, testHook{"PostToolUse", "", userCmd(t, HookNameSessionIntent, bin, true)})
		if (&ClaudeCodeAgent{}).PluginCopySuperseded(context.Background(), HookNameSessionIntent, []byte(payload)) {
			t.Error("the plugin defers to a user copy that steps aside for the project hook")
		}
	})
}

// A user-level hook scoped user/v<N> steps aside for any project Entire hook
// on its event however the flag is written, so the plugin records an event
// only that user hook would have covered.
func TestPluginCopySuperseded_UserCopyScopeForms(t *testing.T) {
	const payload = `{"session_id":"s1","tool_name":"Skill"}`
	for name, userCommand := range map[string]string{
		"equals form": projectHookCommandPrefix + "--scope=" + UserScopePrefix + "2 " + HookNamePostTask,
		"space form":  projectHookCommandPrefix + "--scope " + UserScopePrefix + "2 " + HookNamePostTask,
		"quoted form": projectHookCommandPrefix + "--scope '" + UserScopePrefix + "2' " + HookNamePostTask,
	} {
		t.Run(name, func(t *testing.T) {
			e := newPluginEnv(t)
			e.putEntireOnPath(t)
			writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Agent", projectCmd(HookNamePostTask)})
			writePluginTestSettings(t, e.userFile(), nil, testHook{"PostToolUse", "Skill", userCommand})
			if (&ClaudeCodeAgent{}).PluginCopySuperseded(context.Background(), HookNamePostTask, []byte(payload)) {
				t.Error("the plugin defers to a user copy that steps aside for the project's PostToolUse hook")
			}
		})
	}
}

func TestPluginCopySuperseded(t *testing.T) {
	stopPayload := `{"session_id":"s1"}`
	for name, tc := range map[string]struct {
		setup   func(t *testing.T, e pluginEnv)
		verb    string
		payload string
		want    bool
	}{
		"review session": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				t.Setenv(ReviewHooksOwnSessionEnvVar, "1")
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"not opted in": {
			setup: func(*testing.T, pluginEnv) {},
			verb:  HookNameStop, payload: stopPayload, want: true,
		},
		"opted in by global enable": {
			setup: func(t *testing.T, e pluginEnv) { t.Helper(); e.globalEnable(t) },
			verb:  HookNameStop, payload: stopPayload, want: false,
		},
		"opted in by enabledPlugins": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), map[string]any{"enabledPlugins": map[string]any{PluginID: true}})
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"enabledPlugins false opts out despite global enable": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				writePluginTestSettings(t, e.projectFile(false), map[string]any{"enabledPlugins": map[string]any{PluginID: false}})
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"local enabledPlugins true overrides shared false": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), map[string]any{"enabledPlugins": map[string]any{PluginID: false}})
				writePluginTestSettings(t, e.projectFile(true), map[string]any{"enabledPlugins": map[string]any{PluginID: true}})
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"project covers the event and can run": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"project covers the event but no entire on PATH": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"project's bare local-dev command runs without entire on PATH": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", agenttestutil.LegacyClaudeProjectDirCommand("hooks claude-code stop")})
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"project's wrapped local-dev command needs entire on PATH": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", agent.WrapProductionSilentHookCommand(agenttestutil.LegacyClaudeProjectDirCommand("hooks claude-code stop"))})
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"project session-start ran before a fresh install": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				t.Setenv(PluginFreshInstallEnvVar, "1")
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"SessionStart", "", projectCmd(HookNameSessionStart)})
			},
			verb: HookNameSessionStart, payload: stopPayload, want: false,
		},
		"fresh install does not affect other verbs": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				t.Setenv(PluginFreshInstallEnvVar, "1")
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"project PostToolUse Agent does not cover Skill": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Agent", projectCmd(HookNamePostTask)})
			},
			verb: HookNamePostTask, payload: `{"session_id":"s1","tool_name":"Skill"}`, want: false,
		},
		"project PostToolUse Agent covers Agent": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Agent", projectCmd(HookNamePostTask)})
			},
			verb: HookNamePostTask, payload: `{"session_id":"s1","tool_name":"Agent"}`, want: true,
		},
		"project post-task does not cover session-intent": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "*", projectCmd(HookNamePostTask)})
			},
			verb: HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Bash"}`, want: false,
		},
		"project session-intent covers session-intent": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Bash", projectCmd(HookNameSessionIntent)})
			},
			verb: HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Bash"}`, want: true,
		},
		"dead Task matcher does not cover Agent": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PreToolUse", "Task", projectCmd(HookNamePreTask)})
			},
			verb: HookNamePreTask, payload: `{"session_id":"s1","tool_name":"Agent"}`, want: false,
		},
		"SubagentStart matcher filters on agent type": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"SubagentStart", "workflow-subagent", projectCmd(HookNameSubagentStart)})
			},
			verb: HookNameSubagentStart, payload: `{"session_id":"s1","agent_type":"general-purpose"}`, want: false,
		},
		"malformed project file covers nothing": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				e.putEntireOnPath(t)
				writeRaw(t, e.projectFile(false), []byte(`{"hooks": {"Stop": `))
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"user copy covers and its pinned binary is there": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				bin := filepath.Join(t.TempDir(), "entire")
				writeExecutable(t, bin)
				writePluginTestSettings(t, e.userFile(), nil, testHook{"Stop", "", userCmd(t, HookNameStop, bin, true)})
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"user copy's pinned binary is missing": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				e.putEntireOnPath(t)
				bin := filepath.Join(t.TempDir(), "entire")
				writePluginTestSettings(t, e.userFile(), nil, testHook{"Stop", "", userCmd(t, HookNameStop, bin, true)})
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"user copy unpinned with entire on PATH": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.userFile(), nil, testHook{"Stop", "", userCmd(t, HookNameStop, "", true)})
			},
			verb: HookNameStop, payload: stopPayload, want: true,
		},
		"user copy unpinned without entire on PATH": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				writePluginTestSettings(t, e.userFile(), nil, testHook{"Stop", "", userCmd(t, HookNameStop, "", true)})
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
		"scoped user copy steps aside for the project's event, so the plugin fills the gap": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Agent", projectCmd(HookNamePostTask)})
				writePluginTestSettings(t, e.userFile(), nil, testHook{"PostToolUse", "Skill", userCmd(t, HookNamePostTask, "", true)})
			},
			verb: HookNamePostTask, payload: `{"session_id":"s1","tool_name":"Skill"}`, want: false,
		},
		"scoped user copy acts where the project has no hook for the event": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", projectCmd(HookNameStop)})
				writePluginTestSettings(t, e.userFile(), nil, testHook{"PostToolUse", "Skill", userCmd(t, HookNamePostTask, "", true)})
			},
			verb: HookNamePostTask, payload: `{"session_id":"s1","tool_name":"Skill"}`, want: true,
		},
		"unscoped user copy never steps aside": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.putEntireOnPath(t)
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"PostToolUse", "Agent", projectCmd(HookNamePostTask)})
				writePluginTestSettings(t, e.userFile(), nil, testHook{"PostToolUse", "Skill", userCmd(t, HookNamePostTask, "", false)})
			},
			verb: HookNamePostTask, payload: `{"session_id":"s1","tool_name":"Skill"}`, want: true,
		},
		"malformed user file covers nothing": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				e.globalEnable(t)
				e.putEntireOnPath(t)
				writeRaw(t, e.userFile(), []byte(`{"hooks": [`))
			},
			verb: HookNameStop, payload: stopPayload, want: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPluginEnv(t)
			tc.setup(t, e)
			got := (&ClaudeCodeAgent{}).PluginCopySuperseded(context.Background(), tc.verb, []byte(tc.payload))
			if got != tc.want {
				t.Errorf("PluginCopySuperseded(%q) = %v, want %v", tc.verb, got, tc.want)
			}
		})
	}
}

func TestPluginSessionContext(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ctx.txt")
	writeRaw(t, file, []byte("  plugin context\n"))
	t.Setenv(PluginSessionContextFileEnvVar, file)
	if got := (&ClaudeCodeAgent{}).PluginSessionContext(); got != "plugin context" {
		t.Errorf("PluginSessionContext() = %q", got)
	}
	writeRaw(t, file, bytes.Repeat([]byte("x"), pluginSessionContextMaxBytes+10))
	if got := (&ClaudeCodeAgent{}).PluginSessionContext(); len(got) != pluginSessionContextMaxBytes {
		t.Errorf("read %d bytes, want the bound %d", len(got), pluginSessionContextMaxBytes)
	}
	t.Setenv(PluginSessionContextFileEnvVar, "relative.txt")
	if got := (&ClaudeCodeAgent{}).PluginSessionContext(); got != "" {
		t.Errorf("relative path read %q", got)
	}
	t.Setenv(PluginSessionContextFileEnvVar, "")
	if got := (&ClaudeCodeAgent{}).PluginSessionContext(); got != "" {
		t.Errorf("unset read %q", got)
	}
}

func TestWriteSessionStartResponse(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := writeSessionStartResponse(&buf, "banner <b>", "ctx & more"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		SystemMessage      string `json:"systemMessage"`
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("not one JSON object: %v: %s", err, buf.String())
	}
	if got.SystemMessage != "banner <b>" || got.HookSpecificOutput.HookEventName != "SessionStart" || got.HookSpecificOutput.AdditionalContext != "ctx & more" {
		t.Errorf("response = %+v", got)
	}
	if strings.Count(strings.TrimSpace(buf.String()), "\n") != 0 {
		t.Errorf("response spans several lines: %q", buf.String())
	}
}
