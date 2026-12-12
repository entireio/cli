package strategy

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/redact"
)

// A Stop may finalize checkpoints made after a rewrite while earlier ones
// still need their original history. A second Stop retries only the latter.
func TestHandleTurnEnd_TranscriptRewrite(t *testing.T) {
	const prompt = `{"type":"user","message":{"role":"user","content":"original request"}}` + "\n"
	const reply = `{"type":"assistant","message":{"role":"assistant","content":"original reply"}}` + "\n"
	const boundary = `{"type":"system","subtype":"compact_boundary"}` + "\n"
	const summary = `{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"summary"}}` + "\n"
	const tail = `{"type":"assistant","message":{"role":"assistant","content":"continued"}}` + "\n"
	original := strings.Repeat(prompt+reply, 5)
	compacted := boundary + summary + tail
	for _, tc := range []struct {
		name, live string
	}{
		{"shorter", compacted},
		{"same length", strings.ReplaceAll(original, "original", "replaced")},
		{"longer", compacted + strings.Repeat(tail, 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, _, _ := strings.Cut(tc.live, "\n")
			saved := [3]string{original, first + "\n", original + reply}
			f := newLocalFinalizeFixture(t, saved)
			ctx := t.Context()
			strat := NewManualCommitStrategy()
			fetches := 0
			strat.checkpointRefFetcher = func(context.Context, plumbing.ReferenceName) error {
				fetches++
				return errors.New("unexpected fetch")
			}
			stop := func(live string) {
				t.Helper()
				require.NoError(t, os.WriteFile(f.state.TranscriptPath, []byte(live), 0o600))
				require.NoError(t, strat.HandleTurnEnd(ctx, f.state, time.Time{}))
				require.Zero(t, fetches)
			}
			check := func(want [3]string) {
				t.Helper()
				for i, cid := range f.checkpointIDs {
					content, err := f.store.ReadSessionContent(ctx, cid, 0)
					require.NoError(t, err)
					require.Equal(t, want[i], string(content.Transcript), "checkpoint %d", i)
				}
			}

			stop(tc.live)
			require.NotNil(t, f.state.CaptureDegradedAt)
			require.Equal(t, []string{f.checkpointIDs[0].String(), f.checkpointIDs[2].String()}, f.state.TurnCheckpointIDs)
			check([3]string{saved[0], tc.live, saved[2]})

			// Appending a compaction marker and summary is safe when the old
			// messages are still present. The successful sibling is not rewritten.
			recovered := saved[2] + compacted
			stop(recovered)
			require.Empty(t, f.state.TurnCheckpointIDs)
			check([3]string{recovered, tc.live, recovered})
		})
	}
}

func TestRequireJSONLHistory(t *testing.T) {
	t.Parallel()
	data := redact.AlreadyRedacted([]byte(testTranscriptPromptResponse))
	require.True(t, requireJSONLHistory(agent.AgentTypeClaudeCode, data))
	require.True(t, requireJSONLHistory(agent.AgentTypeCodex, data))
	require.False(t, requireJSONLHistory(agent.AgentTypeOpenCode, data))
	require.False(t, requireJSONLHistory("external", data))
	require.False(t, requireJSONLHistory(agent.AgentTypeClaudeCode, redact.RedactedBytes{}))
}
