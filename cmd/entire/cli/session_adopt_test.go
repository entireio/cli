package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestSessionAdopt_HelpDistinguishesForceAndYes(t *testing.T) {
	cmd := newAdoptCmd()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("expected help to render without error, got: %v", err)
	}

	out := stdout.String()
	for _, want := range []string{
		"--force",
		"replace an existing local state file for the same session",
		"--yes",
		"confirm same-store adoption and replacement without prompting",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("help missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "replace an existing local state file for the same session") != 1 {
		t.Fatalf("--force and --yes should not share replacement help text:\n%s", out)
	}
}

func TestSessionAdopt_MovesExternalSessionIntoCurrentWorktree(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-session-001"
	transcriptPath := claudeAdoptTranscriptPath(t, sourceRepo, sessionID)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcriptPath, []byte(`{"type":"user","message":{"role":"user","content":"update target file"},"uuid":"u1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	lastInteraction := time.Now().Add(-1 * time.Minute)
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		TranscriptPath:      transcriptPath,
		LastPrompt:          "update target file",
		FilesTouched:        []string{"source-only.txt"},
		TurnCheckpointIDs:   []string{"abc123def456"},
		AttachedManually:    true,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil {
		t.Fatal("expected adopted session state in target repo")
	}
	if adopted.WorktreePath != targetRepo {
		t.Fatalf("WorktreePath = %q, want %q", adopted.WorktreePath, targetRepo)
	}
	if adopted.BaseCommit != testutil.GetHeadHash(t, targetRepo) {
		t.Fatalf("BaseCommit = %q, want target HEAD", adopted.BaseCommit)
	}
	if adopted.TranscriptPath != transcriptPath {
		t.Fatalf("TranscriptPath = %q, want %q", adopted.TranscriptPath, transcriptPath)
	}
	if adopted.AttachedManually {
		t.Fatal("adopted active sessions should not be marked manually attached")
	}
	if len(adopted.FilesTouched) != 1 || adopted.FilesTouched[0] != "feature.txt" {
		t.Fatalf("FilesTouched = %v, want [feature.txt]", adopted.FilesTouched)
	}
	if len(adopted.TurnCheckpointIDs) != 0 {
		t.Fatalf("TurnCheckpointIDs = %v, want empty target-local checkpoint bookkeeping", adopted.TurnCheckpointIDs)
	}
	if !bytes.Contains(out.Bytes(), []byte("Adopted session")) {
		t.Fatalf("output = %q, want adoption confirmation", out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("Review tracked files before committing")) {
		t.Fatalf("output = %q, want tracked-file attribution warning", out.String())
	}
}

func TestSessionAdopt_ExternalStoreRetiresSourceSession(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-external-retire-source"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		LastPrompt:          "continue work in target repo",
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil {
		t.Fatal("expected adopted target session state")
	}
	if adopted.Phase != session.PhaseActive || adopted.EndedAt != nil {
		t.Fatalf("target state Phase/EndedAt = %q/%v, want active/nil", adopted.Phase, adopted.EndedAt)
	}

	sourceAfter, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceAfter == nil {
		t.Fatal("expected source session state to remain as a retired record")
	}
	if sourceAfter.Phase != session.PhaseEnded {
		t.Fatalf("source Phase = %q, want ended", sourceAfter.Phase)
	}
	if sourceAfter.EndedAt == nil {
		t.Fatal("source EndedAt = nil, want retirement timestamp")
	}
	if isAdoptableSourceSession(sourceAfter) {
		t.Fatalf("source state remains adoptable after external adoption: %#v", sourceAfter)
	}

	t.Chdir(sourceRepo)
	sourceAgent := &mockLifecycleAgent{name: agent.AgentNameClaudeCode, agentType: agent.AgentTypeClaudeCode}
	if err := handleLifecycleSessionStart(context.Background(), sourceAgent, &agent.Event{
		Type:      agent.SessionStart,
		SessionID: sessionID,
	}); err != nil {
		t.Fatalf("SessionStart in the adopted-away source repo should no-op without disrupting the hook, got: %v", err)
	}
	sourceAfterSessionStart, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceAfterSessionStart == nil {
		entries, readErr := os.ReadDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
		if readErr != nil {
			t.Fatalf("source state disappeared after SessionStart; read state dir: %v", readErr)
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("source state disappeared after SessionStart; state dir contains %v", names)
	}
	if sourceAfterSessionStart.Phase != session.PhaseEnded {
		t.Fatalf("source Phase after SessionStart = %q, want ended", sourceAfterSessionStart.Phase)
	}
	if sourceAfterSessionStart.EndedAt == nil {
		t.Fatal("source EndedAt after SessionStart = nil, want retirement timestamp")
	}

	_, err = strategy.NewManualCommitStrategy().InitializeSessionForPrompt(
		context.Background(),
		sessionID,
		agent.AgentTypeClaudeCode,
		"",
		"source prompt after adoption",
		"",
		"",
		false,
	)
	if err != nil {
		t.Fatalf("InitializeSessionForPrompt in the adopted-away source repo should no-op without disrupting the hook, got: %v", err)
	}

	sourceAfterTurnStart, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceAfterTurnStart.Phase != session.PhaseEnded {
		t.Fatalf("source Phase after rejected TurnStart = %q, want ended", sourceAfterTurnStart.Phase)
	}
	if sourceAfterTurnStart.EndedAt == nil {
		t.Fatal("source EndedAt after rejected TurnStart = nil, want retirement timestamp")
	}
}

func TestSessionAdopt_ExternalStoreRollsBackTargetWhenSourceRetireFails(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("uses POSIX directory permissions to force source save failure")
	}

	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-retire-rollback"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStateDir := filepath.Join(sourceRepo, ".git", session.SessionStateDirName)
	sourceStore := session.NewStateStoreWithDir(sourceStateDir)
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		LastPrompt:          "move this session",
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)
	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := targetStore.Save(context.Background(), &session.State{
		SessionID:    sessionID,
		AgentType:    agent.AgentTypeClaudeCode,
		StartedAt:    time.Now().Add(-10 * time.Minute),
		Phase:        session.PhaseIdle,
		BaseCommit:   testutil.GetHeadHash(t, targetRepo),
		WorktreePath: targetRepo,
		LastPrompt:   "preexisting target state",
	}); err != nil {
		t.Fatal(err)
	}

	_, _, sourceCommonDir, err := stateStoreForWorktree(context.Background(), sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	_, _, targetCommonDir, err := stateStoreForWorktree(context.Background(), targetRepo)
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(sourceStateDir)
	if err != nil {
		t.Fatal(err)
	}
	restoreSourceStateDir := func() error {
		return os.Chmod(sourceStateDir, info.Mode().Perm())
	}
	if err := os.Chmod(sourceStateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := restoreSourceStateDir(); err != nil {
			t.Logf("restore source state dir permissions: %v", err)
		}
	})

	_, _, err = adoptFromExternalSessionStore(
		context.Background(),
		sourceStore,
		sourceRepo,
		sourceCommonDir,
		targetStore,
		targetCommonDir,
		sessionID,
		adoptOptions{Force: true},
	)
	if err := restoreSourceStateDir(); err != nil {
		t.Fatalf("restore source state dir permissions: %v", err)
	}
	if err == nil {
		t.Fatal("adoptFromExternalSessionStore succeeded, want source-retire failure")
	}
	if !strings.Contains(err.Error(), "retire source session state") {
		t.Fatalf("adoptFromExternalSessionStore error = %v, want source-retire failure", err)
	}

	loadedTarget, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedTarget == nil {
		t.Fatal("target rollback removed preexisting state, want restore")
	}
	if loadedTarget.LastPrompt != "preexisting target state" {
		t.Fatalf("target LastPrompt after rollback = %q, want preexisting target state", loadedTarget.LastPrompt)
	}
	if loadedTarget.Phase != session.PhaseIdle {
		t.Fatalf("target Phase after rollback = %q, want idle", loadedTarget.Phase)
	}

	sourceAfter, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sourceAfter == nil || sourceAfter.Phase != session.PhaseActive {
		t.Fatalf("source state after failed adoption = %#v, want original active state", sourceAfter)
	}
}

func TestSessionAdopt_ExternalStoreClearsNewTargetWhenSourceRetireFails(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("uses POSIX directory permissions to force source save failure")
	}

	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-retire-clear-target"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStateDir := filepath.Join(sourceRepo, ".git", session.SessionStateDirName)
	sourceStore := session.NewStateStoreWithDir(sourceStateDir)
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		LastPrompt:          "move this session",
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)
	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, _, sourceCommonDir, err := stateStoreForWorktree(context.Background(), sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	_, _, targetCommonDir, err := stateStoreForWorktree(context.Background(), targetRepo)
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(sourceStateDir)
	if err != nil {
		t.Fatal(err)
	}
	restoreSourceStateDir := func() error {
		return os.Chmod(sourceStateDir, info.Mode().Perm())
	}
	if err := os.Chmod(sourceStateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := restoreSourceStateDir(); err != nil {
			t.Logf("restore source state dir permissions: %v", err)
		}
	})

	_, _, err = adoptFromExternalSessionStore(
		context.Background(),
		sourceStore,
		sourceRepo,
		sourceCommonDir,
		targetStore,
		targetCommonDir,
		sessionID,
		adoptOptions{Force: true},
	)
	if err := restoreSourceStateDir(); err != nil {
		t.Fatalf("restore source state dir permissions: %v", err)
	}
	if err == nil {
		t.Fatal("adoptFromExternalSessionStore succeeded, want source-retire failure")
	}
	if !strings.Contains(err.Error(), "retire source session state") {
		t.Fatalf("adoptFromExternalSessionStore error = %v, want source-retire failure", err)
	}

	loadedTarget, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedTarget != nil {
		t.Fatalf("target state after rollback = %#v, want nil", loadedTarget)
	}
}

func TestSessionAdopt_ClearsSourceOwner(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-clear-owner"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		Owner:               &proclive.Identity{PID: os.Getpid(), Start: "source-owner"},
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil {
		t.Fatal("expected adopted session state in target repo")
	}
	if adopted.Owner != nil {
		t.Fatalf("Owner = %#v, want nil so source process liveness cannot finalize adopted session", adopted.Owner)
	}
}

func TestSessionAdopt_RejectsUnexpectedSourceTranscriptPath(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-reject-transcript"
	transcriptPath := filepath.Join(t.TempDir(), sessionID+".jsonl")
	if err := os.WriteFile(transcriptPath, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	lastInteraction := time.Now().Add(-1 * time.Minute)
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		TranscriptPath:      transcriptPath,
		LastPrompt:          "update target file",
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err == nil {
		t.Fatal("runAdopt succeeded, want transcript-path refusal")
	}
	if !strings.Contains(err.Error(), "unexpected transcript path") {
		t.Fatalf("runAdopt error = %v, want unexpected transcript path", err)
	}

	targetStore, storeErr := session.NewStateStore(context.Background())
	if storeErr != nil {
		t.Fatal(storeErr)
	}
	adopted, loadErr := targetStore.Load(context.Background(), sessionID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if adopted != nil {
		t.Fatalf("target state was written despite transcript-path refusal: %#v", adopted)
	}
}

func TestSessionAdopt_ExternalStoreRejectsSourceEndedAfterInitialSelection(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-external-source-stale"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := selectAdoptSourceSession(context.Background(), sourceStore, sourceRepo, sessionID); err != nil {
		t.Fatalf("initial source selection failed: %v", err)
	}

	endedAt := time.Now()
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		EndedAt:             &endedAt,
		Phase:               session.PhaseIdle,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)
	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, _, sourceCommonDir, err := stateStoreForWorktree(context.Background(), sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	_, _, targetCommonDir, err := stateStoreForWorktree(context.Background(), targetRepo)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = adoptFromExternalSessionStore(
		context.Background(),
		sourceStore,
		sourceRepo,
		sourceCommonDir,
		targetStore,
		targetCommonDir,
		sessionID,
		adoptOptions{Force: true},
	)
	if err == nil {
		t.Fatal("adoptFromExternalSessionStore succeeded from stale ended source, want refusal")
	}
	if !strings.Contains(err.Error(), "ended or fully condensed") {
		t.Fatalf("adoptFromExternalSessionStore error = %v, want ended-session refusal", err)
	}
}

func TestSessionAdopt_ExternalStoreChecksTargetStateAfterLockWait(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-external-target-race"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)
	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, _, sourceCommonDir, err := stateStoreForWorktree(context.Background(), sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	_, _, targetCommonDir, err := stateStoreForWorktree(context.Background(), targetRepo)
	if err != nil {
		t.Fatal(err)
	}

	lockPath := filepath.Join(targetCommonDir, "entire-session-locks", sessionID+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o750); err != nil {
		t.Fatal(err)
	}
	release, err := flock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, adoptErr := adoptFromExternalSessionStore(
			context.Background(),
			sourceStore,
			sourceRepo,
			sourceCommonDir,
			targetStore,
			targetCommonDir,
			sessionID,
			adoptOptions{},
		)
		done <- adoptErr
	}()

	select {
	case err := <-done:
		release()
		t.Fatalf("adoptFromExternalSessionStore finished before target lock released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := targetStore.Save(context.Background(), &session.State{
		SessionID:    sessionID,
		AgentType:    agent.AgentTypeClaudeCode,
		StartedAt:    time.Now(),
		Phase:        session.PhaseActive,
		BaseCommit:   testutil.GetHeadHash(t, targetRepo),
		WorktreePath: targetRepo,
		LastPrompt:   "concurrent target state",
	}); err != nil {
		release()
		t.Fatal(err)
	}
	release()

	err = <-done
	if err == nil {
		t.Fatal("adoptFromExternalSessionStore succeeded, want existing target refusal")
	}
	if !strings.Contains(err.Error(), "already tracked in this repo") {
		t.Fatalf("adoptFromExternalSessionStore error = %v, want existing-state refusal", err)
	}

	loaded, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.LastPrompt != "concurrent target state" {
		t.Fatalf("target state LastPrompt = %q, want concurrent target state", loaded.LastPrompt)
	}
}

func TestSessionAdopt_EnablesPrepareCommitMsgTrailer(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-trailer-001"
	targetRelPath := "src/feature.go"
	targetAbsPath := filepath.Join(targetRepo, targetRelPath)

	transcriptPath := claudeAdoptTranscriptPath(t, sourceRepo, sessionID)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o750); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"human","message":{"content":"write feature.go"}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":"` + targetAbsPath + `","content":"package src\n"}}]}}
`
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-3 * time.Minute)
	if err := os.Chtimes(transcriptPath, stale, stale); err != nil {
		t.Fatal(err)
	}

	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		TranscriptPath:      transcriptPath,
		LastPrompt:          "write feature.go",
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, targetRelPath, "package src\n")
	testutil.GitAdd(t, targetRepo, targetRelPath)
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	commitMsgFile := filepath.Join(targetRepo, "COMMIT_EDITMSG")
	if err := os.WriteFile(commitMsgFile, []byte("add feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := strategy.NewManualCommitStrategy().PrepareCommitMsg(context.Background(), commitMsgFile, ""); err != nil {
		t.Fatalf("PrepareCommitMsg failed: %v", err)
	}

	content, err := os.ReadFile(commitMsgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "Entire-Checkpoint:") {
		t.Fatalf("commit message = %q, want Entire-Checkpoint trailer", string(content))
	}
}

