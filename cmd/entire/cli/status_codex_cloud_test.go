package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func TestCodexCloudStatusRequiresBothHints(t *testing.T) {
	t.Setenv("CODEX_CAAS_SESSION_ID", "")
	t.Setenv("CODEX_ENVIRONMENT_ID", "")
	t.Setenv("CODEX_CI", "1")
	t.Setenv("ENTIRE_CODEX_CLOUD", "1")
	require.Nil(t, inspectCodexCloud(t.Context(), false))
	t.Setenv("CODEX_ENVIRONMENT_ID", "env")
	require.Nil(t, inspectCodexCloud(t.Context(), false))
	t.Setenv("CODEX_CAAS_SESSION_ID", "container")
	require.Equal(t, "disabled", inspectCodexCloud(t.Context(), false).State)
	require.Equal(t, "unavailable", codexCloudStatus(t.Context(), true, nil, os.ErrPermission).State)
	t.Setenv("CODEX_ENVIRONMENT_ID", "")
	require.Nil(t, inspectCodexCloud(t.Context(), false))
}

func TestCodexCloudCallerEvidence(t *testing.T) {
	for _, key := range agent.CallerSessionEnvVars() {
		t.Setenv(key, "")
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	ctx := t.Context()
	root, err := paths.WorktreeRoot(ctx)
	require.NoError(t, err)
	now := time.Now()
	st := &session.State{SessionID: "codex-cloud-test", AgentType: agent.AgentTypeCodex, WorktreePath: root, StartedAt: now, Phase: session.PhaseIdle}
	check := func(want string) {
		t.Helper()
		require.Equal(t, want, codexCloudCaller(ctx, []*session.State{st}).State)
	}
	check("unidentified")
	t.Setenv("CODEX_SESSION_ID", "other")
	check("unobserved")
	t.Setenv("CODEX_SESSION_ID", st.SessionID)
	check("no_turn")
	st.SessionTurnCount = 1
	check("recorded")
	st.Phase = session.PhaseActive
	st.LastTurnStartAt = &now
	check("active")
	st.AgentHome = filepath.Join(dir, "other-home")
	check("profile_mismatch")
	st.AgentHome = ""
	st.CaptureDegradedAt = &now
	check("degraded")
	st.CaptureDegradedAt = nil
	st.StartedAt = now.Add(-2 * session.StaleSessionThreshold)
	check("stale")
	st.EndedAt = &now
	check("ended")
	st.WorktreePath = t.TempDir()
	check("worktree_mismatch")
}

func TestCodexCloudSymlinkedProfile(t *testing.T) {
	testutil.SkipWithoutSymlinks(t)
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	root, err := paths.WorktreeRoot(t.Context())
	require.NoError(t, err)
	profile := t.TempDir()
	alias := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, os.Symlink(profile, alias))
	t.Setenv("CODEX_HOME", alias)
	st := &session.State{WorktreePath: root, StartedAt: time.Now(), AgentHome: profile, SessionTurnCount: 1, Phase: session.PhaseIdle}
	require.Equal(t, "recorded", codexCloudEvidence(t.Context(), st).State)
	st.AgentHome = t.TempDir()
	require.Equal(t, "profile_mismatch", codexCloudEvidence(t.Context(), st).State)
}
