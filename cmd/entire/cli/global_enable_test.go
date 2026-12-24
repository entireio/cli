package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// agentUserHomes are the user-level config directories the global-enable
// tests point Codex, Pi and OpenCode at. None exists unless a test creates
// it, so an agent a test does not set up is not in use, and nothing reaches
// the developer's real agent config.
type agentUserHomes struct{ codex, pi, xdgConfig string }

func isolateAgentUserHomes(t *testing.T) agentUserHomes {
	t.Helper()
	base := t.TempDir()
	homes := agentUserHomes{
		codex:     filepath.Join(base, "codex"),
		pi:        filepath.Join(base, "pi", "agent"),
		xdgConfig: filepath.Join(base, "xdg"),
	}
	t.Setenv("CODEX_HOME", homes.codex)
	t.Setenv("PI_CODING_AGENT_DIR", homes.pi)
	t.Setenv("XDG_CONFIG_HOME", homes.xdgConfig)
	return homes
}

// runVersionWithUserFlag runs `entire version` outside any repository with
// the given user settings file, and returns the isolated Claude config dir.
// t.Setenv/t.Chdir make these tests process-global, so no t.Parallel.
func runVersionWithUserFlag(t *testing.T, userSettings string) (claudeDir, stderr string) {
	t.Helper()
	entireDir := t.TempDir()
	claudeDir = t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	if os.Getenv("CODEX_HOME") == "" { // a test may have set the homes up itself
		isolateAgentUserHomes(t)
	}
	t.Chdir(t.TempDir())
	if userSettings != "" {
		if err := os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(userSettings), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	root := NewRootCmd()
	var errOut bytes.Buffer
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&errOut)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("entire version failed: %v", err)
	}
	return claudeDir, errOut.String()
}

// With the flag on, any Entire invocation — here one outside every
// repository — puts Entire's hooks into the user-level Claude settings, so
// Claude calls Entire in repositories that were never enabled.
func TestGlobalEnable_FlagOnInstallsUserLevelClaudeHooks(t *testing.T) {
	claudeDir, stderr := runVersionWithUserFlag(t, `{"global_enable": true}`)

	data, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil {
		t.Fatalf("user-level Claude settings not written: %v", err)
	}
	if !strings.Contains(string(data), "entire hooks claude-code --scope=user/v2 stop") {
		t.Errorf("user-level Claude settings lack Entire's hooks:\n%s", data)
	}
	if !strings.Contains(stderr, filepath.Join(claudeDir, "settings.json")) {
		t.Errorf("stderr does not name the file it changed: %q", stderr)
	}
}

// Codex set up after `entire enable --global` gets its hooks the next time
// Entire runs, and that path also says the hooks need approving in Codex.
func TestGlobalEnable_LaterCodexInstallSaysToApprove(t *testing.T) {
	homes := isolateAgentUserHomes(t)
	require.NoError(t, os.MkdirAll(homes.codex, 0o750))
	_, stderr := runVersionWithUserFlag(t, `{"global_enable": true}`)
	assert.Contains(t, stderr, "added Entire's Codex hooks to "+filepath.Join(homes.codex, "hooks.json"))
	assert.Contains(t, stderr, "open /hooks in Codex")
}

// A command that refuses to run, here in a bare repository, does nothing: it
// leaves the user-level hooks alone too.
func TestGlobalEnable_RefusedCommandSkipsInstall(t *testing.T) {
	entireDir := t.TempDir()
	claudeDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	isolateAgentUserHomes(t)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	bare := t.TempDir()
	testutil.RunGit(t, bare, "init", "--bare", "-q")
	t.Chdir(bare)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)

	root := NewRootCmd()
	var errOut bytes.Buffer
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&errOut)
	root.SetArgs([]string{"checkpoint", "list"})
	err := root.Execute()
	require.ErrorIs(t, err, paths.ErrNoWorkTree)

	assert.NoFileExists(t, filepath.Join(claudeDir, "settings.json"))
	assert.NotContains(t, errOut.String(), "Global enable is on")
}

func TestGlobalEnable_FlagOffLeavesClaudeSettingsAlone(t *testing.T) {
	for name, file := range map[string]string{
		"no user file": "",
		"flag off":     `{"global_enable": false}`,
		"old key":      `{"preferences": {"enabled": true}}`,
	} {
		t.Run(name, func(t *testing.T) {
			claudeDir, _ := runVersionWithUserFlag(t, file)
			if _, err := os.Stat(filepath.Join(claudeDir, "settings.json")); !os.IsNotExist(err) {
				t.Errorf("user-level Claude settings touched with the flag off (stat err = %v)", err)
			}
		})
	}
}

// Hidden commands (hook invocations, background workers), `entire enable`
// (which installs hooks itself) and `entire disable` do not (re)install the
// user-level hooks.
func TestGlobalEnable_HiddenEnableAndDisableCommandsSkipInstall(t *testing.T) {
	t.Parallel()
	root := NewRootCmd()
	for _, args := range [][]string{
		{"hooks", "claude-code", "stop"},
		{"hooks", "git", "pre-push"},
		{"__sweep_sessions"},
		{"enable"},
		{"disable"},
	} {
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatalf("find %v: %v", args, err)
		}
		if !skipsGlobalEnableHooks(cmd) {
			t.Errorf("%v would install the user-level hooks", args)
		}
	}
	for _, args := range [][]string{{"version"}, {"status"}} {
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatalf("find %v: %v", args, err)
		}
		if skipsGlobalEnableHooks(cmd) {
			t.Errorf("%v skips the user-level hooks", args)
		}
	}
	// The annotation decides, not the name.
	unannotated := &cobra.Command{Use: "enable"}
	(&cobra.Command{Use: "entire"}).AddCommand(unannotated)
	if skipsGlobalEnableHooks(unannotated) {
		t.Error("an unannotated command named enable skips the user-level hooks")
	}
}

// runGlobalCmd runs `entire <args>` in a fresh git repository with isolated
// Entire and Claude config directories, returning those directories and the
// command's output. claudeDir is created only when withClaude is set.
func runGlobalCmd(t *testing.T, withClaude bool, userSettings string, args ...string) (entireDir, claudeDir, repo, out string, err error) {
	t.Helper()
	return runGlobalCmdAs(t, withClaude, userSettings, "", args...)
}

// runGlobalCmdAs is runGlobalCmd with agentVar, when set, marking the caller
// as an agent session.
func runGlobalCmdAs(t *testing.T, withClaude bool, userSettings, agentVar string, args ...string) (entireDir, claudeDir, repo, out string, err error) {
	t.Helper()
	entireDir = t.TempDir()
	claudeDir = filepath.Join(t.TempDir(), "claude")
	if withClaude {
		if mkErr := os.Mkdir(claudeDir, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
	}
	repo = t.TempDir()
	testutil.InitRepo(t, repo)
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	if os.Getenv("CODEX_HOME") == "" { // a test may have set the homes up itself
		isolateAgentUserHomes(t)
	}
	clearAgentCallerEnv(t)
	if agentVar != "" {
		t.Setenv(agentVar, "1")
	}
	pinTestHookBinary(t)
	t.Chdir(repo)
	if userSettings != "" {
		if wErr := os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(userSettings), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	}

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(args)
	err = root.Execute()
	return entireDir, claudeDir, repo, buf.String(), err
}

func readUserSettingsFile(t *testing.T, entireDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(entireDir, usersettings.FileName))
	if err != nil {
		t.Fatalf("read user settings: %v", err)
	}
	return string(data)
}