func TestSessionAdopt_IdleSourceSurvivesPrepareCommitMsgTrailer(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-idle-source"
	targetRelPath := "src/idle.go"
	targetAbsPath := filepath.Join(targetRepo, targetRelPath)
	transcriptPath := claudeAdoptTranscriptPath(t, sourceRepo, sessionID)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o750); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"human","message":{"content":"write idle.go"}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":"` + targetAbsPath + `","content":"package src\n"}}]}}
`
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseIdle,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		TranscriptPath:      transcriptPath,
		LastPrompt:          "write idle.go",
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, targetRelPath, "package src\n")
	testutil.GitAdd(t, targetRepo, targetRelPath)
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil {
		t.Fatal("expected adopted session state")
	}
	if adopted.Phase != session.PhaseActive {
		t.Fatalf("Phase = %q, want active so commit hooks do not sweep adopted state", adopted.Phase)
	}
	if adopted.EndedAt != nil {
		t.Fatalf("EndedAt = %v, want nil", adopted.EndedAt)
	}

	commitMsgFile := filepath.Join(targetRepo, "COMMIT_EDITMSG")
	if err := os.WriteFile(commitMsgFile, []byte("add idle feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := strategy.NewManualCommitStrategy().PrepareCommitMsg(context.Background(), commitMsgFile, ""); err != nil {
		t.Fatalf("PrepareCommitMsg failed: %v", err)
	}
	content, err := os.ReadFile(commitMsgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "Entire-Checkpoint:") {
		t.Fatalf("commit message = %q, want Entire-Checkpoint trailer", string(content))
	}
}

func TestSessionAdopt_RejectsEndedAtSourceSession(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-ended-at"
	endedAt := time.Now().Add(-30 * time.Second)
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		EndedAt:             &endedAt,
		Phase:               session.PhaseIdle,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err == nil {
		t.Fatal("runAdopt succeeded, want ended-session refusal")
	}
	if !strings.Contains(err.Error(), "ended or fully condensed") {
		t.Fatalf("runAdopt error = %v, want ended-session refusal", err)
	}

	_, err = selectAdoptSourceSession(context.Background(), sourceStore, sourceRepo, "")
	if err == nil {
		t.Fatal("selectAdoptSourceSession succeeded, want no recent active sessions")
	}
	if !strings.Contains(err.Error(), "no recent active sessions") {
		t.Fatalf("selectAdoptSourceSession error = %v, want no recent active sessions", err)
	}
}

func TestSessionAdopt_ResetsSourceCheckpointWindow(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-reset-window"
	targetRelPath := "src/feature.go"
	targetAbsPath := filepath.Join(targetRepo, targetRelPath)

	transcriptPath := claudeAdoptTranscriptPath(t, sourceRepo, sessionID)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o750); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"human","message":{"content":"first source prompt"},"uuid":"source-user"}
{"type":"assistant","message":{"content":"source response"},"uuid":"source-assistant"}
{"type":"human","message":{"content":"write target feature"},"uuid":"target-user"}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":"` + targetAbsPath + `","content":"package src\n"}}]},"uuid":"target-assistant"}
`
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:                   sessionID,
		AgentType:                   agent.AgentTypeClaudeCode,
		StartedAt:                   time.Now().Add(-5 * time.Minute),
		LastInteractionTime:         &lastInteraction,
		Phase:                       session.PhaseActive,
		BaseCommit:                  testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:                sourceRepo,
		TranscriptPath:              transcriptPath,
		LastPrompt:                  "write target feature",
		StepCount:                   4,
		SessionDurationMs:           120_000,
		SessionTurnCount:            7,
		ContextTokens:               42_000,
		ContextWindowSize:           200_000,
		CheckpointTranscriptStart:   2,
		CheckpointTranscriptSize:    1234,
		CondensedTranscriptLines:    2, //nolint:staticcheck // legacy field, asserted so migration keeps working
		TranscriptLinesAtStart:      2, //nolint:staticcheck // legacy field, asserted so migration keeps working
		TranscriptIdentifierAtStart: "source-assistant",
		TurnID:                      "source-turn",
		TurnCheckpointIDs:           []string{"abc123def456"},
		LastCheckpointID:            id.MustCheckpointID("abc123def456"),
		CheckpointIDs:               []id.CheckpointID{id.MustCheckpointID("0a0b0c0d0e0f"), id.MustCheckpointID("abc123def456")},
		CondensationAttempt: &session.CondensationAttempt{
			CheckpointID:    id.MustCheckpointID("fedcba987654"),
			RecoveryPending: true,
		},
		CheckpointTokenUsage:     &agent.TokenUsage{InputTokens: 100, OutputTokens: 25, APICallCount: 1},
		PromptWindowBase:         3,
		PromptWindowResetPending: true,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, targetRelPath, "package src\n")
	testutil.GitAdd(t, targetRepo, targetRelPath)
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil {
		t.Fatal("expected adopted session state in target repo")
	}
	if adopted.StepCount != 0 {
		t.Fatalf("StepCount = %d, want 0 for first target checkpoint", adopted.StepCount)
	}
	if adopted.CheckpointTranscriptStart != 0 {
		t.Fatalf("CheckpointTranscriptStart = %d, want 0", adopted.CheckpointTranscriptStart)
	}
	if adopted.CheckpointTranscriptSize != 0 {
		t.Fatalf("CheckpointTranscriptSize = %d, want 0", adopted.CheckpointTranscriptSize)
	}
	if adopted.TranscriptIdentifierAtStart != "" {
		t.Fatalf("TranscriptIdentifierAtStart = %q, want empty", adopted.TranscriptIdentifierAtStart)
	}
	if adopted.SessionDurationMs != 120_000 {
		t.Fatalf("SessionDurationMs = %d, want preserved source duration", adopted.SessionDurationMs)
	}
	if adopted.SessionTurnCount != 7 {
		t.Fatalf("SessionTurnCount = %d, want preserved source turn count", adopted.SessionTurnCount)
	}
	if adopted.ContextTokens != 42_000 {
		t.Fatalf("ContextTokens = %d, want preserved source context tokens", adopted.ContextTokens)
	}
	if adopted.ContextWindowSize != 200_000 {
		t.Fatalf("ContextWindowSize = %d, want preserved source context window size", adopted.ContextWindowSize)
	}
	if adopted.PromptWindowBase != adopted.SessionTurnCount {
		t.Fatalf("PromptWindowBase = %d, want current SessionTurnCount %d", adopted.PromptWindowBase, adopted.SessionTurnCount)
	}
	if adopted.PromptWindowResetPending {
		t.Fatal("PromptWindowResetPending = true, want false for adopted target window")
	}
	if len(adopted.TurnCheckpointIDs) != 0 {
		t.Fatalf("TurnCheckpointIDs = %v, want empty", adopted.TurnCheckpointIDs)
	}
	if adopted.TurnID != "" {
		t.Fatalf("TurnID = %q, want empty target-local turn ID", adopted.TurnID)
	}
	if !adopted.LastCheckpointID.IsEmpty() {
		t.Fatalf("LastCheckpointID = %s, want empty", adopted.LastCheckpointID.String())
	}
	// Adopted from another repository: the checkpoint list starts afresh
	// (TestSessionAdopt_CrossRepoStartsAFreshCheckpointList).
	if len(adopted.CheckpointIDs) != 0 {
		t.Fatalf("CheckpointIDs = %v, want none after a cross-repository adopt", adopted.CheckpointIDs)
	}
	if adopted.CondensationAttempt != nil {
		t.Fatalf("CondensationAttempt = %#v, want nil", adopted.CondensationAttempt)
	}
	// Token accounting continues from the source's last checkpoint: the
	// retired source never condenses its pending tokens, so the target does.
	if adopted.CheckpointTokenUsage == nil || adopted.CheckpointTokenUsage.InputTokens != 100 || adopted.CheckpointTokenUsage.OutputTokens != 25 {
		t.Fatalf("CheckpointTokenUsage = %#v, want the source's pending 100/25", adopted.CheckpointTokenUsage)
	}
	if adopted.TokenStart() != 2 {
		t.Fatalf("TokenStart = %d, want the source's 2 so checkpointed turns are not recounted", adopted.TokenStart())
	}

	commitMsgFile := filepath.Join(targetRepo, "COMMIT_EDITMSG")
	if err := os.WriteFile(commitMsgFile, []byte("add target feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := strategy.NewManualCommitStrategy().PrepareCommitMsg(context.Background(), commitMsgFile, ""); err != nil {
		t.Fatalf("PrepareCommitMsg failed: %v", err)
	}
	content, err := os.ReadFile(commitMsgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "Entire-Checkpoint:") {
		t.Fatalf("commit message = %q, want Entire-Checkpoint trailer", string(content))
	}
}

