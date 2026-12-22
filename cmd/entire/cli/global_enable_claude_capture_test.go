package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const claudeUserStopHook = "entire hooks claude-code --scope=user/v2 stop"

func claudeUserSettings(t *testing.T, claudeDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

// enableClaudePluginForUser turns the Entire plugin on in Claude Code's
// user settings, as `claude plugin install` does, keeping what is there.
func enableClaudePluginForUser(t *testing.T, claudeDir string) {
	t.Helper()
	doc := map[string]any{}
	if existing := claudeUserSettings(t, claudeDir); existing != "" {
		require.NoError(t, json.Unmarshal([]byte(existing), &doc))
	}
	doc["enabledPlugins"] = map[string]any{claudecode.PluginID: true}
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), data, 0o600))
}

func currentPluginProfile(t *testing.T) claudecode.PluginProfile {
	t.Helper()
	profile, err := claudecode.ReadPluginProfile()
	require.NoError(t, err)
	return profile
}

// `entire enable --global --claude-capture=plugin` turns global enable on
// without Claude Code's user-level hooks, records the choice for this
// profile, and warns when the plugin has never run here.
func TestEnableGlobal_ClaudeCapturePlugin(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)

	assert.NotContains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	assert.True(t, currentPluginProfile(t).CapturesThroughPlugin())
	assert.Contains(t, out, "Claude Code sessions are now recorded by the Entire plugin")
	assert.Contains(t, out, "Claude Code sessions are recorded by the Entire plugin, so its user-level hooks are not added")
	assert.Contains(t, out, "has not run for this Claude Code profile yet")
	assert.Contains(t, out, "claude plugin install entire@entire")
	assert.Contains(t, out, "Global enable records Claude Code (through the Entire plugin)")
	assert.NotContains(t, out, "Claude Code's user-level config already has Entire's hooks")
}

// Switching an existing global enable to the plugin removes the hooks; the
// install every later command runs leaves them out; switching back to hooks
// clears the record and adds them again.
func TestEnableGlobal_ClaudeCaptureSwitchesBothWays(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	require.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)

	out, err = runRoot(t, "enable", "--global", "--claude-capture=plugin")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Removed Entire's hooks from Claude Code's user-level config")
	assert.NotContains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	assert.NotContains(t, out, "has not run for this Claude Code profile yet", "the plugin was seen")
	assert.Contains(t, out, "user settings do not turn the Entire plugin on", "seen, but only some project turns it on")
	assert.True(t, currentPluginProfile(t).CapturesThroughPlugin())

	// A re-run without the flag keeps the choice.
	enableClaudePluginForUser(t, claudeDir)
	out, err = runRoot(t, "enable", "--global")
	require.NoError(t, err, out)
	assert.NotContains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	assert.Contains(t, out, "recorded by the Entire plugin, so its user-level hooks are not added")
	assert.NotContains(t, out, "user settings do not turn the Entire plugin on")

	out, err = runRoot(t, "enable", "--global", "--claude-capture=hooks")
	require.NoError(t, err, out)
	assert.Contains(t, out, "recorded by Entire's user-level hooks again")
	assert.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	profile := currentPluginProfile(t)
	assert.False(t, profile.CapturesThroughPlugin())
	assert.Equal(t, "0.2.0", profile.PluginVersion, "the seen fields stay")
}

// The install every visible command runs with global enable on skips Claude
// Code for a profile captured by the plugin, and only for that profile.
func TestEnsureGlobalEnableHooks_SkipsClaudeCapturedByThePlugin(t *testing.T) {
	entireDir := t.TempDir()
	claudeDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	isolateAgentUserHomes(t)
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600))
	require.NoError(t, claudecode.SetClaudeCapture(context.Background(), claudecode.ClaudeCapturePlugin))

	out, err := runRoot(t, "version")
	require.NoError(t, err, out)
	assert.NotContains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	assert.NotContains(t, out, "Claude Code hooks")

	// Another profile still gets its hooks.
	otherProfile := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", otherProfile)
	out, err = runRoot(t, "version")
	require.NoError(t, err, out)
	assert.Contains(t, claudeUserSettings(t, otherProfile), claudeUserStopHook)
}

// --claude-capture needs --global and one of its two values; a bad value is
// refused before anything is written.
func TestEnableGlobal_ClaudeCaptureFlagIsChecked(t *testing.T) {
	entireDir, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=both")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid --claude-capture "both"`)
	assert.NotContains(t, out, "Accepted with --yes", "nothing was agreed to")
	assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName))
	assert.NoFileExists(t, filepath.Join(entireDir, claudecode.PluginPresenceFile))
	assert.Empty(t, claudeUserSettings(t, claudeDir))

	out, err = runRepoCmd(t, "enable", "--claude-capture=plugin")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "--claude-capture applies only with --global")
}

