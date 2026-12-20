//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"

	"github.com/stretchr/testify/require"
)

// pluginHookScope is the --scope the Entire plugin for Claude Code passes on
// every hook command (plugins/claude-code/scripts/capture.sh).
const pluginHookScope = claudecode.PluginScopePrefix + "v1"

// pluginCaptureDirs are the per-test configuration directories
// newPluginCaptureEnv points the hooks at.
type pluginCaptureDirs struct {
	entireConfig string // ENTIRE_CONFIG_DIR: the user-tier settings
	claudeConfig string // CLAUDE_CONFIG_DIR: Claude Code's user settings
}

// newPluginCaptureEnv isolates env for the plugin-scope tests: there are no
// Claude Code hooks anywhere unless the test adds them. The project has no
// .claude settings, and the test's own Claude config directory
// (CLAUDE_CONFIG_DIR) and Entire config directory (ENTIRE_CONFIG_DIR) start
// empty, so there are no user-level hooks and no user-tier rule unless the
// test writes one. CLAUDE_PROJECT_DIR is the repository, as Claude Code sets
// it for every hook it runs.
//
// Two variables the plugin path reads are cleared, since a developer running
// this suite can have them set: an `entire review` session exports
// ReviewHooksOwnSessionEnvVar to every shell its agent starts, which makes the
// plugin copy step aside, and PluginFreshInstallEnvVar=1 would change what
// counts as the project's SessionStart. An empty value reads as unset, and
// exec keeps the last of duplicate names.
func newPluginCaptureEnv(t *testing.T, env *TestEnv) pluginCaptureDirs {
	t.Helper()
	dirs := pluginCaptureDirs{entireConfig: t.TempDir(), claudeConfig: t.TempDir()}
	env.ExtraEnv = append(env.ExtraEnv,
		"ENTIRE_CONFIG_DIR="+dirs.entireConfig,
		"CLAUDE_CONFIG_DIR="+dirs.claudeConfig,
		"CLAUDE_PROJECT_DIR="+env.RepoDir,
		claudecode.ReviewHooksOwnSessionEnvVar+"=",
		claudecode.PluginFreshInstallEnvVar+"=",
	)
	require.NoFileExists(t, filepath.Join(env.RepoDir, ".claude", claudecode.ClaudeSettingsFileName))
	return dirs
}

// writeJSONFile writes value as JSON to path.
func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// runPluginHook runs a hook the way the plugin's capture.sh does:
// `entire hooks claude-code --scope=user/plugin-v1 <verb>` with the event
// payload on stdin. Returns the combined output.
func runPluginHook(t *testing.T, env *TestEnv, verb string, payload map[string]string) string {
	t.Helper()
	input, err := json.Marshal(payload)
	require.NoError(t, err)
	cmd := execx.NonInteractive(context.Background(), getTestBinary(), "hooks", agentClaudeCode, "--scope="+pluginHookScope, verb)
	cmd.Dir = env.RepoDir
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = append(testutil.GitIsolatedEnv(), "ENTIRE_TEST_CLAUDE_PROJECT_DIR="+env.ClaudeProjectDir)
	cmd.Env = append(cmd.Env, env.ExtraEnv...)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "plugin-scope %s failed\nInput: %s\nOutput: %s", verb, input, output)
	t.Logf("plugin-scope %s output: %s", verb, output)
	return string(output)
}

func sessionStartPayload(sessionID, transcriptPath string) map[string]string {
	return map[string]string{"session_id": sessionID, "transcript_path": transcriptPath, "source": "startup", "hook_event_name": "SessionStart"}
}

func promptPayload(sessionID, transcriptPath, prompt string) map[string]string {
	return map[string]string{"session_id": sessionID, "transcript_path": transcriptPath, "prompt": prompt, "hook_event_name": "UserPromptSubmit"}
}

func stopPayload(sessionID, transcriptPath string) map[string]string {
	return map[string]string{"session_id": sessionID, "transcript_path": transcriptPath, "hook_event_name": "Stop"}
}

