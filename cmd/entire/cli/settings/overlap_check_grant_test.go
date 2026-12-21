package settings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// Only two settings may turn the overlap check on: `preferences`, and the
// `repos` entry keyed by the identity of origin's first fetch URL, which is
// the repository whose session intents the check fetches. Every other `repos`
// entry that matches this checkout may only turn it off.
//
// newFolderRepo sets the user config directory with t.Setenv, so these
// subtests cannot run in parallel.
func TestLoad_OverlapCheckOnlyThePrimaryOriginKeyGrants(t *testing.T) {
	const trusted = `"gh/acme/trusted"`
	tests := []struct {
		name string
		// setup changes the repository newFolderRepo made, whose origin is
		// https://github.com/acme/widgets.git, and returns values for the
		// placeholders in user: KEY for one path key.
		setup func(t *testing.T, base, root string) string
		// user: ROOT expands to this worktree's path, OUTER to a folder rule
		// covering it, KEY to what setup returned.
		user string
		want bool
		by   string // substring of OverlapCheckBy; "" wants it empty
	}{
		{name: "primary origin key on", user: `{"repos":{"gh/acme/widgets":{"overlap_check":true}}}`, want: true, by: `repos["gh/acme/widgets"]`},
		{name: "primary origin key in another case on", user: `{"repos":{"GH/Acme/Widgets":{"overlap_check":true}}}`, want: true, by: `repos["GH/Acme/Widgets"]`},
		{name: "preferences on", user: `{"preferences":{"overlap_check":true}}`, want: true, by: "preferences"},
		{
			name: "fork: push URL key on is ignored", setup: forkOrigin,
			user: `{"repos":{` + trusted + `:{"overlap_check":true}}}`,
		},
		{
			name: "fork: push URL key off beats primary on", setup: forkOrigin,
			user: `{"repos":{` + trusted + `:{"overlap_check":false},"gh/other/project":{"overlap_check":true}}}`,
			by:   `repos["gh/acme/trusted"]`,
		},
		{
			name: "fork: push URL key off beats preferences on", setup: forkOrigin,
			user: `{"preferences":{"overlap_check":true},"repos":{` + trusted + `:{"overlap_check":false}}}`,
			by:   `repos["gh/acme/trusted"]`,
		},
		{
			name: "fork: primary key on", setup: forkOrigin,
			user: `{"repos":{"gh/other/project":{"overlap_check":true}}}`, want: true, by: `repos["gh/other/project"]`,
		},
		{
			name: "second fetch URL key on is ignored",
			setup: func(t *testing.T, _, root string) string {
				t.Helper()
				testutil.RunGit(t, root, "remote", "set-url", "--add", "origin", "https://github.com/acme/trusted.git")
				return ""
			},
			user: `{"repos":{` + trusted + `:{"overlap_check":true}}}`,
		},
		{
			name: "first fetch URL not recognised: push URL key on is ignored",
			setup: func(t *testing.T, base, root string) string {
				t.Helper()
				testutil.RunGit(t, root, "remote", "set-url", "origin", filepath.Join(base, "mirror.git"))
				testutil.RunGit(t, root, "remote", "set-url", "--push", "origin", "https://github.com/acme/widgets.git")
				return ""
			},
			user: `{"repos":{"gh/acme/widgets":{"overlap_check":true}}}`,
		},
		{name: "exact path key on is ignored", user: `{"repos":{ROOT:{"overlap_check":true}}}`},
		{name: "exact path key with a slash on is ignored", user: `{"repos":{ROOTSLASH:{"overlap_check":true}}}`},
		{name: "folder rule on is ignored", user: `{"repos":{OUTER:{"overlap_check":true}}}`},
		{name: "exact path key off beats primary on", user: `{"repos":{"gh/acme/widgets":{"overlap_check":true},ROOT:{"overlap_check":false}}}`, by: "repos["},
		{name: "folder rule off beats preferences on", user: `{"preferences":{"overlap_check":true},"repos":{OUTER:{"overlap_check":false}}}`, by: "repos["},
		{
			name: "stale sibling worktree path key on is ignored", setup: staleSiblingWorktree,
			user: `{"repos":{KEY:{"overlap_check":true}}}`,
		},
		{
			name: "stale sibling worktree path key off beats primary on", setup: staleSiblingWorktree,
			user: `{"repos":{"gh/acme/widgets":{"overlap_check":true},KEY:{"overlap_check":false}}}`, by: "repos[",
		},
		{
			name: "folder key through a symlink to this worktree on is ignored",
			setup: func(t *testing.T, _, root string) string {
				t.Helper()
				if runtime.GOOS == "windows" {
					t.Skip("symlinks need privileges on Windows")
				}
				if err := os.Symlink(".", filepath.Join(root, "trusted")); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(root, "trusted") + "/"
			},
			user: `{"repos":{KEY:{"overlap_check":true}}}`,
		},
		{
			name: "subdirectory path key on is ignored",
			setup: func(t *testing.T, _, root string) string {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(root, "sub")
			},
			user: `{"repos":{KEY:{"overlap_check":true}}}`,
		},
		{
			name: "subdirectory path key off beats primary on",
			setup: func(t *testing.T, _, root string) string {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(root, "sub")
			},
			user: `{"repos":{"gh/acme/widgets":{"overlap_check":true},KEY:{"overlap_check":false}}}`, by: "repos[",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			var key string
			if tt.setup != nil {
				key = tt.setup(t, base, root)
			}
			ClearOriginKeyCache()
			user := strings.NewReplacer(
				"ROOTSLASH", jsonString(root+"/"),
				"ROOT", jsonString(root),
				"OUTER", jsonString(filepath.Join(base, "outer")+"/"),
				"KEY", jsonString(key),
			).Replace(tt.user)
			writeUserSettings(t, user)

			s := loadAt(t, root)

			if got := s.OverlapCheckChosen(); got != tt.want {
				t.Fatalf("OverlapCheckChosen() = %v, want %v (by %q)", got, tt.want, s.OverlapCheckBy())
			}
			by := s.OverlapCheckBy()
			if tt.by == "" && by != "" {
				t.Errorf("OverlapCheckBy() = %q, want empty", by)
			}
			if !strings.Contains(by, tt.by) {
				t.Errorf("OverlapCheckBy() = %q, want it to contain %q", by, tt.by)
			}
		})
	}
}