// `entire enable --global` writes the switch, keeps the rest of the file,
// installs Claude's user-level hooks at once, and leaves the repository it
// ran in untouched.
func TestEnableGlobal_WritesTheFlagAndInstallsHooks(t *testing.T) {
	entireDir, claudeDir, repo, out, err := runGlobalCmd(t, true,
		`{"preferences": {"telemetry": false}}`, "enable", "--global", "--yes")
	if err != nil {
		t.Fatalf("enable --global: %v\n%s", err, out)
	}
	assert.JSONEq(t, `{"preferences": {"telemetry": false}, "global_enable": true}`, readUserSettingsFile(t, entireDir))

	hooks, readErr := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if readErr != nil || !strings.Contains(string(hooks), "entire hooks claude-code --scope=user/v2 stop") {
		t.Errorf("Claude user-level hooks not installed (err=%v):\n%s", readErr, hooks)
	}
	if !strings.Contains(out, filepath.Join(claudeDir, "settings.json")) {
		t.Errorf("output does not name the hooks file:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(repo, ".entire")); !os.IsNotExist(statErr) {
		t.Errorf("enable --global set up the current repository (stat err = %v)", statErr)
	}
	assert.Contains(t, out, "Accepted with --yes")
	assert.Contains(t, out, "records your coding agent sessions (Claude Code, Codex, Pi and OpenCode) in every git repository")
	assert.NotContains(t, out, "other agents are recorded only where you ran it", "global enable covers every agent")
	assert.Contains(t, out, "may later leave this machine without a commit", "the consent does not promise sessions leave only with a push")
	assert.Contains(t, out, "pushed with your git pushes")
}

// With no Claude config directory, nothing is created and the output does
// not claim hooks were installed. The "not set up" lines name the directory
// Entire looked for: Pi's agent directory and OpenCode's config directory,
// not the file's own directory.
func TestEnableGlobal_WithoutClaudeSaysSo(t *testing.T) {
	homes := isolateAgentUserHomes(t)
	entireDir, claudeDir, _, out, err := runGlobalCmd(t, false, "", "enable", "--global", "-y")
	if err != nil {
		t.Fatalf("enable --global: %v\n%s", err, out)
	}
	assert.JSONEq(t, `{"global_enable": true}`, readUserSettingsFile(t, entireDir))
	if _, statErr := os.Stat(claudeDir); !os.IsNotExist(statErr) {
		t.Errorf("Claude config dir created (stat err = %v)", statErr)
	}
	if strings.Contains(out, "Added Entire's hooks") {
		t.Errorf("output claims hooks were installed:\n%s", out)
	}
	assert.Contains(t, out, "Pi is not set up here ("+homes.pi+" not found)")
	assert.Contains(t, out, "("+filepath.Join(homes.xdgConfig, "opencode")+" not found)")
}

func TestDisableGlobal_WritesFalseAndKeepsTheRest(t *testing.T) {
	entireDir, _, _, out, err := runGlobalCmd(t, true,
		`{"global_enable": true, "repos": {"github/acme/app": {"log_level": "debug"}}}`, "disable", "--global")
	if err != nil {
		t.Fatalf("disable --global: %v\n%s", err, out)
	}
	assert.JSONEq(t, `{"global_enable": false, "repos": {"github/acme/app": {"log_level": "debug"}}}`,
		readUserSettingsFile(t, entireDir))
	assert.NotContains(t, out, "repos entry", "no entry enables a repository")
}

// disable --global also takes Entire's hooks out of Claude Code's user-level
// settings (the merge's keeping of user keys is tested in claudecode), and
// names the repositories a repos entry alone enabled, which recorded only
// through those hooks.
func TestDisableGlobal_RemovesTheUserLevelClaudeHooks(t *testing.T) {
	const on = `{"global_enable": true, "repos": {"gh/acme/app": {"enabled": true}}}`
	_, claudeDir, _, out, err := runGlobalCmd(t, true, on, "enable", "--global")
	if err != nil {
		t.Fatalf("enable --global: %v\n%s", err, out)
	}
	hooksPath := filepath.Join(claudeDir, "settings.json")

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"disable", "--global"})
	if err := root.Execute(); err != nil {
		t.Fatalf("disable --global: %v\n%s", err, buf.String())
	}
	assert.NoFileExists(t, hooksPath, "enable --global created the file, and it held only Entire's hooks")
	assert.Contains(t, buf.String(), "Removed Entire's hooks from Claude Code's user-level config")
	assert.Contains(t, buf.String(), "entire enable --agent <name>")
}

// enable --global installs every in-use agent's user-level hooks, skips the
// ones not in use, and disable --global removes them all.
func TestGlobal_InstallsAndRemovesEveryAgentsUserLevelHooks(t *testing.T) {
	homes := isolateAgentUserHomes(t)
	for _, dir := range []string{homes.codex, homes.pi, filepath.Join(homes.xdgConfig, "opencode")} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
	}
	codexHooks := filepath.Join(homes.codex, "hooks.json")
	piExtension := filepath.Join(homes.pi, "extensions", "entire", "index.ts")
	openCodePlugin := filepath.Join(homes.xdgConfig, "opencode", "plugin", "entire.ts")

	_, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, readUserSettingsRaw(t, codexHooks), "--scope=user/v1")
	assert.FileExists(t, piExtension)
	assert.FileExists(t, openCodePlugin)
	assert.Contains(t, out, "Added Entire's hooks to Codex's user-level config")
	assert.Contains(t, out, "open /hooks in Codex", "Codex needs the hooks approved")

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"disable", "--global"})
	require.NoError(t, root.Execute(), buf.String())
	assert.NoFileExists(t, codexHooks, "enable --global created the file, and it held only Entire's hooks")
	assert.NoFileExists(t, piExtension)
	assert.NoFileExists(t, openCodePlugin)
}

func readUserSettingsRaw(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// --global covers every repository, so a repository-scoped flag beside it is
// an error, and nothing is written.
func TestGlobal_RejectsRepositoryFlags(t *testing.T) {
	for name, args := range map[string][]string{
		"enable --agent":      {"enable", "--global", "--agent", "claude-code"},
		"enable --local":      {"enable", "--global", "--local"},
		"enable --telemetry":  {"enable", "--global", "--yes", "--telemetry=false"},
		"disable --project":   {"disable", "--global", "--project"},
		"disable --uninstall": {"disable", "--global", "--uninstall"},
	} {
		t.Run(name, func(t *testing.T) {
			entireDir, _, _, out, err := runGlobalCmd(t, true, "", args...)
			if err == nil {
				t.Fatalf("%v succeeded:\n%s", args, out)
			}
			if !strings.Contains(err.Error(), "--global") {
				t.Errorf("error does not name --global: %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(entireDir, usersettings.FileName)); !os.IsNotExist(statErr) {
				t.Errorf("user settings written despite the error (stat err = %v)", statErr)
			}
		})
	}
}

// An agent session cannot turn global enable on, or even
// re-run it once it is on: the answer is the user's. Nothing is written.
func TestEnableGlobal_RefusesAnAgentSession(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		args []string
	}{
		"turn on":    {"", []string{"enable", "--global", "--yes"}},
		"already on": {`{"global_enable": true}`, []string{"enable", "--global"}},
	} {
		t.Run(name, func(t *testing.T) {
			entireDir, claudeDir, _, out, err := runGlobalCmdAs(t, true, tc.file, "CLAUDECODE", tc.args...)
			if err == nil {
				t.Fatalf("%v from an agent session succeeded:\n%s", tc.args, out)
			}
			assert.Contains(t, err.Error(), "ask the user to run it")
			if tc.file == "" {
				assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName))
			} else {
				assert.JSONEq(t, tc.file, readUserSettingsFile(t, entireDir))
			}
			assert.NoFileExists(t, filepath.Join(claudeDir, "settings.json"))
		})
	}
}

// Without a terminal to ask in and without --yes, nothing is written: not the
// user settings file, and not Claude's hooks.
func TestEnableGlobal_RefusesWithoutConfirmation(t *testing.T) {
	entireDir, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global")
	if err == nil {
		t.Fatalf("enable --global without a terminal or --yes succeeded:\n%s", out)
	}
	assert.Contains(t, err.Error(), "--yes")
	assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName))
	assert.NoFileExists(t, filepath.Join(claudeDir, "settings.json"))
}

