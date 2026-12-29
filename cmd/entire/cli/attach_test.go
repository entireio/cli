package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/claudecode" // register agent
	codexagent "github.com/entireio/cli/cmd/entire/cli/agent/codex"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/cursor" // register agent
	"github.com/entireio/cli/cmd/entire/cli/agent/external"
	_ "github.com/entireio/cli/cmd/entire/cli/agent/factoryaidroid" // register agent
	piagent "github.com/entireio/cli/cmd/entire/cli/agent/pi"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	cliReview "github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
)

func TestAttach_MissingSessionID(t *testing.T) {
	t.Parallel()

	cmd := newAttachCmd()
	cmd.SetArgs([]string{})

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("expected help output, got error: %v", err)
	}
	if !strings.Contains(out.String(), "attach <session-id>") {
		t.Errorf("expected help output containing usage, got: %s", out.String())
	}
}

func TestAttach_TranscriptNotFound(t *testing.T) {
	setupAttachTestRepo(t)

	// Set up a fake Claude project dir that's empty
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", t.TempDir())
	// Redirect HOME so the fallback search doesn't walk real ~/.claude/projects
	t.Setenv("HOME", t.TempDir())

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, "nonexistent-session-id", agent.AgentNameClaudeCode, attachOptions{Force: true})
	if err == nil {
		t.Fatal("expected error for missing transcript")
	}
	if !strings.Contains(err.Error(), `transcript not found for agent "claude-code"`) {
		t.Fatalf("runAttach error = %v, want existing transcript-not-found error", err)
	}
	// Auto-detection does not export on the user's behalf, so the error has to
	// point at the agent that could have.
	if !strings.Contains(err.Error(), "--agent opencode") {
		t.Errorf("runAttach error = %v, want a hint naming the on-demand-export agent", err)
	}
}

func TestUnprobedFetcherHint(t *testing.T) {
	t.Parallel()

	hint := unprobedFetcherHint(agent.AgentNameClaudeCode)
	if !strings.Contains(hint, "--agent opencode") {
		t.Errorf("unprobedFetcherHint(claude-code) = %q, want it to name opencode", hint)
	}
	if got := unprobedFetcherHint(agent.AgentNameOpenCode); got != "" {
		t.Errorf("unprobedFetcherHint(opencode) = %q, want empty (nothing left to suggest)", got)
	}
}

type failingTranscriptFetcher struct {
	agent.Agent

	baseDir    string
	baseDirErr error
	err        error
	calls      int
}

func (a *failingTranscriptFetcher) FetchTranscript(context.Context, string) (string, error) {
	a.calls++
	return "", a.err
}

func (a *failingTranscriptFetcher) GetSessionBaseDir() (string, error) {
	return a.baseDir, a.baseDirErr
}

func TestResolveAndValidateTranscript_PreservesFetchFailureAfterFallback(t *testing.T) {
	setupAttachTestRepo(t)

	baseAgent, err := agent.Get(agent.AgentNameClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("opencode export timed out")
	ag := &failingTranscriptFetcher{
		Agent:      baseAgent,
		baseDirErr: errors.New("fallback unavailable"),
		err:        wantErr,
	}

	_, err = resolveAndValidateTranscript(context.Background(), "test-fetch-failure", ag, lookupAllowFetch)
	if err == nil || err.Error() != wantErr.Error() {
		t.Fatalf("resolveAndValidateTranscript error = %v, want %q", err, wantErr)
	}
	if !errors.Is(err, wantErr) {
		t.Fatal("final error does not retain the fetch failure")
	}
}

// TestResolveAndValidateTranscript_LocalOnlyDoesNotFetch pins the gate that keeps
// auto-detection cheap: probing an agent the user did not name must not spawn its
// export subprocess or write into the repo.
func TestResolveAndValidateTranscript_LocalOnlyDoesNotFetch(t *testing.T) {
	setupAttachTestRepo(t)

	baseAgent, err := agent.Get(agent.AgentNameClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	ag := &failingTranscriptFetcher{
		Agent:      baseAgent,
		baseDirErr: errors.New("fallback unavailable"),
		err:        errors.New("fetch must not run"),
	}

	_, err = resolveAndValidateTranscript(context.Background(), "test-local-only", ag, lookupLocalOnly)
	if err == nil {
		t.Fatal("expected transcript-not-found error")
	}
	if ag.calls != 0 {
		t.Errorf("FetchTranscript called %d times during a local-only lookup, want 0", ag.calls)
	}
	if !strings.Contains(err.Error(), "transcript not found for agent") {
		t.Errorf("error = %v, want the generic transcript-not-found error", err)
	}
}

func TestResolveAndValidateTranscript_FallbackWinsAfterFetchFailure(t *testing.T) {
	setupAttachTestRepo(t)

	const sessionID = "test-fetch-fallback"
	baseAgent, err := agent.Get(agent.AgentNameClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	baseDir := t.TempDir()
	fallbackDir := filepath.Join(baseDir, "project")
	if err := os.MkdirAll(fallbackDir, 0o750); err != nil {
		t.Fatal(err)
	}
	fallbackPath := baseAgent.ResolveSessionFile(fallbackDir, sessionID)
	if err := os.WriteFile(fallbackPath, []byte("transcript"), 0o600); err != nil {
		t.Fatal(err)
	}
	ag := &failingTranscriptFetcher{
		Agent:   baseAgent,
		baseDir: baseDir,
		err:     errors.New("fetch failed"),
	}

	got, err := resolveAndValidateTranscript(context.Background(), sessionID, ag, lookupAllowFetch)
	if err != nil {
		t.Fatalf("expected fallback transcript to win, got: %v", err)
	}
	if got != fallbackPath {
		t.Fatalf("resolved path = %q, want %q", got, fallbackPath)
	}
}

// emptyTranscriptAgent has a transcript on disk and can fetch the session.
type emptyTranscriptAgent struct {
	agent.Agent

	path, fetched string
	err           error
}

func (a *emptyTranscriptAgent) ResolveSessionFile(string, string) string { return a.path }

func (a *emptyTranscriptAgent) GetSessionDir(string) (string, error) {
	return filepath.Dir(a.path), nil
}

func (a *emptyTranscriptAgent) GetSessionBaseDir() (string, error) {
	return "", errors.New("no other folder")
}

func (a *emptyTranscriptAgent) FetchTranscript(context.Context, string) (string, error) {
	return a.fetched, a.err
}

// A transcript that lost its content is not the session: attaching it would say
// that the session was saved.
func TestResolveAndValidateTranscript_FetchesInPlaceOfAnEmptyFile(t *testing.T) {
	setupAttachTestRepo(t)
	baseAgent, err := agent.Get(agent.AgentNameClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	const id = "test-empty-transcript"
	path := filepath.Join(t.TempDir(), id+".jsonl")
	for name, tt := range map[string]struct {
		content string
		lookup  transcriptLookup
		err     error
		want    string
	}{
		"empty":                {lookup: lookupAllowFetch, want: "fetched"},
		"empty, fetch fails":   {lookup: lookupAllowFetch, err: errors.New("the agent does not have it")},
		"empty, while probing": {lookup: lookupLocalOnly, want: path},
		"with content":         {content: "{}\n", lookup: lookupAllowFetch, want: path},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			ag := &emptyTranscriptAgent{Agent: baseAgent, path: path, fetched: "fetched", err: tt.err}
			got, err := resolveAndValidateTranscript(t.Context(), id, ag, tt.lookup)
			if got != tt.want || !errors.Is(err, tt.err) || (err == nil) != (tt.err == nil) {
				t.Errorf("got %q, %v, want %q, %v", got, err, tt.want, tt.err)
			}
		})
	}
}

func TestResolveAgentAndTranscript_HidesFailedAutoDetectionAfterFetchFailure(t *testing.T) {
	setupAttachTestRepo(t)
	t.Setenv("ENTIRE_TEST_OPENCODE_MOCK_EXPORT", "1")
	t.Setenv("HOME", t.TempDir())

	var out bytes.Buffer
	_, _, err := resolveAgentAndTranscript(
		context.Background(),
		&out,
		"test-fetch-failure-autodetect",
		agent.AgentNameOpenCode,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "mock export file not found") {
		t.Fatalf("resolveAgentAndTranscript error = %v, want fetch failure", err)
	}
	if strings.Contains(err.Error(), "also tried auto-detecting") {
		t.Fatalf("error contains noisy auto-detection failure: %v", err)
	}
}

func TestAttach_Success(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-session-001"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"create a hello world file"},"uuid":"uuid-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Write","input":{"file_path":"hello.txt","content":"world"}}]},"uuid":"uuid-2"}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"wrote file"}]},"uuid":"uuid-3"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Done! I created hello.txt."}]},"uuid":"uuid-4"}
`)

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	// Verify session state was created
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
		return
	}
	if state.SessionID != sessionID {
		t.Errorf("session ID = %q, want %q", state.SessionID, sessionID)
	}
	if state.LastCheckpointID.IsEmpty() {
		t.Error("expected LastCheckpointID to be set after attach")
	}

	// Verify output message
	output := out.String()
	if !strings.Contains(output, "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", output)
	}
	if !strings.Contains(output, "Created checkpoint") {
		t.Errorf("expected 'Created checkpoint' in output, got: %s", output)
	}
}

// TestAttach_PopulatesBaseCommitFromHEAD is a regression for
// https://github.com/entireio/cli/issues/411 / PR #1102.
//
// When `entire attach` ran on an existing session whose state had an empty
// BaseCommit (e.g., after a hook initialization failure on session start, or
// for sessions started before `entire enable` ran), saveAttachSessionState
// left BaseCommit empty. The prepare-commit-msg hook then refused to
// recognize the session as active and never wrote Entire-Checkpoint trailers
// onto subsequent commits in that session.
//
// After attach, BaseCommit must be populated from HEAD so the session is
// recognized as active.
func TestAttach_PopulatesBaseCommitFromHEAD(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-empty-base-commit"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)

	// Pre-create a session state with empty BaseCommit — simulates a session
	// that started while hook init failed, or a session that pre-dates `entire
	// enable`. State exists, but BaseCommit was never populated.
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), &session.State{
		SessionID: sessionID,
		AgentType: agent.AgentTypeClaudeCode,
		StartedAt: time.Now(),
		// BaseCommit deliberately empty.
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	// Attach added the trailer to HEAD, so the base is the rewritten HEAD.
	headHash := headCommitOf(t).Hash.String()
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to exist after attach")
	}
	if state.BaseCommit != headHash {
		t.Errorf("BaseCommit = %q, want %q (HEAD); attach did not populate empty BaseCommit",
			state.BaseCommit, headHash)
	}
}

