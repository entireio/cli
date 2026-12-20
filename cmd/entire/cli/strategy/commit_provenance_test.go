//go:build linux || darwin

package strategy

import (
	"os/exec"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/stretchr/testify/require"
)

// liveNonAncestorOwner starts a long-lived child and returns its identity: a
// live process that is provably not an ancestor of this test process, standing
// in for another agent that is running while somebody else commits.
func liveNonAncestorOwner(t *testing.T) *proclive.Identity {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Wait() }) //nolint:errcheck // killed by the test context
	id, ok := proclive.IdentityOf(cmd.Process.Pid)
	require.True(t, ok, "IdentityOf(child) must resolve on supported platforms")
	return &id
}

// Not parallel: clears and sets caller-session environment variables.
func TestCommitProvenance_ForeignSessions(t *testing.T) {
	clearCallerSessionEnv(t)

	dead := *selfAncestorOwner(t)
	dead.Start = "not-this-process"

	foreign := &SessionState{SessionID: "other-agent", Owner: liveNonAncestorOwner(t)}
	claimed := &SessionState{SessionID: "claimed", Owner: liveNonAncestorOwner(t)}
	states := []*SessionState{
		foreign,
		claimed,
		{SessionID: "committing-agent", Owner: selfAncestorOwner(t)},
		{SessionID: "no-owner"},
		{SessionID: "dead-owner", Owner: &dead},
		{SessionID: "no-host", Owner: func() *proclive.Identity {
			id := *foreign.Owner
			id.Host = ""
			return &id
		}()},
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", claimed.SessionID)

	provenance := newCommitProvenance(t.Context(), states)

	require.True(t, provenance.isForeign("other-agent"), "a live agent outside the commit's ancestry did not make the commit")
	for _, id := range []string{"claimed", "committing-agent", "no-owner", "dead-owner", "no-host"} {
		require.False(t, provenance.isForeign(id), "%s must keep today's linking: nothing proves it foreign", id)
	}

	want := map[string]commitOrigin{
		"other-agent":      originForeign,
		"claimed":          originAgentMade, // named by its caller-session variable
		"committing-agent": originAgentMade, // owner in the commit's ancestry
		"no-owner":         originUnknown,
		"dead-owner":       originUnknown,
		"no-host":          originUnknown,
	}
	for id, origin := range want {
		require.Equal(t, origin, provenance.origin(id), id)
	}
}

// A caller-session claim is evidence without any ancestry walk: a platform
// that cannot walk, or a truncated walk, still credits the claimed session.
//
// Not parallel: swaps currentAncestry and sets caller-session variables.
func TestCommitProvenance_ClaimWithoutCompleteWalkIsAgentMade(t *testing.T) {
	clearCallerSessionEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "outer")
	t.Setenv("CODEX_SESSION_ID", "inner")
	old := currentAncestry
	t.Cleanup(func() { currentAncestry = old })

	states := []*SessionState{
		{SessionID: "outer", Owner: liveNonAncestorOwner(t)},
		{SessionID: "inner", Owner: liveNonAncestorOwner(t)},
		{SessionID: "bystander", Owner: liveNonAncestorOwner(t)},
	}
	for name, walk := range map[string]func() (proclive.Ancestry, bool){
		"failed walk":     func() (proclive.Ancestry, bool) { return proclive.Ancestry{}, false },
		"incomplete walk": func() (proclive.Ancestry, bool) { return proclive.Ancestry{}, true },
	} {
		currentAncestry = walk
		provenance := newCommitProvenance(t.Context(), states)
		require.Equal(t, originAgentMade, provenance.origin("outer"), name)
		require.Equal(t, originAgentMade, provenance.origin("inner"), name+": nested agents both count")
		require.Equal(t, originUnknown, provenance.origin("bystander"), name+": nothing proves either way")
	}
}

// One OpenCode service hosts several sessions under one owner. When two ACTIVE
// sessions share the committing owner, neither earns whole-commit credit; a
// caller-session claim still identifies its session.
//
// Not parallel: clears and sets caller-session environment variables.
func TestCommitProvenance_SharedActiveOwnerIsAmbiguous(t *testing.T) {
	clearCallerSessionEnv(t)
	owner := selfAncestorOwner(t)
	states := []*SessionState{
		{SessionID: "a", Owner: owner, Phase: session.PhaseActive},
		{SessionID: "b", Owner: owner, Phase: session.PhaseActive},
		{SessionID: "idle", Owner: owner, Phase: session.PhaseIdle},
	}

	provenance := newCommitProvenance(t.Context(), states)
	require.Equal(t, originAgentShared, provenance.origin("a"))
	require.Equal(t, originAgentShared, provenance.origin("b"))
	require.Equal(t, originAgentShared, provenance.origin("idle"))

	require.Equal(t, originAgentMade, newCommitProvenance(t.Context(), []*SessionState{states[0], states[2]}).origin("a"),
		"an idle session sharing the owner does not make the active one ambiguous")

	t.Setenv("CLAUDE_CODE_SESSION_ID", "a")
	provenance = newCommitProvenance(t.Context(), states)
	require.Equal(t, originAgentMade, provenance.origin("a"), "a claim names the committer")
	require.Equal(t, originAgentShared, provenance.origin("b"))
}

