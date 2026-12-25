//go:build integration && unix

package integration

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// `claude -p` kills async hooks still running at teardown. The sender the hook
// starts must survive that: the hook runs here in a process group of its own,
// the whole group is killed as soon as the hook returns, and the sender must
// still run, which its log line shows. (It is refused before any request, as
// every hook-started sender in these tests is; see newSessionIntentEnv.)
func TestSessionIntent_SenderSurvivesHookTeardown(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)

	cmd := exec.CommandContext(context.Background(), getTestBinary(), "hooks", agentClaudeCode, "session-intent")
	cmd.Dir = env.RepoDir
	cmd.Stdin = bytes.NewReader(claudeSessionIntentInput(sessionID, intentEchoCommand("ship it")))
	cmd.Env = append(testutil.GitIsolatedEnv(), "ENTIRE_TEST_CLAUDE_PROJECT_DIR="+env.ClaudeProjectDir)
	cmd.Env = append(cmd.Env, env.ExtraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	pgid := cmd.Process.Pid
	require.NoError(t, cmd.Wait())
	_ = syscall.Kill(-pgid, syscall.SIGKILL) //nolint:errcheck // the group may already be empty

	logPath := filepath.Join(env.RepoDir, ".entire", "logs", "entire.log")
	deadline := time.Now().Add(20 * time.Second)
	for {
		data, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(data), `"component":"session-intent"`) && strings.Contains(string(data), "session intent send") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the detached sender left no log line after the hook's process group was killed; log:\n%s", data)
		}
		time.Sleep(200 * time.Millisecond)
	}
	require.Empty(t, server.recordedPosts(), "a hook-started sender must not send without --insecure-http-auth")
	// The sender ran, so SpawnDetached must have recorded it; an empty PID dir
	// means cleanup would stop waiting for detached children without notice.
	pids, err := os.ReadDir(env.DetachedPIDDir)
	require.NoError(t, err)
	require.NotEmpty(t, pids, "SpawnDetached recorded no PID for the sender it started")
}
