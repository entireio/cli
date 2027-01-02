package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

func cloudHistoryFixture(t *testing.T) string {
	t.Helper()
	setupAttachTestRepo(t)
	attachHomesEnv(t)
	const id = attachHomeCodexSessionID
	data := strings.Replace(attachHomeCodexTranscript, `"payload":{`, `"payload":{"originator":"`+codex.CloudHistoryOrigin+`",`, 1) +
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","status":"completed","changes":{"src/example.go":{},"../other":{}}}}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","status":"failed","changes":{"bad.txt":{}}}}}
`
	file := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026", "04", "08", "rollout-2026-04-08T10-43-48-"+id+".jsonl")
	writeStaleFile(t, file, data)
	return file
}

func TestAttachCloudHistory(t *testing.T) {
	cloudHistoryFixture(t)
	_, state := attachAndLoad(t, attachHomeCodexSessionID, agent.AgentNameCodex)
	repo, err := gitrepo.OpenCurrent(t.Context())
	require.NoError(t, err)
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	content, err := store.ReadSessionContent(t.Context(), state.LastCheckpointID, 0)
	require.NoError(t, err)
	require.NotNil(t, content)
	require.Equal(t, []string{"src/example.go"}, content.Metadata.FilesTouched)
}

func TestCloudTurnEndExcludesLocalChanges(t *testing.T) {
	// The shared fixture changes cwd and isolates agent homes.
	file := cloudHistoryFixture(t)
	full, err := os.ReadFile(file)
	require.NoError(t, err)
	initial, _, ok := strings.Cut(string(full), `{"type":"event_msg"`)
	require.True(t, ok)
	writeStaleFile(t, file, initial)
	ctx := t.Context()
	ag := codex.NewCodexAgent()
	const id = attachHomeCodexSessionID
	require.NoError(t, os.WriteFile("init.txt", []byte("tracked"), 0o600))
	require.NoError(t, os.WriteFile("draft.txt", []byte("before"), 0o600))
	require.NoError(t, handleLifecycleSessionStart(ctx, ag, &agent.Event{Type: agent.SessionStart, SessionID: id, SessionRef: file, Timestamp: time.Now()}))
	start := &agent.Event{Type: agent.TurnStart, SessionID: id, SessionRef: file, Prompt: "Cloud edit", Timestamp: time.Now()}
	require.NoError(t, handleLifecycleTurnStart(ctx, ag, start))
	require.NoError(t, os.WriteFile("draft.txt", []byte("changed locally"), 0o600))
	require.NoError(t, os.WriteFile("local.txt", []byte("new local file"), 0o600))
	pre, err := LoadPrePromptState(ctx, id)
	require.NoError(t, err)
	root, err := os.Getwd()
	require.NoError(t, err)
	writeStaleFile(t, file, string(full))
	require.NoError(t, os.Mkdir("src", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join("src", "example.go"), []byte("imported"), 0o600))
	require.Contains(t, pre.ChangedUntrackedFiles(root), "draft.txt")
	end := &agent.Event{Type: agent.TurnEnd, SessionID: id, SessionRef: file, Timestamp: time.Now()}
	require.NoError(t, handleLifecycleTurnEnd(ctx, ag, end))
	state, err := strategy.LoadSessionState(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, []string{"src/example.go"}, state.FilesTouched)
}
