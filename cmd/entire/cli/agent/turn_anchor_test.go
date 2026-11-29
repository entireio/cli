package agent

import (
	"regexp"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

// turnAnchorPattern is the exact v1 shape a parser matches. It is spelled out
// here, independently of FormatTurnAnchor, so a change to the rendered format
// fails this test instead of silently changing what stored logs contain.
var turnAnchorPattern = regexp.MustCompile(`^<entire-anchor v="1" session="([a-z0-9-]+):([A-Za-z0-9._-]+)" turn="([A-Za-z0-9._-]+)"/>$`)

func TestFormatTurnAnchor_ExactShape(t *testing.T) {
	t.Parallel()

	got, err := FormatTurnAnchor("claude-code", "6f1d0c2e-9b7a-4c1e-8d2f-0a1b2c3d4e5f", "a1b2c3d4e5f6")
	require.NoError(t, err)
	require.Equal(t, `<entire-anchor v="1" session="claude-code:6f1d0c2e-9b7a-4c1e-8d2f-0a1b2c3d4e5f" turn="a1b2c3d4e5f6"/>`, got)

	m := turnAnchorPattern.FindStringSubmatch(got)
	require.NotNil(t, m, "anchor must match the v1 pattern")
	require.Equal(t, "claude-code", m[1])
	require.Equal(t, "6f1d0c2e-9b7a-4c1e-8d2f-0a1b2c3d4e5f", m[2])
	require.Equal(t, "a1b2c3d4e5f6", m[3])
}

func TestFormatTurnAnchor_RefusesValuesThatNeedEscaping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		agentName types.AgentName
		sessionID string
		turnID    string
	}{
		{"empty agent name", "", "s", "t"},
		{"colon in agent name", "claude:code", "s", "t"},
		{"empty session ID", "pi", "", "t"},
		{"quote in session ID", "pi", `a"b`, "t"},
		{"space in session ID", "pi", "a b", "t"},
		{"newline in session ID", "pi", "a\nb", "t"},
		{"angle bracket in session ID", "pi", "a>b", "t"},
		{"colon in session ID", "pi", "a:b", "t"},
		{"non-ASCII in session ID", "pi", "sessión", "t"},
		{"empty turn ID", "pi", "s", ""},
		{"slash in turn ID", "pi", "s", "a/b"},
		{"session ID over the cap", "pi", strings.Repeat("s", transcriptlib.MaxTurnAnchorTokenLen+1), "t"},
		{"turn ID over the cap", "pi", "s", strings.Repeat("t", transcriptlib.MaxTurnAnchorTokenLen+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := FormatTurnAnchor(tt.agentName, tt.sessionID, tt.turnID)
			require.Error(t, err)
			require.Empty(t, got)
		})
	}
}

// Each value may be exactly transcriptlib.MaxTurnAnchorTokenLen characters long.
func TestFormatTurnAnchor_AcceptsValuesAtTheCap(t *testing.T) {
	t.Parallel()
	atCap := strings.Repeat("a", transcriptlib.MaxTurnAnchorTokenLen)
	got, err := FormatTurnAnchor(types.AgentName(atCap), atCap, atCap)
	require.NoError(t, err)
	require.Contains(t, got, `turn="`+atCap+`"`)
}
