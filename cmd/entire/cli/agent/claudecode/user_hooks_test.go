package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// ensureUserHooks installs the user-level hooks with Entire's record of them
// kept out of the developer's config.
func ensureUserHooks(t *testing.T) (int, string, error) {
	t.Helper()
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	install, err := (&ClaudeCodeAgent{}).EnsureUserHooks(context.Background(), nil)
	return install.Changed, install.Path, err
}

func readUserClaudeSettings(t *testing.T, dir string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ClaudeSettingsFileName))
	if err != nil {
		t.Fatalf("read user settings: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse user settings: %v", err)
	}
	return raw
}

// The hooks land in the user file Claude Code reads for every project. They
// are the hooks `entire enable` writes into a project, each command carrying
// --scope=user/v<N> after `claude-code` so it can step aside for the project
// install (Claude Code would otherwise run both).
func TestEnsureUserHooks_WritesScopedProjectHooks(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	repo := t.TempDir()
	t.Chdir(repo)

	n, path, err := ensureUserHooks(t)
	if err != nil {
		t.Fatalf("EnsureUserHooks() error = %v", err)
	}
	if n == 0 {
		t.Fatal("EnsureUserHooks() installed 0 hooks into an empty user config")
	}
	if want := filepath.Join(userDir, ClaudeSettingsFileName); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if _, err := (&ClaudeCodeAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatalf("InstallHooks() error = %v", err)
	}

	user := readUserClaudeSettings(t, userDir)
	project := readUserClaudeSettings(t, filepath.Join(repo, ".claude"))
	scope := "claude-code --scope=" + UserScopePrefix + strconv.Itoa(userHooksVersion) + " "
	if want := strings.ReplaceAll(string(project["hooks"]), "claude-code ", scope); string(user["hooks"]) != want {
		t.Errorf("user hooks are not the scoped project hooks\nuser: %s\nwant: %s", user["hooks"], want)
	}
}

