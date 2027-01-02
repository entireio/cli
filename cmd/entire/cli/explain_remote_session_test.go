package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
)

func TestSessionMetadataToJSON_RemoteSession(t *testing.T) {
	t.Parallel()
	rs := &checkpoint.RemoteSession{Provider: "claude-code-cloud", SessionID: "cse_01ABCdef234567", OwnerKind: "bot"}

	got := sessionMetadataToJSON(0, &checkpoint.Metadata{SessionID: "s", RemoteSession: rs})
	b, err := json.Marshal(got)
	require.NoError(t, err)
	require.Contains(t, string(b), `"remote_session":{"provider":"claude-code-cloud","session_id":"cse_01ABCdef234567","owner_kind":"bot"}`)

	b, err = json.Marshal(sessionMetadataToJSON(0, &checkpoint.Metadata{SessionID: "s"}))
	require.NoError(t, err)
	require.NotContains(t, string(b), "remote_session")
}

func TestFormatCheckpointHeader_RemoteSession(t *testing.T) {
	t.Parallel()
	header := func(rs *checkpoint.RemoteSession) string {
		meta := checkpoint.Metadata{SessionID: "s", CreatedAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), RemoteSession: rs}
		return formatCheckpointHeader(nil, meta, id.MustCheckpointID("a3b2c4d5e6f7"), nil, checkpoint.Author{}, statusStyles{width: 60})
	}

	got := header(&checkpoint.RemoteSession{Provider: "claude-code-cloud", SessionID: "cse_01ABCdef234567"})
	require.Contains(t, got, "  cloud    Claude Code cloud session cse_01ABCdef234567\n")

	require.NotContains(t, header(nil), "cloud")
	// The stored value is unverified checkpoint data: a malformed ID or an
	// unknown provider is not shown, so it cannot inject terminal escapes.
	for _, rs := range []*checkpoint.RemoteSession{
		{Provider: "claude-code-cloud", SessionID: "cse_01ABCdef234567\x1b[2J"},
		{Provider: "other-cloud", SessionID: "cse_01ABCdef234567"},
	} {
		if got := header(rs); strings.Contains(got, "cloud session") {
			t.Errorf("header shows an invalid remote session %+v:\n%q", rs, got)
		}
	}
}