// The prompt shows the disclosure where the question is asked; declining
// writes nothing, accepting writes the flag.
func TestEnableGlobal_PromptAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []string // one per prompt: consent, then the recording rule
		want    bool
	}{
		"accept":  {[]string{"y\n", "1\n"}, true},
		"decline": {[]string{"n\n"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(interactive.EnvTestTTY, "1")
			t.Setenv("ACCESSIBLE", "1")
			var terminal bytes.Buffer
			answerPrompts(t, &terminal, tc.answers...)
			answerGlobalTelemetry(t, false)

			entireDir, _, _, out, err := runGlobalCmd(t, false, "", "enable", "--global")
			if err != nil {
				t.Fatalf("enable --global: %v\n%s", err, out)
			}
			assert.Contains(t, terminal.String(), "records your coding agent sessions")
			assert.Contains(t, terminal.String(), "pushed with your git pushes")
			if tc.want {
				assert.JSONEq(t, `{"global_enable": true, "preferences": {"telemetry": false}}`, readUserSettingsFile(t, entireDir))
			} else {
				assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName))
			}
		})
	}
}

// On a first run the recording choice is asked before global_enable is
// written: when it cannot be answered, nothing is saved and the command fails
// rather than recording every repository.
func TestEnableGlobal_FirstRunUnansweredRecordingChoiceWritesNothing(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "1")
	t.Setenv("ACCESSIBLE", "1")
	var terminal bytes.Buffer
	answerPrompts(t, &terminal, "y\n")
	answered := openPromptTerminal
	openPromptTerminal = func() (promptTerminal, error) {
		if strings.Contains(terminal.String(), "records your coding agent sessions") {
			return promptTerminal{}, errors.New("no terminal")
		}
		return answered()
	}

	entireDir, _, _, out, err := runGlobalCmd(t, false, "", "enable", "--global")
	require.Error(t, err, out)
	assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName))
	assert.NotContains(t, out, "now enabled in every repository")
}

// The recording-rule picker renders on the prompt terminal, not on the
// command's streams: with stdout or stderr redirected it is still seen and
// answered.
func TestEnableGlobal_RecordingPickerUsesPromptTerminal(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "1")
	t.Setenv("ACCESSIBLE", "1")
	var terminal bytes.Buffer
	answerPrompts(t, &terminal, "y\n", "1\n")
	answerGlobalTelemetry(t, false)

	entireDir, _, _, out, err := runGlobalCmd(t, false, "", "enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, terminal.String(), "Which repositories should Entire record?")
	assert.NotContains(t, out, "Which repositories should Entire record?")
	assert.Contains(t, readUserSettingsFile(t, entireDir), `"global_enable": true`)
}

// answerPrompts serves each prompt terminal opened in turn one answer,
// rendering every prompt on terminal.
func answerPrompts(t *testing.T, terminal *bytes.Buffer, answers ...string) {
	t.Helper()
	prev := openPromptTerminal
	openPromptTerminal = func() (promptTerminal, error) {
		require.NotEmpty(t, answers, "unexpected extra prompt")
		in := answers[0]
		answers = answers[1:]
		return promptTerminal{in: strings.NewReader(in), out: terminal}, nil
	}
	t.Cleanup(func() { openPromptTerminal = prev })
}

// newGlobalOnlyRepo is a git repository with no settings of its own, in a
// process whose user settings turn global enable on (or off).
func newGlobalOnlyRepo(t *testing.T, globalEnable bool) string {
	t.Helper()
	repo := setupTestRepo(t)
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "claude"))
	clearAgentCallerEnv(t)
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	t.Cleanup(settings.ClearOriginKeyCache)
	content := `{"global_enable": false}`
	if globalEnable {
		content = `{"global_enable": true}`
	}
	if err := os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo
}

// runRepoCmd runs `entire enable`/`entire disable` (args[0]) in the current
// repository. The identity resolver fails: these repositories already have a
// git identity, so asking for one is a bug.
func runRepoCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var cmd *cobra.Command
	switch args[0] {
	case "disable":
		cmd = newDisableCmd()
	case "configure":
		cmd = newSetupCmd()
	default:
		cmd = newEnableCmdWithIdentityResolverFactory(func(io.Writer, io.Writer, bool) gitIdentityResolver {
			return func(context.Context) (*authProfile, error) {
				return nil, errors.New("identity resolver called")
			}
		})
	}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args[1:])
	err := cmd.Execute()
	return buf.String(), err
}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return out
}

// userReposEntry returns the user settings file's repos[key], or nil.
func userReposEntry(t *testing.T, key string) map[string]any {
	t.Helper()
	repos, ok := readJSONFile(t, filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))["repos"].(map[string]any)
	if !ok {
		return nil
	}
	entry, ok := repos[key].(map[string]any)
	if !ok {
		return nil
	}
	return entry
}

// Running `entire enable` in a repository that was on only through global
// enable records that the developer enabled it themselves. The claim goes to
// the user settings file, so it covers every clone and worktree of the
// repository. (The committed-disabled path is
// TestEnable_CommittedDisabledUnderGlobalKeepsTheCommittedFile.)
func TestEnable_ClaimsARepoEnabledOnlyByGlobal(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	out, err := runRepoCmd(t, "enable")
	require.NoError(t, err, out)
	assert.Equal(t, true, userReposEntry(t, "gh/acme/widgets")["enabled"])
	assert.Contains(t, out, "every clone of github.com/acme/widgets")
	if local, err := os.ReadFile(filepath.Join(repo, EntireSettingsLocalFile)); err == nil {
		assert.NotContains(t, string(local), `"enabled": true`, "the claim is clone-wide, not this worktree's")
	}

	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.True(t, s.Enabled)
	assert.False(t, s.EnabledOnlyByGlobal())
}

// An agent cannot claim a repository on the developer's behalf: enable still
// succeeds, but the repository stays on only through global enable and the
// output says the developer has to run it themselves.
func TestEnable_AgentSessionDoesNotClaim(t *testing.T) {
	newGlobalOnlyRepo(t, true)
	t.Setenv("CLAUDECODE", "1")

	out, err := runRepoCmd(t, "enable")
	if err != nil {
		t.Fatalf("enable: %v\n%s", err, out)
	}
	assert.Contains(t, out, "ask the user to run `entire enable` here themselves")
	s, err := settings.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assert.True(t, s.EnabledOnlyByGlobal())
}