// A malformed user file is the user's to fix; overwriting it would destroy
// whatever else they keep there.
func TestEnsureUserHooks_RefusesAMalformedFile(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Chdir(t.TempDir())
	settingsPath := filepath.Join(userDir, ClaudeSettingsFileName)
	if err := os.WriteFile(settingsPath, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := ensureUserHooks(t); err == nil {
		t.Fatal("EnsureUserHooks() error = nil, want a parse error")
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{not json` {
		t.Errorf("malformed file was rewritten to %q", data)
	}
}

// RemoveUserHooks takes out exactly Entire's hooks and keeps everything the
// user put in the file, including their own hooks.
func TestRemoveUserHooks_RemovesOnlyEntireHooks(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Chdir(t.TempDir())
	existing := `{"model":"opus","hooks":{"Notification":[{"matcher":"","hooks":[{"type":"command","command":"say hi"}]}],"Stop":[{"matcher":"","hooks":[{"type":"command","command":"say bye"}]}]}}`
	if err := os.WriteFile(filepath.Join(userDir, ClaudeSettingsFileName), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureUserHooks(t); err != nil {
		t.Fatal(err)
	}

	removed, path, err := (&ClaudeCodeAgent{}).RemoveUserHooks(context.Background())
	if err != nil {
		t.Fatalf("RemoveUserHooks() error = %v", err)
	}
	if want := filepath.Join(userDir, ClaudeSettingsFileName); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if !removed {
		t.Error("RemoveUserHooks() reported nothing removed")
	}
	raw := readUserClaudeSettings(t, userDir)
	if string(raw["model"]) != `"opus"` {
		t.Errorf("model = %s, want the user's value kept", raw["model"])
	}
	var hooks map[string][]ClaudeHookMatcher
	if err := json.Unmarshal(raw["hooks"], &hooks); err != nil {
		t.Fatal(err)
	}
	for hookType, matchers := range hooks {
		if hasEntireHook(matchers) {
			t.Errorf("%s still has an Entire hook", hookType)
		}
	}
	if len(hooks["Notification"]) != 1 || len(hooks["Stop"]) != 1 {
		t.Errorf("the user's own hooks were not kept: %s", raw["hooks"])
	}
}

// The metadata deny rule is retired from project files only: at user level
// it is the user's own rule, so install and removal both keep it.
func TestUserHooks_KeepTheUsersDenyRule(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Chdir(t.TempDir())
	existing := `{"permissions":{"deny":["` + agent.MetadataDenyRule + `"]}}`
	if err := os.WriteFile(filepath.Join(userDir, ClaudeSettingsFileName), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	assertRuleKept := func(stage string) {
		t.Helper()
		if raw := readUserClaudeSettings(t, userDir); !strings.Contains(string(raw["permissions"]), agent.MetadataDenyRule) {
			t.Errorf("%s dropped the user's deny rule: %s", stage, raw["permissions"])
		}
	}
	if _, _, err := ensureUserHooks(t); err != nil {
		t.Fatal(err)
	}
	assertRuleKept("install")
	if _, _, err := (&ClaudeCodeAgent{}).RemoveUserHooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRuleKept("removal")
}

// The user-level hook version is stamped into the commands' --scope and
// Entire's own record; inspect reads it back.
func TestEnsureUserHooks_RecordsTheVersion(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	ag := &ClaudeCodeAgent{}

	if _, err := ag.EnsureUserHooks(context.Background(), nil); err != nil {
		t.Fatalf("EnsureUserHooks() error = %v", err)
	}
	report := ag.InspectUserHooks(context.Background())
	if report.State != agent.UserHooksCurrent || report.Version != userHooksVersion {
		t.Errorf("InspectUserHooks() = %+v, want current at version %d", report, userHooksVersion)
	}

	if _, _, err := ag.RemoveUserHooks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := ag.InspectUserHooks(context.Background()).Version; got != 0 {
		t.Errorf("version after removal = %d, want 0", got)
	}
}

// A user-level hook steps aside per event: only where the project's shared or
// local settings carry an Entire hook (any command version) for that event.
// ProjectHooksSupersede, which status reports, needs every event covered.
func TestProjectHookSupersedesVerb(t *testing.T) {
	older := "entire hooks claude-code user-prompt-submit"
	for name, tc := range map[string]struct {
		file, command string
		verb          string
		want          bool
	}{
		"shared file covers the event":     {ClaudeSettingsFileName, older, HookNameUserPromptSubmit, true},
		"local file covers the event":      {"settings.local.json", older, HookNameUserPromptSubmit, true},
		"another event is not covered":     {ClaudeSettingsFileName, older, HookNameStop, false},
		"a non-Entire hook does not count": {ClaudeSettingsFileName, "echo hi", HookNameUserPromptSubmit, false},
		"no project file":                  {"", "", HookNameUserPromptSubmit, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			repo := t.TempDir()
			testutil.InitRepo(t, repo)
			t.Chdir(repo)
			t.Setenv("CLAUDE_PROJECT_DIR", repo)
			if tc.file != "" {
				writeClaudeSettings(t, filepath.Join(repo, ".claude"), tc.command)
				if tc.file != ClaudeSettingsFileName {
					if err := os.Rename(filepath.Join(repo, ".claude", ClaudeSettingsFileName), filepath.Join(repo, ".claude", tc.file)); err != nil {
						t.Fatal(err)
					}
				}
			}
			ag := &ClaudeCodeAgent{}
			if got := ag.ProjectHookSupersedesVerb(context.Background(), tc.verb); got != tc.want {
				t.Errorf("ProjectHookSupersedesVerb(%q) = %v, want %v", tc.verb, got, tc.want)
			}
			if ag.ProjectHooksSupersede(context.Background()) {
				t.Error("ProjectHooksSupersede() = true with only one event covered")
			}
		})
	}
}

// With a full project install every event is covered, so status reports the
// project hooks as taking over.
func TestProjectHooksSupersede_FullInstall(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	ag := &ClaudeCodeAgent{}
	if _, err := ag.InstallHooks(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !ag.ProjectHooksSupersede(context.Background()) {
		t.Error("ProjectHooksSupersede() = false with a full project install")
	}
}

// Claude Code reads the shared .claude/settings.json only from the session's
// launch directory ($CLAUDE_PROJECT_DIR), so root-only project hooks cover a
// session launched at the root but not one launched in a subdirectory, nor one
// whose launch directory is unknown: there the user-level hooks keep running.
// settings.local.json is read at the repository root wherever the session
// starts.
func TestProjectHookSupersedesVerb_LaunchDirectory(t *testing.T) {
	older := "entire hooks claude-code user-prompt-submit"
	for name, tc := range map[string]struct {
		file   string
		launch string // relative to the repo; "-" leaves CLAUDE_PROJECT_DIR unset
		want   bool
	}{
		"shared file, launched at root":         {ClaudeSettingsFileName, ".", true},
		"shared file, launched in subdirectory": {ClaudeSettingsFileName, "pkg", false},
		"shared file, launch dir unknown":       {ClaudeSettingsFileName, "-", false},
		"local file, launched in subdirectory":  {"settings.local.json", "pkg", true},
		"local file, launch dir unknown":        {"settings.local.json", "-", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			repo := t.TempDir()
			testutil.InitRepo(t, repo)
			if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(filepath.Join(repo, "pkg"))
			if tc.launch == "-" {
				t.Setenv("CLAUDE_PROJECT_DIR", "")
			} else {
				t.Setenv("CLAUDE_PROJECT_DIR", filepath.Join(repo, tc.launch))
			}
			writeClaudeSettings(t, filepath.Join(repo, ".claude"), older)
			if tc.file != ClaudeSettingsFileName {
				if err := os.Rename(filepath.Join(repo, ".claude", ClaudeSettingsFileName), filepath.Join(repo, ".claude", tc.file)); err != nil {
					t.Fatal(err)
				}
			}
			if got := (&ClaudeCodeAgent{}).ProjectHookSupersedesVerb(context.Background(), HookNameUserPromptSubmit); got != tc.want {
				t.Errorf("ProjectHookSupersedesVerb() = %v, want %v", got, tc.want)
			}
		})
	}
}

// In a main checkout the launch directory's legacy local file is the root
// file itself, so it is listed once: the two roots are compared by identity,
// since a checkout reached through a symlink has git name its root by the
// resolved path while the common directory keeps the path the process used.
func TestProjectSettingsLocations_MainCheckoutThroughSymlink(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and t.Setenv.
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	t.Chdir(link)
	t.Setenv("CLAUDE_PROJECT_DIR", link)
	ctx := context.Background()
	repoRoot, err := resolveInstallRepoRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rels []string
	for _, loc := range projectSettingsLocations(ctx, repoRoot, false) {
		rels = append(rels, loc.rel)
	}
	want := []string{claudeLocalSettingsRel, ".claude/" + ClaudeSettingsFileName}
	if !slices.Equal(rels, want) {
		t.Errorf("projectSettingsLocations() rels = %q, want %q", rels, want)
	}
}

// In a linked worktree Claude Code reads settings.local.json at the main
// checkout's root, so a hook there covers the session. The worktree's own
// file counts only when the session was launched there, since Claude Code
// still reads a legacy file in the starting directory; with the launch
// directory unknown it does not.
func TestProjectHookSupersedesVerb_LinkedWorktreeLocalFile(t *testing.T) {
	older := "entire hooks claude-code user-prompt-submit"
	for name, tc := range map[string]struct {
		inMain         bool
		launchedAtRoot bool
		want           bool
	}{
		"local file at the main checkout root":                  {true, false, true},
		"local file only in the worktree":                       {false, false, false},
		"local file only in the worktree, launched at its root": {false, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			main := t.TempDir()
			testutil.InitRepo(t, main)
			testutil.WriteFile(t, main, "f.txt", "x")
			testutil.GitAdd(t, main, "f.txt")
			testutil.GitCommit(t, main, "init")
			wt := filepath.Join(t.TempDir(), "wt")
			testutil.RunGit(t, main, "worktree", "add", "-q", wt)
			t.Chdir(wt)
			if tc.launchedAtRoot {
				t.Setenv("CLAUDE_PROJECT_DIR", wt)
			}
			dir := filepath.Join(wt, ".claude")
			if tc.inMain {
				dir = filepath.Join(main, ".claude")
			}
			writeClaudeSettings(t, dir, older)
			if err := os.Rename(filepath.Join(dir, ClaudeSettingsFileName), filepath.Join(dir, "settings.local.json")); err != nil {
				t.Fatal(err)
			}
			if got := (&ClaudeCodeAgent{}).ProjectHookSupersedesVerb(context.Background(), HookNameUserPromptSubmit); got != tc.want {
				t.Errorf("ProjectHookSupersedesVerb() = %v, want %v", got, tc.want)
			}
		})
	}
}

// In an `entire review` session the injected settings carry Entire's hooks
// and mark the session, so user-level hooks step aside even with no project
// install: otherwise both copies record each prompt.
func TestProjectHookSupersedesVerb_ReviewSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	ag := &ClaudeCodeAgent{}
	t.Setenv(ReviewHooksOwnSessionEnvVar, "")
	if ag.ProjectHookSupersedesVerb(context.Background(), HookNameUserPromptSubmit) {
		t.Fatal("stepped aside with no project hooks and no review marker")
	}
	t.Setenv(ReviewHooksOwnSessionEnvVar, "1")
	if !ag.ProjectHookSupersedesVerb(context.Background(), HookNameUserPromptSubmit) {
		t.Error("user-level hook did not step aside in a review session")
	}
}

// writeClaudeSettings writes a Claude settings file whose UserPromptSubmit
// runs command (none when empty).
func writeClaudeSettings(t *testing.T, dir, command string) {
	t.Helper()
	content := `{}`
	if command != "" {
		hooks, err := json.Marshal(map[string]any{"hooks": map[string]any{"UserPromptSubmit": []map[string]any{
			{"matcher": "", "hooks": []map[string]any{{"type": "command", "command": command}}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		content = string(hooks)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ClaudeSettingsFileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Claude Code runs a command in both its user and project settings once only
// when the two are byte-identical, so a prompt can fire Entire twice only
// when both files carry Entire's UserPromptSubmit hook and they differ, and
// the user-level one predates --scope (a scoped one steps aside instead).
func TestPromptHookMayFireTwice(t *testing.T) {
	current := agent.WrapProductionSilentHookCommand("entire hooks claude-code user-prompt-submit")
	scoped := agent.WrapProductionSilentHookCommand(userHookCommandPrefix() + HookNameUserPromptSubmit)
	const older = "entire hooks claude-code user-prompt-submit"
	for name, tc := range map[string]struct {
		user, project string
		want          bool
	}{
		"identical commands":        {current, current, false},
		"older project command":     {current, older, true},
		"only the user-level copy":  {current, "", false},
		"only the project copy":     {"", older, false},
		"project hook not Entire's": {current, "echo hi", false},
		"scoped user-level command": {scoped, current, false},
	} {
		t.Run(name, func(t *testing.T) {
			userDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", userDir)
			repo := t.TempDir()
			testutil.InitRepo(t, repo)
			t.Chdir(repo)
			writeClaudeSettings(t, userDir, tc.user)
			writeClaudeSettings(t, filepath.Join(repo, ".claude"), tc.project)
			if got := (&ClaudeCodeAgent{}).PromptHookMayFireTwice(context.Background()); got != tc.want {
				t.Errorf("PromptHookMayFireTwice() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Lifecycle reaches these checks only through the agent capabilities.
func TestClaudeCodeImplementsLifecycleHookCapabilities(t *testing.T) {
	t.Parallel()
	ag := &ClaudeCodeAgent{}
	if _, ok := agent.AsPromptRepeatReporter(ag); !ok {
		t.Error("Claude Code must implement agent.PromptRepeatReporter")
	}
	if _, ok := agent.AsRequiredHooksReporter(ag); !ok {
		t.Error("Claude Code must implement agent.RequiredHooksReporter")
	}
}

// userEntireCommands lists every Entire hook command in the user settings.
func userEntireCommands(t *testing.T, dir string) []string {
	t.Helper()
	var hooks map[string][]ClaudeHookMatcher
	if err := json.Unmarshal(readUserClaudeSettings(t, dir)["hooks"], &hooks); err != nil {
		t.Fatal(err)
	}
	var commands []string
	for _, matchers := range hooks {
		commands = append(commands, entireHookCommands(matchers)...)
	}
	slices.Sort(commands)
	return commands
}

// Pinning a binary rewrites every bare user-level hook to run it, and
// unpinning rewrites them back, each time replacing the set rather than adding
// a second one; removal takes out either form. The path has spaces.
func TestUserHooks_PinnedBinaryReplacesBareHooks(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	ctx := context.Background()
	ag := &ClaudeCodeAgent{}

	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	bare := userEntireCommands(t, userDir)
	if len(bare) == 0 {
		t.Fatal("no hooks installed")
	}

	binary := filepath.Join(t.TempDir(), "Application Support", "entire")
	if err := agent.SetUserHookBinary(ctx, binary); err != nil {
		t.Fatal(err)
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksOutdated {
		t.Errorf("bare hooks under a pin: state = %v, want outdated", state)
	}
	install, err := ag.EnsureUserHooks(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !install.Updated {
		t.Error("switching to the pinned form is not reported as an update")
	}
	pinned := userEntireCommands(t, userDir)
	if len(pinned) != len(bare) {
		t.Fatalf("%d Entire hooks after pinning, want %d (no second set):\n%s", len(pinned), len(bare), strings.Join(pinned, "\n"))
	}
	for _, command := range pinned {
		got, ok := agent.PinnedHookBinary(command)
		if !ok || got != binary {
			t.Errorf("hook does not run the pinned binary: %s", command)
		}
		if !isScopedUserHookCommand(command) {
			t.Errorf("pinned hook lost its --scope: %s", command)
		}
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksCurrent {
		t.Errorf("state = %v, want current", state)
	}

	if err := agent.SetUserHookBinary(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := userEntireCommands(t, userDir); strings.Join(got, "\n") != strings.Join(bare, "\n") {
		t.Errorf("unpinning did not restore the bare hooks:\n%s", strings.Join(got, "\n"))
	}

	if err := agent.SetUserHookBinary(ctx, binary); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	removed, _, err := ag.RemoveUserHooks(ctx)
	if err != nil || !removed {
		t.Fatalf("RemoveUserHooks() = %v, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(userDir, ClaudeSettingsFileName)); !os.IsNotExist(err) {
		t.Errorf("settings file Entire created still there after removing the pinned hooks (err = %v)", err)
	}
}

// A binary a hook command cannot carry is refused with the file left alone.
func TestUserHooks_UnpinnableBinaryIsRefused(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	ctx := context.Background()
	if err := agent.SetUserHookBinary(ctx, filepath.Join(t.TempDir(), "o'brien", "entire")); err != nil {
		t.Fatal(err)
	}
	if _, err := (&ClaudeCodeAgent{}).EnsureUserHooks(ctx, nil); err == nil || !strings.Contains(err.Error(), "single quote") {
		t.Fatalf("EnsureUserHooks() error = %v, want the single-quote refusal", err)
	}
	if _, err := os.Stat(filepath.Join(userDir, ClaudeSettingsFileName)); !os.IsNotExist(err) {
		t.Errorf("settings written for an unpinnable binary (err = %v)", err)
	}
}

// A release from before pinning does not recognize pinned hooks, so when it
// runs with global enable on it adds a bare set beside them. The pinned
// binary's next install takes that set out again rather than keep both,
// which would run every event twice.
func TestUserHooks_PinnedInstallRemovesABareSetBesideIt(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	ctx := context.Background()
	ag := &ClaudeCodeAgent{}
	binary := filepath.Join(t.TempDir(), "entire")
	if err := agent.SetUserHookBinary(ctx, binary); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	pinned := userEntireCommands(t, userDir)

	// What the older release's merge leaves: its bare hooks added beside the
	// pinned ones it took for the user's own.
	path := filepath.Join(userDir, ClaudeSettingsFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	var hooks map[string][]ClaudeHookMatcher
	if err := json.Unmarshal(settings["hooks"], &hooks); err != nil {
		t.Fatal(err)
	}
	cmds, err := userHookCommands("")
	if err != nil {
		t.Fatal(err)
	}
	hooks["Stop"] = append(hooks["Stop"], ClaudeHookMatcher{Hooks: []ClaudeHookEntry{{Type: "command", Command: cmds.silent(HookNameStop)}}})
	hooks["UserPromptSubmit"] = append(hooks["UserPromptSubmit"], ClaudeHookMatcher{Hooks: []ClaudeHookEntry{{Type: "command", Command: cmds.silent(HookNameUserPromptSubmit)}}})
	raw, err := json.Marshal(hooks)
	if err != nil {
		t.Fatal(err)
	}
	settings["hooks"] = raw
	out, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksOutdated {
		t.Errorf("a bare set beside the pinned one: state = %v, want outdated", state)
	}

	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := userEntireCommands(t, userDir); strings.Join(got, "\n") != strings.Join(pinned, "\n") {
		t.Errorf("the bare set was not removed:\n%s", strings.Join(got, "\n"))
	}
}

// User-level hooks an older CLI wrote with the session-intent hook limited to
// Bash echo calls are outdated, and the next ensure moves it to the match-all
// matcher without leaving a second copy.
func TestUserHooks_BashEchoSessionIntentIsMigrated(t *testing.T) {
	userDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", userDir)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	ctx := context.Background()
	ag := &ClaudeCodeAgent{}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(userDir, ClaudeSettingsFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings ClaudeSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	var intentCmd string
	for i, m := range settings.Hooks.PostToolUse {
		if m.Matcher == "" {
			intentCmd = m.Hooks[0].Command
			settings.Hooks.PostToolUse[i].Matcher = "Bash"
			settings.Hooks.PostToolUse[i].Hooks[0].If = "Bash(echo *)"
		}
	}
	if !strings.Contains(intentCmd, HookNameSessionIntent) {
		t.Fatalf("no user-level session-intent hook under the match-all matcher: %+v", settings.Hooks.PostToolUse)
	}
	writeUserClaudeHooks(t, path, settings.Hooks)

	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksOutdated {
		t.Errorf("Bash echo session-intent hook: state = %v, want outdated", state)
	}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, m := range settings.Hooks.PostToolUse {
		for _, h := range m.Hooks {
			if h.Command == intentCmd {
				found++
				if m.Matcher != "" || h.If != "" {
					t.Errorf("session-intent hook left under matcher %q with if %q", m.Matcher, h.If)
				}
			}
		}
	}
	if found != 1 {
		t.Errorf("%d user-level session-intent hooks, want 1", found)
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksCurrent {
		t.Errorf("after ensure: state = %v, want current", state)
	}
}

func writeUserClaudeHooks(t *testing.T, path string, hooks ClaudeHooks) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["hooks"], err = json.Marshal(hooks); err != nil {
		t.Fatal(err)
	}
	if data, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A project config an older CLI wrote runs the session-intent hook only for
// Bash echo calls. The user-level copy, which runs on every tool call, must
// then keep recording tool-call activity rather than step aside; it steps
// aside once the project entry covers every tool. Status likewise does not
// report the old project config as taking over.
func TestProjectHookSupersedesVerb_SessionIntentNeedsEveryTool(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	ag := &ClaudeCodeAgent{}
	if _, err := ag.InstallHooks(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if !ag.ProjectHookSupersedesVerb(context.Background(), HookNameSessionIntent) {
		t.Fatal("a current project install must take over session-intent")
	}

	settings := readClaudeSettings(t, repo)
	for i, m := range settings.Hooks.PostToolUse {
		if m.Matcher == "" {
			settings.Hooks.PostToolUse[i].Matcher = "Bash"
			settings.Hooks.PostToolUse[i].Hooks[0].If = "Bash(echo *)"
		}
	}
	writeClaudeHooks(t, repo, settings.Hooks)

	if ag.ProjectHookSupersedesVerb(context.Background(), HookNameSessionIntent) {
		t.Error("an echo-only project session-intent hook must not take over every tool call")
	}
	if !ag.ProjectHookSupersedesVerb(context.Background(), HookNamePostTask) {
		t.Error("post-task is still covered by the project install")
	}
	if ag.ProjectHooksSupersede(context.Background()) {
		t.Error("ProjectHooksSupersede() = true while the user-level session-intent hook still runs")
	}
}

// Only the session-intent command on every tool call covers it: another
// Entire hook under a match-all matcher neither satisfies the required-hook
// check nor makes the user-level session-intent hook step aside.
func TestSessionIntentCoverage_NeedsTheSessionIntentCommand(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	t.Setenv("CLAUDE_PROJECT_DIR", repo)
	ag := &ClaudeCodeAgent{}
	if _, err := ag.InstallHooks(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	settings := readClaudeSettings(t, repo)
	postTask := agent.WrapProductionSilentHookCommand("entire hooks claude-code " + HookNamePostTask)
	for i, m := range settings.Hooks.PostToolUse {
		if m.Matcher == "" {
			settings.Hooks.PostToolUse[i].Hooks[0].Command = postTask
		}
	}
	writeClaudeHooks(t, repo, settings.Hooks)

	if ag.ProjectHookSupersedesVerb(context.Background(), HookNameSessionIntent) {
		t.Error("a match-all post-task hook must not take over session-intent")
	}
	loaded, err := loadClaudeSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !missingRequiredHooks(loaded) {
		t.Error("a match-all post-task hook must not count as the session-intent hook")
	}
}
