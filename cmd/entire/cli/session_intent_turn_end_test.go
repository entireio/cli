package cli

import (
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/stretchr/testify/require"
)

// Turn end reads an uncaught session intent only from Claude Code's
// transcript, whose reader is checked against what its tool hook records.
// Another agent's echo the hook missed stays unrecorded.
func TestOnlyClaudeCodeReadsTurnSessionIntent(t *testing.T) {
	t.Parallel()
	var readers []types.AgentName
	for _, name := range agent.List() {
		ag, err := agent.Get(name)
		require.NoError(t, err)
		if _, ok := agent.AsTurnSessionIntentReader(ag); ok {
			readers = append(readers, name)
		}
	}
	require.Equal(t, []types.AgentName{agent.AgentNameClaudeCode}, readers)
}