// disable --global forgets the plugin choice along with global enable.
func TestDisableGlobal_ClearsTheClaudeCaptureRecord(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	require.True(t, currentPluginProfile(t).CapturesThroughPlugin())

	out, err = runRoot(t, "disable", "--global")
	require.NoError(t, err, out)
	assert.False(t, currentPluginProfile(t).CapturesThroughPlugin())
	assert.Contains(t, out, "Global enable no longer records Claude Code sessions through the Entire plugin")

	// Nothing to clear: nothing said.
	out, err = runRoot(t, "disable", "--global")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Entire plugin")
}

// status and `status --global` name Claude Code as recorded by the plugin,
// not as having user-level hooks, once the plugin runs and is on.
func TestStatus_ReportsClaudeCapturedByThePlugin(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)

	scopes := resolveAgentHookScopes(context.Background())
	assert.Equal(t, []string{"Claude Code"}, agentDisplayNames(scopes.plugin))
	assert.NotContains(t, agentDisplayNames(scopes.userLevel), "Claude Code")
	assert.Equal(t, hookScopeGlobalPlugin, agentHookScopeLabel(scopes, "claude-code"))

	var buf bytes.Buffer
	require.NoError(t, runStatusGlobal(context.Background(), &buf, false))
	assert.Contains(t, buf.String(), "Recorded by the Entire plugin: Claude Code")
	assert.NotContains(t, buf.String(), "User-level hooks: not installed yet")

	buf.Reset()
	require.NoError(t, runStatusGlobal(context.Background(), &buf, true))
	assert.Contains(t, buf.String(), `"plugin_capture":["Claude Code"]`)
	assert.Contains(t, buf.String(), `"plugin_capture_state":{"Claude Code":"recording"}`)

	var b strings.Builder
	writeStatusAgentLines(context.Background(), &b, resolveStatusAgents(context.Background()), statusStylesFor(false, 0))
	assert.Contains(t, b.String(), "Recorded by the Entire plugin · Claude Code")
	assert.NotContains(t, b.String(), "!")
}

