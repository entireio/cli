package claudecode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	agenttestutil "github.com/entireio/cli/cmd/entire/cli/agent/testutil"
)

// Every hook command shape Entire writes, for every verb the plugin runs,
// reads as invoking exactly that verb.
func TestClaudeCodeHookVerbs_EveryShapeEntireWrites(t *testing.T) {
	t.Parallel()
	pinned := filepath.Join(t.TempDir(), "bin dir", "entire")
	user, err := userHookCommands(pinned)
	if err != nil {
		t.Fatal(err)
	}
	const winPinned = `C:\Users\dev\bin\entire.exe`
	// Global enable pins whatever binary ran it, under its own name.
	renamed := map[string]hookCommands{}
	for _, name := range []string{"entire-beta", "entire_darwin_arm64", "ent"} {
		cmds, err := userHookCommands(filepath.Join(t.TempDir(), "bin", name))
		if err != nil {
			t.Fatal(err)
		}
		renamed[name] = cmds
	}
	for _, verb := range append(PluginCaptureVerbs(), HookNamePostTodo) {
		project := projectHookCommandPrefix + verb
		scoped := userHookCommandPrefix() + verb
		pluginScoped := projectHookCommandPrefix + "--scope=" + PluginScopePrefix + "v1 " + verb
		shapes := map[string]string{
			"project silent":                projectHookCommands.silent(verb),
			"project warning":               projectHookCommands.warning(verb),
			"user pinned silent":            user.silent(verb),
			"user pinned warning":           user.warning(verb),
			"bare":                          project,
			"plugin scope":                  pluginScoped,
			"windows silent":                agent.WrapWindowsProductionSilentHookCommand(project),
			"windows cmd host":              agent.WrapWindowsProductionSilentHookCommandForCmdHost(project),
			"windows direct":                agent.WrapWindowsProductionSilentHookCommandDirect(project),
			"windows plain-text warning":    agent.WrapWindowsProductionPlainTextWarningHookCommand(project, agent.WarningFormatMultiLine),
			"windows pinned user":           agent.WrapWindowsSilentHookCommand(winPinned, scoped),
			"legacy local-dev":              agenttestutil.LegacyLocalDevCommand("hooks claude-code " + verb),
			"legacy CLAUDE_PROJECT_DIR":     agenttestutil.LegacyClaudeProjectDirCommand("hooks claude-code " + verb),
			"wrapped legacy local-dev":      agent.WrapProductionSilentHookCommand(agenttestutil.LegacyClaudeProjectDirCommand("hooks claude-code " + verb)),
			"env-prefixed":                  "ENTIRE_LOG_LEVEL=warn " + project,
			"exec after a cd":               "cd \"$CLAUDE_PROJECT_DIR\" && exec " + scoped,
			"quoted pinned path, hand made": `'/opt/entire tools/entire' hooks claude-code ` + verb,
		}
		for name, cmds := range renamed {
			shapes["user pinned "+name+" silent"] = cmds.silent(verb)
			shapes["user pinned "+name+" warning"] = cmds.warning(verb)
		}
		for name, command := range shapes {
			if got := claudeCodeHookVerbs(command); !slices.Equal(got, []string{verb}) {
				t.Errorf("%s %s: claudeCodeHookVerbs(%q) = %v, want [%s]", verb, name, command, got, verb)
			}
		}
	}
}

// Commands that do not run a Claude Code hook verb read as running none, and
// a verb is never read as a shorter one it starts with.
func TestClaudeCodeHookVerbs_Others(t *testing.T) {
	t.Parallel()
	for command, want := range map[string][]string{
		"entire hooks codex stop":                                             nil,
		"entire status --json":                                                nil,
		"myentire hooks claude-code stop":                                     nil,
		"entire hooks claude-code-x stop":                                     nil,
		"entire hooks claude-code stop-failure":                               {HookNameStopFailure},
		"entire hooks claude-code session-start-x":                            {"session-start-x"},
		"entire hooks claude-code stop; entire hooks claude-code session-end": {HookNameStop, HookNameSessionEnd},
		"": nil,
	} {
		if got := claudeCodeHookVerbs(command); !slices.Equal(got, want) {
			t.Errorf("claudeCodeHookVerbs(%q) = %v, want %v", command, got, want)
		}
	}
}

// dedupeHook is one hook entry of a dedupe scenario's project settings.
type dedupeHook struct {
	event, matcher, command, ifRule string
}

