package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/grokbot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
)

const grokBotChat = "138447e7-0982-4760-9be8-94655d67fe34"

// setupGrokBot creates a repo, and a chat with one request per element of
// requests; the last is the one being worked on.
func setupGrokBot(t *testing.T, requests ...string) {
	t.Helper()
	if !grokbot.Supported() {
		t.Skip("the chat files have no Windows location")
	}
	setupAttachTestRepo(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SAND_AGENT", "1")
	t.Setenv("CURSOR_CONVERSATION_ID", grokBotChat)
	writeGrokBotChat(t, requests...)
}

func writeGrokBotChat(t *testing.T, requests ...string) {
	t.Helper()
	dir, err := grokbot.New().GetSessionDir("")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	entries := make([]map[string]any, 0, len(requests))
	for i, text := range requests {
		entries = append(entries, map[string]any{"id": fmt.Sprintf("m%d", i), "kind": "message", "role": "user", "content": text, "requestId": fmt.Sprintf("r%d", i), "seq": i + 1, "timestampMs": 1798756324000})
	}
	value, err := json.Marshal(map[string]any{"schemaVersion": 1, "value": map[string]any{"entries": entries}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chat"), fmt.Appendf(nil, "%q\n%s", "x.transcript.replicas."+grokBotChat, value), 0o600))
	t.Setenv("CURSOR_REQUEST_ID", fmt.Sprintf("r%d", len(requests)-1))
}

func attachGrokBot(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, runAttach(context.Background(), &out, &out, grokBotChat, agent.AgentNameGrokBot, attachOptions{}), out.String())
	return out.String()
}

func headCheckpointCount(t *testing.T) int {
	t.Helper()
	return len(trailers.ParseAllCheckpoints(headCommitOf(t).Message))
}

func TestGrokBotAttach_OffUntilTheUserTurnsItOn(t *testing.T) {
	setupGrokBot(t, "add work.txt")
	commitAt(t, "work.txt")
	// An unreachable remote must not turn "off" into an error.
	testutil.RunGit(t, mustGetwd(t), "remote", "add", "origin", filepath.Join(t.TempDir(), "missing.git"))
	cmd := newAttachCmd()
	var attachOut bytes.Buffer
	cmd.SetOut(&attachOut)
	cmd.SetErr(&attachOut)
	cmd.SetArgs([]string{grokBotChat, "--agent", "grokbot"})
	require.NoError(t, cmd.ExecuteContext(context.Background()), attachOut.String())
	require.Contains(t, attachOut.String(), "entire enable --agent grokbot")
	require.Zero(t, headCheckpointCount(t))

	var out bytes.Buffer
	err := setupAgentHooksNonInteractive(context.Background(), &out, grokbot.New(), EnableOptions{})
	require.ErrorContains(t, err, "only the user can turn on")

	t.Setenv("SAND_AGENT", "")
	require.NoError(t, setupAgentHooksNonInteractive(context.Background(), &out, grokbot.New(), EnableOptions{}), out.String())
	on, err := grokBotRecordingOn(context.Background())
	require.NoError(t, err)
	require.True(t, on)
	require.Contains(t, resolveStatusAgents(context.Background()).project, "Grok Bot")
	require.NoError(t, runRemoveAgent(context.Background(), &out, "grokbot"))
	require.NotContains(t, resolveStatusAgents(context.Background()).project, "Grok Bot")
	on, err = grokBotRecordingOn(context.Background())
	require.NoError(t, err)
	require.False(t, on)
}

func TestGrokBotAttach_SavesOnlyNewRequestsForThisRepo(t *testing.T) {
	setupGrokBot(t, "add one.txt")
	require.NoError(t, settings.SetRecordGrokBot(context.Background(), true))
	root, err := paths.WorktreeRoot(context.Background())
	require.NoError(t, err)
	first := "in " + root + " add one.txt"

	writeGrokBotChat(t, "a private aside", first)
	commitAt(t, "one.txt")
	out := attachGrokBot(t) // no --force: turning it on was the agreement
	require.Contains(t, out, "add one.txt")
	require.NotContains(t, out, "private aside")
	require.Equal(t, 1, headCheckpointCount(t))

	writeGrokBotChat(t, "a private aside", first, "in "+root+" add two.txt", "now commit it")
	commitAt(t, "two.txt")
	out = attachGrokBot(t)
	require.Contains(t, out, "add two.txt")
	require.Contains(t, out, "now commit it")
	require.NotContains(t, out, "add one.txt")
	require.NotContains(t, out, "shorter")
	require.Equal(t, 1, headCheckpointCount(t))
}

// A pushed commit's checkpoint uploads at once, so turning recording on is not
// enough, even when the commit already has a checkpoint to join.
func TestGrokBotAttach_PushedCommitStillAsks(t *testing.T) {
	setupGrokBot(t, "add one.txt")
	require.NoError(t, settings.SetRecordGrokBot(context.Background(), true))
	commitAt(t, "one.txt")
	out, err := attachHeadless(t, "attach-before-push", attachOptions{})
	require.NoError(t, err, out)
	pushToOrigin(t)

	var buf bytes.Buffer
	err = runAttach(context.Background(), &buf, &buf, grokBotChat, agent.AgentNameGrokBot, attachOptions{})
	require.ErrorContains(t, err, "--force", buf.String())
	require.NotContains(t, buf.String(), "Pushed checkpoint metadata")
}

func TestGrokBotSetting_CommittedValueIsIgnored(t *testing.T) {
	setupGrokBot(t, "hi")
	dir := mustGetwd(t)
	testutil.WriteFile(t, dir, settings.EntireSettingsFile, `{"enabled":true,"record_grok_bot":true}`)
	on, err := grokBotRecordingOn(context.Background())
	require.NoError(t, err)
	require.False(t, on)
}
