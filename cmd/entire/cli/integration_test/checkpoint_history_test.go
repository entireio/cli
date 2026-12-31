//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// previousCheckpointKey reads the raw previous_checkpoint_id of a
// checkpoint's first session from the metadata branch: present reports
// whether the key is there at all, since "" (the session's first checkpoint)
// and an absent key (not recorded) mean different things.
func previousCheckpointKey(t *testing.T, env *TestEnv, cpID string) (value string, present bool) {
	t.Helper()
	path := id.MustCheckpointID(cpID).Path() + "/0/" + paths.MetadataFileName
	content, ok := env.ReadFileFromBranch(paths.MetadataBranchName, path)
	if !ok {
		t.Fatalf("no session metadata at %s", path)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	raw, present := doc["previous_checkpoint_id"]
	if !present {
		return "", false
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("parse previous_checkpoint_id %s: %v", raw, err)
	}
	return value, true
}

// TestCheckpointHistory_PromptsWithCommitsBetween runs one session over three
// prompts: an agent commit mid-turn, a user commit after a turn that is then
// amended, and a user commit after a later turn. The session's checkpoint
// list keeps every checkpoint in order through the turn starts and ends that
// clear TurnCheckpointIDs and LastCheckpointID, the amend adds nothing, and
// each checkpoint records the one before it.
func TestCheckpointHistory_PromptsWithCommitsBetween(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	sess := env.NewSession()

	// Prompt 1: the agent commits during its turn.
	if err := env.SimulateUserPromptSubmitWithTranscriptPath(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("prompt 1: %v", err)
	}
	env.WriteFile("one.txt", "one")
	sess.CreateTranscript("Create one.txt and commit it", []FileChange{{Path: "one.txt", Content: "one"}})
	env.GitCommitWithHooksAsAgent("Add one", "one.txt")
	cp1 := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	if cp1 == "" {
		t.Fatal("agent commit got no checkpoint trailer")
	}
	if err := env.SimulateStop(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("stop 1: %v", err)
	}

	// Prompt 2: the user commits after the turn, then amends the commit.
	if err := env.SimulateUserPromptSubmitWithTranscriptPath(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("prompt 2: %v", err)
	}
	env.WriteFile("two.txt", "two")
	sess.CreateTranscript("Create two.txt", []FileChange{{Path: "two.txt", Content: "two"}})
	if err := env.SimulateStop(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("stop 2: %v", err)
	}
	env.GitCommitWithHooks("Add two", "two.txt")
	cp2 := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	if cp2 == "" || cp2 == cp1 {
		t.Fatalf("second commit checkpoint = %q, want a new one (first %s)", cp2, cp1)
	}
	env.GitCommitAmendWithHooks("Add two (amended)")
	if got := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()); got != cp2 {
		t.Fatalf("amend changed the checkpoint trailer: %q, want %s", got, cp2)
	}

	// Prompt 3: the user commits after a later turn.
	if err := env.SimulateUserPromptSubmitWithTranscriptPath(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("prompt 3: %v", err)
	}
	state, err := env.GetSessionState(sess.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if !state.LastCheckpointID.IsEmpty() || len(state.TurnCheckpointIDs) != 0 {
		t.Fatalf("a new prompt clears LastCheckpointID and TurnCheckpointIDs, got %s and %v", state.LastCheckpointID, state.TurnCheckpointIDs)
	}
	env.WriteFile("three.txt", "three")
	sess.CreateTranscript("Create three.txt", []FileChange{{Path: "three.txt", Content: "three"}})
	if err := env.SimulateStop(sess.ID, sess.TranscriptPath); err != nil {
		t.Fatalf("stop 3: %v", err)
	}
	env.GitCommitWithHooks("Add three", "three.txt")
	cp3 := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash())
	if cp3 == "" || cp3 == cp2 {
		t.Fatalf("third commit checkpoint = %q, want a new one (second %s)", cp3, cp2)
	}

	state, err = env.GetSessionState(sess.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	want := []id.CheckpointID{id.MustCheckpointID(cp1), id.MustCheckpointID(cp2), id.MustCheckpointID(cp3)}
	if !slices.Equal(state.CheckpointIDs, want) {
		t.Fatalf("CheckpointIDs = %v, want %v", state.CheckpointIDs, want)
	}

	for _, tc := range []struct{ cp, previous string }{{cp1, ""}, {cp2, cp1}, {cp3, cp2}} {
		got, present := previousCheckpointKey(t, env, tc.cp)
		if !present || got != tc.previous {
			t.Errorf("checkpoint %s previous_checkpoint_id = %q (present %v), want %q", tc.cp, got, present, tc.previous)
		}
	}
}
