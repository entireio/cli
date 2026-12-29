package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
)

func TestAttachCloudHistory(t *testing.T) {
	setupAttachTestRepo(t)
	attachHomesEnv(t)
	const id = attachHomeCodexSessionID
	data := strings.Replace(attachHomeCodexTranscript, `"payload":{`, `"payload":{"originator":"`+codex.CloudHistoryOrigin+`",`, 1) +
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","status":"completed","changes":{"src/example.go":{},"../other":{}}}}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","status":"failed","changes":{"bad.txt":{}}}}}
`
	file := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026", "04", "08", "rollout-2026-04-08T10-43-48-"+id+".jsonl")
	writeStaleFile(t, file, data)
	_, state := attachAndLoad(t, id, agent.AgentNameCodex)
	repo, err := gitrepo.OpenCurrent(t.Context())
	require.NoError(t, err)
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	content, err := store.ReadSessionContent(t.Context(), state.LastCheckpointID, 0)
	require.NoError(t, err)
	require.NotNil(t, content)
	require.Equal(t, []string{"src/example.go"}, content.Metadata.FilesTouched)
}
