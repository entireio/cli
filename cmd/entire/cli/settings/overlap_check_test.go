package settings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// The overlap check hands other people's session intents to the agent, so it
// is off unless the person's own user settings turn it on. The repository's
// files may turn it off, never on, and a project false wins over everything.
//
// newFolderRepo sets the user config directory with t.Setenv, so these
// subtests cannot run in parallel.
func TestLoad_OverlapCheckPrecedence(t *testing.T) {
	const widgets = `"gh/acme/widgets"`
	tests := []struct {
		name    string
		user    string // OUTER expands to a folder rule covering this worktree
		project string
		local   string
		// gitConfigBroken makes reading the origin fail.
		gitConfigBroken bool
		want            bool
		by              string // substring of OverlapCheckBy; "" wants it empty
	}{
		{name: "off by default"},
		{name: "preferences on", user: `{"preferences":{"overlap_check":true}}`, want: true, by: "preferences in your user settings"},
		{name: "this repo's entry on", user: `{"repos":{` + widgets + `:{"overlap_check":true}}}`, want: true, by: `repos["gh/acme/widgets"]`},
		{name: "another repo's entry on", user: `{"repos":{"gh/other/thing":{"overlap_check":true}}}`},
		{name: "folder rule covering this worktree on", user: `{"repos":{OUTER:{"overlap_check":true}}}`, want: true, by: "repos["},
		{name: "repo entry off beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":{` + widgets + `:{"overlap_check":false}}}`, by: `repos["gh/acme/widgets"]`},
		{name: "repo entry on beats preferences off", user: `{"preferences":{"overlap_check":false},"repos":{` + widgets + `:{"overlap_check":true}}}`, want: true, by: `repos["gh/acme/widgets"]`},
		{name: "project on is ignored", project: `{"enabled":true,"overlap_check":true}`},
		{name: "project off beats preferences on", project: `{"enabled":true,"overlap_check":false}`, user: `{"preferences":{"overlap_check":true}}`, by: EntireSettingsFile},
		{name: "project off beats repo entry on", project: `{"enabled":true,"overlap_check":false}`, user: `{"repos":{` + widgets + `:{"overlap_check":true}}}`, by: EntireSettingsFile},
		{name: "project off beats local off", project: `{"enabled":true,"overlap_check":false}`, local: `{"overlap_check":false}`, user: `{"preferences":{"overlap_check":true}}`, by: EntireSettingsFile},
		{name: "local on is ignored", local: `{"overlap_check":true}`},
		{name: "local on does not beat preferences off", local: `{"overlap_check":true}`, user: `{"preferences":{"overlap_check":false}}`, by: "preferences"},
		{name: "local off beats repo entry on", local: `{"overlap_check":false}`, user: `{"repos":{` + widgets + `:{"overlap_check":true}}}`, by: EntireSettingsLocalFile},
		{name: "local silent keeps preferences on", local: `{"log_level":"debug"}`, user: `{"preferences":{"overlap_check":true}}`, want: true, by: "preferences"},
		// Part of the user tier that may hold this person's false could not
		// be read: the check is off whatever the rest of that tier says.
		{name: "unreadable user file", user: `{"preferences":`, by: "your user settings (" + "XDIR" + "): it could not be read"},
		{name: "rejected preferences holding on", user: `{"preferences":{"overlap_check":true,"no_such_key":1}}`, by: "Entire rejects preferences, which may turn it off"},
		{name: "rejected preferences with a bad value", user: `{"preferences":{"overlap_check":"yes"}}`, by: "Entire rejects preferences, which may turn it off"},
		{name: "rejected preferences beats repo entry on", user: `{"preferences":{"no_such_key":1},"repos":{` + widgets + `:{"overlap_check":true}}}`, by: "Entire rejects preferences, which may turn it off"},
		{name: "rejected preferences not an object beats repo entry on", user: `{"preferences":[],"repos":{` + widgets + `:{"overlap_check":true}}}`, by: "Entire rejects preferences, which may turn it off"},
		{name: "rejected repo entry holding on", user: `{"repos":{` + widgets + `:{"overlap_check":true,"no_such_key":1}}}`, by: `Entire rejects repos["gh/acme/widgets"], which may turn it off`},
		{name: "rejected repo entry beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":{` + widgets + `:{"no_such_key":1}}}`, by: `your user settings (XDIR): Entire rejects repos["gh/acme/widgets"], which may turn it off`},
		{name: "rejected folder rule beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":{OUTER:{"no_such_key":1}}}`, by: `Entire rejects repos["`},
		{name: "repos block not an object", user: `{"repos":[]}`, by: "Entire rejects repos, which may turn it off"},
		{name: "repos block not an object beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":[]}`, by: "Entire rejects repos, which may turn it off"},
		{name: "origin unreadable with a repo entry on", user: `{"repos":{` + widgets + `:{"overlap_check":true}}}`, gitConfigBroken: true, by: `this repository's origin could not be read to match repos["gh/acme/widgets"]`},
		{name: "origin unreadable beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":{` + widgets + `:{"log_level":"debug"}}}`, gitConfigBroken: true, by: `this repository's origin could not be read to match repos["gh/acme/widgets"]`},
		{name: "local off still names itself over an unreadable block", local: `{"overlap_check":false}`, user: `{"preferences":{"overlap_check":true},"repos":[]}`, by: EntireSettingsLocalFile},
		// Nothing that may hold this person's false was lost.
		{name: "origin unreadable with only path entries keeps preferences on", user: `{"preferences":{"overlap_check":true},"repos":{"/nowhere/else":{"log_level":"debug"}}}`, gitConfigBroken: true, want: true, by: "preferences"},
		{name: "rejected entry for another repo keeps preferences on", user: `{"preferences":{"overlap_check":true},"repos":{"gh/other/thing":{"no_such_key":1}}}`, want: true, by: "preferences"},
		{name: "dropped key in preferences keeps it on", user: `{"preferences":{"overlap_check":true,"enabled":false}}`, want: true, by: "preferences"},
		{name: "dropped key in repo entry keeps it on", user: `{"repos":{` + widgets + `:{"overlap_check":true,"checkpoints":{"primary":{"type":"git-refs"}}}}}`, want: true, by: `repos["gh/acme/widgets"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			if tt.project != "" {
				testutil.WriteFile(t, root, EntireSettingsFile, tt.project)
			}
			if tt.local != "" {
				testutil.WriteFile(t, root, EntireSettingsLocalFile, tt.local)
			}
			if tt.gitConfigBroken {
				appendFile(t, filepath.Join(root, ".git", "config"), "[remote \"origin\"\n\turl\n")
			}
			if tt.user != "" {
				writeUserSettings(t, strings.ReplaceAll(tt.user, "OUTER", jsonString(filepath.Join(base, "outer")+"/")))
			}

			s := loadAt(t, root)

			if got := s.OverlapCheckChosen(); got != tt.want {
				t.Fatalf("OverlapCheckChosen() = %v, want %v (by %q)", got, tt.want, s.OverlapCheckBy())
			}
			if got := s.IsOverlapCheckEnabled(); got != tt.want {
				t.Errorf("IsOverlapCheckEnabled() = %v, want %v", got, tt.want)
			}
			by := s.OverlapCheckBy()
			wantBy := strings.ReplaceAll(tt.by, "XDIR", filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
			if tt.by == "" && by != "" {
				t.Errorf("OverlapCheckBy() = %q, want empty", by)
			}
			if !strings.Contains(by, wantBy) {
				t.Errorf("OverlapCheckBy() = %q, want it to contain %q", by, wantBy)
			}
		})
	}
}

// A folder rule that covers only another worktree of this clone can turn the
// check off here, never on: the worktree list comes from the repository's own
// git directory.
func TestLoad_OverlapCheckSiblingFolderRule(t *testing.T) {
	tests := []struct {
		name string
		// SIBLING expands to the sibling-only folder rule, ROOT to a rule
		// naming this worktree.
		user string
		want bool
		by   string // substring of OverlapCheckBy
	}{
		{name: "sibling on is ignored", user: `{"repos":{SIBLING:{"overlap_check":true}}}`},
		{name: "sibling off-rule's on is ignored", user: `{"repos":{SIBLING:{"enabled":false,"overlap_check":true},ROOT:{"enabled":true}}}`},
		{name: "sibling off applies over preferences on", user: `{"preferences":{"overlap_check":true},"repos":{SIBLING:{"overlap_check":false}}}`},
		{name: "sibling silent keeps preferences on", user: `{"preferences":{"overlap_check":true},"repos":{SIBLING:{"log_level":"debug"}}}`, want: true},
		{name: "rejected sibling rule beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":{SIBLING:{"no_such_key":1}}}`, by: `Entire rejects repos["`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			testutil.WriteFile(t, root, "f.txt", "x")
			testutil.GitAdd(t, root, "f.txt")
			testutil.GitCommit(t, root, "init")
			testutil.RunGit(t, root, "worktree", "add", "-b", "side", filepath.Join(base, "elsewhere", "sib"))
			usersettings.ClearCommonDirCache()
			user := strings.ReplaceAll(tt.user, "SIBLING", jsonString(filepath.Join(base, "elsewhere")+"/"))
			writeUserSettings(t, strings.ReplaceAll(user, "ROOT", jsonString(root+"/")))

			s := loadAt(t, root)

			if got := s.OverlapCheckChosen(); got != tt.want {
				t.Errorf("OverlapCheckChosen() = %v, want %v (by %q)", got, tt.want, s.OverlapCheckBy())
			}
			if by := s.OverlapCheckBy(); !strings.Contains(by, tt.by) {
				t.Errorf("OverlapCheckBy() = %q, want it to contain %q", by, tt.by)
			}
		})
	}
}

