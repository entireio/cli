package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// newFolderRepo is base/outer/inner/repo with origin gh/acme/widgets, under
// global enable; it returns base and the repository root.
func newFolderRepo(t *testing.T) (base, root string) {
	t.Helper()
	base = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(base); err == nil {
		base = resolved
	}
	root = filepath.Join(base, "outer", "inner", "repo")
	require.NoError(t, os.MkdirAll(root, 0o755))
	testutil.InitRepo(t, root)
	testutil.RunGit(t, root, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	t.Cleanup(ClearOriginKeyCache)
	return base, root
}

func loadAt(t *testing.T, root string) *EntireSettings {
	t.Helper()
	s, err := loadMergedSettings(t.Context(),
		filepath.Join(root, EntireSettingsFile), "", filepath.Join(root, EntireSettingsLocalFile))
	require.NoError(t, err)
	return s
}

// The precedence the settings merge applies to `enabled`, which is what every
// hook gate reads: local file → this repository's repos entries → closest
// folder rule → committed enabled:false → org rule → global enable.
func TestRecordingPrecedence(t *testing.T) {
	for name, tc := range map[string]struct {
		user      string // the user settings file; OUTER/INNER expand to folder keys
		committed string
		local     string
		want      bool
		reason    string
	}{
		"global enable records":                {user: `{"global_enable": true}`, want: true},
		"folder off":                           {user: `{"global_enable": true, "repos": {OUTER: {"enabled": false}}}`, reason: "turned off by"},
		"closest folder wins (inner on)":       {user: `{"global_enable": true, "repos": {OUTER: {"enabled": false}, INNER: {"enabled": true}}}`, want: true},
		"closest folder wins (inner off)":      {user: `{"global_enable": true, "repos": {OUTER: {"enabled": true}, INNER: {"enabled": false}}}`, reason: "inner"},
		"repo entry beats folder":              {user: `{"global_enable": true, "repos": {INNER: {"enabled": false}, "gh/acme/widgets": {"enabled": true}}}`, want: true},
		"repo entry off beats folder on":       {user: `{"global_enable": true, "repos": {INNER: {"enabled": true}, "gh/acme/widgets": {"enabled": false}}}`, reason: "github.com/acme/widgets"},
		"local beats folder":                   {user: `{"global_enable": true, "repos": {OUTER: {"enabled": false}}}`, local: `{"enabled": true}`, want: true},
		"folder on beats committed off":        {user: `{"global_enable": true, "repos": {OUTER: {"enabled": true}}}`, committed: `{"enabled": false}`, want: true},
		"committed off beats global":           {user: `{"global_enable": true}`, committed: `{"enabled": false}`},
		"org rule records its org":             {user: `{"global_enable": true, "record_orgs": ["gh/acme"]}`, want: true},
		"org rule leaves other orgs out":       {user: `{"global_enable": true, "record_orgs": ["github.com/other"]}`, reason: "not in your organizations (github.com/other)"},
		"repo entry beats org rule":            {user: `{"global_enable": true, "record_orgs": ["gh/other"], "repos": {"gh/acme/widgets": {"enabled": true}}}`, want: true},
		"org rule beats committed on":          {user: `{"global_enable": true, "record_orgs": ["gh/other"]}`, committed: `{"enabled": true}`, reason: "not in your organizations"},
		"folder on beats org rule":             {user: `{"global_enable": true, "record_orgs": ["gh/other"], "repos": {OUTER: {"enabled": true}}}`, want: true},
		"invalid org rule records nothing new": {user: `{"global_enable": true, "record_orgs": ["nope"]}`, reason: "invalid"},
		"org rule needs global enable":         {user: `{"record_orgs": ["gh/other"], "repos": {"gh/acme/widgets": {"enabled": true}}}`, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			user := tc.user
			user = strings.ReplaceAll(user, "OUTER", jsonString(filepath.Join(base, "outer")+"/"))
			user = strings.ReplaceAll(user, "INNER", jsonString(filepath.Join(base, "outer", "inner")+"/"))
			writeUserSettings(t, user)
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
			if tc.committed != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, EntireSettingsFile), []byte(tc.committed), 0o644))
			}
			if tc.local != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, EntireSettingsLocalFile), []byte(tc.local), 0o644))
			}
			s := loadAt(t, root)
			assert.Equal(t, tc.want, s.Enabled)
			if tc.reason != "" {
				assert.Contains(t, s.NotRecordedReason(), tc.reason)
			} else {
				assert.Empty(t, s.NotRecordedReason())
			}
		})
	}
}