// TestAttach_PreservesActivePhase is a regression for PR #1102.
//
// `entire attach` could be called against a session that is currently active
// (e.g., the user runs attach mid-session to repair a missed checkpoint).
// Previously, saveAttachSessionState unconditionally set Phase to PhaseEnded,
// which broke the running session: the prepare-commit-msg hook then treated
// the session as ended and skipped Entire-Checkpoint trailers on every
// subsequent commit until the agent restarted.
//
// Attach must preserve PhaseActive when the session is already active.
func TestAttach_PreservesActivePhase(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-active-session"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)

	// Pre-create an ACTIVE session — agent is mid-turn when the user runs attach.
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), &session.State{
		SessionID: sessionID,
		AgentType: agent.AgentTypeClaudeCode,
		StartedAt: time.Now(),
		Phase:     session.PhaseActive,
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to exist after attach")
	}
	if state.Phase != session.PhaseActive {
		t.Errorf("Phase = %q, want %q; attach clobbered an active session into PhaseEnded",
			state.Phase, session.PhaseActive)
	}
}

func TestAttach_SessionAlreadyTracked_NoCheckpoint(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-duplicate"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"explain the auth module"},"uuid":"uuid-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"The auth module handles user authentication via JWT tokens."}]},"uuid":"uuid-2"}
`)

	// Pre-create session state without a checkpoint ID (simulates hooks tracking
	// the session but condensation never happening).
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), &session.State{
		SessionID: sessionID,
		AgentType: agent.AgentTypeClaudeCode,
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("expected attach to handle already-tracked session, got error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", output)
	}

	// Verify checkpoint was created
	reloadedState, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if reloadedState.LastCheckpointID.IsEmpty() {
		t.Error("expected LastCheckpointID to be set after re-attach")
	}
}

func TestAttach_OutputContainsCheckpointID(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-checkpoint-output"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"add error handling"},"uuid":"uuid-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Edit","input":{"file_path":"main.go","old_string":"return nil","new_string":"return fmt.Errorf(\"failed: %w\", err)"}}]},"uuid":"uuid-2"}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"edited file"}]},"uuid":"uuid-3"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Added error wrapping."}]},"uuid":"uuid-4"}
`)

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	output := out.String()

	// Must contain an Entire-Checkpoint trailer with a checkpoint ID in either
	// supported format (legacy hex or ULID) — reuse the canonical pattern instead
	// of re-hardcoding the hex-only shape.
	re := regexp.MustCompile(`Entire-Checkpoint: ` + id.CheckpointPattern)
	if !re.MatchString(output) {
		t.Errorf("expected 'Entire-Checkpoint: <checkpoint-id>' in output, got:\n%s", output)
	}
}

func TestAttach_AppendsAsAdditionalSessionWhenIDDiffers(t *testing.T) {
	setupAttachTestRepo(t)

	firstSessionID := "first-session-a-original"
	setupClaudeTranscript(t, firstSessionID, `{"type":"user","message":{"role":"user","content":"first"},"uuid":"u1"}
`)
	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, firstSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}

	repoRoot := mustGetwd(t)
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	headRef, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	headCommit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		t.Fatal(err)
	}
	existingCheckpoints := trailers.ParseAllCheckpoints(headCommit.Message)
	if len(existingCheckpoints) != 1 {
		t.Fatalf("expected one Entire-Checkpoint trailer after first attach; got %v", existingCheckpoints)
	}
	checkpointID := existingCheckpoints[0]

	secondSessionID := "second-session-b-append"
	setupClaudeTranscript(t, secondSessionID, `{"type":"user","message":{"role":"user","content":"second"},"uuid":"u1"}
`)
	out.Reset()
	if err := runAttach(context.Background(), &out, &out, secondSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("second attach failed: %v", err)
	}

	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	summary, err := store.Read(context.Background(), checkpointID)
	if err != nil {
		t.Fatalf("Read(%s): %v", checkpointID, err)
	}
	if summary == nil {
		t.Fatalf("checkpoint %s summary nil after two attaches", checkpointID)
	}
	if len(summary.Sessions) != 2 {
		t.Fatalf("checkpoint has %d sessions, want 2", len(summary.Sessions))
	}

	idx0, err := store.ReadSessionContent(context.Background(), checkpointID, 0)
	if err != nil {
		t.Fatalf("ReadSessionContent(0): %v", err)
	}
	idx1, err := store.ReadSessionContent(context.Background(), checkpointID, 1)
	if err != nil {
		t.Fatalf("ReadSessionContent(1): %v", err)
	}
	haveFirst := idx0.Metadata.SessionID == firstSessionID || idx1.Metadata.SessionID == firstSessionID
	haveSecond := idx0.Metadata.SessionID == secondSessionID || idx1.Metadata.SessionID == secondSessionID
	if !haveFirst {
		t.Errorf("first session %q missing from checkpoint; got [%q, %q]",
			firstSessionID, idx0.Metadata.SessionID, idx1.Metadata.SessionID)
	}
	if !haveSecond {
		t.Errorf("second session %q missing from checkpoint; got [%q, %q]",
			secondSessionID, idx0.Metadata.SessionID, idx1.Metadata.SessionID)
	}
}

// Regression: under the git-refs backend a checkpoint lives at its own ref, not
// on the v1 branch. Attaching a second session to a commit that already carries
// a git-refs (ULID) checkpoint must find it present locally and append — the
// earlier v1-branch presence gate wrongly refused it as "missing from the local
// entire/checkpoints/v1 branch" (which does not exist in a refs-only repo).
func TestAttach_GitRefsBackend_AppendsToExistingCheckpoint(t *testing.T) {
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	setupAttachTestRepo(t)

	firstSessionID := "refs-first-session-original"
	setupClaudeTranscript(t, firstSessionID, `{"type":"user","message":{"role":"user","content":"first"},"uuid":"u1"}
`)
	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, firstSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}

	repoRoot := mustGetwd(t)
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	headRef, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	headCommit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		t.Fatal(err)
	}
	existing := trailers.ParseAllCheckpoints(headCommit.Message)
	if len(existing) != 1 {
		t.Fatalf("expected one Entire-Checkpoint trailer after first attach; got %v", existing)
	}
	checkpointID := existing[0]
	if checkpointID.Kind() != id.KindULID {
		t.Fatalf("git-refs backend should mint a ULID checkpoint id; got %q (kind %v)", checkpointID, checkpointID.Kind())
	}

	// The checkpoint must live at its per-checkpoint ref, and no v1 branch should exist.
	refName, err := cpkg.RefName(checkpointID)
	if err != nil {
		t.Fatalf("RefName(%s): %v", checkpointID, err)
	}
	if _, err := repo.Reference(refName, true); err != nil {
		t.Fatalf("checkpoint ref %s should exist after attach: %v", refName, err)
	}
	if _, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true); err == nil {
		t.Fatal("git-refs backend must not create the entire/checkpoints/v1 branch")
	}

	// Second attach on the same HEAD (now carrying the ULID trailer) must see the
	// checkpoint at its ref as present and append, not refuse it as missing.
	secondSessionID := "refs-second-session-append"
	setupClaudeTranscript(t, secondSessionID, `{"type":"user","message":{"role":"user","content":"second"},"uuid":"u1"}
`)
	out.Reset()
	if err := runAttach(context.Background(), &out, &out, secondSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("second attach failed (checkpoint at its ref must be seen as present): %v", err)
	}

	stores, err := cpkg.Open(context.Background(), repo, cpkg.OpenOptions{})
	if err != nil {
		t.Fatalf("open git-refs store: %v", err)
	}
	summary, err := stores.Persistent.Read(context.Background(), checkpointID)
	if err != nil {
		t.Fatalf("Read(%s): %v", checkpointID, err)
	}
	if summary == nil {
		t.Fatalf("checkpoint %s summary nil after two attaches", checkpointID)
	}
	if len(summary.Sessions) != 2 {
		t.Fatalf("checkpoint has %d sessions, want 2", len(summary.Sessions))
	}
}

func TestAttach_RefusesWhenCheckpointMissingFromLocalBranch(t *testing.T) {
	setupAttachTestRepo(t)

	repoRoot := mustGetwd(t)
	runGitInDir(t, repoRoot, "commit", "--amend", "-m", "init\n\nEntire-Checkpoint: ffffffffeeee")

	sessionID := "orphaned-attach-session"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"attach please"},"uuid":"u1"}