func TestSessionAdopt_ClearsLegacyTranscriptOffsets(t *testing.T) {
	targetRepo := setupAdoptRepo(t)
	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	adopted, _, err := buildAdoptedSessionState(context.Background(), &session.State{
		SessionID:                 "test-adopt-legacy-offsets",
		AgentType:                 agent.AgentTypeClaudeCode,
		StartedAt:                 time.Now().Add(-5 * time.Minute),
		Phase:                     session.PhaseActive,
		BaseCommit:                "source-head",
		WorktreePath:              "/source/repo",
		CheckpointTranscriptStart: 9,
		CondensedTranscriptLines:  9, //nolint:staticcheck // legacy field, asserted so migration keeps working
		TranscriptLinesAtStart:    9, //nolint:staticcheck // legacy field, asserted so migration keeps working
	}, adoptAgentHome{}, "")
	if err != nil {
		t.Fatalf("buildAdoptedSessionState failed: %v", err)
	}
	if adopted.CheckpointTranscriptStart != 0 {
		t.Fatalf("CheckpointTranscriptStart = %d, want 0", adopted.CheckpointTranscriptStart)
	}

	encoded, err := json.Marshal(adopted)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("condensed_transcript_lines")) {
		t.Fatalf("adopted state JSON contains condensed_transcript_lines: %s", encoded)
	}
	if bytes.Contains(encoded, []byte("transcript_lines_at_start")) {
		t.Fatalf("adopted state JSON contains transcript_lines_at_start: %s", encoded)
	}
}