// A folder rule is not a repository entry: it never takes part in the
// origin-vs-path conflict warning, and `entire disable` inside a covered
// repository writes the repository's own entry, not the folder's.
func TestFolderRule_IsNotARepoEntry(t *testing.T) {
	base, root := newFolderRepo(t)
	folder := filepath.Join(base, "outer") + "/"
	writeUserSettings(t, `{"repos": {"gh/acme/widgets": {"enabled": true}, `+jsonString(folder)+`: {"enabled": false}}}`)
	_, _, ok := RepoEnabledConflict(t.Context(), root)
	assert.False(t, ok, "folder keys are not exact-path keys")

	written, err := SetRepoEnabled(t.Context(), root, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"gh/acme/widgets"}, written)
}

// A path to the repository itself written with a trailing slash was an
// exact-path entry before folder rules existed. It keeps that rank, so an
// origin entry turning the repository on does not override it after upgrade.
func TestFolderKeyNamingThisRepo_KeepsExactPathRank(t *testing.T) {
	_, root := newFolderRepo(t)
	writeUserSettings(t, `{"repos": {"gh/acme/widgets": {"enabled": true}, `+jsonString(root+"/")+`: {"enabled": false}}}`)
	assert.False(t, loadAt(t, root).Enabled)

	// Enable and disable write that entry too, so each takes effect.
	written, err := SetRepoEnabled(t.Context(), root, true)
	require.NoError(t, err)
	assert.Contains(t, written, root+"/")
	assert.True(t, loadAt(t, root).Enabled)
	_, err = SetRepoEnabled(t.Context(), root, false)
	require.NoError(t, err)
	assert.False(t, loadAt(t, root).Enabled)
}

func TestLoadRecordingRule(t *testing.T) {
	base, _ := newFolderRepo(t)
	folder := filepath.Join(base, "outer") + "/"
	writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/acme"], "repos": {"gh/x/y": {"enabled": false}, "gh/x/z": {"enabled": true}, `+jsonString(folder)+`: {"enabled": false}}}`)
	assert.Equal(t, RecordingRule{GlobalEnable: true, Orgs: []string{"gh/acme"}, TurnedOff: []string{folder, "gh/x/y"}},
		LoadRecordingRule(t.Context()))

	require.Error(t, SetRecordOrgs(t.Context(), []string{"nope"}))
	require.NoError(t, SetRecordOrgs(t.Context(), nil))
	assert.Empty(t, LoadRecordingRule(t.Context()).Orgs)
}

// The org rule matches any remote, not only origin: a fork cloned from the
// developer's account with the org's repository as upstream is recorded.
func TestOrgRule_MatchesAnyRemote(t *testing.T) {
	_, root := newFolderRepo(t)
	testutil.RunGit(t, root, "remote", "set-url", "origin", "https://github.com/me/widgets.git")
	writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/acme"]}`)
	assert.False(t, loadAt(t, root).Enabled, "origin alone is not in the org")

	testutil.RunGit(t, root, "remote", "add", "upstream", "git@github.com:acme/widgets.git")
	ClearOriginKeyCache()
	s := loadAt(t, root)
	assert.True(t, s.Enabled, "upstream is in the org")
	assert.Empty(t, s.NotRecordedReason())
}

