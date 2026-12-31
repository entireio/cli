package checkpoint

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

// A hook killed between writing the checkpoint and saving the session's state
// writes the same usage again.
func TestAddLateUsage_RepeatAddsNothing(t *testing.T) {
	t.Parallel()
	metadata := Metadata{TokenUsage: &types.TokenUsage{InputTokens: 5}, SessionTokenUsage: &types.TokenUsage{InputTokens: 5}}
	req := SessionLateUsage{Usage: &types.TokenUsage{InputTokens: 3}, SessionTotal: &types.TokenUsage{InputTokens: 8}}
	for range 2 {
		AddLateUsage(&metadata, req)
		require.Equal(t, 8, metadata.TokenUsage.InputTokens)
		require.Equal(t, 8, metadata.SessionTokenUsage.InputTokens)
	}
}
