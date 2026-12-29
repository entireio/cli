package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/factoryaidroid"
	"github.com/entireio/cli/cmd/entire/cli/agent/grok"
)

// Grok's parent session already counts its subagents' tokens, so crediting them
// again would double them. Droid's does not.
func TestWorkerTurnTokenUsage_NotCreditedWhenParentCountsIt(t *testing.T) {
	t.Parallel()
	usage := &agent.TokenUsage{InputTokens: 5, OutputTokens: 1}
	event := &agent.Event{SessionID: "child", TokenUsage: usage}
	assert.Nil(t, workerTurnTokenUsage(t.Context(), &grok.GrokAgent{}, event, nil, nil))
	assert.Equal(t, usage, workerTurnTokenUsage(t.Context(), &factoryaidroid.FactoryAIDroidAgent{}, event, nil, nil))
}