// An owner recorded before Identity.OS existed and the same owner recorded
// since are one owner: during an upgrade, two ACTIVE sessions of one OpenCode
// service must stay ambiguous rather than both earn whole-commit credit.
//
// Not parallel: clears caller-session environment variables.
func TestCommitProvenance_SharedOwnerAcrossUpgradeIsAmbiguous(t *testing.T) {
	clearCallerSessionEnv(t)
	owner := selfAncestorOwner(t)
	require.NotEmpty(t, owner.OS, "today's records name their OS")
	legacy := *owner
	legacy.OS = ""
	states := []*SessionState{
		{SessionID: "before-upgrade", Owner: &legacy, Phase: session.PhaseActive},
		{SessionID: "after-upgrade", Owner: owner, Phase: session.PhaseActive},
	}

	provenance := newCommitProvenance(t.Context(), states)
	require.Equal(t, originAgentShared, provenance.origin("before-upgrade"))
	require.Equal(t, originAgentShared, provenance.origin("after-upgrade"))
}

// A caller-session claim earns whole-commit credit only for a listed session
// whose owner is alive: a variable inherited by a later process must not
// credit an ended session, and a claim naming no session here credits none.
//
// Not parallel: clears and sets caller-session environment variables.
func TestCommitProvenance_ClaimNeedsALiveListedSession(t *testing.T) {
	clearCallerSessionEnv(t)
	dead := *selfAncestorOwner(t)
	dead.Start = "not-this-process"
	t.Setenv("CLAUDE_CODE_SESSION_ID", "ended")
	t.Setenv("CODEX_SESSION_ID", "unlisted")

	provenance := newCommitProvenance(t.Context(), []*SessionState{
		{SessionID: "ended", Owner: &dead},
		{SessionID: "bystander", Owner: liveNonAncestorOwner(t)},
	})
	require.Equal(t, originUnknown, provenance.origin("ended"), "a dead owner's claim earns no credit, and is not foreign")
	require.Equal(t, originUnknown, provenance.origin("unlisted"))
	require.Equal(t, originForeign, provenance.origin("bystander"))

	provenance = newCommitProvenance(t.Context(), []*SessionState{{SessionID: "ended"}})
	require.Equal(t, originUnknown, provenance.origin("ended"), "no owner, no proof the claimant is live")
}

// An IDE-hosted agent's owner (Cursor, Antigravity) also hosts the user's
// terminals, so finding it in the commit's ancestry proves nothing; only its
// caller-session variable counts.
//
// Not parallel: clears and sets caller-session environment variables.
func TestCommitProvenance_IDEHostedOwnerNeedsAClaim(t *testing.T) {
	clearCallerSessionEnv(t)
	states := []*SessionState{
		{SessionID: "cursor", AgentType: agent.AgentTypeCursor, Owner: selfAncestorOwner(t)},
		{SessionID: "antigravity", AgentType: agent.AgentTypeAntigravity, Owner: selfAncestorOwner(t)},
		{SessionID: "opencode", AgentType: agent.AgentTypeOpenCode, Owner: selfAncestorOwner(t)},
	}

	provenance := newCommitProvenance(t.Context(), states[:1])
	require.Equal(t, originUnknown, provenance.origin("cursor"))
	provenance = newCommitProvenance(t.Context(), states[1:2])
	require.Equal(t, originUnknown, provenance.origin("antigravity"))
	provenance = newCommitProvenance(t.Context(), states[2:])
	require.Equal(t, originAgentMade, provenance.origin("opencode"), "a CLI agent's owner in the ancestry is evidence")

	t.Setenv("CURSOR_CONVERSATION_ID", "cursor")
	provenance = newCommitProvenance(t.Context(), states[:1])
	require.Equal(t, originAgentMade, provenance.origin("cursor"), "the caller-session variable names the committer")
}
