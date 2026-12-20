package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// A repository a broad rule decides (global enable, or the org rule or a
// folder rule leaving it out) and the developer never claimed keeps Entire's
// operational log in the per-user cache, not in its working tree; `entire
// doctor logs` reads it from there. A repository the developer enabled keeps
// .entire/logs.
func TestNewLogger_UnclaimedRepoLogsOutsideTheWorktree(t *testing.T) {
	cases := map[string]struct {
		userSettings func(repo string) string // "" keeps newGlobalOnlyRepo's file
		localEnabled bool
		badCommitted bool // a malformed .entire/settings.json makes the full load fail
		inCache      bool
	}{
		"global only":     {inCache: true},
		"org excluded":    {userSettings: func(string) string { return `{"global_enable": true, "record_orgs": ["gh/other"]}` }, inCache: true},
		"folder excluded": {userSettings: folderOffSettings, inCache: true},
		"enabled locally, committed settings unreadable": {
			userSettings: func(string) string { return `{"global_enable": true, "record_orgs": ["gh/other"]}` },
			badCommitted: true, localEnabled: true,
		},
		"org excluded, committed settings unreadable": {
			userSettings: func(string) string { return `{"global_enable": true, "record_orgs": ["gh/other"]}` },
			badCommitted: true, inCache: true,
		},
		// What `entire disable` writes in a repository on only through
		// global enable: the repository's own entry turns it off.
		"exact entry off": {userSettings: func(string) string {
			return `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": false}}}`
		}, inCache: true},
		"exact entry off, committed settings unreadable": {
			userSettings: func(string) string {
				return `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": false}}}`
			},
			badCommitted: true, inCache: true,
		},
		"exact entry off, enabled locally": {
			userSettings: func(string) string {
				return `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": false}}}`
			},
			localEnabled: true,
		},
		"enabled locally": {localEnabled: true},
		"exact entry":     {userSettings: func(string) string { return `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": true}}}` }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newGlobalOnlyRepo(t, true)
			testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
			if tc.userSettings != nil {
				path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
				require.NoError(t, os.WriteFile(path, []byte(tc.userSettings(repo)), 0o600))
			}
			cache := t.TempDir()
			t.Setenv(userdirs.EnvCacheHome, cache)
			t.Chdir(repo)
			if tc.badCommitted {
				require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"), []byte(`{not json`), 0o600))
			}
			if tc.localEnabled { // the developer enabled this worktree themselves
				require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.local.json"), []byte(`{"enabled": true}`), 0o600))
			}
			paths.ClearWorktreeRootCache()
			ctx := context.Background()

			l, err := newLogger(ctx)
			require.NoError(t, err)
			logging.Error(logging.WithLogger(ctx, l), "hello")
			require.NoError(t, l.Close())

			worktree, err := paths.WorktreeRoot(ctx)
			require.NoError(t, err)
			inTree := filepath.Join(worktree, logging.LogsDir, logging.LogFileName)
			root, name, display, err := openLogForRead(ctx, worktree)
			require.NoError(t, err)
			_, statErr := root.Stat(name)
			require.NoError(t, statErr, "the reader finds the file the logger wrote")
			if tc.inCache {
				if tc.badCommitted {
					assert.NoDirExists(t, filepath.Join(worktree, logging.LogsDir), "no log directory in the working tree")
				} else {
					assert.NoDirExists(t, filepath.Join(worktree, ".entire"), "nothing written in the working tree")
				}
				assert.True(t, filepath.IsAbs(display))
				assert.FileExists(t, display)
				realCache, evalErr := filepath.EvalSymlinks(cache)
				require.NoError(t, evalErr)
				realDisplay, evalErr := filepath.EvalSymlinks(display)
				require.NoError(t, evalErr)
				rel, relErr := filepath.Rel(realCache, realDisplay)
				require.NoError(t, relErr)
				assert.NotContains(t, rel, "..", "the log is under the cache directory")
			} else {
				assert.FileExists(t, inTree)
				assert.Equal(t, inTree, display)
			}
		})
	}
}

// folderOffSettings is global enable with a folder rule turning off the
// folder holding repo.
func folderOffSettings(repo string) string {
	return fmt.Sprintf(`{"global_enable": true, "repos": {%q: {"enabled": false}}}`, filepath.ToSlash(filepath.Dir(repo))+"/")
}

// A committed `"enabled": true` in a repository the developer never claimed
// changes only the label: the status line reads as normally enabled, but the
// safety guards still treat the repository as on only through global enable.
// Anyone who can push may write that file.
func TestCommittedEnabled_LabelOnlyGuardsStay(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	t.Setenv(userdirs.EnvCacheHome, t.TempDir())
	t.Chdir(repo)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"), []byte(`{"enabled": true}`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".githooks"), 0o750))
	testutil.RunGit(t, repo, "config", "core.hooksPath", ".githooks")
	paths.ClearWorktreeRootCache()
	ctx := context.Background()

	s, err := LoadEntireSettings(ctx)
	require.NoError(t, err)
	require.True(t, s.Enabled)
	assert.False(t, s.EnabledOnlyByGlobal())
	line := formatSettingsStatusShort(ctx, s, statusStyles{width: 60})
	assert.NotContains(t, line, "global enable", "status label reads as normally enabled: %q", line)

	assert.True(t, globalOnlyWithSharedHooksDir(ctx), "tracked hooksPath is still skipped")
	worktree, err := paths.WorktreeRoot(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, unclaimedLogDir(ctx, worktree), "log stays in the user cache")
}
