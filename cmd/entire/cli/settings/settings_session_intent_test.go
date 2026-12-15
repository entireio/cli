package settings

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// Session intent is on unless a layer sets disable_session_intent, and the
// local file wins over the project's.
func TestLoad_SessionIntentDefaultsOnAndLocalWins(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		project string
		local   string // empty: no local file
		want    bool
	}{
		{"on when no layer sets it", `{"enabled":true}`, "", true},
		{"project disables", `{"enabled":true,"disable_session_intent":true}`, "", false},
		{"project explicitly not disabled", `{"enabled":true,"disable_session_intent":false}`, "", true},
		{"local disables, project silent", `{"enabled":true}`, `{"disable_session_intent":true}`, false},
		{"local disables over project", `{"enabled":true,"disable_session_intent":false}`, `{"disable_session_intent":true}`, false},
		{"local silent keeps project off", `{"enabled":true,"disable_session_intent":true}`, `{"log_level":"debug"}`, false},
		// session_intent was the opt-in key in nightlies before intent was on by
		// default, and its docs put it in the committed file. The strict loader
		// must still load files that have it; it no longer means anything.
		{"retired session_intent in project loads", `{"enabled":true,"session_intent":true}`, "", true},
		{"retired session_intent in local loads", `{"enabled":true}`, `{"session_intent":false}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := sessionIntentRepo(t, tt.project, tt.local)

			ctx := WithWorktreeRoot(context.Background(), root)
			got, err := Load(ctx)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.IsSessionIntentEnabled() != tt.want {
				t.Errorf("IsSessionIntentEnabled() = %v, want %v", got.IsSessionIntentEnabled(), tt.want)
			}
			if IsSessionIntentEnabled(ctx) != tt.want {
				t.Errorf("IsSessionIntentEnabled(ctx) = %v, want %v", !tt.want, tt.want)
			}
		})
	}
}

// A tracked settings.local.json is not a person's own choice: its opt-out is
// ignored like the rest of that layer, so intent stays at the default.
func TestLoad_SessionIntentTrackedLocalOptOutIgnored(t *testing.T) {
	t.Parallel()
	root := sessionIntentRepo(t, `{"enabled":true}`, `{"disable_session_intent":true}`)
	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)

	if !IsSessionIntentEnabled(WithWorktreeRoot(context.Background(), root)) {
		t.Error("a tracked local file turned session intent off")
	}
}

// When settings cannot be read, the person's opt-out cannot be read either, so
// no agent is asked for an intent.
func TestIsSessionIntentEnabled_OffWhenSettingsUnreadable(t *testing.T) {
	t.Parallel()
	root := sessionIntentRepo(t, `{"enabled":true,`, "")

	if IsSessionIntentEnabled(WithWorktreeRoot(context.Background(), root)) {
		t.Error("session intent on with unreadable settings")
	}
}

func sessionIntentRepo(t *testing.T, project, local string) string {
	t.Helper()
	root := t.TempDir()
	testutil.InitRepo(t, root)
	entireDir := filepath.Join(root, ".entire")
	if err := os.MkdirAll(entireDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(project), 0o600); err != nil {
		t.Fatal(err)
	}
	if local != "" {
		if err := os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte(local), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// The user settings file is the one personal layer every worktree and clone
// shares. A team's opt-out in the project file always wins; otherwise the
// person's most specific choice wins: preferences, then this repository's
// repos entry, then the local file. A user tier that cannot be read, or a
// dropped block that may hold the opt-out, means off, so a typo never turns
// sharing back on.
//
// t.Setenv points the user config directory at a temp dir, so these subtests
// cannot run in parallel.
func TestLoad_SessionIntentUserTier(t *testing.T) {
	const widgets = `"gh/acme/widgets"`
	tests := []struct {
		name    string
		project string
		local   string // empty: no local file
		user    string // empty: no user settings file
		// gitConfigBroken makes reading the origin fail, as a git error
		// on the hook path would.
		gitConfigBroken bool
		want            bool
		offBy           string // substring of SessionIntentOffBy when off
	}{
		{name: "no user file", want: true},
		{name: "unreadable user file beats local on", local: `{"disable_session_intent":false}`, user: `{"preferences":`, offBy: "could not be read"},
		{name: "rejected opt-out beats local on", local: `{"disable_session_intent":false}`, user: `{"preferences":{"disable_session_intent":true,"no_such_key":1}}`, offBy: "Entire rejects"},
		{name: "rejected preferences with the opt-out in other case", user: `{"preferences":{"DISABLE_SESSION_INTENT":true,"no_such_key":1}}`, offBy: "Entire rejects"},
		{name: "rejected repo entry with the opt-out in other case", user: `{"repos":{` + widgets + `:{"Disable_Session_Intent":true,"no_such_key":1}}}`, offBy: "Entire rejects"},
		{name: "origin unreadable with a repo opt-out", user: `{"repos":{` + widgets + `:{"disable_session_intent":true}}}`, gitConfigBroken: true, offBy: "origin could not be read"},
		{name: "origin unreadable without an opt-out", user: `{"repos":{` + widgets + `:{"log_level":"debug"}}}`, gitConfigBroken: true, want: true},
		{name: "preferences off", user: `{"preferences":{"disable_session_intent":true}}`, offBy: "preferences"},
		{name: "this repo's entry off", user: `{"repos":{` + widgets + `:{"disable_session_intent":true}}}`, offBy: `repos["gh/acme/widgets"]`},
		{name: "another repo's entry off", user: `{"repos":{"gh/other/thing":{"disable_session_intent":true}}}`, want: true},
		{name: "repo entry turns it on over preferences", user: `{"preferences":{"disable_session_intent":true},"repos":{` + widgets + `:{"disable_session_intent":false}}}`, want: true},
		{name: "local turns it off over repo entry", local: `{"disable_session_intent":true}`, user: `{"repos":{` + widgets + `:{"disable_session_intent":false}}}`, offBy: EntireSettingsLocalFile},
		{name: "local turns it on over preferences", local: `{"disable_session_intent":false}`, user: `{"preferences":{"disable_session_intent":true}}`, want: true},
		{name: "local silent keeps repo entry off", local: `{"log_level":"debug"}`, user: `{"repos":{` + widgets + `:{"disable_session_intent":true}}}`, offBy: "repos"},
		{name: "team off beats preferences on", project: `{"enabled":true,"disable_session_intent":true}`, user: `{"preferences":{"disable_session_intent":false}}`, offBy: EntireSettingsFile},
		{name: "team off beats repo entry on", project: `{"enabled":true,"disable_session_intent":true}`, user: `{"repos":{` + widgets + `:{"disable_session_intent":false}}}`, offBy: EntireSettingsFile},
		{name: "team off beats local on", project: `{"enabled":true,"disable_session_intent":true}`, local: `{"disable_session_intent":false}`, offBy: EntireSettingsFile},
		{name: "unreadable user file", user: `{"preferences":`, offBy: "could not be read"},
		{name: "rejected preferences with the opt-out", user: `{"preferences":{"disable_session_intent":true,"no_such_key":1}}`, offBy: "Entire rejects"},
		{name: "rejected preferences with a bad opt-out value", user: `{"preferences":{"disable_session_intent":"yes"}}`, offBy: "Entire rejects"},
		{name: "rejected preferences without the opt-out", user: `{"preferences":{"telemetry":"yes"}}`, want: true},
		{name: "rejected repo entry with the opt-out", user: `{"repos":{` + widgets + `:{"disable_session_intent":true,"no_such_key":1}}}`, offBy: "Entire rejects"},
		{name: "rejected other repo's entry", user: `{"repos":{"gh/other/thing":{"disable_session_intent":true,"no_such_key":1}}}`, want: true},
		{name: "repos block not an object", user: `{"repos":[]}`, offBy: "Entire rejects"},
		{name: "local opt-out in other case", local: `{"DISABLE_SESSION_INTENT":true}`, offBy: EntireSettingsLocalFile},
		{name: "local opt-out in other case beats repo entry on", local: `{"Disable_Session_Intent":true}`, user: `{"repos":{` + widgets + `:{"disable_session_intent":false}}}`, offBy: EntireSettingsLocalFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project := tt.project
			if project == "" {
				project = `{"enabled":true}`
			}
			root := sessionIntentRepo(t, project, tt.local)
			testutil.RunGit(t, root, "remote", "add", "origin", "https://github.com/acme/widgets.git")
			if tt.gitConfigBroken {
				appendFile(t, filepath.Join(root, ".git", "config"), "[remote \"origin\"\n\turl\n")
			}
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			t.Cleanup(ClearOriginKeyCache)
			ClearOriginKeyCache()
			if tt.user != "" {
				if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(tt.user), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			ctx := WithWorktreeRoot(context.Background(), root)
			got, err := Load(ctx)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.IsSessionIntentEnabled() != tt.want {
				t.Fatalf("IsSessionIntentEnabled() = %v, want %v (off by %q)", got.IsSessionIntentEnabled(), tt.want, got.SessionIntentOffBy())
			}
			offBy := got.SessionIntentOffBy()
			if tt.want && offBy != "" {
				t.Errorf("SessionIntentOffBy() = %q while on, want empty", offBy)
			}
			if !tt.want && !strings.Contains(offBy, tt.offBy) {
				t.Errorf("SessionIntentOffBy() = %q, want it to contain %q", offBy, tt.offBy)
			}
		})
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

// Some writers load the merged settings and save the whole struct to a
// repository file (interactive enable does). A person's opt-out from the user
// settings file must not ride along into the committed file, where it would
// turn intent off for the whole team.
//
// Not parallel: Save resolves its target from the working directory, so the
// test runs inside its temp repository with t.Chdir.
func TestSave_MergedLoadDoesNotCarryUserOptOut(t *testing.T) {
	root := sessionIntentRepo(t, `{"enabled":true}`, "")
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"preferences":{"disable_session_intent":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := WithWorktreeRoot(context.Background(), root)
	s, err := Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.IsSessionIntentEnabled() {
		t.Fatal("premise: the user opt-out turns intent off")
	}

	if err := Save(ctx, s); err != nil {
		t.Fatalf("Save: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, EntireSettingsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "disable_session_intent") {
		t.Errorf("project file gained the user opt-out: %s", data)
	}
}

// A typed save of the local file keeps its explicit false, which is what turns
// intent back on over an opt-out in the user settings file. omitempty would
// otherwise drop it, and agent setup saves the local file this way.
func TestSaveLocal_KeepsLocalOptIn(t *testing.T) {
	root := sessionIntentRepo(t, `{"enabled":true}`, `{"disable_session_intent":false}`)
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"preferences":{"disable_session_intent":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := WithWorktreeRoot(context.Background(), root)
	s, err := Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !s.IsSessionIntentEnabled() {
		t.Fatal("premise: the local false turns intent on")
	}

	if err := SaveLocal(ctx, s); err != nil {
		t.Fatalf("SaveLocal: %v", err)
	}

	after, err := Load(ctx)
	if err != nil {
		t.Fatalf("Load after save: %v", err)
	}
	if !after.IsSessionIntentEnabled() {
		data, _ := os.ReadFile(filepath.Join(root, EntireSettingsLocalFile)) //nolint:errcheck // diagnostic only
		t.Errorf("local opt-in dropped by the save: %s", data)
	}
}

// A typed save of a merged Load writes each file's own disable_session_intent,
// never the merged value: a local false must not delete the team's opt-out
// from the project file, and a local true must not be copied into it.
func TestSave_MergedLoadKeepsEachFilesOwnValue(t *testing.T) {
	tests := []struct {
		name        string
		project     string
		local       string
		wantProject string // the project file's raw value, "" for absent
	}{
		{name: "local on keeps team off", project: `{"enabled":true,"disable_session_intent":true}`, local: `{"disable_session_intent":false}`, wantProject: "true"},
		{name: "local off stays out of the project file", project: `{"enabled":true}`, local: `{"disable_session_intent":true}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := sessionIntentRepo(t, tt.project, tt.local)
			t.Chdir(root)
			paths.ClearWorktreeRootCache()
			t.Cleanup(paths.ClearWorktreeRootCache)
			t.Setenv(userdirs.EnvConfigDir, t.TempDir())
			ctx := WithWorktreeRoot(context.Background(), root)
			s, err := Load(ctx)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			if err := Save(ctx, s); err != nil {
				t.Fatalf("Save: %v", err)
			}

			data, err := os.ReadFile(filepath.Join(root, EntireSettingsFile))
			if err != nil {
				t.Fatal(err)
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			if got := string(raw[UserPreferenceDisableSessionIntent]); got != tt.wantProject {
				t.Errorf("project disable_session_intent = %q, want %q: %s", got, tt.wantProject, data)
			}
		})
	}
}

// A folder rule that covers only another worktree of this clone may turn
// recording off here, but its disable_session_intent: false must not turn
// intent on here over the person's opt-out.
func TestLoad_SiblingFolderRuleDoesNotTurnIntentOn(t *testing.T) {
	base, root := newFolderRepo(t)
	testutil.WriteFile(t, root, "f.txt", "x")
	testutil.GitAdd(t, root, "f.txt")
	testutil.GitCommit(t, root, "init")
	sibling := filepath.Join(base, "elsewhere", "sib")
	testutil.RunGit(t, root, "worktree", "add", "-b", "side", sibling)
	usersettings.ClearCommonDirCache()
	writeUserSettings(t, `{"preferences":{"disable_session_intent":true},"repos":{`+
		jsonString(filepath.Join(base, "elsewhere")+"/")+`:{"enabled":false,"disable_session_intent":false},`+
		jsonString(root+"/")+`:{"enabled":true}}}`)

	s := loadAt(t, root)

	if s.IsSessionIntentEnabled() {
		t.Error("a folder rule for a sibling worktree turned intent on here")
	}
}

// A folder rule that turns intent off in one worktree turns it off in every
// worktree of the clone, as an enabled:false rule does, but carries nothing
// else here: a sibling rule can only turn things off.
func TestLoad_SiblingFolderRuleTurnsIntentOff(t *testing.T) {
	base, root := newFolderRepo(t)
	testutil.WriteFile(t, root, "f.txt", "x")
	testutil.GitAdd(t, root, "f.txt")
	testutil.GitCommit(t, root, "init")
	sibling := filepath.Join(base, "elsewhere", "sib")
	testutil.RunGit(t, root, "worktree", "add", "-b", "side", sibling)
	usersettings.ClearCommonDirCache()
	testutil.WriteFile(t, root, EntireSettingsFile, `{"enabled":false}`)
	writeUserSettings(t, `{"repos":{`+jsonString(filepath.Join(base, "elsewhere")+"/")+
		`:{"enabled":true,"disable_session_intent":true}}}`)

	s := loadAt(t, root)

	if s.IsSessionIntentEnabled() {
		t.Error("a folder rule's opt-out did not reach another worktree of the clone")
	}
	if s.Enabled {
		t.Error("a folder rule for a sibling worktree turned Entire on here")
	}
}

// The settings decoder reads disable_session_intent in any case, so every
// writer keeps a case-variant opt-out as the file stores it.
func TestSave_KeepsCaseVariantOptOut(t *testing.T) {
	tests := []struct {
		name    string
		project string
		local   string
		save    func(context.Context, *EntireSettings) error
		load    func(context.Context) (*EntireSettings, error)
	}{
		{
			name:    "merged save to the project file",
			project: `{"enabled":true,"DISABLE_SESSION_INTENT":true}`,
			save:    Save,
			load:    Load,
		},
		{
			name:    "merged save to the local file",
			project: `{"enabled":true}`,
			local:   `{"Disable_Session_Intent":true}`,
			save:    SaveLocal,
			load:    Load,
		},
		{
			name:    "option save to the local file",
			project: `{"enabled":true}`,
			local:   `{"Disable_Session_Intent":true}`,
			save: func(ctx context.Context, s *EntireSettings) error {
				return SaveOptionsToFile(ctx, s, EntireSettingsLocalFile)
			},
			load: func(ctx context.Context) (*EntireSettings, error) {
				path, err := entiredir.PathTo(ctx, EntireSettingsLocalFile)
				if err != nil {
					return nil, err
				}
				return LoadFromFile(path)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := sessionIntentRepo(t, tt.project, tt.local)
			t.Chdir(root)
			paths.ClearWorktreeRootCache()
			t.Cleanup(paths.ClearWorktreeRootCache)
			t.Setenv(userdirs.EnvConfigDir, t.TempDir())
			ctx := WithWorktreeRoot(context.Background(), root)
			if IsSessionIntentEnabled(ctx) {
				t.Fatal("premise: the case-variant opt-out turns intent off")
			}
			s, err := tt.load(ctx)
			if err != nil {
				t.Fatalf("load: %v", err)
			}

			if err := tt.save(ctx, s); err != nil {
				t.Fatalf("save: %v", err)
			}

			if IsSessionIntentEnabled(ctx) {
				t.Error("the save dropped the case-variant opt-out")
			}
		})
	}
}

// Turning intent on or off for a repository never edits a folder rule, even
// one whose path is this worktree: it also covers every repository below it.
func TestSetRepoSessionIntentDisabled_LeavesFolderRules(t *testing.T) {
	_, root := newFolderRepo(t)
	folder := jsonString(root + "/")
	writeUserSettings(t, `{"repos":{`+folder+`:{"disable_session_intent":true}}}`)

	keys, err := SetRepoSessionIntentDisabled(context.Background(), root, false)
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(keys, root+"/") {
		t.Errorf("wrote the folder rule: %v", keys)
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Repos map[string]map[string]any `json:"repos"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if got := file.Repos[root+"/"]["disable_session_intent"]; got != true {
		t.Errorf("folder rule disable_session_intent = %v, want true", got)
	}
}

// When git cannot read the origin, the opt-out is refused rather than keyed
// by this clone's path, which would leave other clones sharing.
func TestSetRepoSessionIntentDisabled_RefusesUnreadableOrigin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script in place of git")
	}
	root := sessionIntentRepo(t, `{"enabled":true}`, "")
	testutil.RunGit(t, root, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	// Only the origin lookup fails, as a transient git error would; every
	// other git command still runs.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = remote ] && [ \"$2\" = get-url ]; then exit 1; fi\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	t.Cleanup(ClearOriginKeyCache)
	ClearOriginKeyCache()

	_, err = SetRepoSessionIntentDisabled(context.Background(), root, true)

	if err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("err = %v, want an origin read error", err)
	}
	if _, statErr := os.Stat(filepath.Join(configDir, usersettings.FileName)); !os.IsNotExist(statErr) {
		t.Errorf("user settings file written: %v", statErr)
	}
}

// The decoder reads disable_session_intent in any case, so a block can hold
// it in two spellings. Each layer reads it the same way: any spelling holding
// true turns intent off, whatever the key order.
func TestLoad_ConflictingSpellingsTurnIntentOffInEveryLayer(t *testing.T) {
	const (
		trueFirst = `"disable_session_intent":true,"Disable_Session_Intent":false`
		trueLast  = `"DISABLE_SESSION_INTENT":false,"disable_session_intent":true`
	)
	tests := []struct {
		name  string
		write func(t *testing.T, root, keys string)
	}{
		{name: "project file", write: func(t *testing.T, root, keys string) {
			testutil.WriteFile(t, root, EntireSettingsFile, `{"enabled":true,`+keys+`}`)
		}},
		{name: "local file", write: func(t *testing.T, root, keys string) {
			testutil.WriteFile(t, root, EntireSettingsLocalFile, `{`+keys+`}`)
		}},
		{name: "preferences", write: func(t *testing.T, _, keys string) {
			writeUserSettings(t, `{"preferences":{`+keys+`}}`)
		}},
		{name: "repos entry", write: func(t *testing.T, _, keys string) {
			writeUserSettings(t, `{"repos":{"gh/acme/widgets":{`+keys+`}}}`)
		}},
	}
	for _, tt := range tests {
		for _, keys := range []string{trueFirst, trueLast} {
			t.Run(tt.name+" "+keys, func(t *testing.T) {
				_, root := newFolderRepo(t)
				tt.write(t, root, keys)

				if loadAt(t, root).IsSessionIntentEnabled() {
					t.Error("intent on although one spelling turns it off")
				}
			})
		}
	}
}

// A save rewrites the keys in its own order, so the team's opt-out must not
// depend on which spelling comes last.
func TestSave_KeepsProjectOptOutWithConflictingSpellings(t *testing.T) {
	_, root := newFolderRepo(t)
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	testutil.WriteFile(t, root, EntireSettingsFile, `{"enabled":true,"DISABLE_SESSION_INTENT":false,"disable_session_intent":true}`)
	if loadAt(t, root).IsSessionIntentEnabled() {
		t.Fatal("premise: the team's opt-out turns intent off")
	}
	s, err := Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if err := Save(context.Background(), s); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if loadAt(t, root).IsSessionIntentEnabled() {
		data, _ := os.ReadFile(filepath.Join(root, EntireSettingsFile)) //nolint:errcheck // diagnostic only
		t.Errorf("save turned the team's opt-out off: %s", data)
	}
}