// The claude_capture setting alone is no proof the plugin records: status
// and `status --global` flag a plugin that never ran instead of listing
// Claude Code as recorded, in text and JSON, and agent list drops its ✓.
func TestStatus_PluginCaptureNotSeenIsFlagged(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	enableClaudePluginForUser(t, claudeDir)
	ctx := context.Background()

	var buf bytes.Buffer
	require.NoError(t, runStatusGlobal(ctx, &buf, false))
	assert.NotContains(t, buf.String(), "Recorded by the Entire plugin")
	assert.Contains(t, buf.String(), "! Claude Code: set to record through the Entire plugin, which has not run lately; run `entire doctor`")
	assert.NotContains(t, buf.String(), "User-level hooks: not installed yet")

	buf.Reset()
	require.NoError(t, runStatusGlobal(ctx, &buf, true))
	assert.NotContains(t, buf.String(), `"plugin_capture":`)
	assert.Contains(t, buf.String(), `"plugin_capture_state":{"Claude Code":"not_seen"}`)

	agents := resolveStatusAgents(ctx)
	assert.Empty(t, agents.plugin)
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.NotContains(t, b.String(), "Recorded by the Entire plugin")
	assert.Contains(t, b.String(), "! Claude Code: set to record through the Entire plugin, which has not run lately · run 'entire doctor'")
	assert.Equal(t, map[string]string{"Claude Code": "not_seen"}, agents.pluginCaptureStates())

	assert.Empty(t, agentHookScopeLabel(resolveAgentHookScopes(ctx), "claude-code"), "no ✓ for a plugin that does not record")

	// A plugin Claude Code's user settings do not turn on records only where
	// a project does.
	_, err = claudecode.RecordPluginSeen(ctx, "0.2.0", time.Now())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{}`), 0o600))
	buf.Reset()
	require.NoError(t, runStatusGlobal(ctx, &buf, false))
	assert.Contains(t, buf.String(), "which is off for your user")
}

// agent list shows an agent global enable set to record through a plugin
// that does not as a problem, not as installed and not as missing, and does
// not claim no agent is installed when that is the only global one.
func TestAgentList_PluginCaptureNotSeen(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	enableClaudePluginForUser(t, claudeDir)
	ctx := context.Background()

	var buf bytes.Buffer
	require.NoError(t, runAgentList(ctx, &buf))
	assert.Contains(t, buf.String(), "! claude-code (global, set to record through the Entire plugin, which has not run lately; run 'entire doctor')")
	assert.NotContains(t, buf.String(), "✓ claude-code")
	assert.NotContains(t, buf.String(), "No agents installed")
	assert.Contains(t, buf.String(), "Global hooks come from 'entire enable --global'")

	_, err = claudecode.RecordPluginSeen(ctx, "0.2.0", time.Now())
	require.NoError(t, err)
	buf.Reset()
	require.NoError(t, runAgentList(ctx, &buf))
	assert.Contains(t, buf.String(), "✓ claude-code (global, through the Entire plugin)")
}

// A project whose Claude Code settings turn the plugin off, with no Entire
// hooks of its own, is not recorded, so repo status does not list Claude
// Code as recorded there and doctor says so; `status --global`, which judges
// every project, still does.
func TestStatus_PluginCaptureOptedOutInProject(t *testing.T) {
	_, claudeDir, repo, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	ctx := context.Background()
	_, err = claudecode.RecordPluginSeen(ctx, "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".claude"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".claude", "settings.json"),
		[]byte(`{"enabledPlugins": {"`+claudecode.PluginID+`": false}}`), 0o600))

	agents := resolveStatusAgents(ctx)
	assert.NotContains(t, agents.plugin, "Claude Code")
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.NotContains(t, b.String(), "Recorded by the Entire plugin")
	assert.Contains(t, b.String(), "which is turned off in this project")
	assert.Equal(t, map[string]string{"Claude Code": "off_in_project"}, agents.pluginCaptureStates())

	doctor := doctorCaptureCmd(t, false)
	assert.Contains(t, doctor, "PLUGIN TURNED OFF IN THIS PROJECT")
	assert.Contains(t, doctor, "it has no Entire hooks of its own, so its Claude Code sessions are not recorded")

	var buf bytes.Buffer
	require.NoError(t, runStatusGlobal(ctx, &buf, true))
	assert.Contains(t, buf.String(), `"plugin_capture":["Claude Code"]`)
}

// optOutOfClaudePluginInProject sets up global enable recording Claude Code
// through the plugin, seen lately and on for the user, in a repository whose
// project settings (written by write, which receives their path) turn the
// plugin off.
func optOutOfClaudePluginInProject(t *testing.T, write func(t *testing.T, path string)) {
	t.Helper()
	_, claudeDir, repo, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".claude"), 0o750))
	write(t, filepath.Join(repo, ".claude", "settings.json"))
}

// A project that turns the plugin off but has an Entire hook for only some
// events is recorded in part, by those hooks: the plugin state stays
// off_in_project rather than recording, status keeps its warning, and doctor
// says the sessions are only partly recorded instead of a check mark.
func TestStatus_PluginCaptureOptedOutInProjectWithPartialHooks(t *testing.T) {
	optOutOfClaudePluginInProject(t, func(t *testing.T, path string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(`{"enabledPlugins": {"`+claudecode.PluginID+`": false}, "hooks": {"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}]}}`), 0o600))
	})
	ctx := context.Background()

	agents := resolveStatusAgents(ctx)
	assert.Empty(t, agents.plugin)
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.NotContains(t, b.String(), "Recorded by the Entire plugin")
	assert.Contains(t, b.String(), "which is turned off in this project")
	assert.Equal(t, map[string]string{"Claude Code": "off_in_project"}, agents.pluginCaptureStates())

	doctor := doctorCaptureCmd(t, false)
	assert.NotContains(t, doctor, "✓ Claude Code capture")
	assert.Contains(t, doctor, "PLUGIN TURNED OFF IN THIS PROJECT")
	assert.Contains(t, doctor, "its own Entire hooks miss some of the hooks Entire installs, so its Claude Code sessions are only partly recorded")
	assert.Contains(t, doctor, "Run `entire agent add claude-code` here to add the missing hooks")
}

// A project that turns the plugin off but whose own Entire hooks take over
// every event is recorded in full by them: the plugin state is still
// off_in_project (JSON stays truthful), but status drops its warning, doctor
// gives a check mark naming the project's hooks, and agent list shows the
// project install alone, shadowing nothing.
func TestStatus_PluginCaptureOptedOutInProjectWithFullHooks(t *testing.T) {
	optOutOfClaudePluginInProject(t, func(t *testing.T, path string) {
		t.Helper()
		_, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
		require.NoError(t, err)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		doc := map[string]any{}
		require.NoError(t, json.Unmarshal(data, &doc))
		doc["enabledPlugins"] = map[string]any{claudecode.PluginID: false}
		data, err = json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	})
	ctx := context.Background()

	agents := resolveStatusAgents(ctx)
	assert.Empty(t, agents.plugin)
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.NotContains(t, b.String(), "Recorded by the Entire plugin")
	assert.NotContains(t, b.String(), "turned off in this project")
	assert.Contains(t, b.String(), "Agents · Claude Code")
	assert.Equal(t, map[string]string{"Claude Code": "off_in_project"}, agents.pluginCaptureStates())

	doctor := doctorCaptureCmd(t, false)
	assert.Contains(t, doctor, "✓ Claude Code capture: this project's own Entire hooks")
	assert.NotContains(t, doctor, "PLUGIN TURNED OFF")

	var buf bytes.Buffer
	require.NoError(t, runAgentList(ctx, &buf))
	assert.Contains(t, buf.String(), "✓ claude-code (project)")
	assert.NotContains(t, buf.String(), "shadowing global")
}

