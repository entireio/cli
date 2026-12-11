package zcode_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/zcode"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func TestZCodeAgent_IdentityAndRegistration(t *testing.T) {
	t.Parallel()

	ag, err := agent.Get(agent.AgentNameZCode)
	require.NoError(t, err)
	require.Equal(t, agent.AgentNameZCode, ag.Name())
	require.Equal(t, agent.AgentTypeZCode, ag.Type())
	require.Contains(t, ag.Description(), "ZCode")
	require.Equal(t, []string{".zcode"}, ag.ProtectedDirs())

	pf, ok := agent.AsProtectedFilesProvider(ag)
	require.True(t, ok)
	require.Equal(t, []string{"zcode.json"}, pf.ProtectedFiles())

	loc, ok := agent.AsHookConfigLocator(ag)
	require.True(t, ok)
	require.Equal(t, ".zcode/config.json", loc.HookConfigRelPath())

	caller, ok := agent.AsCallerSessionIdentifier(ag)
	require.True(t, ok)
	require.Equal(t, "ZCODE_SESSION_ID", caller.CallerSessionEnvVar())

	require.Equal(t, "zcode --resume sess_abc123", ag.FormatResumeCommand("sess_abc123"))
	require.Equal(t, "zcode --continue", ag.FormatResumeCommand(""))
}

func TestZCodeAgent_DetectPresence(t *testing.T) {
	// Not parallel: uses t.Chdir to test worktree root detection.
	t.Run("absent", func(t *testing.T) {
		dir := t.TempDir()
		testutil.InitRepo(t, dir)
		t.Chdir(dir)

		ag := &zcode.ZCodeAgent{}
		present, err := ag.DetectPresence(context.Background())
		require.NoError(t, err)
		require.False(t, present)
	})

	t.Run("dot zcode dir", func(t *testing.T) {
		dir := t.TempDir()
		testutil.InitRepo(t, dir)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".zcode"), 0o750))
		t.Chdir(dir)

		ag := &zcode.ZCodeAgent{}
		present, err := ag.DetectPresence(context.Background())
		require.NoError(t, err)
		require.True(t, present)
	})

	t.Run("zcode.json file", func(t *testing.T) {
		dir := t.TempDir()
		testutil.InitRepo(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "zcode.json"), []byte(`{}`), 0o600))
		t.Chdir(dir)

		ag := &zcode.ZCodeAgent{}
		present, err := ag.DetectPresence(context.Background())
		require.NoError(t, err)
		require.True(t, present)
	})
}

func TestZCodeAgent_ChunkAndReassembleTranscript(t *testing.T) {
	t.Parallel()

	ag := &zcode.ZCodeAgent{}
	raw := []byte("{\"type\":\"session\",\"id\":\"sess_1\"}\n{\"type\":\"message\",\"id\":\"msg_1\"}\n{\"type\":\"message\",\"id\":\"msg_2\"}\n")

	chunks, err := ag.ChunkTranscript(context.Background(), raw, 45)
	require.NoError(t, err)
	require.Greater(t, len(chunks), 1)

	reassembled, err := ag.ReassembleTranscript(chunks)
	require.NoError(t, err)
	require.Equal(t, string(raw), string(reassembled))
}

func TestResolveSessionDBPath(t *testing.T) {
	// Not parallel: mutates environment variables.
	t.Setenv("ENTIRE_TEST_ZCODE_SESSION_DB", "")
	t.Setenv("ZCODE_SESSION_DB_PATH", "")
	t.Setenv("ZCODE_SESSION_DB", "")

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	gotDefault, err := zcode.ResolveSessionDBPath()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".zcode", "cli", "db", "db.sqlite"), gotDefault)

	legacyDB := filepath.Join(t.TempDir(), "legacy.sqlite")
	t.Setenv("ZCODE_SESSION_DB", legacyDB)
	gotLegacy, err := zcode.ResolveSessionDBPath()
	require.NoError(t, err)
	require.Equal(t, legacyDB, gotLegacy)

	primaryDB := filepath.Join(t.TempDir(), "primary.sqlite")
	t.Setenv("ZCODE_SESSION_DB_PATH", primaryDB)
	gotPrimary, err := zcode.ResolveSessionDBPath()
	require.NoError(t, err)
	require.Equal(t, primaryDB, gotPrimary)

	t.Setenv("ZCODE_SESSION_DB_PATH", "~/custom/db.sqlite")
	gotTilde, err := zcode.ResolveSessionDBPath()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "custom", "db.sqlite"), gotTilde)

	t.Setenv("ZCODE_SESSION_DB_PATH", "relative/db.sqlite")
	_, err = zcode.ResolveSessionDBPath()
	require.Error(t, err)
}