// TestSessionAdopt_KeepsSourceSubagentBaseline: adoption retires the source
// session, which never condenses again, so subagent tokens it used after its
// last checkpoint must be counted by the first adopted checkpoint. The adopted
// state keeps the source's baseline (its last checkpoint) rather than
// re-baselining to the current cumulative, which would drop them.
func TestSessionAdopt_KeepsSourceSubagentBaseline(t *testing.T) {
	for _, tc := range []struct {
		name           string
		sourceBaseline *agent.TokenUsage
		wantIn         int
		wantOut        int
	}{
		// Source never condensed: no subagent tokens are checkpointed yet, so
		// the first adopted checkpoint counts all of them.
		{name: "never-condensed-source", sourceBaseline: nil, wantIn: 500, wantOut: 250},
		// Source condensed earlier: only growth since that checkpoint counts.
		{name: "previously-condensed-source", sourceBaseline: &agent.TokenUsage{InputTokens: 200, OutputTokens: 100, APICallCount: 2}, wantIn: 300, wantOut: 150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetRepo := setupAdoptRepo(t)
			testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
			t.Chdir(targetRepo)

			adopted, _, err := buildAdoptedSessionState(context.Background(), &session.State{
				SessionID:    "test-adopt-subagent-baseline-" + tc.name,
				AgentType:    agent.AgentTypeClaudeCode,
				StartedAt:    time.Now().Add(-5 * time.Minute),
				Phase:        session.PhaseActive,
				BaseCommit:   "source-head",
				WorktreePath: "/source/repo",
				TokenUsage: &agent.TokenUsage{
					InputTokens:    1000,
					OutputTokens:   500,
					APICallCount:   10,
					SubagentTokens: &agent.TokenUsage{InputTokens: 500, OutputTokens: 250, APICallCount: 5},
				},
				SubagentTokensBaseline: tc.sourceBaseline,
			}, adoptAgentHome{}, "")
			if err != nil {
				t.Fatalf("buildAdoptedSessionState failed: %v", err)
			}

			delta := types.SubtractTokenUsage(adopted.TokenUsage.SubagentTokens, adopted.SubagentTokensBaseline)
			if delta.InputTokens != tc.wantIn || delta.OutputTokens != tc.wantOut {
				t.Fatalf("first post-adopt subagent delta = %#v, want %d/%d", delta, tc.wantIn, tc.wantOut)
			}
		})
	}
}

func TestSessionAdopt_PreservesReviewAndInvestigateMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind session.Kind
	}{
		{name: "review", kind: session.KindAgentReview},
		{name: "investigate", kind: session.KindAgentInvestigate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetRepo := setupAdoptRepo(t)
			testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
			t.Chdir(targetRepo)

			adopted, _, err := buildAdoptedSessionState(context.Background(), &session.State{
				SessionID:         "test-adopt-kind-" + tc.name,
				AgentType:         agent.AgentTypeClaudeCode,
				StartedAt:         time.Now().Add(-5 * time.Minute),
				Phase:             session.PhaseActive,
				Kind:              tc.kind,
				ReviewSkills:      []string{"/review"},
				ReviewPrompt:      "review this branch",
				InvestigateRunID:  "abcdef012345",
				InvestigateTopic:  "Why is adoption misclassified?",
				BaseCommit:        "source-head",
				WorktreePath:      "/source/repo",
				LastCheckpointID:  id.MustCheckpointID("abc123def456"),
				TurnCheckpointIDs: []string{"abc123def456"},
				PromptWindowBase:  3,
				SessionTurnCount:  7,
				AttachedManually:  true,
			}, adoptAgentHome{}, "")
			if err != nil {
				t.Fatalf("buildAdoptedSessionState failed: %v", err)
			}

			if adopted.Kind != tc.kind {
				t.Fatalf("Kind = %q, want %q", adopted.Kind, tc.kind)
			}
			if len(adopted.ReviewSkills) != 1 || adopted.ReviewSkills[0] != "/review" {
				t.Fatalf("ReviewSkills = %v, want [/review]", adopted.ReviewSkills)
			}
			if adopted.ReviewPrompt != "review this branch" {
				t.Fatalf("ReviewPrompt = %q, want review prompt", adopted.ReviewPrompt)
			}
			if adopted.InvestigateRunID != "abcdef012345" {
				t.Fatalf("InvestigateRunID = %q, want source run ID", adopted.InvestigateRunID)
			}
			if adopted.InvestigateTopic != "Why is adoption misclassified?" {
				t.Fatalf("InvestigateTopic = %q, want source topic", adopted.InvestigateTopic)
			}
		})
	}
}