// The decoder reads overlap_check in any case and keeps the last spelling, so
// each layer reads every spelling itself: one holding false means off there,
// whatever the key order.
func TestLoad_OverlapCheckConflictingSpellingsMeanOff(t *testing.T) {
	const turnedOn = `{"preferences":{"overlap_check":true}}`
	// KEYS expands to both spellings of overlap_check, in each order.
	layers := map[string]struct{ user, project, local string }{
		"preferences":  {user: `{"preferences":{KEYS}}`},
		"repos entry":  {user: `{"repos":{"gh/acme/widgets":{KEYS}}}`},
		"project file": {user: turnedOn, project: `{"enabled":true,KEYS}`},
		"local file":   {user: turnedOn, local: `{KEYS}`},
	}
	orders := []string{
		`"overlap_check":false,"Overlap_Check":true`,
		`"OVERLAP_CHECK":true,"overlap_check":false`,
	}
	for name, layer := range layers {
		for _, keys := range orders {
			t.Run(name+" "+keys, func(t *testing.T) {
				_, root := newFolderRepo(t)
				expand := func(s string) string { return strings.ReplaceAll(s, "KEYS", keys) }
				writeUserSettings(t, expand(layer.user))
				if layer.project != "" {
					testutil.WriteFile(t, root, EntireSettingsFile, expand(layer.project))
				}
				if layer.local != "" {
					testutil.WriteFile(t, root, EntireSettingsLocalFile, expand(layer.local))
				}

				if loadAt(t, root).OverlapCheckChosen() {
					t.Error("overlap check on although one spelling turns it off")
				}
			})
		}
	}
}

