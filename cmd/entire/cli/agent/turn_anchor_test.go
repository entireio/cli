package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// FormatTurnAnchor delegates to transcriptlib.FormatTurnAnchor, whose tests
// cover the format and every rule for refusing a value. These check only that
// the arguments reach it intact and that its refusal comes back.

func TestFormatTurnAnchor_ExactShape(t *testing.T) {
	t.Parallel()

	got, err := FormatTurnAnchor("claude-code", "6f1d0c2e-9b7a-4c1e-8d2f-0a1b2c3d4e5f", "a1b2c3d4e5f6")
	require.NoError(t, err)
	require.Equal(t, `<entire-anchor v="1" session="claude-code:6f1d0c2e-9b7a-4c1e-8d2f-0a1b2c3d4e5f" turn="a1b2c3d4e5f6"/>`, got)
}

func TestFormatTurnAnchor_ReturnsTheRefusal(t *testing.T) {
	t.Parallel()

	got, err := FormatTurnAnchor("pi", `a"b`, "t")
	require.Error(t, err)
	require.Empty(t, got)
}
