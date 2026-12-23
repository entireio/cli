//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestSharedCheckout_CodexChildEditThroughALinkIsClaimed covers a Codex
// subagent that edits a tracked file through a directory link inside the
// repository (alias -> real) while another session's turn runs. The parent's
// rollout does not name the file and the child's names it only as
// alias/data.txt, which git status never lists. The child's paths must still
// count as named when the overlap rule narrows git status's view, so the
// session keeps real/data.txt as main does, while b.txt, changed by the other
// session's shell, stays out.
func TestSharedCheckout_CodexChildEditThroughALinkIsClaimed(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.WriteFile("real/data.txt", "data\n")
	env.WriteFile("b.txt", "b\n")
	if err := os.Symlink("real", filepath.Join(env.RepoDir, "alias")); err != nil {
		t.Skipf("cannot create a directory link here: %v", err)
	}
	env.GitAdd("real/data.txt", "b.txt", "alias")
	env.GitCommit("Add real/data.txt, a link to its directory, and b.txt")

	assertCodexChildEditClaimed(t, env, codexChildEdit{
		cwd:       env.RepoDir,
		patchPath: "alias/data.txt",
		writePath: "alias/data.txt",
		wantFile:  "real/data.txt",
	})
}

// TestSharedCheckout_CodexChildEditFromASubdirectoryIsClaimed covers a Codex
// session that runs in a subdirectory, sub, whose subagent edits data.txt
// there by a path relative to it, while another session's turn runs. The
// child's path must count as named once placed under the session's
// directory, so the session keeps sub/data.txt as main does.
func TestSharedCheckout_CodexChildEditFromASubdirectoryIsClaimed(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.WriteFile("sub/data.txt", "data\n")
	env.WriteFile("b.txt", "b\n")
	env.GitAdd("sub/data.txt", "b.txt")
	env.GitCommit("Add sub/data.txt and b.txt")

	assertCodexChildEditClaimed(t, env, codexChildEdit{
		cwd:       filepath.Join(env.RepoDir, "sub"),
		patchPath: "data.txt",
		writePath: "sub/data.txt",
		wantFile:  "sub/data.txt",
	})
}

// codexChildEdit is a Codex subagent's edit: the directory the session runs
// in, the path the child's apply_patch names, the repo-relative path the test
// writes for it, and the file git status lists for it.
type codexChildEdit struct {
	cwd       string
	patchPath string
	writePath string
	wantFile  string
}

// assertCodexChildEditClaimed runs a Codex turn whose subagent makes edit
// while another Codex session's turn runs, and b.txt changes by a shell. The
// session must claim and commit edit.wantFile, and leave b.txt out.
func assertCodexChildEditClaimed(t *testing.T, env *TestEnv, edit codexChildEdit) {
	t.Helper()
	const (
		sessionID = "test-codex-shared-child"
		agentID   = "child-thread-edit"
		otherID   = "test-codex-shared-other"
	)
	env.ExtraEnv = append(env.ExtraEnv, "ENTIRE_TEST_CODEX_SESSION_DIR="+filepath.Join(env.RepoDir, ".entire", "tmp"))
	rolloutDir := filepath.Join(env.RepoDir, ".entire", "tmp", "codex-rollouts")
	if err := os.MkdirAll(rolloutDir, 0o750); err != nil {
		t.Fatalf("mkdir rollouts: %v", err)
	}
	parentRollout := filepath.Join(rolloutDir, "rollout-"+sessionID+".jsonl")
	if err := os.WriteFile(parentRollout, []byte(`{"type":"session_meta","payload":{"id":"`+sessionID+`","thread_source":"user"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("write parent rollout: %v", err)
	}
	childRollout := filepath.Join(rolloutDir, "rollout-"+agentID+".jsonl")
	if err := os.WriteFile(childRollout, []byte(
		`{"type":"session_meta","payload":{"id":"`+agentID+`","forked_from_id":"`+sessionID+`"}}`+"\n"+
			`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"custom_tool_call","status":"completed","name":"apply_patch","input":"*** Begin Patch\n*** Update File: `+edit.patchPath+`\n-data\n+data, edited by the child\n*** End Patch"}}`+"\n"+
			`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("write child rollout: %v", err)
	}

	// The other session's turn starts first and still runs when this one's
	// ends. It is a Codex session too, since this test's Codex sessions
	// directory holds every transcript under .entire/tmp.
	otherRollout := filepath.Join(rolloutDir, "rollout-"+otherID+".jsonl")
	if err := os.WriteFile(otherRollout, []byte(`{"type":"session_meta","payload":{"id":"`+otherID+`","thread_source":"user"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("write other rollout: %v", err)
	}
	codexHooker(t, env.RepoDir, otherID, otherRollout)("user-prompt-submit", map[string]any{"prompt": "tidy b.txt", "hook_event_name": "UserPromptSubmit"})

	hook := codexHooker(t, env.RepoDir, sessionID, parentRollout)
	hook("user-prompt-submit", map[string]any{"prompt": "have a reviewer fix the data file", "hook_event_name": "UserPromptSubmit", "cwd": edit.cwd})

	hook("subagent-start", map[string]any{
		"hook_event_name": "SubagentStart",
		"agent_id":        agentID,
		"agent_type":      "reviewer",
		"turn_id":         "turn-1",
		"cwd":             edit.cwd,
	})
	env.WriteFile(edit.writePath, "data, edited by the child\n")
	env.WriteFile("b.txt", "b, edited by the other session's shell\n")
	hook("subagent-stop", map[string]any{
		"hook_event_name":       "SubagentStop",
		"agent_id":              agentID,
		"agent_type":            "reviewer",
		"agent_transcript_path": childRollout,
		"stop_hook_active":      false,
		"turn_id":               "turn-1",
		"cwd":                   edit.cwd,
	})
	hook("stop", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "done", "cwd": edit.cwd})

	state, err := env.GetSessionState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("GetSessionState(%s) failed: %v (state=%v)", sessionID, err, state)
	}
	if !slices.Contains(state.FilesTouched, edit.wantFile) {
		t.Errorf("FilesTouched = %v, want %s: the child edited it as %s", state.FilesTouched, edit.wantFile, edit.patchPath)
	}
	if slices.Contains(state.FilesTouched, "b.txt") {
		t.Errorf("FilesTouched = %v, want no b.txt: it changed while another session's turn ran", state.FilesTouched)
	}

	env.GitCommitWithHooks("Commit "+edit.wantFile, edit.wantFile)
	summary := headCheckpointSummary(t, env)
	env.AssertCheckpointContainsSession(t, summary, sessionID)
	env.AssertCheckpointExcludesSession(t, summary, otherID)
}
