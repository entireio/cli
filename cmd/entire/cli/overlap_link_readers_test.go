package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	checkpointid "github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
)

const (
	unwrittenTrailerCheckpoint = "ddd2c3d4e5f6"
	overlapLinkCheckpoint      = "eee2c3d4e5f6"
)

// commitWithUnwrittenTrailer commits auth.py with a trailer naming a
// checkpoint that is never written, and records the commit on another
// checkpoint, as post-commit does when an overlapping commit's checkpoint took
// the work the trailer was stamped for. It returns the commit's SHA.
func commitWithUnwrittenTrailer(t *testing.T, repoRoot string) string {
	t.Helper()
	testutil.WriteFile(t, repoRoot, "auth.py", "human_line = 1\nai_line = 2\n")
	testutil.GitAdd(t, repoRoot, "auth.py")
	testutil.GitCommit(t, repoRoot, trailers.FormatCheckpoint("overlapping commit", checkpointid.MustCheckpointID(unwrittenTrailerCheckpoint)))
	sha := strings.TrimSpace(testutil.RunGit(t, repoRoot, "rev-parse", "HEAD"))
	writeAttributionCheckpoint(t, repoRoot, overlapLinkCheckpoint, checkpoint.WriteOptions{
		SessionID:        "session-overlap-12345678",
		Prompts:          []string{"Add the second line."},
		FilesTouched:     []string{"auth.py"},
		Agent:            agent.AgentTypeClaudeCode,
		CheckpointsCount: 1,
		LinkedCommits:    []checkpoint.LinkedCommit{{SHA: sha}},
	})
	return sha
}

func TestAttribution_TrailerNamingAnUnwrittenCheckpointFollowsTheRecordedLink(t *testing.T) {
	repoRoot := newAttributionRepo(t)
	commitWithUnwrittenTrailer(t, repoRoot)

	var jsonOut bytes.Buffer
	require.NoError(t, runAttributionBlame(context.Background(), &jsonOut, "auth.py", attributionBlameOptions{LineFlag: "2", JSON: true}))
	var payload fileAttributionResult
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &payload))
	require.Len(t, payload.Lines, 1)
	line := payload.Lines[0]
	require.Equal(t, lineStatusCheckpoint, line.Status)
	require.Equal(t, overlapLinkCheckpoint, line.CheckpointID)
	require.Equal(t, "session-overlap-12345678", line.SessionID)
	require.True(t, line.RecordedLink, "a recorded link is unverified and marked as one")
	require.False(t, line.MetadataMissing)
}

func TestExplainCommit_TrailerNamingAnUnwrittenCheckpointFollowsTheRecordedLink(t *testing.T) {
	repoRoot := newAttributionRepo(t)
	sha := commitWithUnwrittenTrailer(t, repoRoot)

	for name, explain := range map[string]func(w, errW *bytes.Buffer) error{
		"explain --commit": func(w, errW *bytes.Buffer) error {
			return runExplainCommit(context.Background(), w, errW, sha, true, false, false, false, false, false, false, 0)
		},
		"explain <commit>": func(w, errW *bytes.Buffer) error {
			return runExplainAuto(context.Background(), w, errW, sha, true, false, false, false, false, false, false, 0)
		},
	} {
		var out, errOut bytes.Buffer
		require.NoError(t, explain(&out, &errOut), "%s: %s", name, errOut.String())
		require.Contains(t, out.String(), overlapLinkCheckpoint, name)
		require.Contains(t, errOut.String(), "which wasn't found", name)
		require.Contains(t, errOut.String(), "can't verify who recorded the link", name)
	}

	// A checkpoint deleted from this clone stays deleted.
	gitdir.ClearCache()
	commonDir, err := gitdir.CommonDir(context.Background())
	require.NoError(t, err)
	require.NoError(t, checkpoint.NewDeletedCheckpoints(commonDir).Record(checkpointid.MustCheckpointID(unwrittenTrailerCheckpoint)))
	var out, errOut bytes.Buffer
	err = runExplainCommit(context.Background(), &out, &errOut, sha, true, false, false, false, false, false, false, 0)
	require.ErrorIs(t, err, checkpoint.ErrCheckpointNotFound)
	require.Contains(t, err.Error(), "deleted with `entire checkpoint delete`")
	require.NotContains(t, out.String(), overlapLinkCheckpoint)
}
