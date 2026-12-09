package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// `entire configure` in a repository on only through global enable writes the
// option it was given and nothing else: an `enabled` key would claim the
// repository, dropping "(global enable)" and applying committed keys the
// developer never opted into.
func TestConfigure_GlobalOnlyRepoDoesNotClaim(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".entire", "settings.json"),
		[]byte(`{"telemetry": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}}}`), 0o644))

	out, err := runRepoCmd(t, "configure", "--local", "--skip-push-sessions")
	require.NoError(t, err, out)

	local := readJSONFile(t, filepath.Join(repo, ".entire", "settings.local.json"))
	assert.NotContains(t, local, "enabled")
	assert.Equal(t, map[string]any{"push_sessions": false}, local["strategy_options"])

	s, err := settings.Load(t.Context())
	require.NoError(t, err)
	assert.True(t, s.EnabledOnlyByGlobal())
	assert.Contains(t, s.CommittedKeysIgnoredForGlobalEnable(), "telemetry")
	assert.Contains(t, s.CommittedKeysIgnoredForGlobalEnable(), "strategy_options.checkpoint_remote")

	var status bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &status, false, false))
	assert.Contains(t, status.String(), "(global enable)")
}

// An existing `enabled` key is written back unchanged.
func TestConfigure_KeepsExistingEnabledKey(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".entire"), 0o755))
	localPath := filepath.Join(repo, ".entire", "settings.local.json")
	require.NoError(t, os.WriteFile(localPath, []byte(`{"enabled": true}`), 0o644))

	out, err := runRepoCmd(t, "configure", "--local", "--skip-push-sessions")
	require.NoError(t, err, out)

	assert.Equal(t, true, readJSONFile(t, localPath)["enabled"])
}
