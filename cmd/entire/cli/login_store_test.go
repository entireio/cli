package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
	"github.com/entireio/cli/internal/entireclient/userconfig"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

func TestLoginRememberFileStore(t *testing.T) {
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	t.Cleanup(osroot.ResetShared)
	called := false
	run := func(loginErr error) error {
		cmd := newLoginCmdWithRunner(func(_ context.Context, _, _ io.Writer, _ string, _, device bool) error {
			require.True(t, device)
			called = true
			return loginErr
		})
		cmd.SetArgs([]string{"--device", "--remember-file-store"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return cmd.ExecuteContext(t.Context())
	}
	t.Setenv(tokenstore.BackendEnvVar, "keyring")
	require.ErrorContains(t, run(nil), "requires ENTIRE_TOKEN_STORE=file")
	require.False(t, called)
	t.Setenv(tokenstore.BackendEnvVar, "file")
	rejected := errors.New("declined")
	require.ErrorIs(t, run(rejected), rejected)
	require.NoFileExists(t, userconfig.FilePath())
	require.NoError(t, run(nil))
	cfg, err := userconfig.Load()
	require.NoError(t, err)
	require.Equal(t, userconfig.TokenStoreFile, cfg.TokenStore)
	require.NoError(t, os.WriteFile(userconfig.FilePath(), []byte(`{"token_store":"keyring"}`), 0o600))
	require.ErrorContains(t, run(nil), "login succeeded but file preference was not saved")
}
