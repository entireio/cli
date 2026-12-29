package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// An installed agent that this clone does not enable is not an unknown one: the
// message has to say what to do.
func TestHooksCmd_ExternalAgentsOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent is a shell script")
	}
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	testutil.WriteFile(t, repo, ".entire/settings.json", `{"enabled": true}`)
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "entire-agent-offtest"), []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for name, want := range map[string]string{
		"offtest":     "external agents are off in this clone, so nothing is recorded; run 'entire enable --agent offtest'",
		"not-a-thing": `unknown agent "not-a-thing"`,
	} {
		cmd := newHooksCmd()
		cmd.SetArgs([]string{name, "stop"})
		cmd.SetIn(bytes.NewReader(nil))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		require.ErrorContains(t, cmd.ExecuteContext(t.Context()), want)
	}
	require.NoFileExists(t, ran, "the agent ran without a grant")

	other := t.TempDir() // a plugin's hooks run here too
	testutil.InitRepo(t, other)
	t.Chdir(other)
	cmd := newHooksCmd()
	cmd.SetArgs([]string{"offtest", "stop"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.ExecuteContext(t.Context()))
	require.NoDirExists(t, filepath.Join(other, ".entire"))
}
