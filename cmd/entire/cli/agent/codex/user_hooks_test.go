package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
)

// userCodexHome points CODEX_HOME at a fresh directory that exists, so
// Codex counts as in use.
func userCodexHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "codex-home")
	require.NoError(t, os.MkdirAll(home, 0o750))
	t.Setenv("CODEX_HOME", home)
	config := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", config)
	// Entire's user-level state opens a shared root on the config directory,
	// which stays open and would block TempDir's removal on Windows. Cleanups
	// run last-registered first, so this one runs before TempDir's.
	t.Cleanup(func() {
		osroot.Forget(config)
		if resolved, err := filepath.EvalSymlinks(config); err == nil {
			osroot.Forget(resolved)
		}
	})
	return home
}

func readUserHooksJSON(t *testing.T, home string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, HooksFileName))
	require.NoError(t, err)
	return string(data)
}

// The user-level file carries every managed event, each command marked
// --scope=user/v<N>, parses as Codex's hooks.json shape, and a second install
// changes nothing.
func TestEnsureUserHooks_InstallsScopedCommandsIdempotently(t *testing.T) {
	home := userCodexHome(t)
	ag := &CodexAgent{}

	install, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, HooksFileName), install.Path)
	assert.Equal(t, len(managedHooks), install.Changed)
	assert.False(t, install.Updated)
	content := readUserHooksJSON(t, home)
	for _, h := range managedHooks {
		assert.Contains(t, content, "entire hooks codex --scope=user/v1 "+h.verb)
	}
	var doc struct {
		Hooks map[string][]MatcherGroup `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal([]byte(content), &doc))
	require.NotEmpty(t, doc.Hooks["Stop"])

	install, err = ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	assert.Zero(t, install.Changed, "second install")

	report := ag.InspectUserHooks(context.Background())
	assert.Equal(t, agent.UserHooksCurrent, report.State)
	assert.Equal(t, userHooksVersion, report.Version)
	require.NotEmpty(t, report.Notes, "no approval records yet: the report says to open /hooks")
	assert.Contains(t, report.Notes[0], "/hooks")
}

// On Windows, an installed file keeps its command form: a later sh probe that
// fails (or is slow) neither runs nor rewrites the hooks, which would make
// Codex ask for approval again.
func TestEnsureUserHooks_KeepsInstalledFormWhenProbeFlips(t *testing.T) {
	home := userCodexHome(t)
	probes := 0
	works := true
	withCodexHookEnvironmentFunc(t, "windows", func(context.Context, string) bool {
		probes++
		return works
	})
	ag := &CodexAgent{}
	_, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	before := readUserHooksJSON(t, home)
	probed := probes
	require.Positive(t, probed)

	works = false
	install, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	assert.Zero(t, install.Changed)
	assert.Equal(t, before, readUserHooksJSON(t, home))
	assert.Equal(t, probed, probes, "the probe ran again for an installed file")
}

// Removal takes out exactly Entire's hooks and keeps the user's own.
func TestRemoveUserHooks_KeepsTheUsersHooks(t *testing.T) {
	home := userCodexHome(t)
	own := `{"theme":"dark","hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(home, HooksFileName), []byte(own), 0o600))
	ag := &CodexAgent{}
	_, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	assert.Contains(t, readUserHooksJSON(t, home), "say done")

	removed, _, err := ag.RemoveUserHooks(context.Background())
	require.NoError(t, err)
	assert.True(t, removed)
	after := readUserHooksJSON(t, home)
	assert.NotContains(t, after, "entire hooks codex")
	assert.Contains(t, after, "say done")
	assert.Contains(t, after, `"theme"`)

	removed, _, err = ag.RemoveUserHooks(context.Background())
	require.NoError(t, err)
	assert.False(t, removed, "nothing left to remove")
}

// trustCodexHooks writes approval records, as Codex would, for every hook in
// hooksPath's managed events into the Codex config.
func trustCodexHooks(t *testing.T, codexHome, hooksPath string) {
	t.Helper()
	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	var doc struct {
		Hooks map[string][]codexRawMatcherGroup `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	var b strings.Builder
	for _, h := range managedHooks {
		for gi, group := range doc.Hooks[h.event] {
			for hi, raw := range group.Hooks {
				hash, ok := codexHookDeclarationHash(h.event, h.label, group.Matcher, raw)
				require.True(t, ok, "hash for %s", h.event)
				fmt.Fprintf(&b, "[hooks.state.\"%s:%s:%d:%d\"]\ntrusted_hash = \"%s\"\n\n",
					tomlBasicEscape(hooksPath), h.label, gi, hi, hash)
			}
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(b.String()), 0o600))
}

// projectWithEntireHooks makes a committed repository at root with Entire's
// project Codex hooks installed.
func projectWithEntireHooks(t *testing.T, root string) {
	t.Helper()
	initCommittedRepo(t, root)
	t.Chdir(root)
	_, err := (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
}

// The user-level hooks step aside only where the project's Entire hooks are
// there and approved; unapproved project hooks do not run, so then the
// user-level ones must.
func TestProjectHooksSupersede_OnlyForTrustedEntireProjectHooks(t *testing.T) {
	t.Cleanup(osroot.ResetShared)
	home := userCodexHome(t)
	root := filepath.Join(t.TempDir(), "repo")
	projectWithEntireHooks(t, root)
	ag := &CodexAgent{}
	ctx := context.Background()

	assert.False(t, ag.ProjectHooksSupersede(ctx), "project hooks not approved yet")

	trustCodexHooks(t, home, canonicalHooksPath(t, root))
	assert.True(t, ag.ProjectHooksSupersede(ctx), "approved project hooks take over")

	require.NoError(t, ag.UninstallHooks(ctx))
	assert.False(t, ag.ProjectHooksSupersede(ctx), "no Entire hooks in the project")
}

// Both hooks files carry Entire's prompt hook and the user-level ones do not
// step aside (a project hook is unapproved), so one prompt reaches Entire
// twice; once the project hooks are approved, only they run.
func TestPromptHookMayFireTwice_WhileUserHooksStayActive(t *testing.T) {
	t.Cleanup(osroot.ResetShared)
	home := userCodexHome(t)
	root := filepath.Join(t.TempDir(), "repo")
	projectWithEntireHooks(t, root)
	ag := &CodexAgent{}
	ctx := context.Background()

	assert.False(t, ag.PromptHookMayFireTwice(ctx), "no user-level hooks")

	_, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	assert.True(t, ag.PromptHookMayFireTwice(ctx), "project hooks unapproved: both run")

	trustCodexHooks(t, home, canonicalHooksPath(t, root))
	assert.False(t, ag.PromptHookMayFireTwice(ctx), "approved project hooks take over")
}

// Codex re-asks for approval once a hook changes, so an approval recorded
// for an earlier definition does not let the user-level hooks step aside.
func TestProjectHooksSupersede_StaleApprovalKeepsUserHooks(t *testing.T) {
	t.Cleanup(osroot.ResetShared)
	home := userCodexHome(t)
	root := filepath.Join(t.TempDir(), "repo")
	projectWithEntireHooks(t, root)
	hooksPath := canonicalHooksPath(t, root)
	trustCodexHooks(t, home, hooksPath)
	ag := &CodexAgent{}
	ctx := context.Background()
	require.True(t, ag.ProjectHooksSupersede(ctx))

	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	changed := strings.Replace(string(data), `"timeout": 30`, `"timeout": 31`, 1)
	require.NotEqual(t, string(data), changed)
	require.NoError(t, os.WriteFile(hooksPath, []byte(changed), 0o600))
	assert.False(t, ag.ProjectHooksSupersede(ctx), "hook changed after approval")

	configPath := filepath.Join(home, "config.toml")
	trustCodexHooks(t, home, hooksPath)
	config, err := os.ReadFile(configPath)
	require.NoError(t, err)
	unhashed := regexp.MustCompile(`(?m)^trusted_hash = .*$`).ReplaceAllString(string(config), "enabled = true")
	require.NoError(t, os.WriteFile(configPath, []byte(unhashed), 0o600))
	assert.False(t, ag.ProjectHooksSupersede(ctx), "records without a trusted_hash")
}

// A linked worktree: Codex discovers the main checkout's hooks, so that
// file decides.
func TestProjectHooksSupersede_LinkedWorktreeUsesTheDiscoveredFile(t *testing.T) {
	t.Cleanup(osroot.ResetShared)
	home := userCodexHome(t)
	tmp := t.TempDir()
	mainRoot := filepath.Join(tmp, "main")
	linkedRoot := filepath.Join(tmp, "linked")
	projectWithEntireHooks(t, mainRoot)
	runGit(t, mainRoot, "worktree", "add", "-b", "feature", linkedRoot)
	require.NoError(t, os.MkdirAll(filepath.Join(linkedRoot, ".codex"), 0o750))
	trustCodexHooks(t, home, canonicalHooksPath(t, mainRoot))
	t.Chdir(linkedRoot)

	assert.True(t, (&CodexAgent{}).ProjectHooksSupersede(context.Background()))
}

// A home directory that is itself a repository: the project hooks file
// would be the user-level one, which never supersedes itself.
func TestProjectHooksSupersede_HomeThatIsARepository(t *testing.T) {
	t.Cleanup(osroot.ResetShared)
	fakeHome := filepath.Join(t.TempDir(), "home")
	initCommittedRepo(t, fakeHome)
	t.Setenv("HOME", fakeHome)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Join(fakeHome, ".codex"), 0o750))
	t.Chdir(fakeHome)
	ag := &CodexAgent{}
	install, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	trustCodexHooks(t, filepath.Join(fakeHome, ".codex"), install.Path)

	assert.False(t, ag.ProjectHooksSupersede(context.Background()))
}

// An approval record whose trusted_hash no longer matches the hook definition
// (an upgrade rewrote the command) is a gap: Codex stops running that hook.
func TestInspectUserHooks_StaleApprovalIsAGap(t *testing.T) {
	home := userCodexHome(t)
	ag := &CodexAgent{}
	ctx := context.Background()
	install, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	trustCodexHooks(t, home, install.Path)
	assert.Empty(t, ag.InspectUserHooks(ctx).Notes, "every hook approved as declared")

	data, err := os.ReadFile(install.Path)
	require.NoError(t, err)
	changed := strings.Replace(string(data), " stop", " stop ", 1)
	require.NotEqual(t, string(data), changed)
	require.NoError(t, os.WriteFile(install.Path, []byte(changed), 0o600))

	notes := ag.InspectUserHooks(ctx).Notes
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "1 of these Codex hooks await approval")
}

// userEntireCommands lists every Entire hook command in the user hooks.json,
// by event.
func userEntireCommands(t *testing.T, home string) map[string][]string {
	t.Helper()
	document, err := decodeHooksDocument("", []byte(readUserHooksJSON(t, home)))
	require.NoError(t, err)
	out := map[string][]string{}
	for _, h := range managedHooks {
		var groups []MatcherGroup
		require.NoError(t, parseHookType(document.rawHooks, h.event, &groups))
		for _, g := range groups {
			for _, hook := range g.Hooks {
				if isEntireHook(hook.Command) {
					out[h.event] = append(out[h.event], hook.Command)
				}
			}
		}
	}
	return out
}

// Pinning a binary rewrites every bare user-level hook to run it, one per
// event (no second set), keeps the version stamp, and removal takes the
// pinned hooks out. The path has spaces.
func TestUserHooks_PinnedBinaryReplacesBareHooks(t *testing.T) {
	home := userCodexHome(t)
	// The sh form, with a working sh on a Windows host.
	withCodexHookEnvironmentFunc(t, runtime.GOOS, func(context.Context, string) bool { return true })
	ctx := context.Background()
	ag := &CodexAgent{}
	_, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)

	binary := filepath.Join(t.TempDir(), "Application Support", "entire")
	require.NoError(t, agent.SetUserHookBinary(ctx, binary))
	assert.Equal(t, agent.UserHooksOutdated, ag.InspectUserHooks(ctx).State)
	install, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	assert.True(t, install.Updated)
	assert.Equal(t, len(managedHooks), install.Changed)

	commands := userEntireCommands(t, home)
	for _, h := range managedHooks {
		require.Len(t, commands[h.event], 1, h.event)
		got, ok := agent.PinnedHookBinary(commands[h.event][0])
		assert.True(t, ok, commands[h.event][0])
		assert.Equal(t, binary, got)
	}
	report := ag.InspectUserHooks(ctx)
	assert.Equal(t, agent.UserHooksCurrent, report.State)
	assert.Equal(t, userHooksVersion, report.Version, "the version stamp is read from a pinned command too")

	removed, _, err := ag.RemoveUserHooks(ctx)
	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoFileExists(t, filepath.Join(home, HooksFileName))
}

// The Windows cmd.exe form runs the pinned binary by name, so it pins only
// one named entire.exe, and says so rather than write a hook that runs
// something else.
func TestUserHooks_WindowsFormNeedsEntireExe(t *testing.T) {
	home := userCodexHome(t)
	withCodexHookEnvironmentFunc(t, "windows", func(context.Context, string) bool { return false })
	ctx := context.Background()
	require.NoError(t, agent.SetUserHookBinary(ctx, filepath.Join(t.TempDir(), "entire-dev")))
	_, err := (&CodexAgent{}).EnsureUserHooks(ctx, nil)
	require.ErrorContains(t, err, "entire.exe")
	assert.NoFileExists(t, filepath.Join(home, HooksFileName))
}

// A Windows-form file written before Entire added commandWindows still counts
// as the Windows form: the next install adds the field without running the sh
// probe, so a probe that now finds sh does not flip every command, and the
// user's own handlers keep the fields Entire does not model.
func TestEnsureUserHooks_AddsCommandWindowsToAnOlderWindowsInstall(t *testing.T) {
	home := userCodexHome(t)
	probes := 0
	works := false
	withCodexHookEnvironmentFunc(t, testWindowsOS, func(context.Context, string) bool {
		probes++
		return works
	})
	ag := &CodexAgent{}
	_, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	installed := readUserHooksJSON(t, home)
	require.Contains(t, installed, `"commandWindows"`)

	userHook := `{"type": "command", "command": "my-hook", "async": true, "statusMessage": "Checking"}`
	older := olderWindowsInstall(t, installed, userHook)
	require.NoError(t, os.WriteFile(filepath.Join(home, HooksFileName), older, 0o600))
	probed := probes
	works = true

	install, err := ag.EnsureUserHooks(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, len(managedHooks), install.Changed)
	assert.Equal(t, probed, probes, "the probe ran again for an installed Windows file")
	var document struct {
		Hooks map[string][]codexRawMatcherGroup `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal([]byte(readUserHooksJSON(t, home)), &document))
	stop := document.Hooks["Stop"]
	require.Len(t, stop, 1)
	require.Len(t, stop[0].Hooks, 2)
	assert.JSONEq(t, userHook, string(stop[0].Hooks[0]))
	var before, after HooksFile
	require.NoError(t, json.Unmarshal([]byte(installed), &before))
	require.NoError(t, json.Unmarshal([]byte(readUserHooksJSON(t, home)), &after))
	after.Hooks.Stop[0].Hooks = after.Hooks.Stop[0].Hooks[1:]
	assert.Equal(t, entireHandlerForms(before), entireHandlerForms(after), "the Windows form was kept")
}

// entireHandlerForms lists each handler's modeled fields, event by event.
func entireHandlerForms(file HooksFile) [][]string {
	events := [][]MatcherGroup{
		file.Hooks.SessionStart, file.Hooks.SessionEnd, file.Hooks.UserPromptSubmit, file.Hooks.Stop,
		file.Hooks.PostToolUse, file.Hooks.SubagentStart, file.Hooks.SubagentStop,
	}
	forms := make([][]string, 0, len(events))
	for _, groups := range events {
		var event []string
		for _, group := range groups {
			for _, hook := range group.Hooks {
				event = append(event, fmt.Sprintf("%s|%s|%s|%d", hook.Type, hook.Command, hook.CommandWindows, hook.Timeout))
			}
		}
		forms = append(forms, event)
	}
	return forms
}

// olderWindowsInstall is installed as an Entire release before commandWindows
// wrote it, with userHook put first in the Stop group.
func olderWindowsInstall(t *testing.T, installed, userHook string) []byte {
	t.Helper()
	var document map[string]map[string][]map[string]any
	require.NoError(t, json.Unmarshal([]byte(installed), &document))
	for _, groups := range document["hooks"] {
		for _, group := range groups {
			hooks, ok := group["hooks"].([]any)
			require.True(t, ok)
			for _, hook := range hooks {
				handler, ok := hook.(map[string]any)
				require.True(t, ok)
				delete(handler, "commandWindows")
			}
		}
	}
	var user map[string]any
	require.NoError(t, json.Unmarshal([]byte(userHook), &user))
	stop := document["hooks"]["Stop"][0]
	hooks, ok := stop["hooks"].([]any)
	require.True(t, ok)
	stop["hooks"] = append([]any{user}, hooks...)
	data, err := json.Marshal(document)
	require.NoError(t, err)
	return data
}