// A project that turns the plugin off in its personal settings.local.json,
// where its full Entire hook install also lives, with no settings.json: the
// project install scan reads only settings.json, but those hooks take over
// every event, so status, agent list and doctor all name the project's hooks,
// and none of them warns.
func TestStatus_PluginCaptureOptedOutInProjectWithFullLocalHooks(t *testing.T) {
	optOutOfClaudePluginInProject(t, func(t *testing.T, path string) {
		t.Helper()
		_, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
		require.NoError(t, err)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		doc := map[string]any{}
		require.NoError(t, json.Unmarshal(data, &doc))
		doc["enabledPlugins"] = map[string]any{claudecode.PluginID: false}
		data, err = json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "settings.local.json"), data, 0o600))
		require.NoError(t, os.Remove(path))
	})
	ctx := context.Background()

	agents := resolveStatusAgents(ctx)
	assert.Equal(t, []string{"Claude Code"}, agents.project)
	assert.Empty(t, agents.plugin)
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.Contains(t, b.String(), "Agents · Claude Code")
	assert.NotContains(t, b.String(), "turned off in this project")
	assert.Equal(t, map[string]string{"Claude Code": "off_in_project"}, agents.pluginCaptureStates())

	doctor := doctorCaptureCmd(t, false)
	assert.Contains(t, doctor, "✓ Claude Code capture: this project's own Entire hooks")

	var buf bytes.Buffer
	require.NoError(t, runAgentList(ctx, &buf))
	assert.Contains(t, buf.String(), "✓ claude-code (project)")
	assert.NotContains(t, buf.String(), "! claude-code")
}

// Entire hooks for only some events in settings.local.json, which also turns
// the plugin off: Claude Code is not listed under Agents, and status, agent
// list and doctor all warn.
func TestStatus_PluginCaptureOptedOutInProjectWithPartialLocalHooks(t *testing.T) {
	optOutOfClaudePluginInProject(t, func(t *testing.T, path string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "settings.local.json"), []byte(`{"enabledPlugins": {"`+claudecode.PluginID+`": false}, "hooks": {"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}]}}`), 0o600))
	})
	ctx := context.Background()

	agents := resolveStatusAgents(ctx)
	assert.Empty(t, agents.project)
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.Contains(t, b.String(), "which is turned off in this project")

	doctor := doctorCaptureCmd(t, false)
	assert.NotContains(t, doctor, "✓ Claude Code capture")
	assert.Contains(t, doctor, "its own Entire hooks miss some of the hooks Entire installs, so its Claude Code sessions are only partly recorded")

	var buf bytes.Buffer
	require.NoError(t, runAgentList(ctx, &buf))
	assert.Contains(t, buf.String(), "! claude-code")
}

// A project that turns the plugin off, with every Entire hook but the Agent
// and Skill post-task ones: each event still has an Entire hook, so the
// project's hooks take precedence (ProjectHooksSupersede), but they record
// less than the plugin would. Status keeps its warning and doctor says the
// sessions are only partly recorded, not a check mark.
func TestStatus_PluginCaptureOptedOutInProjectWithoutPostTaskHooks(t *testing.T) {
	optOutOfClaudePluginInProject(t, func(t *testing.T, path string) {
		t.Helper()
		_, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
		require.NoError(t, err)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var doc struct {
			Hooks map[string][]claudecode.ClaudeHookMatcher `json:"hooks"`
		}
		require.NoError(t, json.Unmarshal(data, &doc))
		before := len(doc.Hooks["PostToolUse"])
		doc.Hooks["PostToolUse"] = slices.DeleteFunc(doc.Hooks["PostToolUse"], func(m claudecode.ClaudeHookMatcher) bool {
			return m.Matcher == "Agent" || m.Matcher == "Skill"
		})
		require.Len(t, doc.Hooks["PostToolUse"], before-2)
		out := map[string]any{"hooks": doc.Hooks, "enabledPlugins": map[string]any{claudecode.PluginID: false}}
		data, err = json.Marshal(out)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
	})
	ctx := context.Background()
	require.True(t, (&claudecode.ClaudeCodeAgent{}).ProjectHooksSupersede(ctx), "precedence still goes to the project's hooks")

	agents := resolveStatusAgents(ctx)
	var b strings.Builder
	writeStatusAgentLines(ctx, &b, agents, statusStylesFor(false, 0))
	assert.Contains(t, b.String(), "which is turned off in this project")

	doctor := doctorCaptureCmd(t, false)
	assert.NotContains(t, doctor, "✓ Claude Code capture")
	assert.Contains(t, doctor, "its own Entire hooks miss some of the hooks Entire installs, so its Claude Code sessions are only partly recorded")
}