// forkOrigin makes origin fetch from one repository and push to another.
func forkOrigin(t *testing.T, _, root string) string {
	t.Helper()
	testutil.RunGit(t, root, "remote", "set-url", "origin", "https://github.com/other/project.git")
	testutil.RunGit(t, root, "remote", "set-url", "--push", "origin", "https://github.com/acme/trusted.git")
	return ""
}

// staleSiblingWorktree adds a worktree to this clone and deletes its
// directory without pruning it, so git still lists it, and returns its path
// as a trailing-slash key.
func staleSiblingWorktree(t *testing.T, base, root string) string {
	t.Helper()
	testutil.WriteFile(t, root, "f.txt", "x")
	testutil.GitAdd(t, root, "f.txt")
	testutil.GitCommit(t, root, "init")
	wt := filepath.Join(base, "stale")
	testutil.RunGit(t, root, "worktree", "add", "-b", "side", wt)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	usersettings.ClearCommonDirCache()
	return wt + "/"
}

// SetRepoOverlapCheck writes true only under the primary origin key, and
// removes a false stored under any other key that names this repository,
// which could never be overwritten with true and would keep the check off.
func TestSetRepoOverlapCheck_OnWritesOnlyThePrimaryKey(t *testing.T) {
	_, root := newFolderRepo(t)
	forkOrigin(t, "", root)
	ClearOriginKeyCache()
	writeUserSettings(t, `{"repos":{"gh/acme/trusted":{"overlap_check":false},`+jsonString(root)+`:{"log_level":"debug"}}}`)

	keys, err := SetRepoOverlapCheck(context.Background(), root, true)
	if err != nil {
		t.Fatal(err)
	}

	if len(keys) != 1 || keys[0] != "gh/other/project" {
		t.Errorf("keys = %v, want [gh/other/project]", keys)
	}
	repos := userRepos(t)
	if got := repos["gh/other/project"]["overlap_check"]; got != true {
		t.Errorf("primary overlap_check = %v, want true", got)
	}
	if entry, ok := repos["gh/acme/trusted"]; ok {
		t.Errorf("push key entry = %v, want its only key, the off, removed with it", entry)
	}
	if _, ok := repos[root]["overlap_check"]; ok {
		t.Errorf("path entry written: %v", repos[root])
	}
	if got := repos[root]["log_level"]; got != "debug" {
		t.Errorf("path entry log_level = %v, want it kept", got)
	}
	if !loadAt(t, root).OverlapCheckChosen() {
		t.Error("overlap check off after turning it on")
	}
}

