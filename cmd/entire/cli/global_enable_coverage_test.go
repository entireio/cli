package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// markAgentsPresent creates the repository directories Cursor and Factory AI
// Droid detect themselves by.
func markAgentsPresent(t *testing.T, repo string) {
	t.Helper()
	for _, dir := range []string{".cursor", ".factory"} {
		require.NoError(t, os.MkdirAll(filepath.Join(repo, dir), 0o755))
	}
}

// Agents without user-level hooks that are detected in a repository on only
// through global enable are named, sorted, in status text and JSON.
func TestStatus_NamesAgentsGlobalEnableDoesNotCover(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	isolateAgentUserHomes(t)
	markAgentsPresent(t, repo)

	var text bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &text, false, false))
	assert.Contains(t, text.String(), "Not recorded by global enable here: cursor, factoryai-droid")
	assert.Contains(t, text.String(), "'entire enable --agent cursor'")

	var out bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &out, false, true))
	var got statusJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, []string{string(agent.AgentNameCursor), string(agent.AgentNameFactoryAIDroid)}, got.UncoveredAgents)
}

// An agent with project hooks here is recorded, so it is not named.
func TestStatus_UncoveredAgentsSkipsProjectHooks(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	isolateAgentUserHomes(t)
	markAgentsPresent(t, repo)
	ag, err := agent.Get(agent.AgentNameCursor)
	require.NoError(t, err)
	_, err = setupAgentHooks(t.Context(), ag, false)
	require.NoError(t, err)

	assert.Equal(t, []string{string(agent.AgentNameFactoryAIDroid)}, uncoveredDetectedAgents(t.Context()))
}

// A repository the developer enabled has the agents they chose: no notice.
func TestStatus_NoUncoveredAgentsWithoutGlobalOnly(t *testing.T) {
	repo := newGlobalOnlyRepo(t, false)
	isolateAgentUserHomes(t)
	markAgentsPresent(t, repo)
	writeSettings(t, `{"enabled": true}`)

	var out bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &out, false, true))
	var got statusJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Empty(t, got.UncoveredAgents)
}

// `entire enable --global` names what it covers and what it does not here.
func TestGlobalEnableCoverage_NamesCoveredAndDetected(t *testing.T) {
	repo := newGlobalOnlyRepo(t, true)
	isolateAgentUserHomes(t)
	markAgentsPresent(t, repo)

	var out bytes.Buffer
	writeGlobalEnableCoverage(t.Context(), &out)
	assert.Contains(t, out.String(), "Global enable records Claude Code, Codex")
	assert.Contains(t, out.String(), "Not recorded by global enable here: cursor, factoryai-droid")
}

func TestUncoveredDetectedAgents_NoneOutsideARepo(t *testing.T) {
	t.Chdir(t.TempDir())
	assert.Nil(t, uncoveredDetectedAgents(t.Context()))
}

// `entire enable --global --checkpoint-backend` sets the user's default
// backend; a later run without the flag leaves it as written.
func TestEnableGlobal_CheckpointBackendPreference(t *testing.T) {
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	entireDir, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "-y", "--checkpoint-backend", "branch")
	require.NoError(t, err, out)
	assert.Contains(t, out, "git-branch (preferences.checkpoints")
	assert.Equal(t, "git-branch", settings.UserCheckpointBackend(t.Context()))

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"enable", "--global", "-y"})
	require.NoError(t, root.Execute(), buf.String())
	assert.Contains(t, buf.String(), "git-branch (your existing preference)")
	assert.Equal(t, "git-branch", settings.UserCheckpointBackend(t.Context()))
	assert.Contains(t, readUserSettingsFile(t, entireDir), `"git-branch"`)
}

// Without the flag and without a preference nothing is written: each
// repository decides for itself.
func TestEnableGlobal_NoCheckpointBackendWritesNothing(t *testing.T) {
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	entireDir, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "-y")
	require.NoError(t, err, out)
	assert.Contains(t, out, "keep the legacy entire/checkpoints/v1 branch if they already have it")
	assert.NotContains(t, readUserSettingsFile(t, entireDir), "checkpoints")
}

func TestEnableGlobal_RejectsAnInvalidCheckpointBackend(t *testing.T) {
	entireDir, _, _, out, err := runGlobalCmd(t, true, "", "enable", "--global", "-y", "--checkpoint-backend", "s3")
	require.Error(t, err, out)
	assert.NoFileExists(t, filepath.Join(entireDir, "settings.json"))
}

// status names the backend in effect and where it came from.
func TestStatus_ShowsCheckpointBackendAndSource(t *testing.T) {
	newGlobalOnlyRepo(t, true)
	isolateAgentUserHomes(t)
	t.Setenv(settings.EnvCheckpointsPrimary, "")
	settings.ClearCheckpointBackendCache()
	t.Cleanup(settings.ClearCheckpointBackendCache)

	var text bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &text, false, false))
	assert.Contains(t, text.String(), "Checkpoint backend · git-refs (no legacy branch found")

	var out bytes.Buffer
	require.NoError(t, runStatus(t.Context(), &out, false, true))
	var got statusJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, "git-refs", got.CheckpointBackend)
	assert.Equal(t, string(settings.CheckpointsSourceAutoUndecided), got.CheckpointBackendSource)
}