// The reverse fork shape: origin in the org, upstream the developer's own.
// Either remote in the org admits the repository.
func TestOrgRule_OriginInOrgWithPersonalUpstream(t *testing.T) {
	_, root := newFolderRepo(t)
	testutil.RunGit(t, root, "remote", "add", "upstream", "https://github.com/me/widgets.git")
	writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/acme"]}`)
	s := loadAt(t, root)
	assert.True(t, s.Enabled, "origin is in the org")
	assert.Empty(t, s.NotRecordedReason())
}

// `entire disable` in a fork the org rule admitted through upstream turns
// that clone off: the origin key it writes beats the org rule.
func TestOrgRule_DisableInForkAdmittedThroughUpstream(t *testing.T) {
	_, root := newFolderRepo(t)
	testutil.RunGit(t, root, "remote", "set-url", "origin", "https://github.com/me/widgets.git")
	testutil.RunGit(t, root, "remote", "add", "upstream", "git@github.com:acme/widgets.git")
	writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/acme"]}`)
	require.True(t, loadAt(t, root).Enabled)

	keys, err := SetRepoEnabled(t.Context(), root, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"gh/me/widgets"}, keys)
	ClearOriginKeyCache()
	assert.False(t, loadAt(t, root).Enabled, "disable turns the fork clone off")
}

// A repository the org rule leaves out is still unclaimed: committed keys
// that act on the developer's behalf, telemetry among them (command telemetry
// is sent even while recording is off), stay withheld. A committed
// checkpoint_remote is not among them: its ownership gate decides it.
func TestOrgRule_ExcludedRepoWithholdsCommittedTelemetry(t *testing.T) {
	_, root := newFolderRepo(t)
	writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/other"]}`)
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, EntireSettingsFile),
		[]byte(`{"telemetry": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "x/y"}}}`), 0o644))
	s := loadAt(t, root)
	assert.False(t, s.Enabled)
	assert.Nil(t, s.Telemetry, "committed telemetry must not opt this developer in")
	assert.Contains(t, s.StrategyOptions, "checkpoint_remote")
}

// A remote git recognizes only through config.worktree (with
// extensions.worktreeConfig) still admits the repository to the org rule.
func TestOrgRule_MatchesWorktreeConfigRemote(t *testing.T) {
	_, root := newFolderRepo(t)
	testutil.RunGit(t, root, "remote", "set-url", "origin", "https://github.com/me/widgets.git")
	testutil.RunGit(t, root, "config", "extensions.worktreeConfig", "true")
	testutil.RunGit(t, root, "config", "--worktree", "remote.upstream.url", "https://github.com/acme/widgets.git")
	writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/acme"]}`)
	s := loadAt(t, root)
	assert.True(t, s.Enabled, "upstream in config.worktree is in the org")
	assert.Empty(t, s.NotRecordedReason())
}