`)

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true})
	if err == nil {
		t.Fatal("expected error: checkpoint referenced by HEAD is missing locally and attach should refuse")
	}
	if !strings.Contains(err.Error(), "missing from the local entire/checkpoints/v1 branch") {
		t.Errorf("error message should explain the missing-branch situation; got: %v", err)
	}
	if !strings.Contains(err.Error(), "git fetch origin entire/checkpoints/v1") {
		t.Errorf("error message should include the fetch command to fix it; got: %v", err)
	}

	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	summary, err := store.Read(context.Background(), "ffffffffeeee")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if summary != nil {
		t.Errorf("attach should NOT have created checkpoint ffffffffeeee locally; found %+v", summary)
	}
}

// Regression for https://github.com/entireio/cli/pull/1014#pullrequestreview-copilot:
// Bob clones a repo where Alice's checkpoint is on the remote-tracking ref
// (refs/remotes/origin/entire/checkpoints/v1) but the local branch doesn't
// exist yet. Read falls back to the remote-tracking tree, so a naive
// "read and check" guard would think all is well. But WriteCommitted would
// then create a *fresh* orphan local branch, and Bob's push would clobber
// Alice's data on origin. Attach must refuse in this shape.
func TestAttach_RefusesWhenCheckpointOnlyInRemoteTrackingRef(t *testing.T) {
	setupAttachTestRepo(t)

	repoRoot := mustGetwd(t)
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}

	// Seed the local branch with a checkpoint representing Alice's session.
	alicesCheckpoint := id.MustCheckpointID("abcdef012345")
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	if writeErr := store.Write(context.Background(), cpkg.Session{
		CheckpointID: alicesCheckpoint,
		SessionID:    "alice-original",
		Strategy:     "manual-commit",
		Transcript:   redact.AlreadyRedacted([]byte(`{"type":"user","message":"hi"}` + "\n")),
		AuthorName:   "Alice",
		AuthorEmail:  "alice@example.com",
	}); writeErr != nil {
		t.Fatalf("WriteCommitted: %v", writeErr)
	}

	// Move the populated branch to the remote-tracking ref, then delete the
	// local ref. This is the shape `git clone` produces for a branch the user
	// never explicitly checked out locally.
	localRef := plumbing.NewBranchReferenceName(paths.MetadataBranchName)
	remoteTrackingRef := plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName)
	populated, err := repo.Reference(localRef, true)
	if err != nil {
		t.Fatalf("reading local ref: %v", err)
	}
	if setErr := repo.Storer.SetReference(plumbing.NewHashReference(remoteTrackingRef, populated.Hash())); setErr != nil {
		t.Fatalf("SetReference remote-tracking: %v", setErr)
	}
	if rmErr := repo.Storer.RemoveReference(localRef); rmErr != nil {
		t.Fatalf("RemoveReference local: %v", rmErr)
	}

	// Amend HEAD so attach treats this as an existing-checkpoint case.
	runGitInDir(t, repoRoot, "commit", "--amend", "-m", "init\n\nEntire-Checkpoint: "+alicesCheckpoint.String())

	sessionID := "bob-attempted-attach"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hi"},"uuid":"u1"}
`)

	var out bytes.Buffer
	err = runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true})
	if err == nil {
		t.Fatal("expected attach to refuse when checkpoint is only in the remote-tracking ref")
	}
	if !strings.Contains(err.Error(), "missing from the local entire/checkpoints/v1 branch") {
		t.Errorf("error should explain the local-branch gap; got: %v", err)
	}

	// Local branch must still not exist — attach should not have created a
	// fresh orphan on refuse.
	if _, refErr := repo.Reference(localRef, true); refErr == nil {
		t.Error("local entire/checkpoints/v1 branch was created despite refuse; would clobber remote on push")
	}

	// Remote-tracking ref must still hold Alice's untouched data.
	remoteRef, err := repo.Reference(remoteTrackingRef, true)
	if err != nil {
		t.Fatalf("remote-tracking ref missing: %v", err)
	}
	if remoteRef.Hash() != populated.Hash() {
		t.Errorf("remote-tracking ref moved from %s to %s", populated.Hash(), remoteRef.Hash())
	}
}

func TestAttach_PopulatesTokenUsage(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-token-usage"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}},"uuid":"a1"}
`)

	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state.TokenUsage == nil {
		t.Fatal("expected TokenUsage to be set")
	}
	if state.TokenUsage.OutputTokens == 0 {
		t.Error("expected OutputTokens > 0")
	}
}

func TestAttach_SetsSessionTurnCount(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-turn-count"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"first prompt"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"response 1"},"uuid":"a1"}
{"type":"user","message":{"role":"user","content":"second prompt"},"uuid":"u2"}
{"type":"assistant","message":{"role":"assistant","content":"response 2"},"uuid":"a2"}
`)

	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state.SessionTurnCount != 2 {
		t.Errorf("SessionTurnCount = %d, want 2", state.SessionTurnCount)
	}
}

func TestCountUserTurns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data []byte
		want int
	}{
		{
			name: "jsonl with tool_result should not double count",
			data: []byte(`{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Write","input":{}}]},"uuid":"a1"}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]},"uuid":"u2"}
{"type":"user","message":{"role":"user","content":"next prompt"},"uuid":"u3"}
`),
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractTranscriptMetadata(tt.data).TurnCount
			if got != tt.want {
				t.Errorf("extractTranscriptMetadata().TurnCount = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestExtractModelFromTranscript(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data []byte
		want string
	}{
		{
			name: "claude code with model",
			data: []byte(`{"type":"user","message":{"role":"user","content":"hi"},"uuid":"u1"}
{"type":"assistant","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-20250514","content":[{"type":"text","text":"hello"}]},"uuid":"a1"}
`),
			want: "claude-sonnet-4-20250514",
		},
		{
			name: "no model field",
			data: []byte(`{"type":"user","message":{"role":"user","content":"hi"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"hello"},"uuid":"a1"}
`),
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := extractTranscriptMetadata(tt.data).Model
			if got != tt.want {
				t.Errorf("extractTranscriptMetadata().Model = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractFirstPromptFromTranscript_JSONLFormat(t *testing.T) {
	t.Parallel()

	data := []byte(`{"type":"user","message":{"role":"user","content":"hello world"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)
	got := extractTranscriptMetadata(data).FirstPrompt
	if got != "hello world" {
		t.Errorf("extractTranscriptMetadata(jsonl).FirstPrompt = %q, want %q", got, "hello world")
	}
}

func TestExtractTranscriptMetadataForAgent_Pi(t *testing.T) {
	t.Parallel()

	data := []byte(`{"type":"session","version":3,"id":"pi-session","cwd":"/tmp/repo"}
{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"Review this trail"}]}}
{"type":"message","id":"m2","parentId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"Reviewing"}],"model":"gpt-5.6-sol"}}
{"type":"message","id":"m3","parentId":"m2","message":{"role":"user","content":[{"type":"text","text":"Apply the fixes"}]}}
{"type":"message","id":"m4","parentId":"m3","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"gpt-5.6-sol"}}
`)
	path := filepath.Join(t.TempDir(), "pi-session.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	generic := extractTranscriptMetadata(data)
	if generic.FirstPrompt != "" || generic.TurnCount != 0 || generic.Model != "" {
		t.Fatalf("generic parser unexpectedly understood native Pi transcript: %+v", generic)
	}

	got := extractTranscriptMetadataForAgent(piagent.NewPiAgent(), path, data, 0)
	if got.FirstPrompt != "Review this trail" {
		t.Errorf("FirstPrompt = %q, want %q", got.FirstPrompt, "Review this trail")
	}
	if got.TurnCount != 2 {
		t.Errorf("TurnCount = %d, want 2", got.TurnCount)
	}
	if got.Model != "gpt-5.6-sol" {
		t.Errorf("Model = %q, want gpt-5.6-sol", got.Model)
	}
}

// TestExtractTranscriptMetadataForAgent_CodexSkipsEnvironmentContext: Codex
// review sessions (and any session where the agent injects an instruction
// preamble) record the <environment_context> block as the first user message.
// Attach must use the first genuine user prompt as the checkpoint title — the
// same filter the resume display path applies (strategy.FirstDisplayPrompt).
func TestExtractTranscriptMetadataForAgent_CodexSkipsEnvironmentContext(t *testing.T) {
	t.Parallel()

	// Single-line form: JSONL test fixtures can't embed raw newlines in a
	// string literal without escaping, and the filter only needs the prefix.
	envContext := "<environment_context><cwd>/Users/soph/Work/repo</cwd><shell>zsh</shell><current_date>2026-08-15</current_date></environment_context>"
	data := []byte(`{"timestamp":"2026-08-15T10:00:00.000Z","type":"session_meta","payload":{"id":"019d6c43-1537-7343-9691-1f8cee04fe59","timestamp":"2026-08-15T10:00:00.000Z"}}
{"timestamp":"2026-08-15T10:00:01.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + envContext + `"}]}}
{"timestamp":"2026-08-15T10:00:02.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Review this trail for correctness"}]}}
{"timestamp":"2026-08-15T10:00:03.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Reviewing"}]}}
`)
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	got := extractTranscriptMetadataForAgent(codexagent.NewCodexAgent(), path, data, 0)
	if got.FirstPrompt != "Review this trail for correctness" {
		t.Errorf("FirstPrompt = %q, want the genuine user prompt, not the injected environment context", got.FirstPrompt)
	}
	// One genuine prompt, so one step: the injected preamble is not a user turn.
	if got.TurnCount != 1 {
		t.Errorf("TurnCount = %d, want 1 (injected preamble is not a user turn)", got.TurnCount)
	}
}

// TestExtractTranscriptMetadata_CodexOnlyEnvironmentContext guards the
// degenerate case: a transcript whose only user content is the injected
// preamble must still yield a title (the raw preamble) rather than an empty
// prompt — an attach checkpoint with no prompt at all is worse than a
// noisy-but-present one.
func TestExtractTranscriptMetadata_CodexOnlyEnvironmentContext(t *testing.T) {
	t.Parallel()

	envContext := "<environment_context><cwd>/repo</cwd></environment_context>"
	data := []byte(`{"timestamp":"2026-08-15T10:00:00.000Z","type":"session_meta","payload":{"id":"019d6c43-1537-7343-9691-1f8cee04fe59","timestamp":"2026-08-15T10:00:00.000Z"}}
{"timestamp":"2026-08-15T10:00:01.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + envContext + `"}]}}
`)
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	got := extractTranscriptMetadataForAgent(codexagent.NewCodexAgent(), path, data, 0)
	if got.FirstPrompt != envContext {
		t.Errorf("FirstPrompt = %q, want the raw environment context as fallback", got.FirstPrompt)
	}
}

// TestExtractTranscriptMetadata_JSONLSkipsInjectedPreamble covers the generic
// JSONL path (agents without a native prompt extractor): an injected
// AGENTS.md instruction message must not become the first prompt.
func TestExtractTranscriptMetadata_JSONLSkipsInjectedPreamble(t *testing.T) {
	t.Parallel()

	preamble := `# AGENTS.md instructions for /repo

<INSTRUCTIONS>
follow the repo conventions
</INSTRUCTIONS>`
	// JSON-escape the preamble so the fixture is valid JSONL (raw newlines in a
	// string literal would break every line parse).
	preambleJSON, err := json.Marshal(preamble)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"type":"user","message":{"role":"user","content":` + string(preambleJSON) + `},"uuid":"u1"}
{"type":"user","message":{"role":"user","content":"fix the crash"},"uuid":"u2"}
`)

	got := extractTranscriptMetadata(data)
	if got.FirstPrompt != "fix the crash" {
		t.Errorf("FirstPrompt = %q, want %q", got.FirstPrompt, "fix the crash")
	}
	if got.TurnCount != 1 {
		t.Errorf("TurnCount = %d, want 1 (injected preamble is not a user turn)", got.TurnCount)
	}
}