// doctorCaptureCmd runs checkClaudePluginCapture and returns its output.
func doctorCaptureCmd(t *testing.T, force bool) string {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	checkClaudePluginCapture(cmd, force)
	return buf.String()
}

// Doctor offers the switch once the plugin has been seen beside the
// user-level hooks: with nobody to ask (or --force) it prints the command,
// and a yes in a terminal switches.
func TestDoctor_OffersTheClaudePluginSwitch(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)

	assert.Empty(t, doctorCaptureCmd(t, false), "no offer before the plugin was seen")

	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	t.Setenv(interactive.EnvTestTTY, "0")
	assert.Empty(t, doctorCaptureCmd(t, false), "no offer while only some project turns the plugin on")

	enableClaudePluginForUser(t, claudeDir)
	out = doctorCaptureCmd(t, false)
	assert.Contains(t, out, "Claude Code capture: PLUGIN AVAILABLE")
	assert.Contains(t, out, "Run `entire enable --global --claude-capture=plugin` to switch.")
	assert.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook, "nothing changed without a yes")

	t.Setenv(interactive.EnvTestTTY, "1")
	assert.Contains(t, doctorCaptureCmd(t, true), "Run `entire enable --global --claude-capture=plugin` to switch.", "--force does not switch")

	asked := ""
	prev := confirmClaudePluginSwitch
	confirmClaudePluginSwitch = func(_ context.Context, _ io.Writer, title string) (bool, error) {
		asked = title
		return true, nil
	}
	t.Cleanup(func() { confirmClaudePluginSwitch = prev })
	out = doctorCaptureCmd(t, false)
	assert.Contains(t, asked, "Entire plugin")
	assert.Contains(t, out, "✓ Fixed: Claude Code sessions are recorded by the Entire plugin")
	assert.NotContains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	assert.True(t, currentPluginProfile(t).CapturesThroughPlugin())

	// Now on the plugin, and it ran lately: healthy, nothing offered.
	out = doctorCaptureCmd(t, false)
	assert.Contains(t, out, "✓ Claude Code capture: through the Entire plugin")
	assert.NotContains(t, out, "PLUGIN AVAILABLE")
}