// A remote defined only in global config (or a global include), which
// `git remote get-url` does not see, still admits the repository.
func TestOrgRule_MatchesGlobalConfigRemote(t *testing.T) {
	_, root := newFolderRepo(t)
	testutil.RunGit(t, root, "remote", "set-url", "origin", "https://github.com/me/widgets.git")
	global := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(global, []byte("[remote \"upstream\"]\n\turl = https://github.com/acme/widgets.git\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	s := loadAt(t, root)
	assert.True(t, s.Enabled, "upstream in global config is in the org")
	assert.Empty(t, s.NotRecordedReason())
}

// Remote URLs are resolved by git itself: insteadOf for every URL,
// pushInsteadOf only where git applies it (not to an explicit pushurl).
func TestOrgRule_AppliesURLRewrites(t *testing.T) {
	for name, tc := range map[string]struct {
		config [][2]string
		want   bool
	}{
		"insteadOf": {config: [][2]string{
			{"url.https://github.com/.insteadOf", "gh:"},
			{"remote.upstream.url", "gh:acme/widgets.git"},
		}, want: true},
		"pushInsteadOf": {config: [][2]string{
			{"url.https://github.com/acme/.pushInsteadOf", "https://example.com/mirror/"},
			{"remote.upstream.url", "https://example.com/mirror/widgets.git"},
		}, want: true},
		"explicit pushurl is not push-rewritten": {config: [][2]string{
			{"url.https://github.com/acme/.pushInsteadOf", "https://github.com/me/"},
			{"remote.upstream.url", "https://github.com/me/widgets.git"},
			{"remote.upstream.pushurl", "https://github.com/me/widgets-push.git"},
			{"remote.origin.pushurl", "https://github.com/me/widgets.git"},
		}},
		"remote with no url": {config: [][2]string{{"remote.bare.fetch", "+refs/heads/*:refs/remotes/bare/*"}}},
		"spaced url subsection": {config: [][2]string{
			{"url.x zz:.pushInsteadOf", "y"},
			{"remote.upstream.url", "zz:.pushinsteadof y/acme/widgets.git"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			testutil.RunGit(t, root, "remote", "set-url", "origin", "https://github.com/me/widgets.git")
			for _, kv := range tc.config {
				testutil.RunGit(t, root, "config", kv[0], kv[1])
			}
			writeUserSettings(t, `{"global_enable": true, "record_orgs": ["github.com/acme"]}`)
			assert.Equal(t, tc.want, loadAt(t, root).Enabled)
		})
	}
}

// A trailing-slash key naming a sibling worktree of this clone is a path
// key, as it was before folder rules: it applies here, ranked as a path.
func TestFolderKeyNamingSiblingWorktree_IsAPathKey(t *testing.T) {
	base, root := newFolderRepo(t)
	testutil.WriteFile(t, root, "f.txt", "x")
	testutil.GitAdd(t, root, "f.txt")
	testutil.GitCommit(t, root, "init")
	sibling := filepath.Join(base, "sibling")
	testutil.RunGit(t, root, "worktree", "add", "-b", "side", sibling)
	usersettings.ClearCommonDirCache()
	writeUserSettings(t, `{"repos": {"gh/acme/widgets": {"enabled": true}, `+jsonString(sibling+"/")+`: {"enabled": false}}}`)
	assert.False(t, loadAt(t, root).Enabled, "the sibling path key outranks the origin entry")

	// The same holds when the key is the main checkout and this worktree lies
	// under it: the key names a worktree of this clone, so it ranks as a path
	// above the origin entry rather than as a folder rule below it.
	nested := filepath.Join(root, ".worktrees", "x")
	testutil.RunGit(t, root, "worktree", "add", "-b", "nested", nested)
	ClearOriginKeyCache()
	writeUserSettings(t, `{"repos": {"gh/acme/widgets": {"enabled": true}, `+jsonString(root+"/")+`: {"enabled": false}}}`)
	assert.False(t, loadAt(t, nested).Enabled, "the main checkout's path key outranks the origin entry")
}

// ParseRecordOrgs is the one check for --org, the prompt and the file.
func TestParseRecordOrgs(t *testing.T) {
	t.Parallel()
	got, err := ParseRecordOrgs([]string{"github.com/acme", "gh/acme", "https://gitlab.example.com/team"})
	require.NoError(t, err)
	assert.Equal(t, []string{"gh/acme", "gitlab.example.com/team"}, got)
	for _, orgs := range [][]string{nil, {}, {""}, {" "}, {"gh/acme", ""}, {"nope"},
		{"github.com/entireio/cli"}, {"gh/entireio/cli"}, {"entireio/cli"}, {"https://github.com/entireio/cli"}} {
		_, err := ParseRecordOrgs(orgs)
		require.Error(t, err, "%q", orgs)
	}
	_, err = ParseRecordOrgs(nil)
	assert.ErrorIs(t, err, ErrNoOrgs)
}

func TestDisplayKey(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]string{
		"gh/entireio":             "github.com/entireio",
		"gh/acme/app":             "github.com/acme/app",
		"gitlab.example.com/team": "gitlab.example.com/team",
		"et/proj/repo":            "et/proj/repo",
		"~/scratch/":              "~/scratch/",
	} {
		assert.Equal(t, want, DisplayKey(key), key)
	}
}