// The check needs session intent: a person who turned it on still gets
// nothing while intent is off, and the choice itself stays readable for the
// status line that says why.
func TestIsOverlapCheckEnabled_NeedsSessionIntent(t *testing.T) {
	tests := []struct {
		name    string
		project string
		user    string
		want    bool
	}{
		{name: "intent on", user: `{"preferences":{"overlap_check":true}}`, want: true},
		{name: "intent off by the project", project: `{"enabled":true,"disable_session_intent":true}`, user: `{"preferences":{"overlap_check":true}}`},
		{name: "intent off by the user", user: `{"preferences":{"overlap_check":true,"disable_session_intent":true}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			if tt.project != "" {
				testutil.WriteFile(t, root, EntireSettingsFile, tt.project)
			}
			writeUserSettings(t, tt.user)
			ctx := WithWorktreeRoot(context.Background(), root)

			s, err := Load(ctx)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			if !s.OverlapCheckChosen() {
				t.Errorf("OverlapCheckChosen() = false, want the person's choice kept")
			}
			if got := s.IsOverlapCheckEnabled(); got != tt.want {
				t.Errorf("IsOverlapCheckEnabled() = %v, want %v", got, tt.want)
			}
			if got := IsOverlapCheckEnabled(ctx); got != tt.want {
				t.Errorf("IsOverlapCheckEnabled(ctx) = %v, want %v", got, tt.want)
			}
		})
	}
}

// Writers that save a merged Load to a repository file must write each file's
// own overlap_check: never the person's true from the user settings file, and
// never dropping a false the file already stores.
//
// Not parallel: Save resolves its target from the working directory.
func TestSave_MergedLoadKeepsEachFilesOwnOverlapCheck(t *testing.T) {
	tests := []struct {
		name        string
		project     string
		local       string
		user        string
		save        func(context.Context, *EntireSettings) error
		load        func(context.Context) (*EntireSettings, error)
		wantProject string // raw overlap_check in the project file, "" for absent
		wantLocal   string // raw overlap_check in the local file, "" for absent
	}{
		{name: "user on stays out of the project file", project: `{"enabled":true}`, user: `{"preferences":{"overlap_check":true}}`, save: Save, load: Load},
		{name: "user on stays out of the local file", project: `{"enabled":true}`, local: `{"log_level":"debug"}`, user: `{"preferences":{"overlap_check":true}}`, save: SaveLocal, load: Load},
		{name: "project off survives a merged save", project: `{"enabled":true,"overlap_check":false}`, user: `{"preferences":{"overlap_check":true}}`, save: Save, load: Load, wantProject: "false"},
		{name: "project off is not copied to the local file", project: `{"enabled":true,"overlap_check":false}`, local: `{"log_level":"debug"}`, save: SaveLocal, load: Load, wantProject: "false"},
		{name: "local off survives a merged save", project: `{"enabled":true}`, local: `{"overlap_check":false}`, user: `{"preferences":{"overlap_check":true}}`, save: SaveLocal, load: Load, wantLocal: "false"},
		{name: "local off is not copied to the project file", project: `{"enabled":true}`, local: `{"overlap_check":false}`, save: Save, load: Load, wantLocal: "false"},
		{
			name: "option save keeps project off", project: `{"enabled":true,"overlap_check":false}`, wantProject: "false",
			save: func(ctx context.Context, s *EntireSettings) error {
				return SaveOptionsToFile(ctx, s, EntireSettingsFile)
			},
			load: loadOneFile(EntireSettingsFile),
		},
		{
			name: "option save keeps local off", project: `{"enabled":true}`, local: `{"overlap_check":false}`, wantLocal: "false",
			save: func(ctx context.Context, s *EntireSettings) error {
				return SaveOptionsToFile(ctx, s, EntireSettingsLocalFile)
			},
			load: loadOneFile(EntireSettingsLocalFile),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := sessionIntentRepo(t, tt.project, tt.local)
			t.Chdir(root)
			paths.ClearWorktreeRootCache()
			t.Cleanup(paths.ClearWorktreeRootCache)
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			if tt.user != "" {
				if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(tt.user), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := WithWorktreeRoot(context.Background(), root)
			s, err := tt.load(ctx)
			if err != nil {
				t.Fatalf("load: %v", err)
			}

			if err := tt.save(ctx, s); err != nil {
				t.Fatalf("save: %v", err)
			}

			if got := rawOverlapCheck(t, filepath.Join(root, EntireSettingsFile)); got != tt.wantProject {
				t.Errorf("project overlap_check = %q, want %q", got, tt.wantProject)
			}
			if got := rawOverlapCheck(t, filepath.Join(root, EntireSettingsLocalFile)); got != tt.wantLocal {
				t.Errorf("local overlap_check = %q, want %q", got, tt.wantLocal)
			}
		})
	}
}

// A save rewrites keys in its own order, so a project false held in one of
// two spellings must still turn the check off afterwards.
func TestSave_KeepsProjectOverlapCheckOffWithConflictingSpellings(t *testing.T) {
	_, root := newFolderRepo(t)
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	writeUserSettings(t, `{"preferences":{"overlap_check":true}}`)
	testutil.WriteFile(t, root, EntireSettingsFile, `{"enabled":true,"overlap_check":false,"Overlap_Check":true}`)
	if loadAt(t, root).OverlapCheckChosen() {
		t.Fatal("premise: the project false turns the check off")
	}
	s, err := Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if err := Save(context.Background(), s); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if loadAt(t, root).OverlapCheckChosen() {
		data, _ := os.ReadFile(filepath.Join(root, EntireSettingsFile)) //nolint:errcheck // diagnostic only
		t.Errorf("save turned the project's off into on: %s", data)
	}
}

// SetRepoOverlapCheck writes this repository's own key, for every clone, and
// leaves a folder rule alone even when its path is this worktree.
func TestSetRepoOverlapCheck_WritesRepoKeyNotFolderRule(t *testing.T) {
	_, root := newFolderRepo(t)
	writeUserSettings(t, `{"repos":{`+jsonString(root+"/")+`:{"overlap_check":false}}}`)

	keys, err := SetRepoOverlapCheck(context.Background(), root, true)
	if err != nil {
		t.Fatal(err)
	}

	if len(keys) != 1 || keys[0] != "gh/acme/widgets" {
		t.Errorf("keys = %v, want [gh/acme/widgets]", keys)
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
	if got := file.Repos["gh/acme/widgets"]["overlap_check"]; got != true {
		t.Errorf("repos[gh/acme/widgets].overlap_check = %v, want true", got)
	}
	if got := file.Repos[root+"/"]["overlap_check"]; got != false {
		t.Errorf("folder rule overlap_check = %v, want false kept", got)
	}
}

func loadOneFile(file string) func(context.Context) (*EntireSettings, error) {
	return func(ctx context.Context) (*EntireSettings, error) {
		path, err := entiredir.PathTo(ctx, file)
		if err != nil {
			return nil, err
		}
		return LoadFromFile(path)
	}
}

// rawOverlapCheck returns the file's overlap_check as written, "" when the
// file or key is absent. Any other spelling of the key counts as present.
func rawOverlapCheck(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var found []string
	for k, v := range raw {
		if strings.EqualFold(k, UserPreferenceOverlapCheck) {
			found = append(found, string(v))
		}
	}
	return strings.Join(found, ",")
}
