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
