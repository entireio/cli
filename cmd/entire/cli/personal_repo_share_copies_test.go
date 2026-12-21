package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --yes shares copies; --off stops them and clears the acknowledgement.
func TestPersonalRepoShareCopies_YesThenOff(t *testing.T) {
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	ctx := context.Background()
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoShareCopies(ctx, &out, true, false))
	sc, err := settings.LoadSessionCopies(ctx)
	require.NoError(t, err)
	assert.True(t, sc.Enabled())
	assert.True(t, sc.Acknowledged())

	out.Reset()
	require.NoError(t, runPersonalRepoShareCopies(ctx, &out, false, true))
	sc, err = settings.LoadSessionCopies(ctx)
	require.NoError(t, err)
	assert.False(t, sc.Enabled())
	assert.False(t, sc.Acknowledged())
	assert.Contains(t, out.String(), "Copies already pushed stay on their remotes")
}

// Without a terminal or --yes nothing is shared.
func TestPersonalRepoShareCopies_NoTerminalNeedsYes(t *testing.T) {
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	ctx := context.Background()
	err := runPersonalRepoShareCopies(ctx, &bytes.Buffer{}, false, false)
	require.ErrorContains(t, err, "--yes")
	sc, err := settings.LoadSessionCopies(ctx)
	require.NoError(t, err)
	assert.False(t, sc.Acknowledged())
}

func TestSessionCopyLines(t *testing.T) {
	t.Parallel()
	assert.Empty(t, sessionCopyLines(strategy.SessionCopyReport{Enabled: true}))
	held := strings.Join(sessionCopyLines(strategy.SessionCopyReport{Enabled: true, Queued: 2}), "\n")
	assert.Contains(t, held, "2 held on this machine")
	assert.Contains(t, held, strategy.SessionCopyShareRemedy)
	assert.Equal(t, []string{"Session copies: 1 waiting to push"},
		sessionCopyLines(strategy.SessionCopyReport{Enabled: true, Acknowledged: true, Queued: 1}))
	off := sessionCopyLines(strategy.SessionCopyReport{Queued: 1, Notes: []string{"note"}})
	assert.Contains(t, off[0], "copies are off")
	assert.Equal(t, "note", off[1])
}