// Doctor warns when capture moved to the plugin but no plugin hook ran for
// two weeks (or ever), and names the command that switches back.
func TestDoctor_WarnsWhenThePluginIsNotSeen(t *testing.T) {
	entireDir, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)

	out = doctorCaptureCmd(t, false)
	assert.Contains(t, out, "Claude Code capture: PLUGIN NOT SEEN")
	assert.Contains(t, out, "it has never run for this Claude Code profile")
	assert.Contains(t, out, "entire enable --global --claude-capture=hooks")

	key, err := claudecode.PluginProfileKey()
	require.NoError(t, err)
	old := time.Now().Add(-20 * 24 * time.Hour).UTC().Format(time.RFC3339)
	record := `{"profiles": {` + jsonQuote(key) + `: {"plugin_version": "0.2.0", "last_seen": "` + old + `", "claude_capture": "plugin"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, claudecode.PluginPresenceFile), []byte(record), 0o600))
	out = doctorCaptureCmd(t, false)
	assert.Contains(t, out, "PLUGIN NOT SEEN")
	assert.Contains(t, out, "it last ran")
}

// Doctor warns when capture moved to the plugin, the plugin runs, but
// Claude Code's user settings do not turn it on: only the projects that turn
// it on themselves are recorded.
func TestDoctor_WarnsWhenThePluginIsNotOnForTheUser(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)

	out = doctorCaptureCmd(t, false)
	assert.Contains(t, out, "Claude Code capture: PLUGIN NOT ON FOR EVERY PROJECT")
	assert.Contains(t, out, "entire enable --global --claude-capture=hooks")

	enableClaudePluginForUser(t, claudeDir)
	assert.Contains(t, doctorCaptureCmd(t, false), "✓ Claude Code capture: through the Entire plugin")
}

// Hooks left next to the plugin record (a failed removal, or another entire
// put them back) are reported as still installed, not blamed on an older
// entire, with the command that removes them; doctor's user-level report does
// not promise the next command rewrites them.
func TestDoctor_ReportsUserHooksBackBesideThePlugin(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	require.NoError(t, claudecode.SetClaudeCapture(context.Background(), claudecode.ClaudeCapturePlugin))

	out = doctorCaptureCmd(t, false)
	assert.Contains(t, out, "USER-LEVEL HOOKS STILL INSTALLED BESIDE THE PLUGIN")
	assert.NotContains(t, out, "older entire")
	assert.Contains(t, out, "entire enable --global --claude-capture=plugin")

	out = doctorUserHooksCmd(t)
	assert.Contains(t, out, "Claude Code user-level hooks: STILL INSTALLED BESIDE THE ENTIRE PLUGIN")
	assert.Contains(t, out, "run `entire enable --global --claude-capture=plugin` to remove them")
	assert.NotContains(t, out, "✓ Claude Code user-level hooks: INSTALLED")
}

// doctorUserHooksCmd runs checkUserLevelHooks and returns its output.
func doctorUserHooksCmd(t *testing.T) string {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	checkUserLevelHooks(cmd)
	return buf.String()
}

// Doctor's user-level report ticks the plugin line only when the plugin
// records: never beside a PLUGIN NOT SEEN.
func TestDoctor_ViaPluginLineNotCheckedWhenUnseen(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	enableClaudePluginForUser(t, claudeDir)

	out = doctorUserHooksCmd(t)
	assert.NotContains(t, out, "✓ Claude Code user-level hooks: NONE")
	assert.Contains(t, out, "Claude Code user-level hooks: NONE; set to record through the Entire plugin, which has not run lately")
	assert.Contains(t, doctorCaptureCmd(t, false), "PLUGIN NOT SEEN")

	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	assert.Contains(t, doctorUserHooksCmd(t), "✓ Claude Code user-level hooks: NONE; the Entire plugin records its sessions")
}

// failingRemovalInstaller is Claude Code's installer whose RemoveUserHooks
// fails, as on a read-only Claude config directory.
type failingRemovalInstaller struct {
	agent.UserHookInstaller
}

func (f failingRemovalInstaller) RemoveUserHooks(context.Context) (bool, string, error) {
	return false, "/claude/settings.json", errors.New("permission denied")
}

// failClaudeHookRemoval makes the switch to the plugin unable to remove
// Claude Code's user-level hooks.
func failClaudeHookRemoval(t *testing.T) {
	t.Helper()
	prev := claudeUserHookInstaller
	claudeUserHookInstaller = func() (agent.UserHookInstaller, bool) {
		installer, ok := prev()
		return failingRemovalInstaller{installer}, ok
	}
	t.Cleanup(func() { claudeUserHookInstaller = prev })
}

// A switch to the plugin whose removal fails exits non-zero, says the hooks
// are still installed and recording rather than "the plugin has not run" or
// "recorded by the Entire plugin", and still installs the other agents.
func TestEnableGlobal_ClaudeCapturePluginRemovalFails(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	failClaudeHookRemoval(t)

	out, err = runRoot(t, "enable", "--global", "--claude-capture=plugin")
	require.Error(t, err, out)
	var silent *SilentError
	require.ErrorAs(t, err, &silent, "the command printed its own message")
	require.ErrorIs(t, err, errClaudeHooksStillInstalled)
	assert.Contains(t, out, "Could not remove Entire's hooks from /claude/settings.json: permission denied")
	assert.Contains(t, out, "still installed in Claude Code's user-level config beside the Entire plugin")
	assert.NotContains(t, out, "has not run for this Claude Code profile")
	assert.NotContains(t, out, "now recorded by the Entire plugin")
	assert.NotContains(t, out, "Global enable records Claude Code (through the Entire plugin)")
	assert.NotContains(t, out, "--claude-capture not applied", "the record was applied")
	assert.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook, "the hooks keep recording")
	assert.Contains(t, out, "Codex", "the other agents are still installed")
}

// Doctor's switch with a failing removal reports a partial result, not Fixed.
func TestDoctor_ClaudePluginSwitchRemovalFailsIsNotFixed(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)
	t.Setenv(interactive.EnvTestTTY, "1")
	prev := confirmClaudePluginSwitch
	confirmClaudePluginSwitch = func(context.Context, io.Writer, string) (bool, error) { return true, nil }
	t.Cleanup(func() { confirmClaudePluginSwitch = prev })
	failClaudeHookRemoval(t)

	out = doctorCaptureCmd(t, false)
	assert.NotContains(t, out, "✓ Fixed")
	assert.Contains(t, out, "Partly switched: Entire's user-level hooks are still installed and keep recording")
	assert.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
}

// A --claude-capture=plugin whose record cannot be written exits non-zero,
// after installing the hooks, which stay.
func TestEnableGlobal_ClaudeCapturePreferenceWriteFails(t *testing.T) {
	entireDir, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	require.NoError(t, os.Mkdir(filepath.Join(entireDir, claudecode.PluginPresenceFile), 0o700))

	out, err = runRoot(t, "enable", "--global", "--claude-capture=plugin")
	require.Error(t, err, out)
	var silent *SilentError
	require.ErrorAs(t, err, &silent)
	assert.Contains(t, out, "Warning: --claude-capture not applied")
	assert.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
}

// Switching back to hooks says they record only once they were added: an
// install that fails says so and exits non-zero.
func TestEnableGlobal_ClaudeCaptureHooksInstallFails(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{not json`), 0o600))

	out, err = runRoot(t, "enable", "--global", "--claude-capture=hooks")
	require.Error(t, err, out)
	var silent *SilentError
	require.ErrorAs(t, err, &silent)
	assert.NotContains(t, out, "recorded by Entire's user-level hooks again")
	assert.Contains(t, out, "Claude Code's user-level hooks were not added")
}