func writeDedupeSettings(t *testing.T, path string, hooks ...dedupeHook) {
	t.Helper()
	byEvent := map[string][]map[string]any{}
	for _, h := range hooks {
		entry := map[string]any{"type": "command", "command": h.command}
		if h.ifRule != "" {
			entry["if"] = h.ifRule
		}
		byEvent[h.event] = append(byEvent[h.event], map[string]any{"matcher": h.matcher, "hooks": []map[string]any{entry}})
	}
	data, err := json.Marshal(map[string]any{"hooks": byEvent})
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, path, data)
}

// The project copy covers a plugin event only where it runs the same verb on
// that event: matchers on SessionStart (source) and SubagentStop (agent type)
// count, the command's verb and agent count on every event, a matcher Go
// cannot compile covers nothing, a foreign `if` narrows the hook so it covers
// nothing, and a command Entire did not write that still runs the verb
// covers. Lettered cases are the review's scenarios.
func TestPluginCopySuperseded_ExactProjectCoverage(t *testing.T) {
	sessionStart := projectCmd(HookNameSessionStart)
	for name, tc := range map[string]struct {
		hooks    []dedupeHook
		noEntire bool
		noGlobal bool
		verb     string
		payload  string
		want     bool
	}{
		"A: SessionStart startup matcher, resume source": {
			hooks: []dedupeHook{{"SessionStart", "startup", sessionStart, ""}},
			verb:  HookNameSessionStart, payload: `{"session_id":"s1","source":"resume"}`, want: false,
		},
		"A: SessionStart startup matcher, startup source": {
			hooks: []dedupeHook{{"SessionStart", "startup", sessionStart, ""}},
			verb:  HookNameSessionStart, payload: `{"session_id":"s1","source":"startup"}`, want: true,
		},
		"A0: project has only Stop, SessionStart event": {
			hooks: []dedupeHook{{"Stop", "", projectCmd(HookNameStop), ""}},
			verb:  HookNameSessionStart, payload: `{"session_id":"s1","source":"startup"}`, want: false,
		},
		"B: SubagentStop Explore matcher, general-purpose agent": {
			hooks: []dedupeHook{{"SubagentStop", "Explore", projectCmd(HookNameSubagentStop), ""}},
			verb:  HookNameSubagentStop, payload: `{"session_id":"s1","agent_type":"general-purpose"}`, want: false,
		},
		"B: SubagentStop Explore matcher, Explore agent": {
			hooks: []dedupeHook{{"SubagentStop", "Explore", projectCmd(HookNameSubagentStop), ""}},
			verb:  HookNameSubagentStop, payload: `{"session_id":"s1","agent_type":"Explore"}`, want: true,
		},
		"C: Stop hook running session-end": {
			hooks: []dedupeHook{{"Stop", "", projectCmd(HookNameSessionEnd), ""}},
			verb:  HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
		"C2: Stop hook running another agent's stop": {
			hooks: []dedupeHook{{"Stop", "", agent.WrapProductionSilentHookCommand("entire hooks codex stop"), ""}},
			verb:  HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
		"C: project Stop hook carrying a user scope steps aside for itself": {
			hooks: []dedupeHook{{"Stop", "", userCmd(t, HookNameStop, "", true), ""}},
			verb:  HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
		"C: project Stop hook carrying a user scope, space form": {
			hooks: []dedupeHook{{"Stop", "", projectHookCommandPrefix + "--scope " + UserScopePrefix + "2 " + HookNameStop, ""}},
			verb:  HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
		"C: project Stop hook carrying the plugin scope, quoted space form": {
			hooks: []dedupeHook{{"Stop", "", projectHookCommandPrefix + "--scope '" + PluginScopePrefix + "v1' " + HookNameStop, ""}},
			verb:  HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
		"C: project Stop hook carrying the plugin scope": {
			hooks: []dedupeHook{{"Stop", "", projectHookCommandPrefix + "--scope=" + PluginScopePrefix + "v1 " + HookNameStop, ""}},
			verb:  HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
		"D: PreToolUse lookahead matcher Go cannot compile": {
			hooks: []dedupeHook{{"PreToolUse", `^(?!Agent$).*`, projectCmd(HookNamePreTask), ""}},
			verb:  HookNamePreTask, payload: `{"session_id":"s1","tool_name":"Agent"}`, want: false,
		},
		"D: PreToolUse regexp matcher covering Agent": {
			hooks: []dedupeHook{{"PreToolUse", `^Ag.*`, projectCmd(HookNamePreTask), ""}},
			verb:  HookNamePreTask, payload: `{"session_id":"s1","tool_name":"Agent"}`, want: true,
		},
		"D: PreToolUse star matcher": {
			hooks: []dedupeHook{{"PreToolUse", "*", projectCmd(HookNamePreTask), ""}},
			verb:  HookNamePreTask, payload: `{"session_id":"s1","tool_name":"Agent"}`, want: true,
		},
		"F: pre-task with a foreign if": {
			hooks: []dedupeHook{{"PreToolUse", "Agent", projectCmd(HookNamePreTask), "Agent(nomatch*)"}},
			verb:  HookNamePreTask, payload: `{"session_id":"s1","tool_name":"Agent"}`, want: false,
		},
		// CLIs up to v0.14.1 limited the hook to Bash echo calls; the plugin's
		// runs on every tool call, so that entry does not stand in for it.
		"session-intent where CLIs up to v0.14.1 put it": {
			hooks: []dedupeHook{{"PostToolUse", "Bash", projectCmd(HookNameSessionIntent), "Bash(echo *)"}},
			verb:  HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Bash"}`, want: false,
		},
		"session-intent as installed now covers any tool": {
			hooks: []dedupeHook{{"PostToolUse", "", projectCmd(HookNameSessionIntent), ""}},
			verb:  HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Read"}`, want: true,
		},
		"session-intent under Bash does not cover another tool": {
			hooks: []dedupeHook{{"PostToolUse", "Bash", projectCmd(HookNameSessionIntent), ""}},
			verb:  HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Read"}`, want: false,
		},
		"session-intent with a foreign if": {
			hooks: []dedupeHook{{"PostToolUse", "Bash", projectCmd(HookNameSessionIntent), "Bash(ls *)"}},
			verb:  HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Bash"}`, want: false,
		},
		"session-intent without an if": {
			hooks: []dedupeHook{{"PostToolUse", "Bash", projectCmd(HookNameSessionIntent), ""}},
			verb:  HookNameSessionIntent, payload: `{"session_id":"s1","tool_name":"Bash"}`, want: true,
		},
		"W: env-prefixed Stop beside Entire's SessionStart": {
			hooks: []dedupeHook{
				{"SessionStart", "", sessionStart, ""},
				{"Stop", "", "ENTIRE_LOG_LEVEL=warn entire hooks claude-code stop", ""},
			},
			noGlobal: true,
			verb:     HookNameStop, payload: `{"session_id":"s1"}`, want: true,
		},
		"W: env-prefixed Stop without entire on PATH": {
			hooks:    []dedupeHook{{"Stop", "", "ENTIRE_LOG_LEVEL=warn entire hooks claude-code stop", ""}},
			noEntire: true,
			verb:     HookNameStop, payload: `{"session_id":"s1"}`, want: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPluginEnv(t)
			if !tc.noGlobal {
				e.globalEnable(t)
			}
			if !tc.noEntire {
				e.putEntireOnPath(t)
			}
			writeDedupeSettings(t, e.projectFile(false), tc.hooks...)
			got := (&ClaudeCodeAgent{}).PluginCopySuperseded(context.Background(), tc.verb, []byte(tc.payload))
			if got != tc.want {
				t.Errorf("PluginCopySuperseded(%q, %s) = %v, want %v", tc.verb, tc.payload, got, tc.want)
			}
		})
	}
}

// Doctor keeps its own bias: a matcher Go cannot compile still reads as
// covering there, so it never adds a second hook beside a working one.
func TestMatcherCoverage_DoctorAndDedupeBiases(t *testing.T) {
	t.Parallel()
	const lookahead = `^(?!Agent$).*`
	if !matcherCoversTool(lookahead, "Agent") {
		t.Error("matcherCoversTool no longer reads an uncompilable matcher as covering")
	}
	if matcherCoversForDedupe(lookahead, "Agent") {
		t.Error("matcherCoversForDedupe reads an uncompilable matcher as covering")
	}
	for _, matcher := range []string{"", "*", "Agent", "Agent|Task", "Agent, Task", "^Ag"} {
		if !matcherCoversForDedupe(matcher, "Agent") {
			t.Errorf("matcherCoversForDedupe(%q, Agent) = false", matcher)
		}
	}
}