// TestExtractTranscriptMetadata_JSONLOnlyInjectedPreamble is the generic-JSONL
// twin of TestExtractTranscriptMetadata_CodexOnlyEnvironmentContext: when every
// user message is injected, the raw preamble must still be recorded as the
// title. Returning an empty FirstPrompt here would write a checkpoint with no
// prompt.txt at all, and — because TurnCount would also be non-zero —
// warnEmptyTranscriptMetadata would stay silent about it.
func TestExtractTranscriptMetadata_JSONLOnlyInjectedPreamble(t *testing.T) {
	t.Parallel()

	preamble := "# AGENTS.md instructions for /repo\n\nfollow the repo conventions"
	preambleJSON, err := json.Marshal(preamble)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"type":"user","message":{"role":"user","content":` + string(preambleJSON) + `},"uuid":"u1"}
`)

	got := extractTranscriptMetadata(data)
	if got.FirstPrompt != preamble {
		t.Errorf("FirstPrompt = %q, want the raw preamble as fallback", got.FirstPrompt)
	}
}

func TestAttach_CursorSuccess(t *testing.T) {
	setupAttachTestRepo(t)

	cursorDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", cursorDir)

	sessionID := "test-attach-cursor-session"
	// Cursor uses JSONL format, same as Claude Code
	transcriptContent := `{"type":"user","message":{"role":"user","content":"add dark mode"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"I'll add dark mode support."},"uuid":"a1"}
`
	// Cursor flat layout: <dir>/<id>.jsonl
	if err := os.WriteFile(filepath.Join(cursorDir, sessionID+".jsonl"), []byte(transcriptContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameCursor, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	if !strings.Contains(out.String(), "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", out.String())
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
		return
	}
	if state.AgentType != agent.AgentTypeCursor {
		t.Errorf("AgentType = %q, want %q", state.AgentType, agent.AgentTypeCursor)
	}
	if state.SessionTurnCount != 1 {
		t.Errorf("SessionTurnCount = %d, want 1", state.SessionTurnCount)
	}
}

func TestAttach_CodexSuccess(t *testing.T) {
	setupAttachTestRepo(t)

	codexDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CODEX_SESSION_DIR", codexDir)

	sessionID := "019d6c43-1537-7343-9691-1f8cee04fe59"
	transcriptContent := `{"timestamp":"2026-04-08T10:43:48.000Z","type":"session_meta","payload":{"id":"019d6c43-1537-7343-9691-1f8cee04fe59","timestamp":"2026-04-08T10:43:48.000Z"}}
{"type":"turn_context","payload":{"model":"gpt-6-astra"}}
{"timestamp":"2026-04-08T10:43:49.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"investigate attach failure"}]}}
{"timestamp":"2026-04-08T10:43:50.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Looking into it."}]}}
`
	sessionFile := filepath.Join(codexDir, "2026", "04", "08", "rollout-2026-04-08T10-43-48-"+sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(sessionFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionFile, []byte(transcriptContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameCodex, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	if !strings.Contains(out.String(), "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", out.String())
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
		return
	}
	if state.AgentType != agent.AgentTypeCodex {
		t.Errorf("AgentType = %q, want %q", state.AgentType, agent.AgentTypeCodex)
	}
	if state.ModelName != "gpt-6-astra" {
		t.Errorf("ModelName = %q, want gpt-6-astra", state.ModelName)
	}

	if state.TranscriptPath != sessionFile {
		t.Errorf("TranscriptPath = %q, want %q", state.TranscriptPath, sessionFile)
	}
	if state.LastCheckpointID.IsEmpty() {
		t.Error("expected LastCheckpointID to be set after attach")
	}
	repo, err := gitrepo.OpenCurrent(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs()).ReadSessionMetadata(context.Background(), state.LastCheckpointID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if metadata == nil {
		t.Fatal("missing checkpoint session metadata")
	}
	if metadata.Model != "gpt-6-astra" {
		t.Errorf("stored model = %q, want gpt-6-astra", metadata.Model)
	}
}

func TestAttach_FactoryAIDroidSuccess(t *testing.T) {
	setupAttachTestRepo(t)

	droidDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_DROID_PROJECT_DIR", droidDir)

	sessionID := "test-attach-droid-session"
	// Factory AI Droid uses JSONL format
	transcriptContent := `{"type":"user","message":{"role":"user","content":"deploy to staging"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"Deploying to staging now."},"uuid":"a1"}
`
	// Factory AI Droid: flat <dir>/<id>.jsonl
	if err := os.WriteFile(filepath.Join(droidDir, sessionID+".jsonl"), []byte(transcriptContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameFactoryAIDroid, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	if !strings.Contains(out.String(), "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", out.String())
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
		return
	}
	if state.AgentType != agent.AgentTypeFactoryAIDroid {
		t.Errorf("AgentType = %q, want %q", state.AgentType, agent.AgentTypeFactoryAIDroid)
	}
	if state.SessionTurnCount != 1 {
		t.Errorf("SessionTurnCount = %d, want 1", state.SessionTurnCount)
	}
}

func TestAttach_CursorNestedLayout(t *testing.T) {
	setupAttachTestRepo(t)

	cursorDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", cursorDir)

	sessionID := "test-cursor-nested-layout"
	transcriptContent := `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
`
	// Cursor IDE nested layout: <dir>/<id>/<id>.jsonl
	nestedDir := filepath.Join(cursorDir, sessionID)
	if err := os.MkdirAll(nestedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, sessionID+".jsonl"), []byte(transcriptContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameCursor, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	if !strings.Contains(out.String(), "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", out.String())
	}
}

// TestAttach_WithReviewFlag exercises runAttach with review mode: the
// attached session must be tagged Kind=agent_review with the given skills
// and the transcript's first prompt captured as ReviewPrompt.
func TestAttach_WithReviewFlag(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-review-001"
	firstPrompt := "please review the auth module for security issues"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"`+firstPrompt+`"},"uuid":"uuid-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Reviewing now."}]},"uuid":"uuid-2"}
`)

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewSkillsOverride: []string{"/pr-review-toolkit:review-pr", "/test-auditor"},
	})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
	}
	if state.Kind != session.KindAgentReview {
		t.Errorf("Kind = %q, want %q", state.Kind, session.KindAgentReview)
	}
	if len(state.ReviewSkills) != 2 {
		t.Errorf("ReviewSkills = %v, want 2 entries", state.ReviewSkills)
	}
	if state.ReviewPrompt != firstPrompt {
		t.Errorf("ReviewPrompt = %q, want %q", state.ReviewPrompt, firstPrompt)
	}
}

func TestReviewAttach_UsesPendingReviewMarkerDefaults(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-review-attach-marker"
	firstPrompt := "manual session prompt"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"`+firstPrompt+`"},"uuid":"uuid-1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Reviewing now."}]},"uuid":"uuid-2"}
`)
	markerPrompt := "marker prompt\nwith scope"
	markerSkills := []string{"/review", "/test-auditor"}
	repoRoot, err := paths.WorktreeRoot(context.Background())
	if err != nil {
		t.Fatalf("WorktreeRoot: %v", err)
	}
	if err := cliReview.WritePendingReviewMarker(context.Background(), cliReview.PendingReviewMarker{
		AgentName:    string(agent.AgentNameClaudeCode),
		Skills:       markerSkills,
		Prompt:       markerPrompt,
		StartingSHA:  "deadbeef",
		StartedAt:    time.Now().UTC(),
		WorktreePath: repoRoot,
	}); err != nil {
		t.Fatalf("WritePendingReviewMarker: %v", err)
	}

	rootCmd := NewRootCmd()
	outBuf := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	rootCmd.SetOut(outBuf)
	rootCmd.SetErr(errBuf)
	rootCmd.SetArgs([]string{"session", "attach", "--review", sessionID, "--force"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("attach --review failed: %v\nstderr: %s", err, errBuf.String())
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
	}
	if state.Kind != session.KindAgentReview {
		t.Errorf("Kind = %q, want %q", state.Kind, session.KindAgentReview)
	}
	if !reflect.DeepEqual(state.ReviewSkills, markerSkills) {
		t.Errorf("ReviewSkills = %v, want %v", state.ReviewSkills, markerSkills)
	}
	if state.ReviewPrompt != markerPrompt {
		t.Errorf("ReviewPrompt = %q, want marker prompt %q", state.ReviewPrompt, markerPrompt)
	}
	if _, ok, err := cliReview.ReadPendingReviewMarker(context.Background()); err != nil || ok {
		t.Fatalf("pending marker should be cleared after attach: ok=%v err=%v", ok, err)
	}
}

// TestAttach_ReviewWithExistingCheckpointErrors: attempting to tag a session
// that already has a checkpoint is refused. Upgrading an existing
// checkpoint's metadata to carry review fields would require rewriting the
// entire/checkpoints/v1 tree — not supported in this first cut.
func TestAttach_ReviewWithExistingCheckpointErrors(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-review-existing"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"uuid-1"}
`)

	// First attach (non-review) creates a checkpoint.
	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}

	// Second attach with --review should error rather than silently
	// linking the existing checkpoint.
	out.Reset()
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewSkillsOverride: []string{"/pr-review-toolkit:review-pr"},
	})
	if err == nil {
		t.Fatal("expected error when review-attaching a session that already has a checkpoint")
	}
	if !strings.Contains(err.Error(), "already recorded in checkpoint") {
		t.Errorf("error should mention 'already recorded in checkpoint'; got: %v", err)
	}
}