func TestSessionAdopt_CloneSourceStateDoesNotShareMutableFields(t *testing.T) {
	lastInteraction := time.Now().Add(-1 * time.Minute)
	endedAt := time.Now()
	source := &session.State{
		SessionID:           "test-adopt-deep-copy",
		StartedAt:           time.Now().Add(-5 * time.Minute),
		EndedAt:             &endedAt,
		LastInteractionTime: &lastInteraction,
		ReviewSkills:        []string{"/review"},
		TurnCheckpointIDs:   []string{"source-checkpoint"},
		FilesTouched:        []string{"source.txt"},
		TaskRecords: []session.TaskRecord{{
			ToolUseID:              "toolu_1",
			DeclaredTranscriptPath: "source.jsonl",
			Files:                  []string{"task.txt"},
			TokenUsage:             &agent.TokenUsage{InputTokens: 5},
		}},
		SubagentInventory: []session.SubagentInventoryEntry{{AgentID: "child", ObservedTurnIDs: []string{"turn-1"}}},
		TokenUsage: &agent.TokenUsage{
			InputTokens: 1,
			SubagentTokens: &agent.TokenUsage{
				OutputTokens: 2,
			},
		},
		SkillEvents: []agent.SkillEvent{
			{
				ID: "skill-event",
				TranscriptAnchor: &agent.SkillEventTranscriptAnchor{
					EntryIDs: []string{"entry-1"},
				},
				Native: map[string]string{"tool": "skill"},
			},
		},
	}

	source.TokenLedger = &session.TokenLedger{Active: true, Main: &agent.TokenUsage{InputTokens: 10}, Children: map[string]*agent.TokenUsage{"child": {InputTokens: 5}}}
	adopted := cloneAdoptSourceState(source)
	adopted.TokenLedger.Main.InputTokens = 99
	adopted.TokenLedger.Children["child"].InputTokens = 99
	*adopted.EndedAt = endedAt.Add(1 * time.Hour)
	*adopted.LastInteractionTime = lastInteraction.Add(1 * time.Hour)
	adopted.ReviewSkills[0] = "/changed"
	adopted.TurnCheckpointIDs[0] = "changed-checkpoint"
	adopted.TaskRecords[0].DeclaredTranscriptPath = ""
	adopted.TaskRecords[0].Files[0] = "changed-task.txt"
	adopted.TaskRecords[0].TokenUsage.InputTokens = 99
	adopted.SubagentInventory[0].ObservedTurnIDs[0] = "changed-turn"
	adopted.FilesTouched[0] = "changed-source.txt"
	adopted.TokenUsage.SubagentTokens.OutputTokens = 99
	adopted.SkillEvents[0].TranscriptAnchor.EntryIDs[0] = "changed-entry"
	adopted.SkillEvents[0].Native["tool"] = "changed-skill"

	if source.TokenLedger.Main.InputTokens != 10 || source.TokenLedger.Children["child"].InputTokens != 5 {
		t.Fatalf("source TokenLedger was mutated: %+v", source.TokenLedger)
	}
	if !source.EndedAt.Equal(endedAt) {
		t.Fatalf("source EndedAt was mutated: %v", source.EndedAt)
	}
	if !source.LastInteractionTime.Equal(lastInteraction) {
		t.Fatalf("source LastInteractionTime was mutated: %v", source.LastInteractionTime)
	}
	if source.ReviewSkills[0] != "/review" {
		t.Fatalf("source ReviewSkills = %v, want unchanged", source.ReviewSkills)
	}
	if source.TurnCheckpointIDs[0] != "source-checkpoint" {
		t.Fatalf("source TurnCheckpointIDs = %v, want unchanged", source.TurnCheckpointIDs)
	}
	if source.FilesTouched[0] != "source.txt" {
		t.Fatalf("source FilesTouched = %v, want unchanged", source.FilesTouched)
	}
	if record := source.TaskRecords[0]; record.DeclaredTranscriptPath != "source.jsonl" ||
		record.Files[0] != "task.txt" || record.TokenUsage.InputTokens != 5 {
		t.Fatalf("source TaskRecords = %+v, want unchanged", source.TaskRecords)
	}
	if source.SubagentInventory[0].ObservedTurnIDs[0] != "turn-1" {
		t.Fatalf("source SubagentInventory = %+v, want unchanged", source.SubagentInventory)
	}
	if source.TokenUsage.SubagentTokens.OutputTokens != 2 {
		t.Fatalf("source TokenUsage.SubagentTokens.OutputTokens = %d, want unchanged", source.TokenUsage.SubagentTokens.OutputTokens)
	}
	if source.SkillEvents[0].TranscriptAnchor.EntryIDs[0] != "entry-1" {
		t.Fatalf("source SkillEvents entry IDs = %v, want unchanged", source.SkillEvents[0].TranscriptAnchor.EntryIDs)
	}
	if source.SkillEvents[0].Native["tool"] != "skill" {
		t.Fatalf("source SkillEvents native = %v, want unchanged", source.SkillEvents[0].Native)
	}
}

func TestSessionAdopt_FromSubdirectoryReadsSourceStore(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sourceSubdir := filepath.Join(sourceRepo, "nested", "dir")
	if err := os.MkdirAll(sourceSubdir, 0o750); err != nil {
		t.Fatal(err)
	}

	sessionID := "test-adopt-from-subdir"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err := runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceSubdir,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed from source subdir: %v", err)
	}
}

func TestSessionAdopt_FiltersSharedSourceStoreByFromWorktree(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	siblingWorktree := filepath.Join(t.TempDir(), "sibling-worktree")
	runAdoptGit(t, sourceRepo, "worktree", "add", siblingWorktree, "-b", "sibling-worktree")
	resolvedSiblingWorktree, err := filepath.EvalSymlinks(siblingWorktree)
	if err != nil {
		t.Fatal(err)
	}
	siblingWorktree = resolvedSiblingWorktree
	t.Cleanup(func() {
		runAdoptGit(t, sourceRepo, "worktree", "remove", siblingWorktree, "--force")
	})
	targetRepo := setupAdoptRepo(t)

	sourceWorktreeID, err := paths.GetWorktreeID(sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	siblingWorktreeID, err := paths.GetWorktreeID(siblingWorktree)
	if err != nil {
		t.Fatal(err)
	}

	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           "source-worktree-session",
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		WorktreeID:          sourceWorktreeID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           "sibling-worktree-session",
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, siblingWorktree),
		WorktreePath:        siblingWorktree,
		WorktreeID:          siblingWorktreeID,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)

	var out bytes.Buffer
	err = runAdopt(context.Background(), &out, "", adoptOptions{
		FromWorktree: sourceRepo,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), "source-worktree-session")
	if err != nil {
		t.Fatal(err)
	}
	if adopted == nil {
		t.Fatal("expected source worktree session to be adopted")
	}
	if wrong, err := targetStore.Load(context.Background(), "sibling-worktree-session"); err != nil {
		t.Fatal(err)
	} else if wrong != nil {
		t.Fatalf("adopted sibling worktree session unexpectedly: %#v", wrong)
	}
}

