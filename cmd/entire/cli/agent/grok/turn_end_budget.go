package grok

import (
	"bytes"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	transcriptlib "github.com/entireio/cli/transcript"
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

// LateTurnEnd implements agent.LateTranscriptEnder: Grok 1 appends a turn's
// final answer, then turn_completed, after its Stop hooks. A Grok 2 transcript
// has no such line, so it reports false.
func (*GrokAgent) LateTurnEnd(transcript []byte, from int64) (int64, bool) {
	if from < 0 || from > int64(len(transcript)) {
		return 0, false
	}
	end := from
	for line := range bytes.Lines(transcript[from:]) {
		end += int64(len(line))
		if update, _, ok := transcriptlib.ParseGrokUpdate(line); ok && update.Kind == transcriptlib.GrokTurnCompleted {
			return end, true
		}
	}
	return 0, false
}