// The retry a failed switch back to hooks asks for also exits non-zero while
// the install keeps failing, though the first run already cleared the plugin
// record; once the settings are fixed it succeeds and adds the hooks.
func TestEnableGlobal_ClaudeCaptureHooksRetryAfterFailedInstall(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	settingsPath := filepath.Join(claudeDir, "settings.json")
	require.NoError(t, os.WriteFile(settingsPath, []byte(`{not json`), 0o600))

	for _, run := range []string{"first", "retry"} {
		out, err = runRoot(t, "enable", "--global", "--claude-capture=hooks")
		require.Error(t, err, "%s run: %s", run, out)
		var silent *SilentError
		require.ErrorAs(t, err, &silent, run)
		assert.Contains(t, out, "Claude Code's user-level hooks were not added", run)
		assert.NotContains(t, out, "recorded by Entire's user-level hooks again", run)
		assert.NotContains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook, run)
		assert.False(t, currentPluginProfile(t).CapturesThroughPlugin(), run)
	}

	// Without the flag the install stays best-effort.
	out, err = runRoot(t, "enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Could not add Entire's hooks to")

	require.NoError(t, os.WriteFile(settingsPath, []byte(`{}`), 0o600))
	out, err = runRoot(t, "enable", "--global", "--claude-capture=hooks")
	require.NoError(t, err, out)
	assert.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)
	assert.NotContains(t, out, "Claude Code's user-level hooks were not added")
	assert.NotContains(t, out, "recorded by Entire's user-level hooks again", "the record was cleared by an earlier run")
}

