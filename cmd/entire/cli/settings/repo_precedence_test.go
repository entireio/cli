package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// newRepoPrecedenceClone builds a clone with origin gh/acme/widgets under a
// fake HOME (so `~` keys resolve into it) plus a linked worktree, and points
// the user config directory at a temp dir. It returns HOME, the main worktree
// and the linked worktree.
//
// t.Setenv makes these tests process-global, so none of them call t.Parallel.
func newRepoPrecedenceClone(t *testing.T) (home, main, linked string) {
	t.Helper()
	home = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	t.Setenv("HOME", home)
	main = filepath.Join(home, "src", "widgets")
	require.NoError(t, os.MkdirAll(main, 0o755))
	testutil.InitRepo(t, main)
	testutil.RunGit(t, main, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	testutil.WriteFile(t, main, "f.txt", "x")
	testutil.GitAdd(t, main, "f.txt")
	testutil.GitCommit(t, main, "init")
	linked = filepath.Join(home, "src", "widgets-linked")
	testutil.RunGit(t, main, "worktree", "add", "-b", "linked-work", linked)
	for _, tree := range []string{main, linked} {
		require.NoError(t, os.MkdirAll(filepath.Join(tree, ".entire"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tree, EntireSettingsFile), []byte(`{"enabled":true}`), 0o644))
	}
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	t.Cleanup(ClearOriginKeyCache)
	return home, main, linked
}

// Matching `repos` entries apply origin first, then sibling-worktree paths,
// then this worktree's exact path, then settings.local.json; within a group in
// sorted key order. Key order in the file and path spelling never matter.
func TestRepoPreferences_Precedence(t *testing.T) {
	cases := []struct {
		name  string
		repos func(home, main, linked string) string
		local string
		want  string
	}{
		{
			name: "exact path beats origin",
			repos: func(_, _, linked string) string {
				return `{` + jsonString(linked) + `:{"review_fix_agent":"path"},"gh/acme/widgets":{"review_fix_agent":"origin"}}`
			},
			want: "path",
		},
		{
			name: "tilde path beats origin, though ~ sorts after gh/",
			repos: func(_, _, _ string) string {
				return `{"gh/acme/widgets":{"review_fix_agent":"origin"},"~/src/widgets-linked":{"review_fix_agent":"tilde"}}`
			},
			want: "tilde",
		},
		{
			name: "sibling worktree path beats origin",
			repos: func(_, main, _ string) string {
				return `{"gh/acme/widgets":{"review_fix_agent":"origin"},` + jsonString(main) + `:{"review_fix_agent":"sibling"}}`
			},
			want: "sibling",
		},
		{
			name: "exact path beats sibling worktree path",
			repos: func(_, main, linked string) string {
				return `{` + jsonString(linked) + `:{"review_fix_agent":"exact"},` + jsonString(main) + `:{"review_fix_agent":"sibling"}}`
			},
			want: "exact",
		},
		{
			name: "origin keys apply in sorted order",
			repos: func(_, _, _ string) string {
				return `{"gh/acme/widgets":{"review_fix_agent":"lower"},"GH/acme/widgets":{"review_fix_agent":"upper"}}`
			},
			want: "lower",
		},
		{
			name: "fields merge across groups",
			repos: func(_, _, linked string) string {
				return `{"gh/acme/widgets":{"review_fix_agent":"origin","log_level":"debug"},` + jsonString(linked) + `:{"log_level":"warn"}}`
			},
			want: "origin",
		},
		{
			name: "local settings file beats every repos entry",
			repos: func(_, _, linked string) string {
				return `{` + jsonString(linked) + `:{"review_fix_agent":"path"}}`
			},
			local: `{"review_fix_agent":"local"}`,
			want:  "local",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, main, linked := newRepoPrecedenceClone(t)
			writeUserSettings(t, `{"repos":`+tc.repos(home, main, linked)+`}`)
			localPath := filepath.Join(linked, EntireSettingsLocalFile)
			if tc.local != "" {
				require.NoError(t, os.WriteFile(localPath, []byte(tc.local), 0o644))
			}
			s, err := loadMergedSettings(t.Context(), filepath.Join(linked, EntireSettingsFile), "", localPath)
			require.NoError(t, err)
			assert.Equal(t, tc.want, s.ReviewFixAgent)
		})
	}
}

func TestRepoEnabledConflict(t *testing.T) {
	cases := []struct {
		name     string
		repos    func(linked string) string
		wantPath bool
	}{
		{
			name: "origin and path disagree",
			repos: func(linked string) string {
				return `{"gh/acme/widgets":{"enabled":true},` + jsonString(linked) + `:{"enabled":false}}`
			},
			wantPath: true,
		},
		{
			name: "origin and path agree",
			repos: func(linked string) string {
				return `{"gh/acme/widgets":{"enabled":false},` + jsonString(linked) + `:{"enabled":false}}`
			},
		},
		{
			name: "path entry does not set enabled",
			repos: func(linked string) string {
				return `{"gh/acme/widgets":{"enabled":true},` + jsonString(linked) + `:{"log_level":"debug"}}`
			},
		},
		{
			name:  "origin only",
			repos: func(string) string { return `{"gh/acme/widgets":{"enabled":false}}` },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, linked := newRepoPrecedenceClone(t)
			writeUserSettings(t, `{"repos":`+tc.repos(linked)+`}`)
			originKey, pathKey, ok := RepoEnabledConflict(t.Context(), linked)
			assert.Equal(t, tc.wantPath, ok)
			if tc.wantPath {
				assert.Equal(t, "gh/acme/widgets", originKey)
				assert.Equal(t, linked, pathKey)
			}
		})
	}
}
