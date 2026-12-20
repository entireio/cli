package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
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
	assert.NotContains(t, s.CommittedKeysIgnoredForGlobalEnable(), "strategy_options.checkpoint_remote",
		"the committed checkpoint_remote is decided by its ownership gate, not withheld")

	var status bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &status, false, false))
	assert.Contains(t, status.String(), "(global enable)")
}

// Every option writer `configure` reaches leaves `enabled` absent in a
// repository on only through global enable, in both target files.
func TestConfigure_OptionWritersDoNotClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		file string
	}{
		"summarize provider":  {args: []string{"--local", "--summarize-provider", "claude-code"}, file: "settings.local.json"},
		"summarize timeout":   {args: []string{"--local", "--summarize-timeout-seconds", "30"}, file: "settings.local.json"},
		"telemetry project":   {args: []string{"--project", "--telemetry=false"}, file: "settings.json"},
		"telemetry local":     {args: []string{"--local", "--telemetry=false"}, file: "settings.local.json"},
		"checkpoint backend":  {args: []string{"--project", "--checkpoint-backend", "refs"}, file: "settings.json"},
		"push option project": {args: []string{"--project", "--skip-push-sessions"}, file: "settings.json"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := newGlobalOnlyRepo(t, true)
			prev := isSummaryCLIAvailable
			isSummaryCLIAvailable = func(types.AgentName) bool { return true }
			t.Cleanup(func() { isSummaryCLIAvailable = prev })
			out, err := runRepoCmd(t, append([]string{"configure"}, tc.args...)...)
			require.NoError(t, err, out)
			got := readJSONFile(t, filepath.Join(repo, ".entire", tc.file))
			assert.NotContains(t, got, "enabled")
			assert.NotEmpty(t, got)
		})
	}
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