func TestSessionAdopt_RejectsSourceSessionWithoutWorktreeMetadata(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)

	sessionID := "missing-worktree-metadata"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
	}); err != nil {
		t.Fatal(err)
	}

	_, err := selectAdoptSourceSession(context.Background(), sourceStore, sourceRepo, sessionID)
	if err == nil {
		t.Fatal("selectAdoptSourceSession succeeded for explicit session without worktree metadata, want refusal")
	}
	if !strings.Contains(err.Error(), "belongs to") || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("selectAdoptSourceSession error = %v, want missing-worktree ownership refusal", err)
	}

	_, err = selectAdoptSourceSession(context.Background(), sourceStore, sourceRepo, "")
	if err == nil {
		t.Fatal("selectAdoptSourceSession auto-selected session without worktree metadata, want no candidate")
	}
	if !strings.Contains(err.Error(), "no recent active sessions") {
		t.Fatalf("selectAdoptSourceSession error = %v, want no recent active sessions", err)
	}
}

func TestStateStoreForWorktreeIgnoresGitStderrOnSuccess(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("uses a POSIX shell script fake git")
	}

	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	script := `#!/bin/sh
printf 'advice: noisy git warning\n' >&2
printf '%s\n%s\n' "$FAKE_WORKTREE_ROOT" "$FAKE_GIT_COMMON_DIR"
`
	if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sourceRoot := filepath.Join(t.TempDir(), "source")
	commonDir := filepath.Join(t.TempDir(), "common.git")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_WORKTREE_ROOT", sourceRoot)
	t.Setenv("FAKE_GIT_COMMON_DIR", commonDir)

	_, gotSourceRoot, gotCommonDir, err := stateStoreForWorktree(context.Background(), ".")
	if err != nil {
		t.Fatalf("stateStoreForWorktree failed: %v", err)
	}
	if gotSourceRoot != sourceRoot {
		t.Fatalf("sourceRoot = %q, want %q", gotSourceRoot, sourceRoot)
	}
	if gotCommonDir != filepath.Clean(commonDir) {
		t.Fatalf("commonDir = %q, want %q", gotCommonDir, filepath.Clean(commonDir))
	}
}

func TestStateStoreForWorktreePreservesGitCommonDirSymlink(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("uses a POSIX shell script fake git")
	}

	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	script := `#!/bin/sh
printf '%s\n%s\n' "$FAKE_WORKTREE_ROOT" "$FAKE_GIT_COMMON_DIR"
`
	if err := os.WriteFile(fakeGit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sourceRoot := filepath.Join(t.TempDir(), "source")
	realCommonDir := filepath.Join(t.TempDir(), "real-common.git")
	if err := os.MkdirAll(realCommonDir, 0o750); err != nil {
		t.Fatal(err)
	}
	commonDirLink := filepath.Join(t.TempDir(), "common-link.git")
	if err := os.Symlink(realCommonDir, commonDirLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_WORKTREE_ROOT", sourceRoot)
	t.Setenv("FAKE_GIT_COMMON_DIR", commonDirLink)

	_, _, gotCommonDir, err := stateStoreForWorktree(context.Background(), ".")
	if err != nil {
		t.Fatalf("stateStoreForWorktree failed: %v", err)
	}
	if gotCommonDir != filepath.Clean(commonDirLink) {
		t.Fatalf("commonDir = %q, want git-reported symlink path %q", gotCommonDir, filepath.Clean(commonDirLink))
	}
}

func TestSameAdoptStoreCanonicalizesGitCommonDirSymlinks(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlink path canonicalization is POSIX-only in this test")
	}

	realCommonDir := filepath.Join(t.TempDir(), "real-common.git")
	if err := os.MkdirAll(realCommonDir, 0o750); err != nil {
		t.Fatal(err)
	}
	commonDirLink := filepath.Join(t.TempDir(), "common-link.git")
	if err := os.Symlink(realCommonDir, commonDirLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if !sameAdoptStore(commonDirLink, realCommonDir) {
		t.Fatalf("sameAdoptStore(%q, %q) = false, want true", commonDirLink, realCommonDir)
	}
}

// An adopt from another repository starts a fresh checkpoint list: the
// session's earlier checkpoints are stored in the source repository, so the
// first checkpoint here records no predecessor rather than one this
// repository never receives. The retired source keeps its list.
func TestSessionAdopt_CrossRepoStartsAFreshCheckpointList(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-cross-repo-list"
	sourceList := []id.CheckpointID{id.MustCheckpointID("0a0b0c0d0e0f"), id.MustCheckpointID("abc123def456")}
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		CheckpointIDs:       sourceList,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)
	var out bytes.Buffer
	if err := runAdopt(context.Background(), &out, sessionID, adoptOptions{FromWorktree: sourceRepo, Force: true}); err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	targetStore, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil || adopted == nil {
		t.Fatalf("adopted state = %v, %v", adopted, err)
	}
	if len(adopted.CheckpointIDs) != 0 {
		t.Fatalf("CheckpointIDs = %v, want none after a cross-repository adopt", adopted.CheckpointIDs)
	}
	if prev := adopted.PreviousCheckpointIDFor(id.MustCheckpointID("111111111111")); !prev.IsEmpty() {
		t.Fatalf("first checkpoint here would follow %s, want none", prev)
	}
	retired, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil || retired == nil {
		t.Fatalf("retired source state = %v, %v", retired, err)
	}
	if !slices.Equal(retired.CheckpointIDs, sourceList) {
		t.Fatalf("retired source CheckpointIDs = %v, want its list %v kept", retired.CheckpointIDs, sourceList)
	}
}

// A --force adopt from another repository into one that already has a state
// for the session (adopted back after a round trip) keeps that repository's
// list: those checkpoints are stored here, so the next one follows them.
func TestSessionAdopt_CrossRepoKeepsTheTargetRepositorysList(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetRepo := setupAdoptRepo(t)

	sessionID := "test-adopt-cross-repo-round-trip"
	sourceList := []id.CheckpointID{id.MustCheckpointID("0a0b0c0d0e0f")}
	targetList := []id.CheckpointID{id.MustCheckpointID("abc123def456"), id.MustCheckpointID("123456abcdef")}
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		CheckpointIDs:       sourceList,
	}); err != nil {
		t.Fatal(err)
	}
	// The record this repository kept when the session was adopted away.
	ended := time.Now().Add(-3 * time.Minute)
	targetStore := session.NewStateStoreWithDir(filepath.Join(targetRepo, ".git", session.SessionStateDirName))
	if err := targetStore.Save(context.Background(), &session.State{
		SessionID:      sessionID,
		AgentType:      agent.AgentTypeClaudeCode,
		StartedAt:      time.Now().Add(-10 * time.Minute),
		EndedAt:        &ended,
		Phase:          session.PhaseEnded,
		FullyCondensed: true,
		BaseCommit:     testutil.GetHeadHash(t, targetRepo),
		WorktreePath:   targetRepo,
		CheckpointIDs:  targetList,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetRepo, "feature.txt", "agent change\n")
	t.Chdir(targetRepo)
	var out bytes.Buffer
	if err := runAdopt(context.Background(), &out, sessionID, adoptOptions{FromWorktree: sourceRepo, Force: true}); err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	adopted, err := targetStore.Load(context.Background(), sessionID)
	if err != nil || adopted == nil {
		t.Fatalf("adopted state = %v, %v", adopted, err)
	}
	if !slices.Equal(adopted.CheckpointIDs, targetList) {
		t.Fatalf("CheckpointIDs = %v, want this repository's list %v", adopted.CheckpointIDs, targetList)
	}
	if prev := adopted.PreviousCheckpointIDFor(id.MustCheckpointID("111111111111")); prev != targetList[1] {
		t.Fatalf("next checkpoint would follow %q, want %s", prev, targetList[1])
	}
}