// The claim is best effort: enable already succeeded, so a failed write is a
// warning, not an error. A user settings file that does not parse is refused
// rather than rewritten.
func TestClaimRepoFromGlobalEnable_WarnsWhenTheWriteFails(t *testing.T) {
	newGlobalOnlyRepo(t, true)
	path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	if err := os.WriteFile(path, []byte(`{"global_enable": true, "repos": [1]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	claimRepoFromGlobalEnable(t.Context(), &out, &errOut, false)
	assert.Empty(t, out.String())
	assert.Contains(t, errOut.String(), "Warning: Entire stays enabled here only through global enable")
}

// `entire disable` in a global-only repository turns it off for every clone
// and worktree through the user settings file, writes nothing in the
// worktree, and says global enable is still on elsewhere.
func TestDisable_GlobalOnlyRepo(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	out, err := runRepoCmd(t, "disable")
	if err != nil {
		t.Fatalf("disable: %v\n%s", err, out)
	}
	assert.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"])
	assert.NoFileExists(t, filepath.Join(repo, EntireSettingsLocalFile))
	assert.Contains(t, out, "every clone of github.com/acme/widgets")
	assert.Contains(t, out, "global enable stays on for your other repositories")

	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assert.False(t, s.Enabled)
}

// A second `entire disable` in a repository a `repos` entry already turned off
// says so, naming the entry, and writes nothing in the worktree.
func TestDisable_AlreadyOffByReposEntry(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	if out, err := runRepoCmd(t, "disable"); err != nil {
		t.Fatalf("first disable: %v\n%s", err, out)
	}
	settings.ClearOriginKeyCache()

	out, err := runRepoCmd(t, "disable")
	if err != nil {
		t.Fatalf("second disable: %v\n%s", err, out)
	}
	assert.Contains(t, out, `already off here: turned off by "github.com/acme/widgets"`)
	assert.NoFileExists(t, filepath.Join(repo, EntireSettingsLocalFile))
}

// A folder rule turning this clone off does not count as already off: it
// leaves clones outside the folder recording, so `entire disable` writes the
// repository's own entry, which turns off a clone outside the folder too.
func TestDisable_FolderRuleOffWritesRepoEntry(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	folder := filepath.ToSlash(filepath.Dir(repo)) + "/"
	path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	content := fmt.Sprintf(`{"global_enable": true, "repos": {%q: {"enabled": false}}}`, folder)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	out, err := runRepoCmd(t, "disable")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "already off here")
	assert.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"])
	assert.NoFileExists(t, filepath.Join(repo, EntireSettingsLocalFile))

	// Not t.TempDir: those share the folder the rule covers.
	other, err := os.MkdirTemp("", "widgets-clone-") //nolint:usetesting // must sit outside the t.TempDir folder the rule covers
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	testutil.InitRepo(t, other)
	testutil.RunGit(t, other, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	t.Chdir(other)
	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.False(t, s.Enabled, "a clone outside the folder")
}

// `entire disable --project` in a global-only repository writes the committed
// file and still keeps the local file out of git, but does not print the
// "stays on elsewhere" line: that line is only for the local-file path.
func TestDisableProject_GlobalOnlyRepo(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	out, err := runRepoCmd(t, "disable", "--project")
	if err != nil {
		t.Fatalf("disable --project: %v\n%s", err, out)
	}
	assert.Equal(t, false, readJSONFile(t, filepath.Join(repo, EntireSettingsFile))["enabled"])
	assert.NoFileExists(t, filepath.Join(repo, EntireSettingsLocalFile))
	gitignore, readErr := os.ReadFile(filepath.Join(repo, ".entire", ".gitignore"))
	if readErr != nil {
		t.Fatalf("disable --project did not write .entire/.gitignore: %v", readErr)
	}
	assert.Contains(t, string(gitignore), "settings.local.json")
	assert.NotContains(t, out, "global enable stays on for your other repositories")

	s, err := settings.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assert.False(t, s.Enabled)
}

// With global enable off, disable is exactly what it was: no .gitignore, and
// no mention of global enable.
func TestDisable_GlobalOffIsUnchanged(t *testing.T) {
	repo := newGlobalOnlyRepo(t, false)
	writeSettings(t, `{"enabled": true}`)
	out, err := runRepoCmd(t, "disable")
	if err != nil {
		t.Fatalf("disable: %v\n%s", err, out)
	}
	assert.NoFileExists(t, filepath.Join(repo, ".entire", ".gitignore"))
	assert.NotContains(t, out, "global enable")
}

// The SessionStart banner follows the user flag, which it checks before
// spawning git to look for hooks.
func TestGlobalEnableBannerSuffix_FollowsTheUserFlag(t *testing.T) {
	for _, on := range []bool{true, false} {
		newGlobalOnlyRepo(t, on)
		got := globalEnableBannerSuffix(t.Context(), agent.AgentNameClaudeCode)
		if on != strings.Contains(got, "Entire is recording this repository (global enable). Run `entire disable` here to stop.") {
			t.Errorf("global_enable %v: banner suffix %q", on, got)
		}
	}
}

// The first-time notice shows once per repository: the session that installs
// its git hooks is the last one to see it.
func TestGlobalEnableBannerSuffix_OncePerRepo(t *testing.T) {
	newGlobalOnlyRepo(t, true)
	require.NotEmpty(t, globalEnableBannerSuffix(t.Context(), agent.AgentNameClaudeCode))
	_, err := strategy.InstallGitHook(t.Context(), true, false)
	require.NoError(t, err)
	assert.Empty(t, globalEnableBannerSuffix(t.Context(), agent.AgentNameClaudeCode))
}

// A repository on only through global enable gets its git hooks on the first
// agent session; doctor says so rather than offering a repair.
func TestCheckGitHooks_GlobalOnlyRepoBeforeFirstSession(t *testing.T) {
	newGlobalOnlyRepo(t, true)
	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkGitHooks(cmd, false))
	assert.NotContains(t, stdout.String(), "NOT INSTALLED")
	assert.Contains(t, stdout.String(), "first agent session")
}

// After `entire disable --global`, a repository set up only through global
// enable keeps its git hooks. Status says "not set up"; doctor and status
// both name the leftover hooks and how to remove them instead of one calling
// them OK.
func TestLeftoverGitHooksAfterGlobalDisable(t *testing.T) {
	newGlobalOnlyRepo(t, false)
	_, err := strategy.InstallGitHook(t.Context(), true, false)
	require.NoError(t, err)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkGitHooks(cmd, false))
	assert.NotContains(t, stdout.String(), "✓ Git hooks: OK")
	assert.Contains(t, stdout.String(), "entire disable --uninstall")

	var buf bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &buf, false, false))
	assert.Contains(t, buf.String(), "not set up")
	assert.Contains(t, buf.String(), "entire disable --uninstall")
}

// disable --global says what it leaves behind in repositories global enable
// set up: their git hooks, which do nothing until removed.
func TestDisableGlobal_NamesLeftoverGitHooks(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, `{"global_enable": true}`, "disable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "keep Entire's git hooks")
	assert.Contains(t, out, "entire disable --uninstall")
}

// A user settings file Entire cannot read turns global enable off everywhere.
// The next SessionStart says so in the session banner, once per session, even
// in a repository that is now not set up; agents without a banner get stderr.
// Doctor names it too.
func TestUnreadableUserSettings_SurfacedAtSessionStartAndInDoctor(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	payload := `{"session_id": "unreadable-settings-1", "transcript_path": "", "source": "startup"}`
	stdout, out, err := runSessionStartCapturingStdout(t, payload, "hooks", "claude-code", "session-start")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "could not read your user settings")
	assert.Contains(t, stdout, `"systemMessage"`)
	assert.Contains(t, stdout, "could not read your user settings")

	stdout, out, err = runSessionStartCapturingStdout(t, payload, "hooks", "claude-code", "session-start")
	require.NoError(t, err, out)
	assert.Empty(t, stdout, "shown once per session")

	stdout, out, err = runSessionStartCapturingStdout(t, `{"session_id": "unreadable-settings-2"}`, "hooks", "opencode", "session-start")
	require.NoError(t, err, out)
	assert.Empty(t, stdout)
	assert.Contains(t, out, "could not read your user settings")

	cmd, doctorOut := newTestCmd(t)
	checkUserLevelHooks(cmd)
	assert.Contains(t, doctorOut.String(), "Entire user settings: UNREADABLE")
}

// In a set-up repository the lifecycle banner ends with the notice: one line
// for Codex, an indented one for the others.
func TestUnreadableUserSettingsBannerSuffix(t *testing.T) {
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	assert.Empty(t, unreadableUserSettingsBannerSuffix(t.Context(), agent.AgentNameClaudeCode))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true`), 0o600))
	assert.True(t, strings.HasPrefix(unreadableUserSettingsBannerSuffix(t.Context(), agent.AgentNameClaudeCode), "\n  Entire could not read"))
	codex := unreadableUserSettingsBannerSuffix(t.Context(), agent.AgentNameCodex)
	assert.True(t, strings.HasPrefix(codex, " Entire could not read"))
	assert.NotContains(t, codex, "\n")
}

