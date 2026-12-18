package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/stretchr/testify/require"
)

// A write of another setting to a user settings block keeps that block's
// overlap_check off: decoding the block keeps only the last of a repeated
// key, which alone would turn a false the reader honors into a true.
//
// newFolderRepo sets the user config directory with t.Setenv, so these
// subtests cannot run in parallel.
func TestUserSettingsWrite_KeepsRepeatedOverlapCheckOff(t *testing.T) {
	tests := map[string]struct {
		user  string
		write func(t *testing.T, root string) error
	}{
		"repos entry": {
			user: `{"repos":{"gh/acme/widgets":{"overlap_check":false,"overlap_check":true}}}`,
			write: func(t *testing.T, root string) error {
				t.Helper()
				_, err := SetRepoSessionIntentDisabled(t.Context(), root, false)
				return err
			},
		},
		"preferences": {
			user: `{"preferences":{"overlap_check":false,"overlap_check":true}}`,
			write: func(t *testing.T, _ string) error {
				t.Helper()
				path, written, err := SetUserPreference(t.Context(), UserPreferenceDisableSessionIntent, false, true)
				require.Equal(t, filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName), path)
				require.True(t, written)
				return err
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			writeUserSettings(t, tt.user)
			require.False(t, loadAt(t, root).OverlapCheckChosen(), "off before the write")

			require.NoError(t, tt.write(t, root))

			s := loadAt(t, root)
			require.False(t, s.OverlapCheckChosen(), "on after an unrelated write (by %q)", s.OverlapCheckBy())
		})
	}
}

// A user settings file that repeats a top-level block, or a `repos` key, is
// not rewritten: every occurrence but the last would be dropped, and with it
// an off the reader honors.
func TestUserSettingsWrite_RefusesRepeatedBlocks(t *testing.T) {
	tests := map[string]string{
		"preferences block": `{"preferences":{"overlap_check":false},"preferences":{"overlap_check":true}}`,
		"repos block":       `{"repos":{"gh/acme/widgets":{"overlap_check":false}},"repos":{"gh/acme/widgets":{"overlap_check":true}}}`,
		"repos key":         `{"repos":{"gh/acme/widgets":{"overlap_check":false},"gh/acme/widgets":{"overlap_check":true}}}`,
	}
	for name, user := range tests {
		t.Run(name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			writeUserSettings(t, user)
			path := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)

			_, err := SetRepoSessionIntentDisabled(t.Context(), root, false)
			require.ErrorContains(t, err, "appears more than once")
			if !strings.HasPrefix(name, "repos key") {
				gotPath, _, err := SetUserPreference(t.Context(), UserPreferenceDisableSessionIntent, false, true)
				require.ErrorContains(t, err, "appears more than once")
				require.Equal(t, path, gotPath, "the error names the file")
			}

			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, user, string(data), "the file is left as written")
		})
	}
}

// overlap_check_max_sessions is raised only by the person's own user
// settings; the repository's files may only lower it. An unset, zero,
// negative or too large value is clamped rather than refused.
func TestLoad_OverlapCheckMaxSessions(t *testing.T) {
	tests := []struct {
		name    string
		user    string
		project string
		local   string
		want    int
	}{
		{name: "unset", want: DefaultOverlapCheckMaxSessions},
		{name: "project lowers the default", project: `{"enabled":true,"overlap_check_max_sessions":5}`, want: 5},
		{name: "project cannot raise it", project: `{"enabled":true,"overlap_check_max_sessions":30}`, want: DefaultOverlapCheckMaxSessions},
		{name: "local lowers the default", local: `{"overlap_check_max_sessions":7}`, want: 7},
		{name: "local cannot raise it", local: `{"overlap_check_max_sessions":30}`, want: DefaultOverlapCheckMaxSessions},
		{name: "lowest repository file wins", project: `{"enabled":true,"overlap_check_max_sessions":5}`, local: `{"overlap_check_max_sessions":7}`, want: 5},
		{name: "preferences", user: `{"preferences":{"overlap_check_max_sessions":20}}`, want: 20},
		{name: "repos entry over preferences", user: `{"preferences":{"overlap_check_max_sessions":20},"repos":{"gh/acme/widgets":{"overlap_check_max_sessions":3}}}`, want: 3},
		{name: "project lowers the user's count", user: `{"preferences":{"overlap_check_max_sessions":20}}`, project: `{"enabled":true,"overlap_check_max_sessions":5}`, want: 5},
		{name: "project cannot raise the user's count", user: `{"preferences":{"overlap_check_max_sessions":4}}`, project: `{"enabled":true,"overlap_check_max_sessions":30}`, want: 4},
		{name: "zero", project: `{"enabled":true,"overlap_check_max_sessions":0}`, want: DefaultOverlapCheckMaxSessions},
		{name: "negative", project: `{"enabled":true,"overlap_check_max_sessions":-4}`, want: DefaultOverlapCheckMaxSessions},
		{name: "too large", user: `{"preferences":{"overlap_check":true,"overlap_check_max_sessions":500}}`, want: MaxOverlapCheckMaxSessions},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, root := newFolderRepo(t)
			if tt.user != "" {
				writeUserSettings(t, tt.user)
			}
			if tt.project != "" {
				testutil.WriteFile(t, root, EntireSettingsFile, tt.project)
			}
			if tt.local != "" {
				testutil.WriteFile(t, root, EntireSettingsLocalFile, tt.local)
			}

			s := loadAt(t, root)

			require.Equal(t, tt.want, s.OverlapCheckMaxSessionsValue())
		})
	}
	t.Run("a value out of range keeps the check on", func(t *testing.T) {
		_, root := newFolderRepo(t)
		writeUserSettings(t, `{"preferences":{"overlap_check":true,"overlap_check_max_sessions":500}}`)
		require.True(t, loadAt(t, root).OverlapCheckChosen())
	})
}