// An adopt within the same repository (another worktree) keeps the
// checkpoint list: the session's checkpoints are this repository's, so its
// next checkpoint follows the last one.
func TestSessionAdopt_SameRepoKeepsTheCheckpointList(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetWorktree := filepath.Join(t.TempDir(), "target-worktree")
	runAdoptGit(t, sourceRepo, "worktree", "add", targetWorktree, "-b", "target-worktree")
	resolvedTargetWorktree, err := filepath.EvalSymlinks(targetWorktree)
	if err != nil {
		t.Fatal(err)
	}
	targetWorktree = resolvedTargetWorktree
	t.Cleanup(func() {
		runAdoptGit(t, sourceRepo, "worktree", "remove", targetWorktree, "--force")
	})
	sourceWorktreeID, err := paths.GetWorktreeID(sourceRepo)
	if err != nil {
		t.Fatal(err)
	}

	sessionID := "test-adopt-same-repo-list"
	sourceList := []id.CheckpointID{id.MustCheckpointID("0a0b0c0d0e0f"), id.MustCheckpointID("abc123def456")}
	lastInteraction := time.Now().Add(-1 * time.Minute)
	store := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := store.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		WorktreeID:          sourceWorktreeID,
		CheckpointIDs:       sourceList,
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetWorktree, "feature.txt", "agent change\n")
	t.Chdir(targetWorktree)
	var out bytes.Buffer
	if err := runAdopt(context.Background(), &out, sessionID, adoptOptions{FromWorktree: sourceRepo, Force: true}); err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	adopted, err := store.Load(context.Background(), sessionID)
	if err != nil || adopted == nil {
		t.Fatalf("adopted state = %v, %v", adopted, err)
	}
	if adopted.WorktreePath != targetWorktree {
		t.Fatalf("WorktreePath = %q, want the adopting worktree %q", adopted.WorktreePath, targetWorktree)
	}
	if !slices.Equal(adopted.CheckpointIDs, sourceList) {
		t.Fatalf("CheckpointIDs = %v, want the session's list %v kept", adopted.CheckpointIDs, sourceList)
	}
	if prev := adopted.PreviousCheckpointIDFor(id.MustCheckpointID("111111111111")); prev != sourceList[1] {
		t.Fatalf("next checkpoint would follow %q, want %s", prev, sourceList[1])
	}
}

func TestSessionAdopt_SameStoreReloadsSourceStateUnderLock(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetWorktree := filepath.Join(t.TempDir(), "target-worktree")
	runAdoptGit(t, sourceRepo, "worktree", "add", targetWorktree, "-b", "target-worktree")
	resolvedTargetWorktree, err := filepath.EvalSymlinks(targetWorktree)
	if err != nil {
		t.Fatal(err)
	}
	targetWorktree = resolvedTargetWorktree
	t.Cleanup(func() {
		runAdoptGit(t, sourceRepo, "worktree", "remove", targetWorktree, "--force")
	})

	sourceWorktreeID, err := paths.GetWorktreeID(sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	targetWorktreeID, err := paths.GetWorktreeID(targetWorktree)
	if err != nil {
		t.Fatal(err)
	}

	sessionID := "test-adopt-same-store-reload"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		WorktreeID:          sourceWorktreeID,
		LastPrompt:          "stale prompt",
		SessionTurnCount:    1,
	}); err != nil {
		t.Fatal(err)
	}
	staleSelected, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:           sessionID,
		AgentType:           agent.AgentTypeClaudeCode,
		StartedAt:           time.Now().Add(-5 * time.Minute),
		LastInteractionTime: &lastInteraction,
		Phase:               session.PhaseActive,
		BaseCommit:          testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:        sourceRepo,
		WorktreeID:          sourceWorktreeID,
		LastPrompt:          "fresh hook prompt",
		SessionTurnCount:    9,
		CheckpointIDs:       []id.CheckpointID{id.MustCheckpointID("0a0b0c0d0e0f")},
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetWorktree, "feature.txt", "agent change\n")
	testutil.GitAdd(t, targetWorktree, "feature.txt")
	t.Chdir(targetWorktree)

	adopted, _, err := adoptFromSameSessionStore(context.Background(), sourceRepo, staleSelected, adoptOptions{
		Force: true,
	})
	if err != nil {
		t.Fatalf("adoptFromSameSessionStore failed: %v", err)
	}
	if adopted.LastPrompt != "fresh hook prompt" {
		t.Fatalf("adopted LastPrompt = %q, want fresh hook prompt", adopted.LastPrompt)
	}
	if adopted.SessionTurnCount != 9 {
		t.Fatalf("adopted SessionTurnCount = %d, want fresh source value", adopted.SessionTurnCount)
	}

	loaded, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.WorktreePath != targetWorktree {
		t.Fatalf("WorktreePath = %q, want %q", loaded.WorktreePath, targetWorktree)
	}
	if loaded.WorktreeID != targetWorktreeID {
		t.Fatalf("WorktreeID = %q, want %q", loaded.WorktreeID, targetWorktreeID)
	}
	if loaded.LastPrompt != "fresh hook prompt" {
		t.Fatalf("loaded LastPrompt = %q, want fresh hook prompt", loaded.LastPrompt)
	}
	if loaded.SessionTurnCount != 9 {
		t.Fatalf("loaded SessionTurnCount = %d, want fresh source value", loaded.SessionTurnCount)
	}
	if want := []id.CheckpointID{id.MustCheckpointID("0a0b0c0d0e0f")}; !slices.Equal(loaded.CheckpointIDs, want) {
		t.Fatalf("loaded CheckpointIDs = %v, want the session's history %v kept", loaded.CheckpointIDs, want)
	}
}