// With no origin Entire recognises there is no key that may turn the check
// on, so nothing is written.
func TestSetRepoOverlapCheck_OnNeedsARecognisedOrigin(t *testing.T) {
	tests := map[string]func(t *testing.T, base, root string){
		"no origin": func(t *testing.T, _, root string) {
			t.Helper()
			testutil.RunGit(t, root, "remote", "remove", "origin")
		},
		"origin not recognised": func(t *testing.T, base, root string) {
			t.Helper()
			testutil.RunGit(t, root, "remote", "set-url", "origin", filepath.Join(base, "mirror.git"))
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			setup(t, base, root)
			ClearOriginKeyCache()

			_, err := SetRepoOverlapCheck(context.Background(), root, true)

			if err == nil || !strings.Contains(err.Error(), "--overlap-check needs an origin remote Entire recognises; use --global to turn it on in every repository") {
				t.Fatalf("err = %v, want the origin error", err)
			}
			if _, statErr := os.Stat(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)); !os.IsNotExist(statErr) {
				t.Errorf("user settings written (stat: %v)", statErr)
			}
		})
	}
}

// Turning it off still writes every key that names this repository, so the
// off sticks whichever key would otherwise apply.
func TestSetRepoOverlapCheck_OffWritesEveryMatchingKey(t *testing.T) {
	_, root := newFolderRepo(t)
	forkOrigin(t, "", root)
	ClearOriginKeyCache()
	writeUserSettings(t, `{"repos":{"gh/acme/trusted":{"overlap_check":true},`+jsonString(root)+`:{"log_level":"debug"}}}`)

	keys, err := SetRepoOverlapCheck(context.Background(), root, false)
	if err != nil {
		t.Fatal(err)
	}

	repos := userRepos(t)
	for _, key := range []string{"gh/other/project", "gh/acme/trusted", root} {
		if got := repos[key]["overlap_check"]; got != false {
			t.Errorf("repos[%s].overlap_check = %v, want false (keys written %v)", key, got, keys)
		}
	}
}

// A JSON object may repeat a key, and decoding it into a map keeps only the
// last occurrence. Any occurrence holding false must still turn the check off.
func TestLoad_OverlapCheckRepeatedKeyFalseWins(t *testing.T) {
	const turnedOn = `{"preferences":{"overlap_check":true}}`
	layers := map[string]struct{ user, project, local string }{
		"preferences":  {user: `{"preferences":{KEYS}}`},
		"repos entry":  {user: `{"repos":{"gh/acme/widgets":{KEYS}}}`},
		"project file": {user: turnedOn, project: `{"enabled":true,KEYS}`},
		"local file":   {user: turnedOn, local: `{KEYS}`},
	}
	repeats := []string{
		`"overlap_check":false,"overlap_check":true`,
		`"overlap_check":false,"overlap_check":null`,
		`"overlap_check":true,"overlap_check":false,"overlap_check":true`,
	}
	for name, layer := range layers {
		for _, keys := range repeats {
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

				if s := loadAt(t, root); s.OverlapCheckChosen() {
					t.Errorf("overlap check on although one occurrence turns it off (by %q)", s.OverlapCheckBy())
				}
			})
		}
	}
}