// runSessionStartCapturingStdout runs a hook with an unreadable user settings
// file and payload on stdin, returning what the agent's hook response wrote to
// os.Stdout and the command's own output.
func runSessionStartCapturingStdout(t *testing.T, payload string, args ...string) (stdout, out string, err error) {
	t.Helper()
	entireDir := t.TempDir()
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "claude"))
	if os.Getenv("CODEX_HOME") == "" {
		isolateAgentUserHomes(t)
	}
	clearAgentCallerEnv(t)
	t.Chdir(repo)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true`), 0o600))

	r, w, pipeErr := os.Pipe()
	require.NoError(t, pipeErr)
	saved := os.Stdout
	os.Stdout = w
	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetIn(strings.NewReader(payload))
	root.SetArgs(args)
	err = root.Execute()
	os.Stdout = saved
	require.NoError(t, w.Close())
	captured, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	return string(captured), buf.String(), err
}

// Turning global enable on when it is on, or off when it was never on, says
// so; turning it off when it was never on does not create the user settings
// file.
func TestGlobal_AlreadyOnAndNeverOn(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, `{"global_enable": true}`, "enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "already enabled in every repository")

	entireDir, _, _, out, err := runGlobalCmd(t, true, "", "disable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "was not enabled in every repository")
	assert.NotContains(t, out, "git hooks", "nothing global enable set up to mention")
	assert.NotContains(t, out, "stay enabled")
	assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName))
}

// A user settings file that does not parse is refused before the --yes
// disclosure is printed: nothing was accepted.
func TestEnableGlobal_UnreadableFileRefusedBeforeDisclosure(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, `{"global_enable": `, "enable", "--global", "--yes")
	require.Error(t, err)
	assert.NotContains(t, out, "Accepted with --yes")
}

// disable --global keeps a user-level settings file that held the user's own
// keys before Entire's hooks were merged in.
func TestDisableGlobal_KeepsAUsersOwnSettingsFile(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, `{"global_enable": true}`, "version")
	require.NoError(t, err, out)
	hooksPath := filepath.Join(claudeDir, "settings.json")
	require.NoError(t, os.WriteFile(hooksPath, []byte(`{"model": "opus"}`), 0o600))
	installUserHooks(t.Context(), nil, func(agent.UserHookInstaller, userHookInstallResult) {})

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"disable", "--global"})
	require.NoError(t, root.Execute(), buf.String())
	assert.JSONEq(t, `{"model": "opus"}`, readUserSettingsRaw(t, hooksPath))
}

// `entire disable` in a repository claimed in the user settings file (a repos
// entry with enabled: true) turns that entry off, for every clone and
// worktree, rather than writing this worktree's local file.
func TestDisable_ClaimedRepoWritesTheReposEntry(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/gadgets.git")
	out, err := runRepoCmd(t, "enable")
	require.NoError(t, err, out)
	require.Equal(t, true, userReposEntry(t, "gh/acme/gadgets")["enabled"])

	out, err = runRepoCmd(t, "disable")
	require.NoError(t, err, out)
	assert.Equal(t, false, userReposEntry(t, "gh/acme/gadgets")["enabled"])
	assert.Contains(t, out, "every clone of github.com/acme/gadgets")
	if local, readErr := os.ReadFile(filepath.Join(repo, EntireSettingsLocalFile)); readErr == nil {
		assert.NotContains(t, string(local), `"enabled"`)
	}
	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.False(t, s.Enabled)
}

// Replacing an existing Entire file (a user edit, or an older render) is an
// update, and says so, in enable --global and on any later command.
func TestGlobal_ReplacingAnEditedCopySaysUpdated(t *testing.T) {
	homes := isolateAgentUserHomes(t)
	require.NoError(t, os.MkdirAll(homes.pi, 0o750))
	extension := filepath.Join(homes.pi, "extensions", "entire", "index.ts")
	_, _, _, out, err := runGlobalCmd(t, false, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Added Entire's hooks to Pi's user-level config")

	edited := readUserSettingsRaw(t, extension) + "// my edit\n"
	require.NoError(t, os.WriteFile(extension, []byte(edited), 0o644))
	_, _, _, out, err = runGlobalCmd(t, false, `{"global_enable": true}`, "enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Updated Entire's hooks in Pi's user-level config")

	require.NoError(t, os.WriteFile(extension, []byte(edited), 0o644))
	_, _, _, out, err = runGlobalCmd(t, false, `{"global_enable": true}`, "version")
	require.NoError(t, err, out)
	assert.Contains(t, out, "updated Entire's Pi hooks in")
}

// After `entire disable` in a repository on only through global enable, the
// repos entry says enabled: false. `entire enable` must turn that same entry
// back on, say so once, and status must then report the repository enabled.
func TestEnable_ReenablesAfterDisableInGlobalOnlyRepo(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	out, err := runRepoCmd(t, "disable")
	require.NoError(t, err, out)
	require.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"])

	out, err = runRepoCmd(t, "enable")
	require.NoError(t, err, out)
	assert.Equal(t, true, userReposEntry(t, "gh/acme/widgets")["enabled"])
	assert.NotContains(t, out, "already enabled")
	assert.Equal(t, 1, strings.Count(out, "now enabled"), out)

	settings.ClearOriginKeyCache()
	var status bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &status, false, false))
	assert.Contains(t, status.String(), "Enabled")
	assert.NotContains(t, status.String(), "(global enable)")
}

// `entire enable` in a repository whose committed settings turn Entire off,
// with global enable on, records the developer's choice in their own repos
// entry. The team's committed file is not edited, and status does not call
// the repository enabled through global enable.
func TestEnable_CommittedDisabledUnderGlobalKeepsTheCommittedFile(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	writeSettings(t, `{"enabled": false}`)
	committed := filepath.Join(repo, EntireSettingsFile)
	before, err := os.ReadFile(committed)
	require.NoError(t, err)

	out, err := runRepoCmd(t, "enable")
	require.NoError(t, err, out)
	after, err := os.ReadFile(committed)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the committed settings file was edited")
	assert.Equal(t, true, userReposEntry(t, "gh/acme/widgets")["enabled"])
	assert.Contains(t, out, "every clone of github.com/acme/widgets")

	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.True(t, s.Enabled)
	assert.False(t, s.EnabledOnlyByGlobal())
	var status bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &status, false, false))
	assert.Contains(t, status.String(), "Enabled")
	assert.NotContains(t, status.String(), "global enable")
	var js bytes.Buffer
	require.NoError(t, runStatusJSON(t.Context(), &js))
	assert.NotContains(t, js.String(), `"enabled_by"`)
}

// Reinstalling Codex's user-level hooks over older Entire ones is an update.
func TestGlobal_CodexUpgradeSaysUpdated(t *testing.T) {
	homes := isolateAgentUserHomes(t)
	require.NoError(t, os.MkdirAll(homes.codex, 0o750))
	hooks := filepath.Join(homes.codex, "hooks.json")
	_, _, _, out, err := runGlobalCmd(t, false, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	older := strings.ReplaceAll(readUserSettingsRaw(t, hooks), "--scope=user/v1", "--scope=user/v0")
	require.NoError(t, os.WriteFile(hooks, []byte(older), 0o600))
	_, _, _, out, err = runGlobalCmd(t, false, `{"global_enable": true}`, "enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Updated Entire's hooks in Codex's user-level config")
}

// `entire disable --uninstall` in a global-only repository records that the
// repository is off in the user settings file; otherwise the user-level hooks
// would treat it as configured and reinstall its git hooks on the next prompt.
func TestUninstall_GlobalOnlyRepoRecordsExclusion(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	writeSettings(t, testSettingsEnabled)

	var stdout, stderr bytes.Buffer
	if err := runUninstall(t.Context(), &stdout, &stderr, true); err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, stdout.String(), stderr.String())
	}
	assert.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"])
	assert.Contains(t, stdout.String(), "every clone of github.com/acme/widgets")

	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assert.False(t, s.Enabled)
}

// With global enable off and no repos entry, uninstall writes no user
// settings entry.
func TestUninstall_GlobalOffWritesNoExclusion(t *testing.T) {
	newGlobalOnlyRepo(t, false)
	writeSettings(t, testSettingsEnabled)

	var stdout, stderr bytes.Buffer
	if err := runUninstall(t.Context(), &stdout, &stderr, true); err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, stdout.String(), stderr.String())
	}
	assert.JSONEq(t, `{"global_enable": false}`,
		readUserSettingsFile(t, os.Getenv(userdirs.EnvConfigDir)))
}

// describeRepoKeys classifies keys as the matcher does, so a "~/" key reads as
// a path, and names every key written.
func TestDescribeRepoKeys(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "every worktree of ~/src/widgets", describeRepoKeys([]string{"~/src/widgets"}))
	assert.Equal(t, "every clone of github.com/acme/widgets and every worktree of /src/widgets",
		describeRepoKeys([]string{"gh/acme/widgets", "/src/widgets"}))
}

// answerGlobalTelemetry answers enable --global's telemetry question with
// consent and returns how many times it was asked.
func answerGlobalTelemetry(t *testing.T, consent bool) *int {
	t.Helper()
	asked := 0
	prev := promptGlobalTelemetry
	promptGlobalTelemetry = func(choice *EntireSettings) error {
		asked++
		choice.Telemetry = &consent
		return nil
	}
	t.Cleanup(func() { promptGlobalTelemetry = prev })
	return &asked
}

// enable --global asks the telemetry question in a terminal and saves the
// answer to the user preferences; --yes asks nothing, saves nothing, and says
// where to set it; an answer already there is not asked again.
func TestEnableGlobal_TelemetryChoiceGoesToUserPreferences(t *testing.T) {
	t.Run("terminal answer saved", func(t *testing.T) {
		t.Setenv(interactive.EnvTestTTY, "1")
		asked := answerGlobalTelemetry(t, true)
		entireDir, _, _, out, err := runGlobalCmd(t, false, `{"global_enable": true, "other": {"k": 1}}`, "enable", "--global", "--all")
		require.NoError(t, err, out)
		assert.Equal(t, 1, *asked)
		assert.JSONEq(t, `{"global_enable": true, "other": {"k": 1}, "preferences": {"telemetry": true}}`, readUserSettingsFile(t, entireDir))
		assert.Contains(t, out, "Saved to "+filepath.Join(entireDir, usersettings.FileName)+"; applies to every repo.")
	})
	t.Run("yes saves nothing", func(t *testing.T) {
		asked := answerGlobalTelemetry(t, true)
		entireDir, _, _, out, err := runGlobalCmd(t, false, "", "enable", "--global", "--yes")
		require.NoError(t, err, out)
		assert.Zero(t, *asked)
		assert.JSONEq(t, `{"global_enable": true}`, readUserSettingsFile(t, entireDir))
		assert.Contains(t, out, "set preferences.telemetry in "+filepath.Join(entireDir, usersettings.FileName))
	})
	t.Run("existing value not asked again", func(t *testing.T) {
		t.Setenv(interactive.EnvTestTTY, "1")
		asked := answerGlobalTelemetry(t, true)
		entireDir, _, _, out, err := runGlobalCmd(t, false, `{"global_enable": true, "preferences": {"telemetry": false}}`, "enable", "--global", "--all")
		require.NoError(t, err, out)
		assert.Zero(t, *asked)
		assert.JSONEq(t, `{"global_enable": true, "preferences": {"telemetry": false}}`, readUserSettingsFile(t, entireDir))
		assert.NotContains(t, out, "Saved to")
	})
}

// Under global enable IsSetUpAny is true everywhere. Enabling a repository
// with no settings file of its own writes the backend already in effect, so
// the new file does not drop it to the git-branch fallback; with settings of
// its own nothing is written.
func TestEnableCheckpointBackend_GlobalEnable(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	settings.ClearCheckpointBackendCache()
	t.Cleanup(settings.ClearCheckpointBackendCache)
	ctx := context.Background()
	require.True(t, settings.IsSetUpAny(ctx))
	assert.Equal(t, "git-refs", enableCheckpointBackend(ctx, "", false), "no legacy branch: refs")

	testutil.RunGit(t, repo, "commit", "--allow-empty", "-m", "init")
	testutil.RunGit(t, repo, "branch", paths.MetadataBranchName)
	settings.ClearCheckpointBackendCache()
	assert.Equal(t, "git-branch", enableCheckpointBackend(ctx, "", false), "legacy branch kept")
	testutil.RunGit(t, repo, "branch", "-D", paths.MetadataBranchName)

	entireDir := os.Getenv(userdirs.EnvConfigDir)
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName),
		[]byte(`{"global_enable": true, "preferences": {"checkpoints": {"primary": {"type": "git-branch"}}}}`), 0o600))
	settings.ClearCheckpointBackendCache()
	assert.Equal(t, "git-branch", enableCheckpointBackend(ctx, "", false), "the user preference is kept")

	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"), []byte(`{"enabled": true}`), 0o600))
	assert.Empty(t, enableCheckpointBackend(ctx, "", false), "the repository's own settings decide")
}

// `entire enable --agent` takes the same backend as the interactive path in
// a repository on only through global enable.
func TestEnableAgent_GlobalOnlyRepoWritesBackendInEffect(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	t.Cleanup(settings.ClearCheckpointBackendCache)
	settings.ClearCheckpointBackendCache()
	out, err := runRepoCmd(t, "enable", "--agent", "claude-code")
	require.NoError(t, err, out)
	data, err := os.ReadFile(filepath.Join(repo, ".entire", "settings.json"))
	require.NoError(t, err, out)
	assert.Contains(t, string(data), `"git-refs"`)
}

// globalOnlyBackend resolves the checkpoint backend of repo with a cold cache;
// no config is the legacy git-branch default.
func globalOnlyBackend(t *testing.T, repo string) string {
	t.Helper()
	settings.ClearCheckpointBackendCache()
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(settings.WithWorktreeRoot(context.Background(), repo))
	require.NoError(t, err)
	if cfg == nil {
		require.Equal(t, settings.CheckpointsSourceDefault, source)
		return "git-branch"
	}
	return cfg.Primary.Type
}

// The first settings file written in a repository on only through global
// enable records the checkpoint backend decision first, so a file without a
// checkpoints block does not move the clone to the legacy branch.
func TestFirstSettingsWrite_GlobalOnlyRepoStaysOnRefs(t *testing.T) {
	// The review profile writers (review.writeRawReviewProfiles) save through
	// this raw path.
	writeReviewProfile := func(t *testing.T, _ string) {
		t.Helper()
		ctx := context.Background()
		path, raw, _, err := settings.LoadLocalRaw(ctx)
		require.NoError(t, err)
		raw["review_profiles"] = json.RawMessage(`{"quick":{}}`)
		require.NoError(t, settings.SaveLocalRaw(ctx, path, raw))
	}
	cases := map[string]func(t *testing.T, repo string){
		"configure --local --session-intent=false": func(t *testing.T, _ string) {
			t.Helper()
			out, err := runRepoCmd(t, "configure", "--local", "--session-intent=false")
			require.NoError(t, err, out)
		},
		"configure --local --summarize-timeout-seconds 30": func(t *testing.T, _ string) {
			t.Helper()
			out, err := runRepoCmd(t, "configure", "--local", "--summarize-timeout-seconds", "30")
			require.NoError(t, err, out)
		},
		"review profile write": writeReviewProfile,
		// Plain disable here writes a user settings repos entry instead.
		"disable --project": func(t *testing.T, repo string) {
			t.Helper()
			out, err := runRepoCmd(t, "disable", "--project")
			require.NoError(t, err, out)
			require.FileExists(t, filepath.Join(repo, ".entire", "settings.json"))
		},
	}
	for name, write := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newGlobalOnlyRepo(t, true)
			t.Cleanup(settings.ClearCheckpointBackendCache)
			settings.ClearCheckpointBackendCache()
			write(t, repo)
			assert.Equal(t, "git-refs", settings.RecordedCheckpointBackend(context.Background(), repo))
			assert.Equal(t, "git-refs", globalOnlyBackend(t, repo))
		})
	}

	// An exact repos entry claims the repository, without global enable:
	// the user settings file still sets it up, so the same holds.
	t.Run("exact repos entry, no global enable", func(t *testing.T) {
		repo := newGlobalOnlyRepo(t, false)
		t.Cleanup(settings.ClearCheckpointBackendCache)
		testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
		require.NoError(t, os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName),
			[]byte(`{"repos": {"gh/acme/widgets": {"enabled": true}}}`), 0o600))
		settings.ClearOriginKeyCache()
		settings.ClearCheckpointBackendCache()
		out, err := runRepoCmd(t, "configure", "--local", "--session-intent=false")
		require.NoError(t, err, out)
		assert.Equal(t, "git-refs", settings.RecordedCheckpointBackend(context.Background(), repo))
		assert.Equal(t, "git-refs", globalOnlyBackend(t, repo))
	})

	t.Run("local v1 branch", func(t *testing.T) {
		repo := newGlobalOnlyRepo(t, true)
		t.Cleanup(settings.ClearCheckpointBackendCache)
		testutil.WriteFile(t, repo, "a.txt", "a")
		testutil.GitAdd(t, repo, "a.txt")
		testutil.GitCommit(t, repo, "init")
		testutil.CreateBranch(t, repo, paths.MetadataBranchName)
		settings.ClearCheckpointBackendCache()
		out, err := runRepoCmd(t, "configure", "--local", "--session-intent=false")
		require.NoError(t, err, out)
		assert.Equal(t, "git-branch", globalOnlyBackend(t, repo))
	})
}

// A repository an older CLI set up (a committed settings file with no
// checkpoints block) keeps the legacy git-branch default even when global
// enable is on and it has no v1 branch in sight: its settings file already
// exists, so no decision is recorded on a later write.
func TestFirstSettingsWrite_OlderCLIRepoKeepsBranch(t *testing.T) {
	for name, args := range map[string][]string{
		"configure": {"configure", "--local", "--summarize-timeout-seconds", "30"},
		"disable":   {"disable", "--project"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newGlobalOnlyRepo(t, true)
			t.Cleanup(settings.ClearCheckpointBackendCache)
			testutil.WriteFile(t, repo, ".entire/settings.json", `{"enabled": true}`)
			testutil.GitAdd(t, repo, ".entire/settings.json")
			testutil.GitCommit(t, repo, "older CLI setup")
			settings.ClearCheckpointBackendCache()
			out, err := runRepoCmd(t, args...)
			require.NoError(t, err, out)
			assert.Equal(t, "git-branch", globalOnlyBackend(t, repo))
			assert.Empty(t, settings.RecordedCheckpointBackend(context.Background(), repo))
		})
	}
}

// With global enable off, a folder rule turning this clone on is not the
// developer's claim: disable writes the repository's own entry without
// mentioning global enable, and enable undoes it.
func TestDisableEnable_FolderRuleWithoutGlobalEnable(t *testing.T) {
	for _, folderOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("folder enabled %v", folderOn), func(t *testing.T) {
			repo := newGlobalOnlyRepo(t, false)
			testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
			folder := filepath.ToSlash(filepath.Dir(repo)) + "/"
			path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
			content := fmt.Sprintf(`{"repos": {%q: {"enabled": %v}}}`, folder, folderOn)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

			out, err := runRepoCmd(t, "disable")
			require.NoError(t, err, out)
			assert.NotContains(t, out, "global enable")
			assert.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"])
			settings.ClearOriginKeyCache()

			out, err = runRepoCmd(t, "enable")
			require.NoError(t, err, out)
			settings.ClearOriginKeyCache()
			s, err := settings.Load(t.Context())
			require.NoError(t, err)
			assert.True(t, s.Enabled, out)
		})
	}
}

// `entire disable` then `entire enable` in a clone whose local file enabled it
// turns the other clones back on too: enable flips the repository's own
// `enabled: false` entry that disable wrote, not only the local file that
// outranks it here.
func TestDisableEnable_LocalClaimRestoresOtherClones(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, EntireSettingsLocalFile), []byte(`{"enabled": true}`), 0o644))

	out, err := runRepoCmd(t, "disable")
	require.NoError(t, err, out)
	require.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"])
	settings.ClearOriginKeyCache()
	out, err = runRepoCmd(t, "enable")
	require.NoError(t, err, out)
	assert.Equal(t, true, userReposEntry(t, "gh/acme/widgets")["enabled"], out)

	other := t.TempDir()
	testutil.InitRepo(t, other)
	testutil.RunGit(t, other, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	t.Chdir(other)
	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.True(t, s.Enabled, "the other clone records again")
}

// An agent running `entire enable` in a repository the org rule leaves out
// changes nothing: no settings file in the worktree, and one message saying
// the user must enable it, as in a repository its own entry turns off.
func TestEnable_AgentInOrgExcludedRepoWritesNothing(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	require.NoError(t, os.WriteFile(path, []byte(`{"global_enable": true, "record_orgs": ["gh/other"]}`), 0o600))
	t.Setenv("CLAUDECODE", "1")

	out, err := runRepoCmd(t, "enable")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Entire stays disabled here")
	assert.NotContains(t, out, "now enabled")
	assert.NoFileExists(t, filepath.Join(repo, EntireSettingsFile))
	assert.NoFileExists(t, filepath.Join(repo, EntireSettingsLocalFile))
}

// A repository turned on by a folder rule names that rule in status, with
// global enable on or off, and in the session banner under global enable.
func TestStatusAndBanner_NameTheFolderRule(t *testing.T) {
	for _, global := range []bool{true, false} {
		t.Run(fmt.Sprintf("global %v", global), func(t *testing.T) {
			repo := newGlobalOnlyRepo(t, global)
			folder := filepath.ToSlash(filepath.Dir(repo)) + "/"
			path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
			content := fmt.Sprintf(`{"global_enable": %v, "repos": {%q: {"enabled": true}}}`, global, folder)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			settings.ClearOriginKeyCache()

			var status bytes.Buffer
			require.NoError(t, runStatus(t.Context(), &status, false, false))
			assert.Contains(t, status.String(), fmt.Sprintf("Enabled (folder rule %q)", folder))
			assert.NotContains(t, status.String(), "(global enable)")
			if global {
				assert.Contains(t, globalEnableBannerSuffix(t.Context(), agent.AgentNameClaudeCode),
					fmt.Sprintf("recording this repository (folder rule %q)", folder))
			}
		})
	}
}

// `entire enable --local` writes only this worktree's file: it does not flip
// the repository's own `enabled: false` entry, so other clones stay off.
func TestEnableLocal_KeepsTheExactOffEntry(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	require.NoError(t, os.WriteFile(path, []byte(`{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": false}}}`), 0o600))

	out, err := runRepoCmd(t, "enable", "--local")
	require.NoError(t, err, out)
	assert.Equal(t, false, userReposEntry(t, "gh/acme/widgets")["enabled"], out)
	settings.ClearOriginKeyCache()
	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.True(t, s.Enabled, "this worktree is on through its local file")
}

// agentRefusalPhrase is in the refusal printAgentCannotEnable prints.
const agentRefusalPhrase = "the user to run `entire enable` here themselves"

// scopedEnableSetup is a repository the user settings file decides, in a
// state an agent's enable must leave alone: on only through global enable,
// or off by the user's own choice.
type scopedEnableSetup struct {
	name string
	// userSettings is the user settings file; %s is the folder holding the
	// repository.
	userSettings string
	committed    string
}

var scopedEnableSetups = []scopedEnableSetup{
	{name: "A global only", userSettings: `{"global_enable": true}`, committed: `{"enabled": true}`},
	{name: "B exact off", userSettings: `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": false}}}`, committed: `{"enabled": true}`},
	{name: "C org excluded", userSettings: `{"global_enable": true, "record_orgs": ["gh/other"]}`, committed: `{"enabled": true}`},
	{name: "D folder off", userSettings: `{"global_enable": true, "repos": {%q: {"enabled": false}}}`, committed: `{"enabled": true}`},
	{name: "F1 committed off", userSettings: `{"global_enable": true}`, committed: `{"enabled": false}`},
}

// scopedEnableCommands are the enables that name a settings file or an
// agent; each step runs in order, and only the last one is checked.
var scopedEnableCommands = []struct {
	name  string
	steps [][]string
}{
	{name: "enable --agent --local", steps: [][]string{{"enable", "--agent", "claude-code", "--local"}}},
	{name: "enable --agent", steps: [][]string{{"enable", "--agent", "claude-code"}}},
	{name: "enable --agent --project", steps: [][]string{{"enable", "--agent", "claude-code", "--project"}}},
	{name: "agent add", steps: [][]string{{"agent-add", "claude-code"}}},
	{name: "enable --local", steps: [][]string{{"enable", "--local"}}},
	{name: "enable --project --checkpoint-push-remote", steps: [][]string{{"enable", "--project", "--checkpoint-push-remote", "origin"}}},
	{name: "configure --local then enable --project", steps: [][]string{
		{"configure", "--local", "--skip-push-sessions"},
		{"enable", "--project"},
	}},
}

// scopedEnableFiles are the worktree's settings files before the command:
// none, the committed file, or the committed file and a local file with no
// `enabled` key.
var scopedEnableFiles = []string{"none", "committed", "committed+local"}

// prepareScopedEnableRepo builds setup's repository with files and returns it.
func prepareScopedEnableRepo(t *testing.T, setup scopedEnableSetup, files string) string {
	t.Helper()
	repo := newGlobalOnlyRepo(t, true)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	userSettings := setup.userSettings
	if strings.Contains(userSettings, "%q") {
		userSettings = fmt.Sprintf(userSettings, filepath.ToSlash(filepath.Dir(repo))+"/")
	}
	path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	require.NoError(t, os.WriteFile(path, []byte(userSettings), 0o600))
	if files != "none" {
		writeSettings(t, setup.committed)
	}
	if files == "committed+local" {
		require.NoError(t, os.WriteFile(filepath.Join(repo, EntireSettingsLocalFile), []byte(`{}`), 0o644))
	}
	settings.ClearOriginKeyCache()
	return repo
}

// runScopedEnableStep runs one step: `entire enable`/`configure`/`disable`
// through runRepoCmd, or `entire agent add` ("agent-add").
func runScopedEnableStep(t *testing.T, args []string) (string, error) {
	t.Helper()
	defer settings.ClearOriginKeyCache()
	if args[0] != "agent-add" {
		return runRepoCmd(t, args...)
	}
	cmd := newAgentAddCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args[1:])
	err := cmd.Execute()
	return buf.String(), err
}