func TestSessionAdopt_MovesSameStoreSessionIntoCurrentWorktree(t *testing.T) {
	sourceRepo := setupAdoptRepo(t)
	targetWorktree := filepath.Join(t.TempDir(), "target-worktree")
	runAdoptGit(t, sourceRepo, "worktree", "add", targetWorktree, "-b", "target-worktree")
	resolvedTargetWorktree, err := filepath.EvalSymlinks(targetWorktree)
	if err != nil {
		t.Fatal(err)
	}
	targetWorktree = resolvedTargetWorktree
	t.Cleanup(func() {
		runAdoptGit(t, sourceRepo, "worktree", "remove", targetWorktree, "--force")
	})

	sourceWorktreeID, err := paths.GetWorktreeID(sourceRepo)
	if err != nil {
		t.Fatal(err)
	}
	targetWorktreeID, err := paths.GetWorktreeID(targetWorktree)
	if err != nil {
		t.Fatal(err)
	}

	sessionID := "test-adopt-same-store"
	lastInteraction := time.Now().Add(-1 * time.Minute)
	sourceStore := session.NewStateStoreWithDir(filepath.Join(sourceRepo, ".git", session.SessionStateDirName))
	if err := sourceStore.Save(context.Background(), &session.State{
		SessionID:                 sessionID,
		AgentType:                 agent.AgentTypeClaudeCode,
		StartedAt:                 time.Now().Add(-5 * time.Minute),
		LastInteractionTime:       &lastInteraction,
		Phase:                     session.PhaseActive,
		BaseCommit:                testutil.GetHeadHash(t, sourceRepo),
		WorktreePath:              sourceRepo,
		WorktreeID:                sourceWorktreeID,
		StepCount:                 4,
		CheckpointTranscriptStart: 2,
		LastCheckpointID:          id.MustCheckpointID("abc123def456"),
	}); err != nil {
		t.Fatal(err)
	}

	testutil.WriteFile(t, targetWorktree, "feature.txt", "agent change\n")
	testutil.GitAdd(t, targetWorktree, "feature.txt")
	t.Chdir(targetWorktree)

	var out bytes.Buffer
	err = runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
	})
	if err == nil {
		t.Fatal("runAdopt succeeded without --force, want existing same-store state refusal")
	}
	if !strings.Contains(err.Error(), "already tracked in this repo") {
		t.Fatalf("runAdopt error = %v, want existing-state refusal", err)
	}

	loaded, err := sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.WorktreePath != sourceRepo {
		t.Fatalf("WorktreePath changed without --force: %q", loaded.WorktreePath)
	}

	err = runAdopt(context.Background(), &out, sessionID, adoptOptions{
		FromWorktree: sourceRepo,
		Force:        true,
	})
	if err != nil {
		t.Fatalf("runAdopt failed: %v", err)
	}

	loaded, err = sourceStore.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.WorktreePath != targetWorktree {
		t.Fatalf("WorktreePath = %q, want %q", loaded.WorktreePath, targetWorktree)
	}
	if loaded.WorktreeID != targetWorktreeID {
		t.Fatalf("WorktreeID = %q, want %q", loaded.WorktreeID, targetWorktreeID)
	}
	if loaded.BaseCommit != testutil.GetHeadHash(t, targetWorktree) {
		t.Fatalf("BaseCommit = %q, want target HEAD", loaded.BaseCommit)
	}
	if loaded.StepCount != 0 {
		t.Fatalf("StepCount = %d, want reset target-local checkpoint state", loaded.StepCount)
	}
	if loaded.CheckpointTranscriptStart != 0 {
		t.Fatalf("CheckpointTranscriptStart = %d, want reset target-local transcript window", loaded.CheckpointTranscriptStart)
	}
	if !loaded.LastCheckpointID.IsEmpty() {
		t.Fatalf("LastCheckpointID = %s, want empty target-local checkpoint ID", loaded.LastCheckpointID.String())
	}

	commitMsgFile := filepath.Join(targetWorktree, "COMMIT_EDITMSG")
	if err := os.WriteFile(commitMsgFile, []byte("add same-store feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := strategy.NewManualCommitStrategy().PrepareCommitMsg(context.Background(), commitMsgFile, ""); err != nil {
		t.Fatalf("PrepareCommitMsg failed: %v", err)
	}
	content, err := os.ReadFile(commitMsgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "Entire-Checkpoint:") {
		t.Fatalf("commit message = %q, want Entire-Checkpoint trailer", string(content))
	}
}

func setupAdoptRepo(t *testing.T) string {
	t.Helper()

	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	testutil.WriteFile(t, repoDir, "init.txt", "init\n")
	testutil.GitAdd(t, repoDir, "init.txt")
	testutil.GitCommit(t, repoDir, "init")
	enableEntire(t, repoDir)
	realRepoDir, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	return realRepoDir
}

func claudeAdoptTranscriptPath(t *testing.T, sourceRepo, sessionID string) string {
	t.Helper()

	transcriptDir := filepath.Join(sourceRepo, ".claude", "projects", "adopt-test")
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", transcriptDir)
	return filepath.Join(transcriptDir, sessionID+".jsonl")
}

func runAdoptGit(t *testing.T, dir string, args ...string) {
	t.Helper()

	testutil.RunGit(t, dir, args...)
}

// A session of an external agent can move, and to another repository only with
// the user's agreement, because its whole transcript goes along.
func TestSessionAdopt_ExternalAgent(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	// Agents found on PATH stay registered, so other tests would see this one.
	const child, name = "ENTIRE_TEST_ADOPT_EXTERNAL", "adopttest-agent"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "PASS") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	source, other := setupAdoptRepo(t), setupAdoptRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	testutil.RunGit(t, source, "worktree", "add", "-q", "-b", "side", worktree)
	for _, dir := range []string{other, worktree} {
		testutil.WriteFile(t, dir, ".entire/settings.local.json", `{"enabled":true,"external_agents":true}`)
	}
	bin, transcripts := t.TempDir(), t.TempDir()
	script := `#!/bin/sh
case "$1" in
  info) echo '{"protocol_version":1,"name":"` + name + `","type":"Adopt Test Agent","description":"x","protected_dirs":[],"hook_names":[],"capabilities":{}}' ;;
  get-session-dir) echo '{"session_dir":"` + transcripts + `"}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "entire-agent-"+name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	store := session.NewStateStoreWithDir(filepath.Join(source, ".git", session.SessionStateDirName))
	now := time.Now()
	for id, agentType := range map[string]types.AgentType{"s1": "Adopt Test Agent", "s2": "Adopt Test Agent", "untyped": ""} {
		if err := store.Save(t.Context(), &session.State{
			SessionID: id, AgentType: agentType, StartedAt: now, LastInteractionTime: &now, Phase: session.PhaseActive,
			BaseCommit: testutil.GetHeadHash(t, source), WorktreePath: source, TranscriptPath: filepath.Join(transcripts, id+".jsonl"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	adopt := func(dir string, args ...string) (string, error) {
		t.Chdir(dir)
		cmd := newAdoptCmd()
		cmd.SetArgs(append([]string{"--from", source}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}
	testutil.WriteFile(t, worktree, ".entire/settings.local.json", `{"enabled":true}`)
	if out, err := adopt(worktree, "s1", "--force"); err == nil || !strings.Contains(err.Error(), "off in this worktree; run 'entire enable' here") {
		t.Errorf("a worktree without external agents: %v\n%s", err, out)
	}
	testutil.WriteFile(t, worktree, ".entire/settings.local.json", `{"enabled":true,"external_agents":true}`)
	if out, err := adopt(worktree, "s1", "--force"); err != nil || !strings.Contains(out, "Adopted session s1") {
		t.Errorf("another worktree: %v\n%s", err, out)
	}
	for _, id := range []string{"s2", "untyped"} {
		out, err := adopt(other, id, "--force")
		if err == nil || !strings.Contains(err.Error(), "can't move to another repository") || !strings.Contains(err.Error(), "Start a new Adopt Test Agent session") {
			t.Errorf("%s, another repository: %v\n%s", id, err, out)
		}
		if state, err := store.Load(t.Context(), id); err != nil || state == nil || state.Phase != session.PhaseActive || state.WorktreePath != source {
			t.Errorf("%s: the source session changed: %+v, %v", id, state, err)
		}
		if state, err := session.NewStateStoreWithDir(filepath.Join(other, ".git", session.SessionStateDirName)).Load(t.Context(), id); err != nil || state != nil {
			t.Errorf("%s: adopted anyway: %+v, %v", id, state, err)
		}
	}
}
