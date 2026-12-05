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