// --claude-capture=hooks on a profile that never moved to the plugin still
// fails when Claude Code's hooks cannot be added, and says nothing about a
// switch back when they can.
func TestEnableGlobal_ClaudeCaptureHooksWithoutPluginRecord(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes")
	require.NoError(t, err, out)
	require.Contains(t, claudeUserSettings(t, claudeDir), claudeUserStopHook)

	out, err = runRoot(t, "enable", "--global", "--claude-capture=hooks")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "recorded by Entire's user-level hooks again")

	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{not json`), 0o600))
	out, err = runRoot(t, "enable", "--global", "--claude-capture=hooks")
	require.Error(t, err, out)
	var silent *SilentError
	require.ErrorAs(t, err, &silent)
	assert.Contains(t, out, "Claude Code's user-level hooks were not added")
}

// On Windows the switch to the plugin needs Git Bash, which runs the
// plugin's sh capture hooks: without one it is refused before anything is
// written, and doctor does not offer it.
func TestEnableGlobal_ClaudeCapturePluginNeedsGitBashOnWindows(t *testing.T) {
	prevWindows, prevBash := claudeHostIsWindows, claudeGitBashFound
	t.Cleanup(func() { claudeHostIsWindows, claudeGitBashFound = prevWindows, prevBash })
	claudeHostIsWindows = func() bool { return true }
	claudeGitBashFound = func() bool { return false }

	entireDir, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "needs Git Bash on Windows")
	assert.NoFileExists(t, filepath.Join(entireDir, usersettings.FileName), "nothing agreed to, nothing written")
	assert.NoFileExists(t, filepath.Join(entireDir, claudecode.PluginPresenceFile))

	out, err = runRoot(t, "enable", "--global", "--yes")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)
	t.Setenv(interactive.EnvTestTTY, "0")
	assert.Empty(t, doctorCaptureCmd(t, false), "no offer the plugin's hooks could not take up")

	claudeGitBashFound = func() bool { return true }
	assert.Contains(t, doctorCaptureCmd(t, false), "PLUGIN AVAILABLE")
	out, err = runRoot(t, "enable", "--global", "--claude-capture=plugin")
	require.NoError(t, err, out)
	assert.True(t, currentPluginProfile(t).CapturesThroughPlugin())
}

// Git Bash is found where Claude Code looks: CLAUDE_CODE_GIT_BASH_PATH, or
// bash.exe in an absolute PATH entry; a relative entry does not count.
func TestFindClaudeGitBash(t *testing.T) {
	writeExe := func(path string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	}
	orig := claudeGitBashDefaultPaths
	t.Cleanup(func() { claudeGitBashDefaultPaths = orig })
	claudeGitBashDefaultPaths = []string{filepath.Join(t.TempDir(), "Program Files", "Git", "bin", "bash.exe")}
	t.Setenv("CLAUDE_CODE_GIT_BASH_PATH", "")
	t.Setenv("PATH", t.TempDir())
	assert.False(t, findClaudeGitBash())

	other := t.TempDir()
	bash := filepath.Join(other, "bash.exe")
	writeExe(bash)
	t.Setenv("CLAUDE_CODE_GIT_BASH_PATH", bash)
	assert.True(t, findClaudeGitBash(), "CLAUDE_CODE_GIT_BASH_PATH")
	t.Setenv("CLAUDE_CODE_GIT_BASH_PATH", "")

	// A bare bash.exe on PATH, such as WSL's launcher in System32, is not
	// one Claude Code runs hooks with.
	t.Setenv("PATH", other)
	assert.False(t, findClaudeGitBash(), "bare bash.exe on PATH")

	// The default Git for Windows install puts only Git\cmd on PATH; its
	// bash.exe is in Git\bin.
	git := filepath.Join(t.TempDir(), "Git")
	writeExe(filepath.Join(git, "cmd", "git.exe"))
	t.Setenv("PATH", filepath.Join(git, "cmd"))
	assert.False(t, findClaudeGitBash(), "git.exe without a bash.exe beside it")
	writeExe(filepath.Join(git, "bin", "bash.exe"))
	assert.True(t, findClaudeGitBash(), "git.exe on PATH, bash.exe under ..\\bin")

	t.Chdir(filepath.Dir(git))
	t.Setenv("PATH", filepath.Join("Git", "cmd"))
	assert.False(t, findClaudeGitBash(), "a relative PATH entry is not scanned")

	t.Setenv("PATH", t.TempDir())
	writeExe(claudeGitBashDefaultPaths[0])
	assert.True(t, findClaudeGitBash(), "default install location")
}

// disable --global does not claim the plugin stopped recording Claude Code
// everywhere: it still records where repositories were turned on otherwise,
// and the advice to add agent hooks there names Claude Code as the exception.
func TestDisableGlobal_PluginCaptureMessageQualified(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, `{"global_enable": true, "repos": {"gh/acme/widget": {"enabled": true}}}`,
		"enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)

	out, err = runRoot(t, "disable", "--global")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Claude Code sessions are no longer recorded by the Entire plugin")
	assert.Contains(t, out, "the plugin still records them in repositories turned on otherwise")
	assert.Contains(t, out, "Claude Code is the exception: the Entire plugin keeps recording its sessions in those repositories")
}

// Without global enable, doctor says nothing about Claude Code capture.
func TestDoctor_ClaudeCaptureQuietWithoutGlobalEnable(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, true, "", "version")
	require.NoError(t, err, out)
	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	assert.Empty(t, doctorCaptureCmd(t, false))
}

// Outside a repository doctor still reports Claude Code's capture, judged for
// every project: the user-level line points to that section, so it must
// follow, and the switch back must be named there.
func TestDoctor_ReportsPluginCaptureOutsideARepository(t *testing.T) {
	_, claudeDir, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "--yes", "--claude-capture=plugin")
	require.NoError(t, err, out)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	strategy.ResetRedactionConfiguredForTest()
	t.Cleanup(strategy.ResetRedactionConfiguredForTest)

	runDoctor := func() string {
		t.Helper()
		cmd := newDoctorCmd()
		cmd.SilenceErrors = true
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetContext(context.Background())
		err := cmd.Execute()
		require.EqualError(t, err, "not a git repository")
		return buf.String()
	}

	out = runDoctor()
	pointer := strings.Index(out, "(see Claude Code capture below)")
	section := strings.Index(out, "Claude Code capture: PLUGIN NOT SEEN")
	require.NotEqual(t, -1, pointer, out)
	require.NotEqual(t, -1, section, out)
	assert.Less(t, pointer, section, "the capture section follows the line pointing to it:\n%s", out)
	assert.Contains(t, out, "entire enable --global --claude-capture=hooks")

	_, err = claudecode.RecordPluginSeen(context.Background(), "0.2.0", time.Now())
	require.NoError(t, err)
	enableClaudePluginForUser(t, claudeDir)
	assert.Contains(t, runDoctor(), "✓ Claude Code capture: through the Entire plugin")
}
