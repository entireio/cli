package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// These tests point the user config directory somewhere temporary with
// t.Setenv (newUserTierRepo), so none of them call t.Parallel.

func TestPersonalStore_AbsentIsNil(t *testing.T) {
	newUserTierRepo(t)
	ps, err := LoadPersonalStore(t.Context())
	require.NoError(t, err)
	assert.Nil(t, ps)
}

func TestPersonalStore_SaveLoadClearKeepsOtherBlocks(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"global_enable": true, "preferences": {"telemetry": true}, "user_redaction": {"all": {}}}`)

	want := PersonalStore{Provider: PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: "01HXREPO"}
	err := SavePersonalStore(t.Context(), want)
	require.NoError(t, err)

	got, err := LoadPersonalStore(t.Context())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, want, *got)

	blocks := readUserBlocks(t)
	for _, key := range []string{"global_enable", "preferences", "user_redaction", PersonalStoreKey} {
		assert.Contains(t, blocks, key)
	}

	err = ClearPersonalStore(t.Context())
	require.NoError(t, err)
	blocks = readUserBlocks(t)
	assert.NotContains(t, blocks, PersonalStoreKey)
	assert.Contains(t, blocks, "preferences")

	err = ClearPersonalStore(t.Context())
	require.ErrorIs(t, err, ErrNoPersonalStore)
}

func TestPersonalStore_RejectsBadBlocks(t *testing.T) {
	for name, block := range map[string]string{
		"other provider":  `{"provider": "github", "repo": "acme/widgets", "repo_id": "01H"}`,
		"no provider":     `{"repo": "acme/widgets", "repo_id": "01H"}`,
		"bare repo name":  `{"provider": "entire", "repo": "widgets", "repo_id": "01H"}`,
		"forge prefix":    `{"provider": "entire", "repo": "et/acme/widgets", "repo_id": "01H"}`,
		"no repo id":      `{"provider": "entire", "repo": "acme/widgets"}`,
		"unknown field":   `{"provider": "entire", "repo": "acme/widgets", "repo_id": "01H", "url": "x"}`,
		"not an object":   `"acme/widgets"`,
		"short project":   `{"provider": "entire", "repo": "ab/widgets", "repo_id": "01H"}`,
		"double dot repo": `{"provider": "entire", "repo": "acme/wid..gets", "repo_id": "01H"}`,
		"lone dot repo":   `{"provider": "entire", "repo": "acme/.", "repo_id": "01H"}`,
		"trailing dot":    `{"provider": "entire", "repo": "acme/widgets.", "repo_id": "01H"}`,
	} {
		t.Run(name, func(t *testing.T) {
			newUserTierRepo(t)
			writeUserSettings(t, `{"personal_store": `+block+`}`)
			ps, err := LoadPersonalStore(t.Context())
			require.Error(t, err)
			assert.Nil(t, ps)
		})
	}
}

// Every repository name the server accepts can be the personal store,
// including one starting with a dot, as native refs allow.
func TestPersonalStore_AcceptsServerRepoNames(t *testing.T) {
	for _, repo := range []string{"my-project/.sessions", "acme/x", "acme/_x", "acme/a.b-c_d"} {
		t.Run(repo, func(t *testing.T) {
			newUserTierRepo(t)
			ps := PersonalStore{Provider: PersonalStoreProviderEntire, Repo: repo, RepoID: "01HXREPO"}
			require.NoError(t, SavePersonalStore(t.Context(), ps))
			got, err := LoadPersonalStore(t.Context())
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, repo, got.Repo)
		})
	}
}

func TestPersonalStore_SaveRejectsInvalid(t *testing.T) {
	newUserTierRepo(t)
	err := SavePersonalStore(t.Context(), PersonalStore{Provider: "gitlab", Repo: "acme/widgets", RepoID: "01H"})
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
	assert.True(t, os.IsNotExist(statErr), "an invalid block must write nothing")
}

// The block sits beside `preferences`, which v0.13.7 decodes strictly: it must
// keep loading in full, because the key is top level and not a preference.
func TestPreferencesUnaffectedByPersonalStore(t *testing.T) {
	_, project, local := newUserTierRepo(t)
	writeUserSettings(t, `{
		"preferences": {"telemetry": true, "log_level": "debug"},
		"personal_store": {"provider": "entire", "repo": "my-sessions/checkpoints", "repo_id": "01HXREPO"}
	}`)

	s, err := loadMergedSettings(t.Context(), project, "", local)
	require.NoError(t, err)
	require.NotNil(t, s.Telemetry)
	assert.True(t, *s.Telemetry)
	assert.Equal(t, "debug", s.LogLevel)
	assert.Empty(t, s.UserLayerRejections())
}

func readUserBlocks(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName))
	require.NoError(t, err)
	var blocks map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &blocks))
	return blocks
}