// Regression for the second "review-attach overwrote the session on the
// checkpoint" report: a DIFFERENT session ID (not present in the existing
// checkpoint) must APPEND at the next-available index, not overwrite
// session 0. In the wild this happens when a user runs a manual claude
// session, commits (with the checkpoint trailer), then runs
// `entire attach --review <new-session-id>` to record a separate review.
// The expected result is two sessions on the same checkpoint.
func TestAttach_ReviewAppendsAsAdditionalSessionWhenIDDiffers(t *testing.T) {
	setupAttachTestRepo(t)

	// First session: a normal claude-code attach creates the checkpoint
	// and session 0. Amend HEAD with the trailer so the next attach sees
	// an existing checkpoint.
	firstSessionID := "first-session-a-original"
	setupClaudeTranscript(t, firstSessionID, `{"type":"user","message":{"role":"user","content":"first"},"uuid":"u1"}
`)
	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, firstSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}

	// Sanity: HEAD now carries the Entire-Checkpoint trailer.
	repoRoot := mustGetwd(t)
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	headRef, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	headCommit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		t.Fatal(err)
	}
	existingCheckpoints := trailers.ParseAllCheckpoints(headCommit.Message)
	if len(existingCheckpoints) != 1 {
		t.Fatalf("expected one Entire-Checkpoint trailer after first attach; got %v", existingCheckpoints)
	}
	checkpointID := existingCheckpoints[0]

	// Second session: a different sessionID tagged as a review.
	secondSessionID := "second-session-b-review"
	setupClaudeTranscript(t, secondSessionID, `{"type":"user","message":{"role":"user","content":"please review"},"uuid":"u1"}
`)
	out.Reset()
	if err := runAttach(context.Background(), &out, &out, secondSessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewSkillsOverride: []string{"/review"},
	}); err != nil {
		t.Fatalf("review attach failed: %v", err)
	}

	// Read the checkpoint summary and verify BOTH sessions are present.
	// Pre-fix observation: session 0 is OVERWRITTEN with the review session,
	// losing the original attach. The summary has only one session entry
	// despite two attach calls with different IDs.
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	summary, err := store.Read(context.Background(), checkpointID)
	if err != nil {
		t.Fatalf("Read(%s): %v", checkpointID, err)
	}
	if summary == nil {
		t.Fatalf("checkpoint %s summary nil after two attaches", checkpointID)
	}
	if len(summary.Sessions) != 2 {
		t.Fatalf("checkpoint has %d sessions, want 2 (original attach + review attach). "+
			"Session-0 overwrite bug: findSessionIndex returned 0 instead of appending.", len(summary.Sessions))
	}

	// Explicitly confirm each session's ID is in the checkpoint.
	var idx0, idx1 *cpkg.SessionContent
	if idx0, err = store.ReadSessionContent(context.Background(), checkpointID, 0); err != nil {
		t.Fatalf("ReadSessionContent(0): %v", err)
	}
	if idx1, err = store.ReadSessionContent(context.Background(), checkpointID, 1); err != nil {
		t.Fatalf("ReadSessionContent(1): %v", err)
	}
	haveFirst := idx0.Metadata.SessionID == firstSessionID || idx1.Metadata.SessionID == firstSessionID
	haveSecond := idx0.Metadata.SessionID == secondSessionID || idx1.Metadata.SessionID == secondSessionID
	if !haveFirst {
		t.Errorf("first session %q missing from checkpoint (overwritten?); got [%q, %q]",
			firstSessionID, idx0.Metadata.SessionID, idx1.Metadata.SessionID)
	}
	if !haveSecond {
		t.Errorf("second session %q missing from checkpoint; got [%q, %q]",
			secondSessionID, idx0.Metadata.SessionID, idx1.Metadata.SessionID)
	}
}

// Reproduces the cross-user "missing checkpoint data" scenario: a
// teammate pushed a branch with commits whose messages carry
// Entire-Checkpoint trailers, but the orphan `entire/checkpoints/v1`
// branch holding the actual session data wasn't fetched (git pull
// doesn't bring it in by default). Running review-attach against the
// trailer used to silently CREATE a fresh checkpoint, orphaning the
// original session on push. Now it must refuse with a clear
// "run `git fetch ...` or ask them to push" message.
func TestAttach_ReviewRefusesWhenCheckpointMissingFromLocalBranch(t *testing.T) {
	setupAttachTestRepo(t)

	// Simulate a teammate's commit: amend HEAD with an Entire-Checkpoint
	// trailer that points at a checkpoint ID the local entire/checkpoints/v1
	// branch doesn't know about. No corresponding checkpoint data is
	// written locally — that's the whole point.
	repoRoot := mustGetwd(t)
	runGitInDir(t, repoRoot, "commit", "--amend", "--no-edit", "-m", "init\n\nEntire-Checkpoint: ffffffffeeee")

	sessionID := "orphaned-review-session"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"review please"},"uuid":"u1"}
`)

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewSkillsOverride: []string{"/review"},
	})
	if err == nil {
		t.Fatal("expected error: checkpoint referenced by HEAD is missing locally and attach should refuse")
	}
	if !strings.Contains(err.Error(), "missing from the local entire/checkpoints/v1 branch") {
		t.Errorf("error message should explain the missing-branch situation; got: %v", err)
	}
	if !strings.Contains(err.Error(), "git fetch origin entire/checkpoints/v1") {
		t.Errorf("error message should include the fetch command to fix it; got: %v", err)
	}

	// Confirm no fresh checkpoint was created for the orphaned ID.
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	summary, err := store.Read(context.Background(), "ffffffffeeee")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if summary != nil {
		t.Errorf("attach should NOT have created checkpoint ffffffffeeee locally; found %+v", summary)
	}
}

// runGitInDir runs `git <args>` in the given directory, failing the test
// on error. Used to amend commits with synthetic trailers for test setup.

// Regression for the "review-attach overwrote the existing session"
// bug: the LastCheckpointID guard in session state only catches the case
// where the state file tracks the checkpoint. A session that's already
// in a checkpoint on HEAD but whose state file is missing, stale, or
// has an empty LastCheckpointID would bypass that guard — findSessionIndex
// would then match by SessionID and overwrite the existing session's
// metadata. Defense-in-depth check against the on-disk checkpoint must
// catch it too.
func TestAttach_ReviewWithExistingCheckpointErrorsEvenWithoutSessionState(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-review-no-state"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"uuid-1"}
`)

	// First attach (non-review) creates a checkpoint and writes session state.
	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}

	// Delete the session state file to simulate the gap: state lost but
	// the checkpoint on disk still has the session. (Real-world triggers:
	// state never written, state file manually removed, condensation path
	// that didn't update LastCheckpointID.)
	repoRoot := mustGetwd(t)
	stateFile := filepath.Join(repoRoot, ".git", "entire-sessions", sessionID+".json")
	if err := os.Remove(stateFile); err != nil {
		t.Fatalf("remove state file: %v", err)
	}

	// Second attach with --review must error. Without the defense-in-depth
	// guard, this call would silently overwrite the existing session's
	// metadata in the checkpoint with review-flavored metadata.
	out.Reset()
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewSkillsOverride: []string{"/pr-review-toolkit:review-pr"},
	})
	if err == nil {
		t.Fatal("expected error when review-attaching a session already recorded in HEAD's checkpoint, even without session state")
	}
	if !strings.Contains(err.Error(), "already recorded in checkpoint") {
		t.Errorf("error should mention 'already recorded in checkpoint'; got: %v", err)
	}
}

func TestAttach_ReviewWithExistingMetadataOnlyCheckpointErrorsEvenWithoutSessionState(t *testing.T) {
	setupAttachTestRepo(t)

	repoRoot := mustGetwd(t)
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatal(err)
	}

	sessionID := "test-attach-review-metadata-only"
	checkpointID := id.MustCheckpointID("aabbccddeeff")
	store := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs())
	if err := store.Write(context.Background(), cpkg.Session{
		CheckpointID: checkpointID,
		SessionID:    sessionID,
		Strategy:     strategy.StrategyNameManualCommit,
		Transcript:   redact.AlreadyRedacted(nil),
		Prompts:      []string{"original prompt"},
		AuthorName:   "Test",
		AuthorEmail:  "test@example.com",
		Agent:        agent.AgentTypeClaudeCode,
	}); err != nil {
		t.Fatalf("WriteCommitted: %v", err)
	}
	runGitInDir(t, repoRoot, "commit", "--amend", "--no-edit", "-m", "init\n\nEntire-Checkpoint: "+checkpointID.String())

	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"review again"},"uuid":"uuid-1"}
