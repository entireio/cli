package grok

import (
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

var _ agent.TurnEndHookTimeouter = (*GrokAgent)(nil)

// TurnEndHookTimeout implements agent.TurnEndHookTimeouter: the timeout Entire
// writes for the hooks that end a turn.
func (*GrokAgent) TurnEndHookTimeout() time.Duration {
	return turnEndTimeoutSeconds * time.Second
}

// WritesUsageAfterTurnEnd implements agent.LateUsageWriter: Grok appends
// turn_completed, the only record of a turn's usage, after its Stop hooks.
func (*GrokAgent) WritesUsageAfterTurnEnd() bool { return true }
