package settings

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests point the user config directory somewhere temporary with
// t.Setenv (newUserTierRepo), so none of them call t.Parallel.

func TestSessionCopies_AbsentIsOnButNotAcknowledged(t *testing.T) {
	newUserTierRepo(t)
	c, err := LoadSessionCopies(t.Context())
	require.NoError(t, err)
	assert.True(t, c.Enabled())
	assert.False(t, c.Acknowledged())
	assert.True(t, SessionCopiesOn(t.Context()))
}

func TestSessionCopies_SaveKeepsOtherBlocks(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"global_enable": true, "personal_store": {"provider": "entire", "repo": "acme/sessions", "repo_id": "01H"}}`)
	now := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	require.NoError(t, SaveSessionCopies(t.Context(), true, now))
	c, err := LoadSessionCopies(t.Context())
	require.NoError(t, err)
	assert.True(t, c.Acknowledged())
	assert.True(t, c.AcknowledgedAt.Equal(now))
	blocks := readUserBlocks(t)
	assert.Contains(t, blocks, "global_enable")
	assert.Contains(t, blocks, PersonalStoreKey)

	require.NoError(t, SaveSessionCopies(t.Context(), false, now))
	c, err = LoadSessionCopies(t.Context())
	require.NoError(t, err)
	assert.False(t, c.Enabled())
	assert.False(t, c.Acknowledged(), "turning copies off drops the acknowledgement")
}

func TestSessionCopies_MalformedFailsClosed(t *testing.T) {
	for name, block := range map[string]string{
		"unknown field": `{"linked_repos": true, "everywhere": true}`,
		"wrong type":    `{"linked_repos": "yes"}`,
		"not an object": `true`,
	} {
		t.Run(name, func(t *testing.T) {
			newUserTierRepo(t)
			writeUserSettings(t, `{"session_copies": `+block+`}`)
			_, err := LoadSessionCopies(t.Context())
			require.Error(t, err)
			assert.False(t, SessionCopiesOn(t.Context()), "an unreadable block turns copies off")
		})
	}
}

func TestRefusesSessionCopies_RestrictionOnly(t *testing.T) {
	t.Parallel()
	assert.False(t, (*EntireSettings)(nil).RefusesSessionCopies())
	assert.False(t, (&EntireSettings{}).RefusesSessionCopies())
	assert.False(t, (&EntireSettings{StrategyOptions: map[string]any{"accept_session_copies": true}}).RefusesSessionCopies())
	assert.False(t, (&EntireSettings{StrategyOptions: map[string]any{"accept_session_copies": "no"}}).RefusesSessionCopies())
	assert.True(t, (&EntireSettings{StrategyOptions: map[string]any{"accept_session_copies": false}}).RefusesSessionCopies())
}