// snapshotEnableState reads everything an enable could change: every file in
// the worktree outside .git, the git hooks and config, and the user settings
// file.
func snapshotEnableState(t *testing.T, repo string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(repo, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(repo, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".git" || strings.HasPrefix(rel, ".git/") {
				if rel != ".git" && rel != ".git/hooks" {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.HasPrefix(rel, ".git/") && !strings.HasPrefix(rel, ".git/hooks/") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		files[rel] = string(data)
		return nil
	})
	require.NoError(t, err)
	config, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
	require.NoError(t, err)
	files[".git/config"] = string(config)
	files["<user settings>"] = readUserSettingsFile(t, os.Getenv(userdirs.EnvConfigDir))
	return files
}

// An agent session cannot turn on or claim a repository the user settings
// file decides by naming a settings file or an agent: in every state where a
// bare `entire enable` is refused (on only through global enable, turned off
// by the user's entry, the org rule or a folder rule, or committed off under
// global enable), every scoped enable is refused the same way, once, before
// it writes anything: no settings, no hooks, no push remote.
//
// Not parallel: sets the agent-caller environment and changes directory.
func TestEnable_AgentScopedEnableRefusedWhereTheUserTierDecides(t *testing.T) {
	for _, setup := range scopedEnableSetups {
		for _, files := range scopedEnableFiles {
			if files == "none" && setup.committed == `{"enabled": false}` {
				continue // committed off needs the committed file
			}
			for _, command := range scopedEnableCommands {
				if files == "none" && len(command.steps) > 1 {
					continue // configure needs a settings file to configure
				}
				t.Run(setup.name+"/"+files+"/"+command.name, func(t *testing.T) {
					repo := prepareScopedEnableRepo(t, setup, files)
					t.Setenv("CLAUDECODE", "1")
					last := len(command.steps) - 1
					for _, step := range command.steps[:last] {
						out, err := runScopedEnableStep(t, step)
						require.NoError(t, err, out)
					}
					s, err := settings.Load(t.Context())
					require.NoError(t, err)
					before := snapshotEnableState(t, repo)

					out, err := runScopedEnableStep(t, command.steps[last])
					require.NoError(t, err, out)

					assert.Equal(t, 1, strings.Count(out, agentRefusalPhrase), out)
					assert.NotContains(t, out, "Checkpoint", "a refused enable reports no checkpoint destination")
					assert.Equal(t, before, snapshotEnableState(t, repo), "the refused enable changed files\n%s", out)
					if local, readErr := os.ReadFile(filepath.Join(repo, EntireSettingsLocalFile)); readErr == nil {
						assert.NotContains(t, string(local), `"enabled"`, out)
					}
					after, err := settings.Load(t.Context())
					require.NoError(t, err)
					assert.Equal(t, s.Enabled, after.Enabled, out)
					assert.Equal(t, s.UnclaimedByDeveloper(), after.UnclaimedByDeveloper(), out)
				})
			}
		}
	}
}

// The same commands run by the user are not refused: the guard is only for
// agent sessions.
//
// Not parallel: sets the environment and changes directory.
func TestEnable_UserScopedEnableNotRefusedWhereTheUserTierDecides(t *testing.T) {
	for _, setup := range scopedEnableSetups {
		for _, command := range scopedEnableCommands {
			t.Run(setup.name+"/"+command.name, func(t *testing.T) {
				prepareScopedEnableRepo(t, setup, "committed+local")
				var out string
				for _, step := range command.steps {
					var err error
					out, err = runScopedEnableStep(t, step)
					require.NoError(t, err, out)
				}
				assert.NotContains(t, out, agentRefusalPhrase)
			})
		}
	}
}

// Without global enable or a matching `repos` entry, the user settings file
// decides nothing, and an agent's `entire enable --agent X --local` turns the
// worktree on through its local file, as before.
//
// Not parallel: sets the agent-caller environment and changes directory.
func TestEnable_AgentScopedEnableWithoutUserTierUnchanged(t *testing.T) {
	repo := newGlobalOnlyRepo(t, false)
	writeSettings(t, `{"enabled": false}`)
	t.Setenv("CLAUDECODE", "1")

	out, err := runRepoCmd(t, "enable", "--agent", "claude-code", "--local")
	require.NoError(t, err, out)
	assert.NotContains(t, out, agentRefusalPhrase)
	assert.Equal(t, true, readJSONFile(t, filepath.Join(repo, EntireSettingsLocalFile))["enabled"], out)
}

// The writers of `enabled: true` are the backstop for the early refusal: a
// path that reaches them in an agent session where the user settings file
// decides fails, writing neither file, while `enabled: false` still goes
// through.
//
// Not parallel: sets the agent-caller environment and changes directory.
func TestEnabledWriters_RefuseAnAgentWhereTheUserTierDecides(t *testing.T) {
	repo := prepareScopedEnableRepo(t, scopedEnableSetups[1], "committed+local")
	t.Setenv("CLAUDECODE", "1")
	before := snapshotEnableState(t, repo)

	require.Error(t, setEnabledFlag(t.Context(), true, true))
	require.Error(t, setEnabledFlag(t.Context(), true, false))
	require.Error(t, saveEnabledState(t.Context(), &EntireSettings{Enabled: true}, true))
	require.Error(t, saveEnabledState(t.Context(), &EntireSettings{Enabled: true}, false))
	assert.Equal(t, before, snapshotEnableState(t, repo))

	require.NoError(t, setEnabledFlag(t.Context(), false, false))
	assert.Equal(t, false, readJSONFile(t, filepath.Join(repo, EntireSettingsLocalFile))["enabled"])
}

// enableInUserSettings and the early refusal decide an agent session through
// one predicate: wherever agentEnableHeld holds, the user-settings enable
// prints the same refusal once and writes nothing.
//
// Not parallel: sets the agent-caller environment and changes directory.
func TestEnableInUserSettings_AgentFollowsTheSharedPredicate(t *testing.T) {
	for _, setup := range scopedEnableSetups {
		t.Run(setup.name, func(t *testing.T) {
			repo := prepareScopedEnableRepo(t, setup, "committed+local")
			t.Setenv("CLAUDECODE", "1")
			_, _, _, held := agentEnableHeld(t.Context())
			require.True(t, held)
			before := snapshotEnableState(t, repo)

			var out bytes.Buffer
			handled, err := enableInUserSettings(t.Context(), &out, true, false)
			require.NoError(t, err)
			assert.True(t, handled)
			assert.Equal(t, 1, strings.Count(out.String(), agentRefusalPhrase), out.String())
			assert.Equal(t, before, snapshotEnableState(t, repo))
		})
	}
}