`)

	var out bytes.Buffer
	err = runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewSkillsOverride: []string{"/pr-review-toolkit:review-pr"},
	})
	if err == nil {
		t.Fatal("expected error when review-attaching a metadata-only session already recorded in HEAD's checkpoint")
	}
	if !strings.Contains(err.Error(), "already recorded in checkpoint") {
		t.Errorf("error should mention 'already recorded in checkpoint'; got: %v", err)
	}
}

// Regression: attach must NOT silently attach skills from the spawn-path
// config. settings.Review[agent] is what the user would run if they used
// `entire review`, not a claim about what ran in a given manual session.
// Only explicit --skills counts as a user assertion; without it,
// ReviewSkills must be empty even when config exists.
func TestAttachCmd_ReviewDoesNotInferSkillsFromConfig(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-review-no-leak"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"review please"},"uuid":"uuid-1"}
`)

	// Seed review config — the spawn-path default. Attach must ignore this.
	if err := settings.ModifyClonePreferences(context.Background(), func(p *settings.ClonePreferences) error {
		p.Review = map[string]settings.ReviewConfig{ //nolint:staticcheck // deliberately seeds the legacy field: attach must ignore it
			"claude-code": {Skills: []string{"/pr-review-toolkit:review-pr"}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rootCmd := NewRootCmd()
	rootCmd.SetArgs([]string{"session", "attach", "--force", "--review", sessionID})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("attach --review failed: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.Kind != session.KindAgentReview {
		t.Errorf("expected session tagged as review; got state=%+v", state)
	}
	if len(state.ReviewSkills) != 0 {
		t.Errorf("ReviewSkills leaked from spawn config: %v; want empty (no --skills passed)", state.ReviewSkills)
	}
}

// TestReviewAttachCmd_TagsSession drives `entire attach --review <id> --skills`,
// verifying the attach path reaches runAttach with review options set.
func TestReviewAttachCmd_TagsSession(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-review-attach-cmd-001"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"check this out"},"uuid":"uuid-1"}
`)

	rootCmd := NewRootCmd()
	rootCmd.SetArgs([]string{"session", "attach", "--review", "--force", "--skills", "/custom-review", sessionID})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("attach --review failed: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.Kind != session.KindAgentReview {
		t.Errorf("expected session tagged as review; got state=%+v", state)
	}
	if len(state.ReviewSkills) != 1 || state.ReviewSkills[0] != "/custom-review" {
		t.Errorf("--skills override not applied: %v", state.ReviewSkills)
	}
}

// TestAttachCmd_ReviewWithoutSkillsOrConfigErrors: the --review flag
// requires either a --skills override or configured skills. Otherwise we
// error rather than tagging a review with an empty skills list.
// TestAttachCmd_ReviewWithoutSkillsOrConfigSucceeds: --review must not
// block attach when neither --skills nor configured skills exist. The
// review is still tagged via Kind + ReviewPrompt (the session's first
// user prompt); ReviewSkills is the queryable convenience, not the
// source of truth, and is allowed to be empty.
func TestAttachCmd_ReviewWithoutSkillsOrConfigSucceeds(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-review-no-skills"
	firstPrompt := "please review this change end-to-end"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"`+firstPrompt+`"},"uuid":"uuid-1"}
`)

	rootCmd := NewRootCmd()
	rootCmd.SetArgs([]string{"session", "attach", "--force", "--review", sessionID})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("attach --review without skills config should succeed; got error: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
	}
	if state.Kind != session.KindAgentReview {
		t.Errorf("Kind = %q, want %q", state.Kind, session.KindAgentReview)
	}
	if state.ReviewPrompt != firstPrompt {
		t.Errorf("ReviewPrompt = %q, want %q", state.ReviewPrompt, firstPrompt)
	}
	if len(state.ReviewSkills) != 0 {
		t.Errorf("ReviewSkills = %v, want empty (no --skills, no config)", state.ReviewSkills)
	}
}

// Regression: `entire attach --review <cursor-session-id>` without
// --agent must attach successfully. The plain attach flow already
// auto-detects Cursor from the transcript; the review path must not
// add a blocking pre-check against the --agent flag's default
// (claude-code), which would have failed when claude-code had no
// matching transcript/config.
func TestAttachCmd_ReviewAutoDetectsAgent(t *testing.T) {
	setupAttachTestRepo(t)

	// Force claude-code transcript lookup to fail so auto-detect kicks in.
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	// Create a valid Cursor transcript in the expected project dir
	// (flat layout: <dir>/<id>.jsonl).
	cursorDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CURSOR_PROJECT_DIR", cursorDir)
	sessionID := "test-review-cursor-autodetect"
	transcriptContent := `{"type":"user","message":{"role":"user","content":"review this"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"reviewing"},"uuid":"a1"}
`
	transcriptFile := filepath.Join(cursorDir, sessionID+".jsonl")
	if err := os.WriteFile(transcriptFile, []byte(transcriptContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Invoke without --agent (flag falls through to DefaultAgentName =
	// claude-code). runAttach's auto-detect should find Cursor.
	rootCmd := NewRootCmd()
	var errBuf, outBuf bytes.Buffer
	rootCmd.SetErr(&errBuf)
	rootCmd.SetOut(&outBuf)
	rootCmd.SetArgs([]string{"session", "attach", "--force", "--review", sessionID})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("attach --review with auto-detect failed: %v\nstderr: %s", err, errBuf.String())
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.Kind != session.KindAgentReview {
		t.Fatalf("expected session tagged as review; got state=%+v", state)
	}
	if state.AgentType != agent.AgentTypeCursor {
		t.Errorf("AgentType = %q, want %q (auto-detect should have found Cursor)", state.AgentType, agent.AgentTypeCursor)
	}
}

// TestAttach_WarnsOnEmptyTranscriptMetadata: a transcript that parses to no
// user prompts and no model must still produce a checkpoint (warn, don't
// fail), with a warning written to stderr — never to stdout, where it would
// interleave with the success lines.
func TestAttach_WarnsOnEmptyTranscriptMetadata(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-empty-meta"
	// Valid JSONL, but no user content and no model field: TurnCount and
	// FirstPrompt both stay zero/empty.
	setupClaudeTranscript(t, sessionID, `{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)

	var out, errOut bytes.Buffer
	if err := runAttach(context.Background(), &out, &errOut, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach should warn, not fail, on empty transcript metadata: %v", err)
	}

	if !strings.Contains(errOut.String(), "no user prompts were parsed") {
		t.Errorf("expected empty-transcript warning on stderr, got: %q", errOut.String())
	}
	// The warning must not leak onto stdout.
	if strings.Contains(out.String(), "no user prompts were parsed") {
		t.Errorf("warning leaked onto stdout: %q", out.String())
	}

	// The checkpoint must still be written.
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.LastCheckpointID.IsEmpty() {
		t.Fatalf("expected checkpoint to be written despite empty metadata; state=%+v", state)
	}
}

// TestAttach_WarnsOnEmptyTranscriptMetadata_Review: with --review and an
// empty transcript, the warning additionally calls out that the review
// prompt will be empty — the review prompt is the point of --review.
func TestAttach_WarnsOnEmptyTranscriptMetadata_Review(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-empty-meta-review"
	setupClaudeTranscript(t, sessionID, `{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)

	var out, errOut bytes.Buffer
	if err := runAttach(context.Background(), &out, &errOut, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:  true,
		Review: true,
	}); err != nil {
		t.Fatalf("runAttach --review should warn, not fail, on empty transcript metadata: %v", err)
	}

	if !strings.Contains(errOut.String(), "no user prompts were parsed") {
		t.Errorf("expected empty-transcript warning on stderr, got: %q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "review prompt will be empty") {
		t.Errorf("expected review-specific warning on stderr, got: %q", errOut.String())
	}
}

// TestAttach_EmptyMetadataReviewWithOverride_NoEmptyPromptWarning: when a
// pending-review marker supplies ReviewPromptOverride, the review prompt is
// NOT empty even with an unparseable transcript, so the review-specific
// warning must be suppressed (the general "no prompts parsed" warning still
// fires).
func TestAttach_EmptyMetadataReviewWithOverride_NoEmptyPromptWarning(t *testing.T) {
	setupAttachTestRepo(t)

	sessionID := "test-attach-empty-meta-review-override"
	setupClaudeTranscript(t, sessionID, `{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)

	var out, errOut bytes.Buffer
	if err := runAttach(context.Background(), &out, &errOut, sessionID, agent.AgentNameClaudeCode, attachOptions{
		Force:                true,
		Review:               true,
		ReviewPromptOverride: "review the auth module for security issues",
	}); err != nil {
		t.Fatalf("runAttach --review with override should not fail: %v", err)
	}

	if !strings.Contains(errOut.String(), "no user prompts were parsed") {
		t.Errorf("expected general empty-transcript warning on stderr, got: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "review prompt will be empty") {
		t.Errorf("review-empty warning must be suppressed when an override prompt is set, got: %q", errOut.String())
	}

	// The override must be recorded as the review prompt.
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil || state.ReviewPrompt != "review the auth module for security issues" {
		t.Errorf("expected override recorded as review prompt; got state=%+v", state)
	}
}

// TestAttachSummaryLine covers the post-attach "Captured: …" footer builder:
// every field present, the token segment omitted when usage is nil or zero,
// and the empty result when nothing is known.
func TestAttachSummaryLine(t *testing.T) {
	t.Parallel()

	tu := &agent.TokenUsage{InputTokens: 1000, OutputTokens: 300}
	if got, want := attachSummaryLine(transcriptMetadata{TurnCount: 12, Model: "claude-opus-4-8"}, tu),
		"12 turns · claude-opus-4-8 · 1.3k tokens"; got != want {
		t.Errorf("attachSummaryLine() = %q, want %q", got, want)
	}

	// nil token usage: token segment omitted; single turn is singular.
	if got, want := attachSummaryLine(transcriptMetadata{TurnCount: 1, Model: "m"}, nil),
		"1 turn · m"; got != want {
		t.Errorf("attachSummaryLine(nil tokens) = %q, want %q", got, want)
	}

	// non-nil but all-zero token usage: token segment still omitted (never
	// render "0 tokens").
	if got, want := attachSummaryLine(transcriptMetadata{TurnCount: 2, Model: "m"}, &agent.TokenUsage{}),
		"2 turns · m"; got != want {
		t.Errorf("attachSummaryLine(zero tokens) = %q, want %q", got, want)
	}

	// Nothing known: empty string (caller skips the line entirely).
	if got := attachSummaryLine(transcriptMetadata{}, nil); got != "" {
		t.Errorf("attachSummaryLine(empty) = %q, want empty", got)
	}
}

// Without a terminal, attach describes the change and makes none until the
// caller reruns with --force; with it, the trailer is added to the unpushed HEAD.
func TestAttach_NonInteractiveNeedsForce(t *testing.T) {
	setupAttachTestRepo(t)
	head := headCommitOf(t)

	sessionID := "test-attach-noninteractive"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)

	var out, errOut bytes.Buffer
	err := runAttach(context.Background(), &out, &errOut, sessionID, agent.AgentNameClaudeCode, attachOptions{})
	if err == nil {
		t.Fatalf("attach without --force and without a terminal succeeded:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "This rewrites git history") || !strings.Contains(errOut.String(), "rerun with --force") {
		t.Errorf("expected the rewrite warning and the --force instruction, got:\n%s", errOut.String())
	}
	if got := headCommitOf(t); got.Hash != head.Hash {
		t.Fatalf("HEAD changed without confirmation: %s", got.Hash)
	}
	if state, err := loadAttachState(t, sessionID); err != nil || state != nil {
		t.Fatalf("session state written without confirmation: %+v (%v)", state, err)
	}

	out.Reset()
	errOut.Reset()
	if err := runAttach(context.Background(), &out, &errOut, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach --force: %v\n%s", err, errOut.String())
	}
	re := regexp.MustCompile(`Added Entire-Checkpoint: ` + id.CheckpointPattern + ` to commit [0-9a-f]+ \(was ` + head.Hash.String()[:12] + `\)`)
	if !re.MatchString(out.String()) {
		t.Errorf("expected HEAD to get the trailer, got:\n%s", out.String())
	}
}

// A checkpoint ID that appears in the body of a commit message, rather than in
// its final trailer block, does not link the commit to that checkpoint: attach
// must not write the attached session into it.
func TestAttach_BodyCheckpointLineDoesNotSelectCheckpoint(t *testing.T) {
	assertAttachIgnoresBodyCheckpoint(t, "Subject\n\nEntire-Checkpoint: a1b2c3d4e5f6\n\nSigned-off-by: Test User <test@example.com>\n")
}

func TestAttach_IndentedCheckpointLineDoesNotSelectCheckpoint(t *testing.T) {
	assertAttachIgnoresBodyCheckpoint(t, "Subject\n\n  Entire-Checkpoint: a1b2c3d4e5f6\n")
}

func TestAttach_CheckpointMentionedInProseDoesNotSelectCheckpoint(t *testing.T) {
	assertAttachIgnoresBodyCheckpoint(t, "Subject\n\nFollow-up to Entire-Checkpoint: a1b2c3d4e5f6 from last week.\n")
}

// Git reads "Entire-Checkpoint:<id>" (no space after the colon) as a trailer,
// so attach joins that checkpoint as it would a canonical trailer.
func TestAttach_NoSpaceTrailerJoinsCheckpoint(t *testing.T) {
	assertAttachJoinsNamedCheckpoint(t, "Subject\n\nEntire-Checkpoint:a1b2c3d4e5f6\n")
}

// commit.cleanup=scissors keeps Entire's explanation below the trailer. Git's
// trailer grammar skips comment lines, so the trailer still links the commit.
func TestAttach_TrailerFollowedByCommentLinesJoinsCheckpoint(t *testing.T) {
	assertAttachJoinsNamedCheckpoint(t, "Subject\n\nEntire-Checkpoint: a1b2c3d4e5f6\n"+
		"# Remove the Entire-Checkpoint trailer above if you don't want to link this commit to Claude Code session context.\n"+
		"# The trailer will be added to your next commit based on this branch.\n")
}

func assertAttachJoinsNamedCheckpoint(t *testing.T, commitMessage string) {
	t.Helper()
	setupAttachTestRepo(t)
	named, state := attachToCommitNamingCheckpoint(t, commitMessage)
	if state.LastCheckpointID != named {
		t.Fatalf("attach wrote the session into %s, want the trailer's checkpoint %s", state.LastCheckpointID, named)
	}
	if summary := readSummary(t, named.String()); len(summary.Sessions) != 2 {
		t.Errorf("joined checkpoint sessions: got %d, want 2", len(summary.Sessions))
	}
}

// attachToCommitNamingCheckpoint stores a checkpoint for an unrelated session,
// commits with commitMessage (which names that checkpoint somewhere), and
// attaches a new session to the commit. Returns the named checkpoint and the
// attached session's state. Requires setupAttachTestRepo.
func attachToCommitNamingCheckpoint(t *testing.T, commitMessage string) (id.CheckpointID, *session.State) {
	t.Helper()
	ctx := context.Background()
	repoDir := mustGetwd(t)
	named := id.MustCheckpointID("a1b2c3d4e5f6")

	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs()).Write(ctx, cpkg.Session{
		CheckpointID: named,
		SessionID:    "unrelated-session",
		Strategy:     "manual-commit",
		Transcript:   redact.AlreadyRedacted([]byte(`{"type":"user","message":"unrelated"}` + "\n")),
		AuthorName:   "Test",
		AuthorEmail:  "test@example.com",
	}); err != nil {
		t.Fatalf("seed unrelated checkpoint: %v", err)
	}

	testutil.WriteFile(t, repoDir, "change.txt", "change")
	testutil.GitAdd(t, repoDir, "change.txt")
	testutil.GitCommit(t, repoDir, commitMessage)

	const sessionID = "attach-body-checkpoint"
	setupClaudeTranscript(t, sessionID, `{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":"hi"},"uuid":"a1"}
`)
	var out bytes.Buffer
	if err := runAttach(ctx, &out, &out, sessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out.String())
	}

	state, err := loadAttachState(t, sessionID)
	if err != nil || state == nil {
		t.Fatalf("load attached session state: %+v (%v)", state, err)
	}
	return named, state
}

func assertAttachIgnoresBodyCheckpoint(t *testing.T, commitMessage string) {
	t.Helper()
	setupAttachTestRepo(t)
	named, state := attachToCommitNamingCheckpoint(t, commitMessage)
	if state.LastCheckpointID == named {
		t.Fatalf("attach wrote the session into checkpoint %s, which the commit only mentions in its body", named)
	}

	headMessage := headCommitOf(t).Message
	if linked := trailers.ParseAllCheckpointsFromFinalTrailerBlock(headMessage, trailers.DefaultCommentPrefix); len(linked) == 0 || linked[0] != state.LastCheckpointID {
		t.Errorf("HEAD's final trailer block should name the attached checkpoint %s, got %v:\n%s",
			state.LastCheckpointID, linked, headMessage)
	}

	if summary := readSummary(t, named.String()); len(summary.Sessions) != 1 {
		t.Errorf("unrelated checkpoint gained sessions: got %d, want 1", len(summary.Sessions))
	}
	repo, err := git.PlainOpen(mustGetwd(t))
	if err != nil {
		t.Fatal(err)
	}
	content, err := cpkg.NewGitStore(repo, cpkg.DefaultV1Refs()).ReadSessionContent(context.Background(), named, 0)
	if err != nil {
		t.Fatalf("read unrelated checkpoint session: %v", err)
	}
	if content.Metadata.SessionID != "unrelated-session" {
		t.Errorf("unrelated checkpoint session = %q, want unrelated-session", content.Metadata.SessionID)
	}
}

// setupAttachTestRepo creates a temp git repo with one commit and enables Entire.
// Returns the repo directory. Caller must not use t.Parallel() (uses t.Chdir).
func setupAttachTestRepo(t *testing.T) {
	t.Helper()
	tmpDir := t.TempDir()
	testutil.InitRepo(t, tmpDir)
	// attach runs `git commit --amend` via the git CLI, which inherits this
	// process's env. Pin git config (gc.auto=0, gc.autoDetach=false) so git
	// doesn't fork a detached `git gc` that keeps writing into the temp repo's
	// .git/objects and races t.TempDir cleanup ("directory not empty", COR-394).
	testutil.IsolateGitConfigEnv(t)
	testutil.WriteFile(t, tmpDir, "init.txt", "init")
	testutil.GitAdd(t, tmpDir, "init.txt")
	testutil.GitCommit(t, tmpDir, "init")
	t.Chdir(tmpDir)
	enableEntire(t, tmpDir)
}

// setupClaudeTranscript creates a fake Claude transcript file.
// The file's mtime is backdated so that waitForTranscriptFlush treats it as
// stale and skips the 3-second poll loop.
func setupClaudeTranscript(t *testing.T, sessionID, content string) {
	t.Helper()
	claudeDir := t.TempDir()
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", claudeDir)
	fpath := filepath.Join(claudeDir, sessionID+".jsonl")
	if err := os.WriteFile(fpath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-3 * time.Minute)
	if err := os.Chtimes(fpath, stale, stale); err != nil {
		t.Fatal(err)
	}
}

// enableEntire creates the .entire/settings.json file to mark Entire as enabled.
func enableEntire(t *testing.T, repoDir string) {
	t.Helper()
	entireDir := filepath.Join(repoDir, ".entire")
	if err := os.MkdirAll(entireDir, 0o750); err != nil {
		t.Fatal(err)
	}
	settingsContent := `{"enabled": true}`
	if err := os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(settingsContent), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestAttach_DiscoversExternalAgents verifies that `entire attach --agent <external>`
// gets past the agent registry check when external_agents is enabled and a
// matching binary is on PATH. Without the DiscoverAndRegister call in the
// attach command, this would fail with "unknown agent: <name>".
//
// This test does not verify end-to-end attach behavior — it asserts only
// that discovery ran. The command is expected to fail later (transcript
// resolution) because we don't stand up a real session.
func TestAttach_DiscoversExternalAgents(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	setupAttachTestRepo(t)

	// Enable external_agents. It goes in the local file: the setting grants
	// execution of entire-agent-* binaries on $PATH, so the loader honors it
	// only from an untracked local override.
	cwd := mustGetwd(t)
	settingsPath := filepath.Join(cwd, ".entire", "settings.local.json")
	if err := os.WriteFile(settingsPath, []byte(`{"external_agents":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Use a unique name so concurrent test runs can't collide in the global
	// agent registry.
	agentName := types.AgentName("attachtest-discovery-agent")

	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "entire-agent-"+string(agentName))
	infoJSON := `{
  "protocol_version": 1,
  "name": "` + string(agentName) + `",
  "type": "Attach Test Agent",
  "description": "Agent for attach discovery test",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {}
}`
	script := "#!/bin/sh\nif [ \"$1\" = \"info\" ]; then\n  echo '" + infoJSON + "'\nfi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write mock agent binary: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cmd := newAttachCmd()
	// Pass a bogus session ID — the point is to exercise the registry check,
	// not full attach flow.
	cmd.SetArgs([]string{"--agent", string(agentName), "-f", "fake-session-id"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	err := cmd.Execute()
	// We expect an error (no transcript), but it must not be the
	// registry-lookup error. A regression (removing DiscoverAndRegister)
	// would produce "unknown agent: attachtest-discovery-agent".
	if err == nil {
		t.Fatalf("expected attach to fail on missing transcript, got success\noutput: %s", out.String())
	}
	if strings.Contains(err.Error(), "unknown agent") {
		t.Fatalf("attach did not discover external agent — got registry miss: %v", err)
	}

	// Also confirm the agent actually landed in the registry, so the check
	// above is meaningful (not merely passing because some other error
	// short-circuited before the registry lookup).
	if _, lookupErr := agent.Get(agentName); lookupErr != nil {
		t.Errorf("expected external agent %q in registry after attach, got: %v", agentName, lookupErr)
	}
}

func runGitInDir(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// TestAttach_OpenCodeFetchesTranscriptForUntrackedSession is a regression test
// for sessions spawned outside a hooked terminal (e.g. by an external session
// host): no hook ever cached an export under .entire/tmp, and
// resolveAndValidateTranscript used to give up because PrepareTranscript was
// only called when the file already existed. OpenCode can materialize the
// transcript via `opencode export`, so attach now consults the
// TranscriptFetcher capability before failing.
func TestAttach_OpenCodeFetchesTranscriptForUntrackedSession(t *testing.T) {
	setupAttachTestRepo(t)
	// Mock-export mode: fetchAndCacheExport returns the pre-written file
	// instead of invoking the opencode CLI.
	t.Setenv("ENTIRE_TEST_OPENCODE_MOCK_EXPORT", "1")

	sessionID := "test-attach-opencode-untracked"
	repoRoot := mustGetwd(t)
	tmpDir := filepath.Join(repoRoot, ".entire", "tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		t.Fatal(err)
	}
	export := `{
  "info": {"id": "test-attach-opencode-untracked", "title": "docs: example"},
  "messages": [
    {
      "info": {"id": "msg_u1", "role": "user", "time": {"created": 1767225600000}},
      "parts": [{"type": "text", "text": "Update the example doc"}]
    },
    {
      "info": {
        "id": "msg_a1", "role": "assistant",
        "providerID": "fireworks-ai", "modelID": "accounts/fireworks/routers/kimi-k3-fast",
        "time": {"created": 1767225660000, "completed": 1767225700000},
        "tokens": {"total": 100, "input": 90, "output": 10, "reasoning": 0, "cache": {"write": 0, "read": 0}}
      },
      "parts": [
        {"type": "tool", "tool": "bash", "callID": "bash_0",
         "state": {"status": "completed", "input": {"command": "git commit -m \"docs: example\""}, "output": "ok"}}
      ]
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(tmpDir, sessionID+".json"), []byte(export), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, sessionID, agent.AgentNameOpenCode, attachOptions{Force: true})
	if err != nil {
		t.Fatalf("runAttach failed: %v", err)
	}

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Load(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		t.Fatal("expected session state to be created")
		return
	}
	if state.LastCheckpointID.IsEmpty() {
		t.Error("expected LastCheckpointID to be set after attach")
	}

	output := out.String()
	if !strings.Contains(output, "Attached session") {
		t.Errorf("expected 'Attached session' in output, got: %s", output)
	}
	if !strings.Contains(output, "Created checkpoint") {
		t.Errorf("expected 'Created checkpoint' in output, got: %s", output)
	}
}

// The refuse error names where the checkpoint actually lives: a ULID is always
// its own ref, even under the git-branch primary, so it must not blame (or
// suggest fetching) the v1 branch.
func TestMissingCheckpointError_NamesCheckpointStorage(t *testing.T) {
	setupAttachTestRepo(t)

	const ulid = "01M3PWG7BKWYH0XJKS810J0XEX"
	const ref = "refs/entire/checkpoints/EX/" + ulid
	msg := missingCheckpointError(context.Background(), id.MustCheckpointID(ulid)).Error()
	if !strings.Contains(msg, "missing from the local checkpoint ref "+ref) {
		t.Errorf("error should name the checkpoint ref; got: %v", msg)
	}
	if !strings.Contains(msg, ref+":"+ref) {
		t.Errorf("error should suggest fetching the checkpoint ref; got: %v", msg)
	}
	if strings.Contains(msg, "entire/checkpoints/v1") {
		t.Errorf("error must not mention the v1 branch for a ULID checkpoint; got: %v", msg)
	}

	msg = missingCheckpointError(context.Background(), id.MustCheckpointID("ffffffffeeee")).Error()
	if !strings.Contains(msg, "missing from the local entire/checkpoints/v1 branch") {
		t.Errorf("hex checkpoint under the branch primary should name the v1 branch; got: %v", msg)
	}

	// Under the git-refs primary a hex checkpoint is read from its ref, then
	// from the pre-migration v1 branch, so both are named and fetchable.
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	const hexRef = "refs/entire/checkpoints/ee/ffffffffeeee"
	msg = missingCheckpointError(context.Background(), id.MustCheckpointID("ffffffffeeee")).Error()
	if !strings.Contains(msg, "missing from the local checkpoint ref "+hexRef+" and entire/checkpoints/v1 branch") {
		t.Errorf("hex checkpoint under the refs primary should name its ref and the v1 branch; got: %v", msg)
	}
	for _, refspec := range []string{hexRef + ":" + hexRef, "entire/checkpoints/v1:entire/checkpoints/v1"} {
		if !strings.Contains(msg, refspec) {
			t.Errorf("error should suggest fetching %q; got: %v", refspec, msg)
		}
	}
}

// A ULID checkpoint lives at its own ref even under the git-branch primary (a
// collaborator on git-refs, or a primary switched back). Attach must find that
// local ref present and append; gating on the v1 branch existing refused it
// because this repo has no v1 branch at all.
func TestAttach_BranchPrimary_AppendsToExistingULIDCheckpoint(t *testing.T) {
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	setupAttachTestRepo(t)

	firstSessionID := "ulid-first-session-original"
	setupClaudeTranscript(t, firstSessionID, `{"type":"user","message":{"role":"user","content":"first"},"uuid":"u1"}
`)
	var out bytes.Buffer
	if err := runAttach(context.Background(), &out, &out, firstSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("first attach failed: %v", err)
	}

	repo, err := git.PlainOpen(mustGetwd(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true); err == nil {
		t.Fatal("precondition: the v1 branch must not exist")
	}

	// Switch to the git-branch primary; the ULID checkpoint stays at its ref.
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-branch")
	secondSessionID := "ulid-second-session-append"
	setupClaudeTranscript(t, secondSessionID, `{"type":"user","message":{"role":"user","content":"second"},"uuid":"u2"}
`)
	out.Reset()
	if err := runAttach(context.Background(), &out, &out, secondSessionID, agent.AgentNameClaudeCode, attachOptions{Force: true}); err != nil {
		t.Fatalf("second attach should append to the local ULID checkpoint; got: %v", err)
	}

	// The append must land in the ULID's ref: a session written to a fresh v1
	// branch instead would be invisible (ULID reads go to refs only) and the
	// orphan branch could clobber the remote on push.
	if _, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true); err == nil {
		t.Fatal("appending to a ULID checkpoint must not create the v1 branch")
	}
	headRef, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	headCommit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		t.Fatal(err)
	}
	existing := trailers.ParseAllCheckpoints(headCommit.Message)
	if len(existing) != 1 || existing[0].Kind() != id.KindULID {
		t.Fatalf("expected one ULID Entire-Checkpoint trailer; got %v", existing)
	}
	stores, err := cpkg.Open(context.Background(), repo, cpkg.OpenOptions{})
	if err != nil {
		t.Fatalf("open checkpoint stores: %v", err)
	}
	summary, err := stores.Persistent.Read(context.Background(), existing[0])
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if summary == nil || len(summary.Sessions) != 2 {
		t.Fatalf("ULID checkpoint should hold both sessions; got %+v", summary)
	}
}

// On a case-insensitive clone the checkpoint ref is stored under its lowercase
// shard, and once packed the canonical name no longer resolves locally. The
// remote still holds the canonical name, which is the one ls-remote must ask for.
func TestConfirmCheckpointDelivered_FoldedPackedRef(t *testing.T) {
	dir, head := foldingShardCaseRepo(t)
	testutil.GitUpdateRef(t, dir, shardCaseFoldedRef, head)
	testutil.RunGit(t, dir, "pack-refs", "--all")

	bare := t.TempDir()
	testutil.RunGit(t, bare, "init", "--bare")
	testutil.RunGit(t, dir, "push", bare, head+":"+shardCaseULIDRef)

	checkpointID, err := id.NewCheckpointID(shardCaseULID)
	if err != nil {
		t.Fatal(err)
	}
	if err := confirmCheckpointDelivered(context.Background(), bare, checkpointID); err != nil {
		t.Fatalf("confirmCheckpointDelivered: %v", err)
	}
}

// A hex checkpoint on the git-refs primary may predate migration and live only
// on the metadata branch. With its own ref absent, the check falls through to
// that branch.
func TestConfirmCheckpointDelivered_HexCheckpointOnMetadataBranch(t *testing.T) {
	t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
	dir, head := shardCaseRepo(t)
	testutil.RunGit(t, dir, "branch", paths.MetadataBranchName, head)

	bare := t.TempDir()
	testutil.RunGit(t, bare, "init", "--bare")
	testutil.RunGit(t, dir, "push", bare, paths.MetadataBranchName)

	checkpointID, err := id.NewCheckpointID("a1b2c3d4e5f6")
	if err != nil {
		t.Fatal(err)
	}
	if err := confirmCheckpointDelivered(context.Background(), bare, checkpointID); err != nil {
		t.Fatalf("confirmCheckpointDelivered: %v", err)
	}
}

// A session no hook reported may hold work from elsewhere, so attach says that
// all of it is saved, and without a terminal waits for the user's agreement. It
// says so again when the agent has already written the transcript.
func TestAttach_UnreportedExternalSessionNeedsAgreement(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	// Agents found on PATH stay registered, so other tests would see this one.
	const child = "ENTIRE_TEST_UNREPORTED_SESSION"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "PASS") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	setupAttachTestRepo(t)
	t.Setenv("ENTIRE_TEST_TTY", "0")
	dir := mustGetwd(t)
	if err := os.WriteFile(filepath.Join(dir, ".entire", "settings.local.json"), []byte(`{"external_agents":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const name = "attachtest-unreported-agent"
	bin, session := t.TempDir(), filepath.Join(t.TempDir(), "s1.jsonl")
	script := `#!/bin/sh
case "$1" in
  info) echo '{"protocol_version":1,"name":"` + name + `","type":"Unreported Test Agent","description":"x","protected_dirs":[],"hook_names":[],"capabilities":{"transcript_fetcher":true}}' ;;
  get-session-dir) echo '{"session_dir":"` + filepath.Dir(session) + `"}' ;;
  resolve-session-file) echo '{"session_file":"` + session + `"}' ;;
  fetch-transcript) echo '{"type":"user","message":{"content":"hello"}}' >'` + session + `'; echo '{"session_file":"` + session + `"}' ;;
  read-transcript) cat '` + session + `' ;;
  chunk-transcript) printf '{"chunks":["%s"]}' "$(base64 | tr -d '\n')" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "entire-agent-"+name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	attach := func(args ...string) (string, error) {
		cmd := newAttachCmd()
		cmd.SetArgs(append([]string{"--agent", name, "s1"}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.Execute()
		return out.String(), err
	}
	for _, when := range []string{"first", "transcript already written"} {
		if out, err := attach(); err == nil || !strings.Contains(out, unreportedSessionWarning) || !strings.Contains(out, "Nothing was changed") {
			t.Fatalf("%s: %v\n%s", when, err, out)
		}
	}
	if out, err := attach("--force"); err != nil || !strings.Contains(out, "Attached session s1") {
		t.Fatalf("--force: %v\n%s", err, out)
	}
}

// Only a session of an external agent that no hook reported needs agreement.
func TestUnreportedSession(t *testing.T) {
	t.Parallel()
	builtIn, err := agent.Get(agent.AgentNameClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	if got := unreportedSession(builtIn, nil); got != nil {
		t.Errorf("built-in agent: %v", got)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	bin := filepath.Join(t.TempDir(), "entire-agent-unreported")
	script := `#!/bin/sh
echo '{"protocol_version":1,"name":"unreported","type":"Unreported","description":"x","protected_dirs":[],"hook_names":[],"capabilities":{}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	plugin, err := external.New(t.Context(), bin)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := external.Wrap(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if got := unreportedSession(ext, &strategy.SessionState{}); got != nil {
		t.Errorf("a session that hooks reported: %v", got)
	}
	if got := unreportedSession(ext, nil); len(got) != 1 {
		t.Errorf("a session that no hook reported: %v", got)
	}
}
