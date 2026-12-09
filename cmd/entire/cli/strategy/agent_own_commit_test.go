package strategy

import (
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/require"
)

func TestIsAgentOwnCommit(t *testing.T) {
	t.Parallel()
	single := &object.Commit{ParentHashes: []plumbing.Hash{plumbing.ZeroHash}}
	merge := &object.Commit{ParentHashes: []plumbing.Hash{plumbing.ZeroHash, plumbing.ZeroHash}}
	active := &SessionState{Phase: session.PhaseActive}
	idle := &SessionState{Phase: session.PhaseIdle}

	require.True(t, isAgentOwnCommit(originAgentMade, active, single, false))
	require.True(t, isAgentOwnCommit(originAgentMade, active, &object.Commit{}, false), "a root commit counts")
	require.False(t, isAgentOwnCommit(originUnknown, active, single, false))
	require.False(t, isAgentOwnCommit(originForeign, active, single, false))
	require.False(t, isAgentOwnCommit(originAgentShared, active, single, false), "an owner shared by two ACTIVE sessions is ambiguous")
	require.False(t, isAgentOwnCommit(originAgentMade, idle, single, false), "after the turn the rule does not apply")
	require.False(t, isAgentOwnCommit(originAgentMade, active, merge, false), "merges keep recorded ∩ committed")
	require.False(t, isAgentOwnCommit(originAgentMade, active, single, true), "a rebase replays older commits")
}