// A repeated block or `repos` entry in the user settings file hides all but
// its last occurrence from the decoder, so the check stays off rather than
// trusting whichever one came last.
func TestLoad_OverlapCheckRepeatedUserBlockMeansOff(t *testing.T) {
	tests := map[string]string{
		"preferences": `{"preferences":{"overlap_check":false},"preferences":{"overlap_check":true}}`,
		"repos":       `{"repos":{"gh/acme/widgets":{"overlap_check":false}},"repos":{"gh/acme/widgets":{"overlap_check":true}}}`,
		"repos entry": `{"repos":{"gh/acme/widgets":{"overlap_check":false},"gh/acme/widgets":{"overlap_check":true}}}`,
	}
	for name, user := range tests {
		t.Run(name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			writeUserSettings(t, user)

			s := loadAt(t, root)

			if s.OverlapCheckChosen() {
				t.Fatalf("overlap check on (by %q)", s.OverlapCheckBy())
			}
			if by := s.OverlapCheckBy(); !strings.Contains(by, "appears more than once") {
				t.Errorf("OverlapCheckBy() = %q, want it to name the repeated key", by)
			}
		})
	}
}

// A typed save keeps a repeated key's false, so the check stays off after it.
//
// Not parallel: Save resolves its target from the working directory.
func TestSave_KeepsRepeatedProjectOverlapCheckFalse(t *testing.T) {
	for _, keys := range []string{
		`"overlap_check":false,"overlap_check":true`,
		`"overlap_check":false,"overlap_check":null`,
	} {
		t.Run(keys, func(t *testing.T) {
			_, root := newFolderRepo(t)
			chdirRepo(t, root)
			writeUserSettings(t, `{"preferences":{"overlap_check":true}}`)
			testutil.WriteFile(t, root, EntireSettingsFile, `{"enabled":true,`+keys+`}`)
			s, err := Load(context.Background())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			if err := Save(context.Background(), s); err != nil {
				t.Fatalf("Save: %v", err)
			}

			if loadAt(t, root).OverlapCheckChosen() {
				data, _ := os.ReadFile(filepath.Join(root, EntireSettingsFile)) //nolint:errcheck // diagnostic only
				t.Errorf("save dropped the project's false: %s", data)
			}
		})
	}
}

// A save that cannot read the file it replaces must not write it: it would
// drop the file-owned keys stored there, such as the project's overlap check
// or session intent off.
//
// Not parallel: Save resolves its target from the working directory.
func TestSave_UnreadableTargetIsNotRewritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod cannot make a file unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads files whatever their mode")
	}
	tests := []struct {
		name    string
		project string
		user    string
		off     func(*EntireSettings) bool
	}{
		{
			name: "overlap check off", project: `{"enabled":true,"overlap_check":false}`, user: `{"preferences":{"overlap_check":true}}`,
			off: func(s *EntireSettings) bool { return !s.OverlapCheckChosen() },
		},
		{
			name: "session intent off", project: `{"enabled":true,"disable_session_intent":true}`, user: `{}`,
			off: func(s *EntireSettings) bool { return !s.IsSessionIntentEnabled() },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			chdirRepo(t, root)
			writeUserSettings(t, tt.user)
			testutil.WriteFile(t, root, EntireSettingsFile, tt.project)
			s, err := Load(context.Background())
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			path := filepath.Join(root, EntireSettingsFile)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o644) }) //nolint:errcheck // best effort for TempDir cleanup

			err = Save(context.Background(), s)

			if err == nil {
				t.Error("Save succeeded over a file it could not read")
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tt.project {
				t.Errorf("file rewritten: %s", data)
			}
			if !tt.off(loadAt(t, root)) {
				t.Error("the stored off no longer applies")
			}
		})
	}
}

func chdirRepo(t *testing.T, root string) {
	t.Helper()
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
}

// userRepos returns the user settings file's `repos` block.
func userRepos(t *testing.T) map[string]map[string]any {
	t.Helper()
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
	return file.Repos
}