// sessionStateBytes returns the raw session state file, nil when absent.
func sessionStateBytes(t *testing.T, env *TestEnv, sessionID string) []byte {
	t.Helper()
	commonDir := strings.TrimSpace(testutil.RunGit(t, env.RepoDir, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	data, err := os.ReadFile(filepath.Join(commonDir, "entire-sessions", sessionID+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return data
}

const (
	pluginCapturePrompt  = "Create main.go with hello world"
	pluginCaptureContent = "package main\n\nfunc main() {\n\tprintln(\"hello\")\n}\n"
)

// runPluginOnlyTurn runs one Claude Code turn whose only Entire hooks are the
// plugin's: session-start, user-prompt-submit, a file change, stop.
func runPluginOnlyTurn(t *testing.T, env *TestEnv, session *Session) {
	t.Helper()
	runPluginHook(t, env, claudecode.HookNameSessionStart, sessionStartPayload(session.ID, session.TranscriptPath))
	runPluginHook(t, env, claudecode.HookNameUserPromptSubmit, promptPayload(session.ID, session.TranscriptPath, pluginCapturePrompt))
	env.WriteFile("main.go", pluginCaptureContent)
	session.CreateTranscript(pluginCapturePrompt, []FileChange{{Path: "main.go", Content: pluginCaptureContent}})
	runPluginHook(t, env, claudecode.HookNameStop, stopPayload(session.ID, session.TranscriptPath))
}

// assertPluginCheckpoint checks that the commit carries a checkpoint holding
// session's turn, through the checkpoint store, so it holds whichever backend
// the repository uses (a never-enabled repository has no settings choosing
// the v1 branch). With onMetadataBranch it also validates the checkpoint on
// that branch file by file, as the other Claude Code integration tests do.
func assertPluginCheckpoint(t *testing.T, env *TestEnv, session *Session, onMetadataBranch bool) {
	t.Helper()
	checkpointID := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	require.NotEmpty(t, checkpointID, "the commit carries an Entire-Checkpoint trailer")
	infos := assertCheckpointCount(t, env, 1, "one turn, one commit")
	require.Equal(t, checkpointID, infos[0].CheckpointID.String(), "the trailer names the stored checkpoint")
	require.Equal(t, session.ID, infos[0].SessionID)
	require.Contains(t, infos[0].FilesTouched, "main.go")
	if !onMetadataBranch {
		return
	}
	require.True(t, env.BranchExists(paths.MetadataBranchName), "the commit condenses the session onto %s", paths.MetadataBranchName)
	require.Equal(t, env.GetLatestCheckpointID(), checkpointID)
	env.ValidateCheckpoint(CheckpointValidation{
		CheckpointID:              checkpointID,
		SessionID:                 session.ID,
		Strategy:                  strategy.StrategyNameManualCommit,
		FilesTouched:              []string{"main.go"},
		ExpectedPrompts:           []string{pluginCapturePrompt},
		ExpectedTranscriptContent: []string{pluginCapturePrompt, "main.go"},
	})
}

// The plugin-scope hook path end to end: with Claude Code capture opted in
// only for the plugin (no project or user-level Entire hook to defer to),
// session-start → user-prompt-submit → stop under --scope=user/plugin-v1
// records the turn, and the commit gets a checkpoint. Every real opt-in is
// covered: a committed enabledPlugins entry, a user-tier repository rule,
// and `global_enable` (what `entire enable --global --claude-capture=plugin`
// leaves: no Claude user hooks, the plugin installed). The user-tier opt-ins
// are also run in a repository `entire enable` never touched (no .entire).
// Without an opt-in, the same hooks record nothing, even with the plugin
// enabled in Claude Code's user settings as `claude plugin install` leaves
// it.
func TestClaudePluginScope_CapturesWhenOnlyPluginOptedIn(t *testing.T) {
	t.Parallel()

	enabledPlugins := map[string]any{"enabledPlugins": map[string]bool{claudecode.PluginID: true}}
	projectEnabledPlugins := func(t *testing.T, env *TestEnv, _ pluginCaptureDirs) {
		t.Helper()
		settings, err := json.Marshal(enabledPlugins)
		require.NoError(t, err)
		rel := filepath.Join(".claude", claudecode.ClaudeSettingsFileName)
		env.WriteFile(rel, string(settings))
		env.GitAdd(rel)
		env.GitCommit("Enable the Entire plugin for Claude Code")
	}
	userTierRepoRule := func(t *testing.T, env *TestEnv, dirs pluginCaptureDirs) {
		t.Helper()
		writeJSONFile(t, filepath.Join(dirs.entireConfig, "settings.json"), map[string]any{
			"repos": map[string]any{env.RepoDir: map[string]any{"enabled": true}},
		})
	}
	globalEnable := func(t *testing.T, _ *TestEnv, dirs pluginCaptureDirs) {
		t.Helper()
		writeJSONFile(t, filepath.Join(dirs.entireConfig, "settings.json"), map[string]any{"global_enable": true})
	}

	cases := []struct {
		name         string
		neverEnabled bool // newNeverEnabledRepo: no .entire settings
		optIn        func(t *testing.T, env *TestEnv, dirs pluginCaptureDirs)
	}{
		{"project enabledPlugins", false, projectEnabledPlugins},
		{"user-tier repository rule", false, userTierRepoRule},
		{"user-tier repository rule, never enabled", true, userTierRepoRule},
		{"global_enable", false, globalEnable},
		{"global_enable, never enabled", true, globalEnable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var env *TestEnv
			if tc.neverEnabled {
				env = newNeverEnabledRepo(t)
			} else {
				env = NewFeatureBranchEnv(t)
			}
			dirs := newPluginCaptureEnv(t, env)
			tc.optIn(t, env, dirs)

			session := env.NewSession()
			runPluginOnlyTurn(t, env, session)

			state := env.AssertTurnEndRecorded(session.ID, "main.go")
			require.Equal(t, agent.AgentTypeClaudeCode, state.AgentType)

			env.GitCommitWithHooks("Add main.go", "main.go")
			assertPluginCheckpoint(t, env, session, !tc.neverEnabled)
		})
	}

	t.Run("not opted in", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		dirs := newPluginCaptureEnv(t, env)
		writeJSONFile(t, filepath.Join(dirs.claudeConfig, claudecode.ClaudeSettingsFileName), enabledPlugins)

		session := env.NewSession()
		runPluginOnlyTurn(t, env, session)

		state, err := env.GetSessionState(session.ID)
		require.NoError(t, err)
		require.Nil(t, state, "installing the plugin alone captures nothing")
		env.GitCommitWithHooks("Add main.go", "main.go")
		require.Empty(t, env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()), "no checkpoint without an opt-in")
	})
}

// With the project's committed Entire hooks present and runnable, the plugin
// copy of every event steps aside: it leaves the session state exactly as it
// found it, and the project copy alone records the turn the commit
// checkpoints.
func TestClaudePluginScope_StepsAsideForProjectHooks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("runs the committed hook commands through /bin/sh")
	}
	env := NewFeatureBranchEnv(t)
	newPluginCaptureEnv(t, env)

	// The project copy needs an `entire` on PATH to count as acting
	// (agent.HookBinaryRuns); make it the binary under test.
	binDir := t.TempDir()
	require.NoError(t, os.Symlink(getTestBinary(), filepath.Join(binDir, "entire")))
	env.ExtraEnv = append(env.ExtraEnv, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	output, err := env.RunCLIWithError("enable", "--agent", agentClaudeCode)
	require.NoError(t, err, "enable --agent claude-code: %s", output)
	projectCommands := projectClaudeHookCommands(t, env)

	runner := env.newHookRunner()
	runProjectHook := func(event string, payload map[string]string) {
		t.Helper()
		input, err := json.Marshal(payload)
		require.NoError(t, err)
		require.NotEmpty(t, projectCommands[event], "enable installs a project %s hook", event)
		for _, command := range projectCommands[event] {
			out := runner.runShellHookCommandWithOutput(command, input, env.ExtraEnv...)
			require.NoError(t, out.Err, "project %s hook %q\nstdout: %s\nstderr: %s", event, command, out.Stdout, out.Stderr)
		}
	}
	// Claude Code starts both copies of an event in parallel with no order;
	// running the plugin's first and comparing the state around it shows it
	// did nothing, whatever the project copy did before. A copy that steps
	// aside also prints nothing: no second session-start banner.
	both := func(event, verb string, payload map[string]string) {
		t.Helper()
		before := sessionStateBytes(t, env, payload["session_id"])
		pluginOutput := runPluginHook(t, env, verb, payload)
		require.Equal(t, string(before), string(sessionStateBytes(t, env, payload["session_id"])),
			"the plugin copy of %s steps aside for the project hook and leaves the session state alone", verb)
		require.Empty(t, pluginOutput, "the plugin copy of %s steps aside silently", verb)
		runProjectHook(event, payload)
	}

	session := env.NewSession()
	both("SessionStart", claudecode.HookNameSessionStart, sessionStartPayload(session.ID, session.TranscriptPath))
	both("UserPromptSubmit", claudecode.HookNameUserPromptSubmit, promptPayload(session.ID, session.TranscriptPath, pluginCapturePrompt))
	env.WriteFile("main.go", pluginCaptureContent)
	session.CreateTranscript(pluginCapturePrompt, []FileChange{{Path: "main.go", Content: pluginCaptureContent}})
	both("Stop", claudecode.HookNameStop, stopPayload(session.ID, session.TranscriptPath))

	state := env.AssertTurnEndRecorded(session.ID, "main.go")
	require.Equal(t, 1, state.StepCount, "one copy recorded the turn")

	env.GitCommitWithHooks("Add main.go", "main.go")
	assertPluginCheckpoint(t, env, session, true)
}

// projectClaudeHookCommands returns the commands of the project's
// .claude/settings.json hooks, by event.
func projectClaudeHookCommands(t *testing.T, env *TestEnv) map[string][]string {
	t.Helper()
	var file struct {
		Hooks map[string][]claudecode.ClaudeHookMatcher `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal([]byte(env.ReadFile(filepath.Join(".claude", claudecode.ClaudeSettingsFileName))), &file))
	commands := map[string][]string{}
	for event, matchers := range file.Hooks {
		for _, matcher := range matchers {
			for _, hook := range matcher.Hooks {
				commands[event] = append(commands[event], hook.Command)
			}
		}
	}
	return commands
}
