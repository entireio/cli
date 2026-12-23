package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/antigravity"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/factoryaidroid"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/worktreedir"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestCmd creates a minimal cobra.Command with captured stdout for testing.
func newTestCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	return cmd, &stdout
}

// testBaseCommit is a fake commit hash used across classifySession tests.
const testBaseCommit = "abcdef1234567890abcdef1234567890abcdef12"

func TestClassifySession_ActiveStale_NilInteractionTime(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID:           "test-active-nil-time",
		BaseCommit:          testBaseCommit,
		Phase:               session.PhaseActive,
		StepCount:           3,
		LastInteractionTime: nil,
	}

	result := classifySession(state, time.Now())

	require.NotNil(t, result, "active session with nil LastInteractionTime should be stuck")
	assert.Contains(t, result.Reason, "active, started")
	assert.Equal(t, 3, result.CheckpointCount)
}

func TestClassifySession_ActiveStale_OldInteractionTime(t *testing.T) {
	t.Parallel()

	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	state := &strategy.SessionState{
		SessionID:           "test-active-stale",
		BaseCommit:          testBaseCommit,
		Phase:               session.PhaseActive,
		StepCount:           2,
		LastInteractionTime: &twoHoursAgo,
		FilesTouched:        []string{"file1.go", "file2.go"},
	}

	now := time.Now()
	result := classifySession(state, now)

	require.NotNil(t, result, "active session with old interaction time should be stuck")
	assert.Contains(t, result.Reason, "active, last interaction")
	assert.Equal(t, 2, result.CheckpointCount)
	assert.Equal(t, 2, result.FilesTouchedCount)
}

func TestClassifySession_ActiveRecent_Healthy(t *testing.T) {
	t.Parallel()

	fiveMinutesAgo := time.Now().Add(-5 * time.Minute)
	state := &strategy.SessionState{
		SessionID:           "test-active-healthy",
		BaseCommit:          testBaseCommit,
		Phase:               session.PhaseActive,
		StepCount:           1,
		LastInteractionTime: &fiveMinutesAgo,
	}

	result := classifySession(state, time.Now())
	assert.Nil(t, result, "active session with recent interaction should be healthy")
}

func TestClassifySession_EndedWithUncondensedData(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID:    "test-ended-uncondensed",
		BaseCommit:   testBaseCommit,
		Phase:        session.PhaseEnded,
		StepCount:    3,
		FilesTouched: []string{"main.go"},
	}

	result := classifySession(state, time.Now())

	require.NotNil(t, result, "ended session with uncondensed steps should be stuck")
	assert.Equal(t, "ended with uncondensed checkpoint data", result.Reason)
	assert.Equal(t, 3, result.CheckpointCount)
	assert.Equal(t, 1, result.FilesTouchedCount)
}

// An ENDED record-bearing session with no steps has condensable task content.
func TestClassifySession_EndedRecordsOnly_Stuck(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID: "test-ended-records-only", BaseCommit: testBaseCommit, Phase: session.PhaseEnded,
		TaskRecords: []session.TaskRecord{{ToolUseID: "toolu_1", StartedAt: time.Now(), CompletedAt: time.Now()}},
	}

	result := classifySession(state, time.Now())
	require.NotNil(t, result, "ended record-bearing session must be reported")
	assert.Equal(t, "ended with uncondensed checkpoint data", result.Reason)
	assert.Equal(t, 1, result.CheckpointCount)
}

// FullyCondensed + leftover live record (pre-fix state or failed sweep capture) is healthy: everything worth keeping is materialized.
func TestClassifySession_EndedFullyCondensedLeftoverRecord_Healthy(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID: "test-ended-condensed-leftover", BaseCommit: testBaseCommit, Phase: session.PhaseEnded,
		FullyCondensed: true, TaskRecords: []session.TaskRecord{{ToolUseID: "toolu_left", StartedAt: time.Now()}},
	}
	assert.Nil(t, classifySession(state, time.Now()),
		"a FullyCondensed ended session must not be re-flagged for a leftover live record")
}

func TestClassifySession_EndedZeroStepCount_Healthy(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID:  "test-ended-zero-steps",
		BaseCommit: "1234567890abcdef1234567890abcdef12345678",
		Phase:      session.PhaseEnded,
		StepCount:  0,
	}

	result := classifySession(state, time.Now())
	assert.Nil(t, result, "ended session with no pending work should be healthy")
}

func TestClassifySession_IdlePhase_Healthy(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID:  "test-idle",
		BaseCommit: testBaseCommit,
		Phase:      session.PhaseIdle,
		StepCount:  1,
	}

	result := classifySession(state, time.Now())
	assert.Nil(t, result, "IDLE session should be healthy")
}

func TestClassifySession_EmptyPhase_Healthy(t *testing.T) {
	t.Parallel()

	state := &strategy.SessionState{
		SessionID:  "test-empty-phase",
		BaseCommit: testBaseCommit,
		Phase:      "",
		StepCount:  1,
	}

	result := classifySession(state, time.Now())
	assert.Nil(t, result, "empty phase (backward compat) should be healthy")
}

func TestClassifySession_StalenessThresholdBoundary(t *testing.T) {
	t.Parallel()

	now := time.Now()

	// Exactly at the threshold — should be stuck (> check, not >=, but let's verify)
	justOverThreshold := now.Add(-session.StuckActiveThreshold - time.Second)
	state := &strategy.SessionState{
		SessionID:           "test-boundary-over",
		BaseCommit:          testBaseCommit,
		Phase:               session.PhaseActive,
		StepCount:           1,
		LastInteractionTime: &justOverThreshold,
	}

	result := classifySession(state, now)
	require.NotNil(t, result, "session just over staleness threshold should be stuck")

	// Just under the threshold — should be healthy
	justUnderThreshold := now.Add(-session.StuckActiveThreshold + time.Minute)
	state2 := &strategy.SessionState{
		SessionID:           "test-boundary-under",
		BaseCommit:          testBaseCommit,
		Phase:               session.PhaseActive,
		StepCount:           1,
		LastInteractionTime: &justUnderThreshold,
	}

	result2 := classifySession(state2, now)
	assert.Nil(t, result2, "session just under staleness threshold should be healthy")
}

// Distinct parentless commits have no common ancestor.
// writeRootlessMetadataCommit builds a metadata commit with an empty tree.
// parents is variadic so a test can build connected history (shared base, two
// children) without a second copy of the go-git plumbing dance; passing none
// yields the rootless commit the disconnection tests want.
func writeRootlessMetadataCommit(t *testing.T, repo *git.Repository, message string, parents ...plumbing.Hash) plumbing.Hash {
	t.Helper()
	emptyTree := &object.Tree{Entries: []object.TreeEntry{}}
	treeObj := repo.Storer.NewEncodedObject()
	require.NoError(t, emptyTree.Encode(treeObj))
	treeHash, err := repo.Storer.SetEncodedObject(treeObj)
	require.NoError(t, err)

	commitObj := &object.Commit{
		Author:    object.Signature{Name: "test", Email: "test@test.com", When: time.Now()},
		Committer: object.Signature{Name: "test", Email: "test@test.com", When: time.Now()},
		Message:   message,
		TreeHash:  treeHash,

		ParentHashes: parents,
	}
	enc := repo.Storer.NewEncodedObject()
	require.NoError(t, commitObj.Encode(enc))
	hash, err := repo.Storer.SetEncodedObject(enc)
	require.NoError(t, err)
	return hash
}

// Outside a repository, doctor still runs the checks that read only per-user
// state (config.json, user-level hooks, user redaction rules, the personal
// store), then stops with one "not a git repository" error instead of running
// every repository check and printing each failure.
func TestRunSessionsFix_NotAGitRepository(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir, t.Setenv, and the worktree-root cache.
	for _, tc := range []struct {
		name         string
		badConfig    bool
		userSettings string
		wantOutput   []string
	}{
		{name: "valid config", wantOutput: nil},
		{name: "invalid config", badConfig: true, wantOutput: []string{"Per-user config: INVALID", `unknown key "tokenstore"`}},
		{
			name:         "global enable reports user-level hooks",
			userSettings: `{"global_enable": true}`,
			wantOutput:   []string{"Claude Code user-level hooks: MISSING"},
		},
		{
			name:         "unreadable user settings",
			userSettings: `{"global_enable": tru`,
			wantOutput:   []string{"Entire user settings: UNREADABLE"},
		},
		{
			name:         "user redaction rule not applied",
			userSettings: `{"user_redaction":{"all":{"custom_redactions":{"A":"aaa_[0-9"}}}}`,
			wantOutput:   []string{"User redaction rules: NOT ALL APPLIED"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGitConfigEnv(t)
			if tc.badConfig {
				writeBadConfig(t)
			} else {
				t.Setenv(userdirs.EnvConfigDir, t.TempDir())
			}
			if tc.userSettings != "" {
				settingsPath := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
				if err := os.WriteFile(settingsPath, []byte(tc.userSettings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			isolateAgentUserHomes(t)
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Chdir(t.TempDir())
			paths.ClearWorktreeRootCache()
			t.Cleanup(paths.ClearWorktreeRootCache)
			strategy.ResetRedactionConfiguredForTest()
			t.Cleanup(strategy.ResetRedactionConfiguredForTest)

			cmd := newDoctorCmd()
			cmd.SilenceErrors = true
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetContext(context.Background())

			err := cmd.Execute()
			if err == nil || err.Error() != "not a git repository" {
				t.Fatalf("err = %v, want \"not a git repository\"", err)
			}
			got := out.String()
			for _, want := range tc.wantOutput {
				if !strings.Contains(got, want) {
					t.Errorf("doctor output missing %q:\n%s", want, got)
				}
			}
			for _, unwanted := range []string{
				"failed to open repository",
				"exit status 128",
				"metadata check failed",
				"legacy shadow branch check failed",
				"failed to list session states",
				"No stuck sessions found",
			} {
				if strings.Contains(got, unwanted) {
					t.Errorf("doctor ran a repository check (%q):\n%s", unwanted, got)
				}
			}
			if len(tc.wantOutput) == 0 && got != "" {
				t.Fatalf("doctor outside a repository printed %q, want no output", got)
			}
		})
	}
}

// TestRunSessionsFix_MetadataCheckFailure_PropagatesError verifies that when
// checkDisconnectedMetadata fails, runSessionsFix returns a SilentError so the
// custom stderr message is not printed twice by main.go.
func TestRunSessionsFix_MetadataCheckFailure_PropagatesError(t *testing.T) {
	// Cannot use t.Parallel() because t.Chdir modifies process-global state.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	// Create a real local metadata branch
	localHash := writeRootlessMetadataCommit(t, repo, "metadata")
	localRef := plumbing.NewHashReference(
		plumbing.NewBranchReferenceName(paths.MetadataBranchName), localHash)
	require.NoError(t, repo.Storer.SetReference(localRef))

	// Configure an origin remote so origin is a checkpoint read candidate —
	// the metadata check only consults tracking refs of configured candidates.
	testutil.AddRemote(t, dir, "origin", "https://example.com/origin.git")

	// Create a remote-tracking ref that points to a nonexistent object.
	// This makes IsMetadataDisconnected call git merge-base with a bad hash,
	// which fails with a non-0/1 exit code → treated as an error.
	bogusHash := plumbing.NewHash("0000000000000000000000000000000000000001")
	remoteRef := plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName), bogusHash)
	require.NoError(t, repo.Storer.SetReference(remoteRef))

	// Build a minimal cobra command with captured output and context
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err = runSessionsFix(cmd, true)

	// The metadata check error should be propagated, not swallowed.
	// It should be SilentError because the user-facing message was already printed.
	require.Error(t, err, "runSessionsFix should return error when metadata check fails")
	var silentErr *SilentError
	require.ErrorAs(t, err, &silentErr)
	assert.Contains(t, err.Error(), "metadata check failed")
	assert.Contains(t, stderr.String(), "Error: metadata check failed")
}

// Even forced doctor repairs must not advance local state from a legacy tier.
func TestCheckDisconnectedMetadata_NonElectedRemote_ReportOnly(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and IsolateGitConfigEnv (t.Setenv)
	// modify process-global state.
	testutil.IsolateGitConfigEnv(t)
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	// Local metadata branch and origin's tracking ref share no common
	// ancestor — a genuine disconnection on the NON-elected remote.
	localHash := writeRootlessMetadataCommit(t, repo, "local metadata")
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.NewBranchReferenceName(paths.MetadataBranchName), localHash)))

	remoteHash := writeRootlessMetadataCommit(t, repo, "stale origin metadata")
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName), remoteHash)))

	// The election picks upstream; origin is only the read-only legacy tier.
	testutil.AddRemote(t, dir, "origin", "https://example.com/origin.git")
	testutil.AddRemote(t, dir, "upstream", "https://example.com/upstream.git")
	testutil.WriteCheckpointPushRemoteSetting(t, dir, "upstream")

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	require.NoError(t, checkDisconnectedMetadata(cmd, newDoctorFixes(true)))

	output := stdout.String()
	assert.Contains(t, output, "Metadata branches: DISCONNECTED",
		"the disconnection must still be reported")
	assert.Contains(t, output, "not the elected checkpoint sync remote",
		"the gate must explain why the repair is withheld")
	assert.NotContains(t, output, "Fixed: metadata branches reconciled",
		"the repair must not run against a non-elected remote")

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err)
	assert.Equal(t, localHash, localRef.Hash(),
		"local v1 must be untouched — origin's stale tracking ref never drives a local-ref rewrite")
}

func TestRunSessionsFix_ForceDiscardOutput_Indented(t *testing.T) {
	// Cannot use t.Parallel() because t.Chdir modifies process-global state.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	state := &strategy.SessionState{
		SessionID:  "2026-02-02-doctor-output",
		BaseCommit: testBaseCommit,
		Phase:      session.PhaseActive,
		StartedAt:  time.Now().Add(-2 * time.Hour),
	}
	require.NoError(t, strategy.SaveSessionState(context.Background(), state))

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	require.NoError(t, runSessionsFix(cmd, true))
	assert.Empty(t, stderr.String())

	output := stdout.String()
	assert.Contains(t, output, "✓ Metadata branches: OK")
	assert.Contains(t, output, "Found 1 stuck session(s):")
	assert.Contains(t, output, "  Session: 2026-02-02-doctor-output")
	assert.Contains(t, output, "  ✓ Discarded session 2026-02-02-doctor-output")

	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "Discarded session") {
			assert.True(t, strings.HasPrefix(line, "  ✓ "), "expected nested success line to stay indented: %q", line)
		}
	}
}

// TestRunSessionsFix_NonInteractive_HintsForceInsteadOfPrompting — `entire
// doctor` without --force used to open the stuck-session huh prompt even with
// no TTY to ask on, crashing mid-scan with "bubbletea: could not open TTY" and
// exiting 1. Non-interactive callers (agents, CI) must instead get the
// diagnosis for EVERY stuck session (no early return after the first hint),
// a Fix: line disclosing what --force would do, and the --force hint, with
// the sessions left untouched.
// newTestCmd is not used here because it discards the stderr buffer; this
// test asserts stderr stays empty.
func TestRunSessionsFix_NonInteractive_HintsForceInsteadOfPrompting(t *testing.T) {
	// Cannot use t.Parallel() because t.Chdir modifies process-global state.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	for _, id := range []string{"2026-08-17-doctor-no-tty", "2026-08-17-doctor-no-tty-2"} {
		state := &strategy.SessionState{
			SessionID:  id,
			BaseCommit: testBaseCommit,
			Phase:      session.PhaseActive,
			StartedAt:  time.Now().Add(-2 * time.Hour),
		}
		require.NoError(t, strategy.SaveSessionState(context.Background(), state))
	}

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	require.NoError(t, runSessionsFix(cmd, false))
	assert.Empty(t, stderr.String())

	output := stdout.String()
	assert.Contains(t, output, "Found 2 stuck session(s):")
	assert.Contains(t, output, "  Session: 2026-08-17-doctor-no-tty")
	assert.Contains(t, output, "  Session: 2026-08-17-doctor-no-tty-2")
	// No pending work exists, so --force would discard — the hint must say so.
	assert.Contains(t, output, "  Fix: discard (no condensable checkpoint data).")
	assert.Contains(t, output, "entire doctor --force")
	assert.NotContains(t, output, "Discarded session")
	assert.NotContains(t, output, "Condensed session")

	// The sessions must survive untouched so --force (or an interactive run)
	// can still act on them.
	states, err := strategy.ListSessionStates(context.Background())
	require.NoError(t, err)
	require.Len(t, states, 2)
	ids := []string{states[0].SessionID, states[1].SessionID}
	assert.ElementsMatch(t, []string{"2026-08-17-doctor-no-tty", "2026-08-17-doctor-no-tty-2"}, ids)
}

func TestRunSessionsFix_NonInteractive_TaskContentHintMatchesForceCondense(t *testing.T) {
	// Cannot use t.Parallel() because t.Chdir modifies process-global state.
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	state := &strategy.SessionState{
		SessionID:  "2026-08-20-doctor-task-content",
		BaseCommit: testBaseCommit,
		Phase:      session.PhaseEnded,
		StartedAt:  time.Now().Add(-2 * time.Hour),
		TaskRecords: []session.TaskRecord{{
			ToolUseID:   "toolu_doctor_task_content",
			StartedAt:   time.Now().Add(-time.Hour),
			CompletedAt: time.Now(),
		}},
	}
	require.NoError(t, strategy.SaveSessionState(context.Background(), state))

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	require.NoError(t, runSessionsFix(cmd, false))
	assert.Empty(t, stderr.String())

	output := stdout.String()
	assert.Contains(t, output, "  Fix: condense to permanent storage.")
	assert.NotContains(t, output, "  Fix: discard (no condensable checkpoint data).")
}

// Doctor's logging setup must cover the whole command, not just the
// exited-session sweep. With no exited session to finalize — the common case,
// and the one this fixture builds — the sweep returns before it touches logging,
// so the condense and discard handlers that run afterwards would emit structured
// slog lines to slog.Default(), i.e. onto the user's terminal interleaved with
// doctor's own report.
//
// Cannot use t.Parallel(): t.Chdir and the process-global slog default.
func TestRunSessionsFix_HandlerLogsStayOffTheTerminal(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	// Already ended, so never a candidate for the exited-owner sweep, but stuck
	// with uncondensed data — which sends --force down the condensing path, and
	// CondenseSessionByID logs.
	require.NoError(t, strategy.SaveSessionState(context.Background(), &strategy.SessionState{
		SessionID:  "2026-02-02-doctor-logging",
		BaseCommit: testBaseCommit,
		Phase:      session.PhaseEnded,
		StepCount:  3,
		StartedAt:  time.Now().Add(-2 * time.Hour),
	}))

	// Anything reaching slog.Default() is on the user's terminal in production.
	var fallback bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&fallback, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// The root pre-run installs the logger for every command; this stands in for
	// it, since runSessionsFix is called directly rather than through the tree.
	l, logErr := newLogger(context.Background())
	require.NoError(t, logErr)
	t.Cleanup(func() { _ = l.Close() })

	cmd, _ := newTestCmd(t)
	cmd.SetContext(logging.WithLogger(cmd.Context(), l))
	require.NoError(t, runSessionsFix(cmd, true))
	require.NoError(t, l.Close()) // flush before reading the file

	assert.Empty(t, fallback.String(),
		"handler logs went to slog.Default() (the user's terminal) instead of .entire/logs/")

	logged, err := os.ReadFile(filepath.Join(dir, ".entire", "logs", "entire.log"))
	require.NoError(t, err, "doctor did not initialize file logging")
	assert.NotEmpty(t, logged, "nothing was logged, so this test proves nothing about where logs go")
}

// An unwritable .entire/logs is the one Entire failure with no channel of its
// own: the write that would report it is the write being dropped, so it exits 0
// with an empty log and looks exactly like a repo where nothing ran. doctor is
// the command users reach for when a redaction rule seems not to fire, so it has
// to be the one that says so.
func TestCheckLogSink_ReportsUnwritableLogDirectory(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	// A regular file where the directory must go. Chosen over chmod because it
	// fails MkdirAll on Windows too, where the test suite also runs.
	entireDir := filepath.Join(dir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "logs"), []byte("not a directory"), 0o600))

	l, err := newLogger(context.Background())
	require.NoError(t, err, "an unusable log dir must not fail logger construction")
	t.Cleanup(func() { _ = l.Close() })

	cmd, stdout := newTestCmd(t)
	cmd.SetContext(logging.WithLogger(cmd.Context(), l))
	checkLogSink(cmd)

	output := stdout.String()
	assert.Contains(t, output, "Operational logs: NOT WRITABLE")
	assert.Contains(t, output, logging.LogsDir,
		"the report must name the directory to fix")
}

// The check has to be silent on the happy path, or it trains users to skip
// doctor's output — and silent for a repo that never set Entire up, where the
// entry point installs no logger and there is nothing to nag about.
func TestCheckLogSink_SilentWhenWritableOrAbsent(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	t.Run("writable", func(t *testing.T) {
		l, err := newLogger(context.Background())
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		cmd, stdout := newTestCmd(t)
		cmd.SetContext(logging.WithLogger(cmd.Context(), l))
		checkLogSink(cmd)

		assert.Empty(t, stdout.String(), "a writable log directory must produce no output")
	})

	t.Run("no logger installed", func(t *testing.T) {
		cmd, stdout := newTestCmd(t)
		checkLogSink(cmd)

		assert.Empty(t, stdout.String(),
			"a repo where Entire was never set up has no logger and nothing to report")
	})
}

// A symlinked directory under .entire stops that whole subtree being written —
// no session metadata, or no logs to explain why — and nothing else in the CLI
// says so, because the refusal happens inside a hook whose output nobody reads.
func TestCheckEntireDirSymlinks_ReportsSymlinkedSubdirectory(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(entiredir.Reset)

	entireDir := filepath.Join(dir, paths.EntireDir)
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(entireDir, "logs")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkEntireDirSymlinks(cmd)

	output := stdout.String()
	assert.Contains(t, output, "SYMLINKS PRESENT")
	assert.Contains(t, output, ".entire/logs", "the report must name the path to fix")
	assert.Contains(t, output, elsewhere, "and where it currently points")
}

// Nested links matter as much as top-level ones: a symlinked session directory
// silently diverts one session's metadata while every other session looks fine.
func TestCheckEntireDirSymlinks_ReportsNestedSymlink(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(entiredir.Reset)

	sessionDir := filepath.Join(dir, paths.EntireMetadataDir, "2026-01-01-abc")
	require.NoError(t, os.MkdirAll(sessionDir, 0o750))
	if err := os.Symlink(t.TempDir(), filepath.Join(sessionDir, "assets")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkEntireDirSymlinks(cmd)

	assert.Contains(t, stdout.String(), "metadata/2026-01-01-abc/assets")
}

// Silent on the happy path and on a repo that never created .entire, or the
// check trains users to skip doctor's output.
func TestCheckEntireDirSymlinks_SilentWhenClean(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(entiredir.Reset)

	t.Run("no .entire at all", func(t *testing.T) {
		cmd, stdout := newTestCmd(t)
		checkEntireDirSymlinks(cmd)
		assert.Empty(t, stdout.String())
	})

	t.Run("real directories only", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, paths.EntireTmpDir), 0o750))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, paths.EntireMetadataDir), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, paths.EntireDir, "settings.json"), []byte("{}"), 0o600))

		cmd, stdout := newTestCmd(t)
		checkEntireDirSymlinks(cmd)
		assert.Empty(t, stdout.String())
	})
}

// The capture path must actually refuse, not just be reported on: a symlinked
// .entire/tmp means the pre-prompt state write fails loudly instead of landing
// outside the repository.
func TestCapturePrePromptState_RefusesSymlinkedTmpDir(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(entiredir.Reset)

	entireDir := filepath.Join(dir, paths.EntireDir)
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(entireDir, "tmp")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	err := CapturePrePromptState(context.Background(), nil, "2026-01-01-sess", "")
	require.ErrorIs(t, err, osroot.ErrSymlinkedPath)

	entries, readErr := os.ReadDir(elsewhere)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "nothing may be written through the link")
}

// TestCheckCodexHookTrust_SilentWhenCodexNotInstalled — `entire doctor`
// shouldn't print anything Codex-related when this repo doesn't have
// .codex/hooks.json. Other agents (Claude, Cursor) keep their existing
// quiet behavior; the codex check has to be opt-in by file presence.
func TestCheckCodexHookTrust_SilentWhenCodexNotInstalled(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.NotContains(t, stdout.String(), "Codex hook trust")
}

func TestCheckCodexHookTrust_MalformedAuthorityReportsInvalid(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".codex"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".codex", "hooks.json"), []byte(`{"hooks":`), 0o600))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	out := stdout.String()
	require.Contains(t, out, "Codex hooks: MALFORMED DISCOVERED CONFIGURATION")
	require.Contains(t, out, resolvedHooksPath(t, dir))
	require.Contains(t, out, "unexpected end of JSON input")
	require.NotContains(t, out, "✓ Codex hooks: INSTALLED")
	require.NotContains(t, out, "Codex hook trust:")
	require.NotContains(t, OutdatedHookAgents(context.Background()), agent.AgentNameCodex)
}

func TestCheckCodexHookTrust_SilentForUserOnlyHooks(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".codex"), 0o750))
	userOnly := `{"custom":true,"hooks":{"Stop":[{"matcher":null,"hooks":[{"type":"command","command":"my-user-hook"}]}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".codex", "hooks.json"), []byte(userOnly), 0o600))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.NotContains(t, stdout.String(), "Codex hooks:")
	require.NotContains(t, GetAgentsWithHooksInstalled(context.Background()), agent.AgentNameCodex)
	require.NotContains(t, OutdatedHookAgents(context.Background()), agent.AgentNameCodex)
}

// resolvedHooksPath returns the .codex/hooks.json path under dir using the
// symlink-resolved form `git rev-parse --show-toplevel` would return. Test
// fixtures need this because t.TempDir() can produce a /var path while git
// hands back the /private/var equivalent on macOS — divergence between the
// two breaks the trust-state key match the production code uses.
func resolvedHooksPath(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return filepath.Join(resolved, ".codex", "hooks.json")
}

// canonicalCodexHooksJSON returns a hooks.json declaring every canonical
// Entire-managed event. Tests use this as the "current"
// install baseline so the missing-hooks check passes.
func canonicalCodexHooksJSON() string {
	return `{"hooks":{
		"SessionStart":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex session-start","timeout":30}]}],
		"SessionEnd":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex session-end","timeout":3}]}],
		"UserPromptSubmit":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex user-prompt-submit","timeout":30}]}],
		"Stop":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex stop","timeout":30}]}],
		"PostToolUse":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex post-tool-use","timeout":30}]}],
		"SubagentStart":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex subagent-start","timeout":30}]}],
		"SubagentStop":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex subagent-stop","timeout":30}]}]
	}}`
}

func writeCodexHooksForDiagnosticTest(t *testing.T, root, contents string) {
	t.Helper()
	projectDir := filepath.Join(root, ".codex")
	require.NoError(t, os.MkdirAll(projectDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, codex.HooksFileName), []byte(contents), 0o600))
}

// TestCheckCodexHookTrust_OKWhenAllTrusted prints "✓ Codex hook trust: OK"
// when every event declared in hooks.json has a matching state entry, whether
// Codex wrote the keys as TOML basic strings (Unix) or literal strings
// (Windows, where the path contains backslashes).
func TestCheckCodexHookTrust_OKWhenAllTrusted(t *testing.T) {
	for _, style := range []struct {
		name   string
		header func(key string) string
	}{
		{"double-quoted", func(key string) string {
			return `[hooks.state."` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(key) + `"]`
		}},
		{"single-quoted", func(key string) string { return `[hooks.state.'` + key + `']` }},
	} {
		t.Run(style.name, func(t *testing.T) {
			dir := setupGitRepoForPhaseTest(t)
			t.Chdir(dir)

			codexDir := filepath.Join(dir, ".codex")
			require.NoError(t, os.MkdirAll(codexDir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(codexDir, "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))

			hooksPath := resolvedHooksPath(t, dir)
			codexHome := filepath.Join(t.TempDir(), "codex-home")
			require.NoError(t, os.MkdirAll(codexHome, 0o750))
			var configTOML strings.Builder
			for _, ev := range []string{"session_start", "session_end", "user_prompt_submit", "stop", "post_tool_use", "subagent_start", "subagent_stop"} {
				configTOML.WriteString(style.header(hooksPath+":"+ev+":0:0") + "\ntrusted_hash = \"sha256:aaa\"\n\n")
			}
			require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(configTOML.String()), 0o600))
			t.Setenv("CODEX_HOME", codexHome)

			cmd, stdout := newTestCmd(t)
			require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
			require.Contains(t, stdout.String(), "✓ Codex hooks: INSTALLED")
			require.Contains(t, stdout.String(), "✓ Codex hook approval records: PRESENT")
		})
	}
}

// TestCheckCodexHookTrust_ListsMissingEvents prints the gap list when a
// hook event has no corresponding trusted_hash. Pinning the format
// keeps the doctor output script-grep-friendly.
func TestCheckCodexHookTrust_ListsMissingEvents(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	codexDir := filepath.Join(dir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))

	hooksPath := resolvedHooksPath(t, dir)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	require.NoError(t, os.MkdirAll(codexHome, 0o750))
	// Trust all but one — PostToolUse is the gap.
	configTOML := `[hooks.state.'` + hooksPath + `:session_start:0:0']
trusted_hash = "sha256:aaa"

[hooks.state.'` + hooksPath + `:session_end:0:0']
trusted_hash = "sha256:eee"

[hooks.state.'` + hooksPath + `:user_prompt_submit:0:0']
trusted_hash = "sha256:bbb"

[hooks.state.'` + hooksPath + `:stop:0:0']
trusted_hash = "sha256:ccc"
`
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(configTOML), 0o600))
	t.Setenv("CODEX_HOME", codexHome)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))

	out := stdout.String()
	require.Contains(t, out, "Codex hook trust: REVIEW NEEDED")
	// The fixture trusts session_start/user_prompt_submit/stop, so the remaining
	// three declared events are untrusted. Codex refuses to run untrusted hooks, so
	// each one named here is a hook that silently would not fire.
	require.Contains(t, out, "3 installed hook(s)")
	require.Contains(t, out, "- post_tool_use")
	require.Contains(t, out, "- subagent_start")
	require.Contains(t, out, "- subagent_stop")
	require.Contains(t, out, "Open /hooks inside Codex")
}

func TestCheckCodexHookTrust_UnknownWhenApprovalRecordsUnreadable(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".codex"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".codex", "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "missing-codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "✓ Codex hooks: INSTALLED")
	require.Contains(t, stdout.String(), "Codex hook trust: UNKNOWN")
	require.Contains(t, stdout.String(), "review their active state")
}

func TestCheckCodexHookTrust_LinkedWorktreeReportsInactiveCurrentWorktreeFile(t *testing.T) {
	tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(linkedRoot, ".codex"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(linkedRoot, ".codex", "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))
	t.Chdir(linkedRoot)
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	out := stdout.String()
	require.Contains(t, out, "Codex hooks: NOT ACTIVE IN THIS WORKTREE")
	require.Contains(t, out, resolvedHooksPath(t, linkedRoot))
	require.Contains(t, out, resolvedHooksPath(t, repoRoot))
	require.Contains(t, out, "Codex will read the discovered file above, not the current-worktree file above")
	require.Contains(t, out, ".codex/hooks.json is tracked — commit it and make sure the root worktree has it")
	require.Contains(t, out, "(merge to the default branch, or check that branch out there).")
	require.NotContains(t, out, "If that root is a Git checkout")
	require.NotContains(t, out, "In a .bare layout")
	require.NotContains(t, out, "migrate")
	require.Contains(t, GetAgentsWithHooksInstalled(context.Background()), agent.AgentNameCodex)
	require.NotContains(t, OutdatedHookAgents(context.Background()), agent.AgentNameCodex)
}

// TestCheckCodexHookTrust_BareWorktreeReportsActiveRootHooks verifies the
// healthy state when Codex discovers the layout root's project hooks.
func TestCheckCodexHookTrust_BareWorktreeReportsActiveRootHooks(t *testing.T) {
	tmp, layoutRoot, linkedRoot := setupBareRepoForDoctorTest(t)
	ag := &codex.CodexAgent{}
	t.Chdir(layoutRoot)
	_, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	t.Chdir(linkedRoot)
	_, err = ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	t.Chdir(linkedRoot)
	paths.ClearWorktreeRootCache()
	session.ClearGitCommonDirCache()
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	out := stdout.String()
	require.Contains(t, out, "✓ Codex hooks: ACTIVE (via root checkout)")
	require.Contains(t, out, resolvedHooksPath(t, layoutRoot))
	require.NotContains(t, out, "CURRENT-WORKTREE FILE NOT DISCOVERED")
	require.NotContains(t, out, "run `entire doctor`")
}

func TestCheckCodexHookTrust_InvalidWorktreePrecedesDiscoveredHooks(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("directory symlinks require privileges on Windows")
	}

	for _, test := range []struct {
		name       string
		discovered string
	}{
		{name: "healthy discovered hooks", discovered: canonicalCodexHooksJSON()},
		{name: "invalid discovered hooks", discovered: "{"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
			writeCodexHooksForDiagnosticTest(t, repoRoot, test.discovered)
			require.NoError(t, os.Symlink(filepath.Join(repoRoot, ".codex"), filepath.Join(linkedRoot, ".codex")))
			t.Chdir(linkedRoot)
			t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))

			cmd, stdout := newTestCmd(t)
			require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
			out := stdout.String()
			if test.discovered == "{" {
				require.Contains(t, out, "Codex hooks: MALFORMED DISCOVERED CONFIGURATION")
			} else {
				require.Contains(t, out, "Codex hooks: PROJECT LAYER MISSING")
			}
			if test.discovered == "{" {
				require.Contains(t, out, resolvedHooksPath(t, repoRoot))
			} else {
				require.Contains(t, out, filepath.Dir(resolvedHooksPath(t, linkedRoot))+" (missing)")
			}
			require.NotContains(t, out, "INVALID CURRENT-WORKTREE CONFIGURATION")
			require.NotContains(t, out, "✓ Codex hooks: INSTALLED")
			require.NotContains(t, out, "Codex hook trust: REVIEW NEEDED")
		})
	}
}

func TestCheckCodexHookTrust_SecondWorktreeLocalCopyRemainsLocal(t *testing.T) {
	tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))
	ag := &codex.CodexAgent{}

	t.Chdir(repoRoot)
	count, err := ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Positive(t, count)

	legacyPath := filepath.Join(linkedRoot, ".codex", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o750))
	require.NoError(t, os.WriteFile(legacyPath, []byte(canonicalCodexHooksJSON()), 0o600))
	t.Chdir(linkedRoot)
	require.Equal(t, agent.HooksOutdated, ag.CheckHookConfig(context.Background()))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "✓ Codex hooks: ACTIVE (via root checkout)")
	require.NotContains(t, stdout.String(), "remove")

	count, err = ag.InstallHooks(context.Background(), false)
	require.NoError(t, err)
	require.Positive(t, count)
	require.FileExists(t, legacyPath)
	require.Equal(t, agent.HooksCurrent, ag.CheckHookConfig(context.Background()))
}

func TestCheckCodexHookTrust_LinkedWorktreeReadsAuthoritativeMissingHooks(t *testing.T) {
	tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".codex"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(linkedRoot, ".codex"), 0o750))
	stale := `{"hooks":{
  "SessionStart":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex session-start"}]}],
  "UserPromptSubmit":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex user-prompt-submit"}]}],
  "Stop":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex stop"}]}]
}}`
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, ".codex", "hooks.json"), []byte(stale), 0o600))
	t.Chdir(linkedRoot)
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "Codex hooks: OUT OF DATE")
	require.Contains(t, stdout.String(), "- post_tool_use")
	require.NotContains(t, stdout.String(), "MISPLACED")
}

func TestCheckCodexHookTrust_LinkedWorktreeReportsMissingProjectLayer(t *testing.T) {
	tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".codex"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, ".codex", "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))
	t.Chdir(linkedRoot)
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	out := stdout.String()
	require.Contains(t, out, "Codex hooks: PROJECT LAYER MISSING")
	require.Contains(t, out, filepath.Dir(resolvedHooksPath(t, linkedRoot))+" (missing)")
	require.Contains(t, out, resolvedHooksPath(t, repoRoot))
	require.Contains(t, out, ".codex/hooks.json is tracked — commit it and make sure the root worktree has it")
	require.NotContains(t, out, "In a .bare layout")
	require.NotContains(t, GetAgentsWithHooksInstalled(context.Background()), agent.AgentNameCodex)
	require.NotContains(t, OutdatedHookAgents(context.Background()), agent.AgentNameCodex)
}

func TestCheckCodexHookTrust_LinkedSubmoduleUsesCurrentWorktreeFallback(t *testing.T) {
	linkedSubmoduleRoot := setupLinkedSubmoduleForDoctorTest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(linkedSubmoduleRoot, ".codex"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(linkedSubmoduleRoot, ".codex", "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))
	t.Chdir(linkedSubmoduleRoot)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "Codex hooks: OUT OF DATE")
	require.NotContains(t, stdout.String(), "Codex hooks: UNRESOLVED")
	require.Contains(t, GetAgentsWithHooksInstalled(context.Background()), agent.AgentNameCodex)
	require.NotContains(t, OutdatedHookAgents(context.Background()), agent.AgentNameCodex)
}

func TestCheckCodexHookTrust_CodexHomeCollisionReportsUnsupported(t *testing.T) {
	_, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".codex"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(linkedRoot, ".codex"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(linkedRoot, ".codex", "hooks.json"), []byte(canonicalCodexHooksJSON()), 0o600))
	t.Chdir(linkedRoot)
	t.Setenv("CODEX_HOME", filepath.Join(repoRoot, ".codex"))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "Codex hooks: UNRESOLVED")
	require.Contains(t, stdout.String(), "user-wide")
	require.NotContains(t, OutdatedHookAgents(context.Background()), agent.AgentNameCodex)
}

func TestSetupAgentHooks_UsesCurrentCheckoutWhenCodexDiscoveryIsUnresolved(t *testing.T) {
	_, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".codex"), 0o750))
	t.Chdir(linkedRoot)
	t.Setenv("CODEX_HOME", filepath.Join(repoRoot, ".codex"))
	ag := &codex.CodexAgent{}

	installed, err := setupAgentHooks(context.Background(), ag, false)
	require.NoError(t, err)
	require.Equal(t, 7, installed)
	require.FileExists(t, filepath.Join(linkedRoot, ".codex", "hooks.json"))
	require.NoFileExists(t, filepath.Join(repoRoot, ".codex", "hooks.json"))
}

func TestCheckCodexHookTrust_ResolverFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".codex", "hooks.json"), 0o750))
	t.Chdir(dir)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "Codex hooks: UNRESOLVED")
	require.Contains(t, stdout.String(), "Git layout could not be resolved")
}

func setupLinkedRepoForDoctorTest(t *testing.T) (tmp, repoRoot, linkedRoot string) {
	t.Helper()
	tmp = t.TempDir()
	repoRoot = filepath.Join(tmp, "repo")
	linkedRoot = filepath.Join(tmp, "linked")
	testutil.InitRepo(t, repoRoot)
	testutil.WriteFile(t, repoRoot, "README.md", "initial\n")
	testutil.GitAdd(t, repoRoot, "README.md")
	testutil.GitCommit(t, repoRoot, "initial")
	runGitForDoctorTest(t, repoRoot, "worktree", "add", "-b", "feature", linkedRoot)
	return tmp, repoRoot, linkedRoot
}

func setupBareRepoForDoctorTest(t *testing.T) (tmp, layoutRoot, linkedRoot string) {
	t.Helper()
	tmp = setupTestDir(t)
	seedRoot := filepath.Join(tmp, "seed")
	layoutRoot = filepath.Join(tmp, "layout")
	bareRoot := filepath.Join(layoutRoot, ".bare")
	mainRoot := filepath.Join(layoutRoot, "main")
	linkedRoot = filepath.Join(layoutRoot, "feature")

	testutil.InitRepo(t, seedRoot)
	testutil.WriteFile(t, seedRoot, "README.md", "initial\n")
	testutil.GitAdd(t, seedRoot, "README.md")
	testutil.GitCommit(t, seedRoot, "initial")
	require.NoError(t, os.MkdirAll(layoutRoot, 0o750))
	runGitForDoctorTest(t, tmp, "clone", "--bare", seedRoot, bareRoot)
	require.NoError(t, os.WriteFile(filepath.Join(layoutRoot, ".git"), []byte("gitdir: ./.bare\n"), 0o600))
	runGitForDoctorTest(t, tmp, "--git-dir", bareRoot, "worktree", "add", mainRoot)
	runGitForDoctorTest(t, tmp, "--git-dir", bareRoot, "worktree", "add", "-b", "feature", linkedRoot)
	return tmp, layoutRoot, linkedRoot
}

func setupLinkedSubmoduleForDoctorTest(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	subjectRoot := filepath.Join(tmp, "subject")
	superRoot := filepath.Join(tmp, "super")
	submoduleRoot := filepath.Join(superRoot, "sub")
	linkedSubmoduleRoot := filepath.Join(tmp, "linked-sub")
	for _, repoRoot := range []string{subjectRoot, superRoot} {
		testutil.InitRepo(t, repoRoot)
		testutil.WriteFile(t, repoRoot, "README.md", "initial\n")
		testutil.GitAdd(t, repoRoot, "README.md")
		testutil.GitCommit(t, repoRoot, "initial")
	}
	runGitForDoctorTest(t, superRoot, "-c", "protocol.file.allow=always", "submodule", "add", subjectRoot, "sub")
	testutil.GitAdd(t, superRoot, ".gitmodules", "sub")
	testutil.GitCommit(t, superRoot, "add submodule")
	runGitForDoctorTest(t, submoduleRoot, "worktree", "add", "-b", "linked", linkedSubmoduleRoot)
	return linkedSubmoduleRoot
}

func runGitForDoctorTest(t *testing.T, repoRoot string, args ...string) {
	t.Helper()
	commandArgs := append([]string{"-C", repoRoot}, args...)
	testutil.RunGit(t, repoRoot, commandArgs...)
}

// TestCheckHookDrift_SilentWhenNotInstalled — the generalized drift check
// prints nothing Claude-Code-related when this repo has no Entire hooks
// installed.
func TestCheckHookDrift_SilentWhenNotInstalled(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))
	require.NotContains(t, stdout.String(), "Claude Code hook")
}

// TestCheckHookDrift_ClaudeCodeOKWhenCurrent — a fresh Claude Code install
// writes the current matchers, so the drift check reports OK.
func TestCheckHookDrift_ClaudeCodeOKWhenCurrent(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	if _, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatalf("InstallHooks() error = %v", err)
	}

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "✓ Claude Code hook config: OK")
}

// writeClaudeHooksMissingIntentHook installs today's Claude Code hooks plus a
// hook of the user's own, then drops Entire's session-intent hook, as a config
// written before that hook existed. Returns the settings path.
func writeClaudeHooksMissingIntentHook(t *testing.T, dir string) string {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no user-level hooks to catch the intent instead
	settingsPath := filepath.Join(dir, claudeDirName, claudecode.ClaudeSettingsFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(settingsPath), 0o750))
	require.NoError(t, os.WriteFile(settingsPath, []byte(`{"hooks": {"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "echo mine"}]}]}}`), 0o600))
	_, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
	removeClaudePostToolUseMatcher(t, settingsPath, "")
	return settingsPath
}

// addClaudePostToolUseHook appends a hook under matcher to the PostToolUse
// list in the settings file at settingsPath, as a newer CLI would.
func addClaudePostToolUseHook(t *testing.T, settingsPath, matcher, command string) {
	t.Helper()
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings map[string]map[string][]map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	settings["hooks"]["PostToolUse"] = append(settings["hooks"]["PostToolUse"], map[string]any{
		"matcher": matcher,
		"hooks":   []map[string]any{{"type": "command", "command": command, "timeout": 5}},
	})
	data, err = json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, data, 0o600))
}

// runAgentSettings runs checkAgentSettings and returns what it did per agent.
func runAgentSettings(t *testing.T, cmd *cobra.Command, force bool) map[types.AgentName]settingsOutcome {
	t.Helper()
	outcomes, err := checkAgentSettings(cmd, newDoctorFixes(force))
	require.NoError(t, err)
	return outcomes
}

// claudeCode and antigravity name the agents in checkAgentSettings' outcomes.
const (
	claudeCodeName  = types.AgentName("claude-code")
	antigravityName = types.AgentName("antigravity")
)

const (
	doctorAskFromTerminal = "Run `entire doctor` from a terminal to be asked first."
	doctorApplyFixesFirst = "Fix the settings reported above first. If this stays, run `entire agent add claude-code` to update it."
	doctorKeptNewerHooks  = "Doctor adds only what is missing and keeps every Entire hook it does not know, so"
	doctorForceFixesToo   = "`entire doctor --force` fixes these too, but applies every other doctor fix without asking."
	doctorSettingsChanged = "The settings file changed. Commit or revert it as you prefer."
)

// Missing hooks are offered as a fix, not a command to run: without --force
// and nobody to ask, doctor changes nothing and says how to be asked. It warns
// that --force applies every other fix too, since that can discard sessions.
// It says intents are not sent, because the missing hook is the intent one.
// The drift check then stays quiet: the finding was already reported.
func TestCheckAgentSettings_MissingHooksWithoutForce(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	t.Setenv(interactive.EnvTestTTY, "0")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	before, err := os.ReadFile(settingsPath)
	require.NoError(t, err)

	cmd, stdout := newTestCmd(t)
	pending := runAgentSettings(t, cmd, false)

	out := stdout.String()
	require.Contains(t, out, "Claude Code hooks: MISSING HOOKS")
	require.Contains(t, out, "Session intents aren't sent live until they are added.")
	require.Contains(t, out, "Fix: add the missing hooks. No other hook changes.")
	require.Contains(t, out, doctorAskFromTerminal)
	require.Contains(t, out, doctorForceFixesToo)
	require.NotContains(t, out, "entire agent add")
	require.NotContains(t, out, "✓ Fixed")
	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "nothing changes without --force or a yes")

	// The config is still out of date, and other drift may hide behind the
	// unapplied fix, so the drift check still says so, pointing at the fixes
	// above before `entire agent add`.
	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, pending, newDoctorFixes(false)))
	out = stdout.String()
	require.Contains(t, out, "Claude Code hooks: OUT OF DATE")
	require.Contains(t, out, doctorApplyFixesFirst)
	require.NotContains(t, out, "Run `entire agent add claude-code` to update it.")
}

// With --force doctor adds the missing hooks, keeps the user's own, and the
// config then reads as current; the next run finds nothing to fix.
func TestCheckAgentSettings_ForceAddsMissingHooks(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)

	cmd, stdout := newTestCmd(t)
	runAgentSettings(t, cmd, true)

	out := stdout.String()
	require.Contains(t, out, "Claude Code hooks: MISSING HOOKS")
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.NotContains(t, out, "Updated outdated Entire hooks", "only the missing hooks changed")
	require.Contains(t, out, doctorSettingsChanged)
	ctx := context.Background()
	require.Equal(t, claudecode.HooksCurrent, claudecode.CheckHookConfig(ctx))
	require.False(t, (&claudecode.ClaudeCodeAgent{}).MissingSessionIntentHook(ctx, false))
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "echo mine", "the user's own hook is kept")

	cmd, stdout = newTestCmd(t)
	runAgentSettings(t, cmd, true)
	require.Empty(t, stdout.String())
	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "✓ Claude Code hook config: OK")
}

// A config a newer CLI wrote carries an Entire hook this CLI does not know.
// Adding the missing hooks keeps it: the fix adds and never removes, so a
// teammate's newer hooks survive a doctor run on an older CLI.
func TestCheckAgentSettings_ForceKeepsNewerHooks(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	newer := agent.WrapProductionSilentHookCommand("entire hooks claude-code new-thing")
	addClaudePostToolUseHook(t, settingsPath, "Edit", newer)

	cmd, stdout := newTestCmd(t)
	outcomes := runAgentSettings(t, cmd, true)

	out := stdout.String()
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.NotContains(t, out, "Updated outdated Entire hooks")
	require.Equal(t, map[types.AgentName]settingsOutcome{claudeCodeName: settingsHooksAdded}, outcomes)
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Contains(t, string(data), newer, "the newer hook was dropped")
	require.False(t, (&claudecode.ClaudeCodeAgent{}).MissingRequiredHooks(context.Background()))

	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, outcomes, newDoctorFixes(false)))
	out = stdout.String()
	require.Contains(t, out, "Claude Code hooks: OUT OF DATE", "the kept hook reads as stale to this CLI")
	require.Contains(t, out, doctorKeptNewerHooks)
	require.NotContains(t, out, "Run `entire agent add claude-code` to update it.")
}

// Every repair to Entire's own entries in one agent's settings is reported
// together and fixed on one answer: missing hooks, missing timeouts and the
// retired deny rule. Without a terminal nothing changes and the hint comes
// once; with --force all three are applied and the file reads exactly as
// `entire enable` writes it today.
func TestCheckAgentSettings_OneAnswerCoversEveryRepair(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	t.Setenv(interactive.EnvTestTTY, "0")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	_, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
	settingsPath := filepath.Join(dir, claudeDirName, claudecode.ClaudeSettingsFileName)
	want, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	removeClaudePostToolUseMatcher(t, settingsPath, "")
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	untimed := regexp.MustCompile(`,\s*"timeout":\s*\d+`).ReplaceAll(data, nil)
	require.NotEqual(t, data, untimed, "fixture should have had timeouts to strip")
	var settings map[string]any
	require.NoError(t, json.Unmarshal(untimed, &settings))
	settings["permissions"] = map[string]any{"deny": []string{agent.MetadataDenyRule}}
	broken, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, broken, 0o600))

	cmd, stdout := newTestCmd(t)
	runAgentSettings(t, cmd, false)
	out := stdout.String()
	require.Contains(t, out, "Claude Code hooks: MISSING HOOKS")
	require.Contains(t, out, "Claude Code hooks: MISSING TIMEOUTS")
	require.Contains(t, out, "Claude Code permissions: STALE RULE")
	require.Equal(t, 1, strings.Count(out, doctorAskFromTerminal), "one hint for the one answer:\n%s", out)
	require.NotContains(t, out, "✓ Fixed")
	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(broken), string(after), "nothing changes without --force or a yes")

	cmd, stdout = newTestCmd(t)
	runAgentSettings(t, cmd, true)
	out = stdout.String()
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.Contains(t, out, "✓ Fixed: timeouts added (your own hooks and timeouts are untouched).")
	require.Contains(t, out, "✓ Fixed: rule removed (your other deny rules are untouched).")
	require.Equal(t, 1, strings.Count(out, doctorSettingsChanged), "one note for the one file:\n%s", out)
	got, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	// Equal in content; the hook types the fix did not touch keep the key
	// order the fixture wrote them in.
	require.JSONEq(t, string(want), string(got))

	cmd, stdout = newTestCmd(t)
	runAgentSettings(t, cmd, true)
	require.Empty(t, stdout.String())
}

// Through the whole fix run: the settings step precedes the drift check, so a
// repaired config reads OK instead of being sent to `entire agent add`.
func TestRunSessionsFix_MissingHooksAndRetiredDenyRule(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	settings["permissions"] = map[string]any{"deny": []string{agent.MetadataDenyRule}}
	data, err = json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, data, 0o600))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, runSessionsFix(cmd, true))

	out := stdout.String()
	require.Contains(t, out, "Claude Code permissions: STALE RULE")
	require.Contains(t, out, "✓ Fixed: rule removed")
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.Contains(t, out, "✓ Claude Code hook config: OK")
	require.NotContains(t, out, "entire agent add")
	data, err = os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), agent.MetadataDenyRule)
}

// A failed install is doctor's error: it reports no fix, and the settings file
// is left as it was.
func TestCheckAgentSettings_InstallFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not honor the permission bits this test removes")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this test removes")
	}
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	before, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	claudeDir := filepath.Dir(settingsPath)
	require.NoError(t, os.Chmod(claudeDir, 0o500))
	t.Cleanup(func() { require.NoError(t, os.Chmod(claudeDir, 0o750)) })

	cmd, stdout := newTestCmd(t)
	pending, err := checkAgentSettings(cmd, newDoctorFixes(true))
	require.Error(t, err)

	require.NotContains(t, stdout.String(), "✓ Fixed")
	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
	// The repair did not happen, so the drift check points at it before
	// `entire agent add`, as it does after a no.
	require.Equal(t, settingsPending, pending[claudeCodeName])
}

// A config from before the Agent and Skill matchers, with bare commands and
// the retired post-todo hook, gets its missing hooks and keeps the rest: the
// add-only fix cannot tell an outdated Entire hook from a newer one. The drift
// check then reports the leftovers and names `entire agent add`, which is the
// user's call.
func TestCheckAgentSettings_OldShapesStayAndDriftSaysSo(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	claudeDir := filepath.Join(dir, claudeDirName)
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	stale := `{
  "hooks": {
    "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}],
    "PreToolUse": [{"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code pre-task"}]}],
    "PostToolUse": [
      {"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code post-task"}]},
      {"matcher": "TodoWrite", "hooks": [{"type": "command", "command": "entire hooks claude-code post-todo"}]}
    ]
  }
}`
	settingsPath := filepath.Join(claudeDir, claudecode.ClaudeSettingsFileName)
	require.NoError(t, os.WriteFile(settingsPath, []byte(stale), 0o600))

	cmd, stdout := newTestCmd(t)
	outcomes := runAgentSettings(t, cmd, true)

	out := stdout.String()
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.NotContains(t, out, "Updated outdated Entire hooks")
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "entire hooks claude-code post-todo", "the add-only fix keeps what it does not know")
	require.Equal(t, claudecode.HooksOutdated, claudecode.CheckHookConfig(context.Background()))

	// What doctor kept may be stale or a newer CLI's; it cannot tell. The drift
	// report says so instead of sending the user straight to the rewrite that
	// would drop them.
	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, outcomes, newDoctorFixes(false)))
	out = stdout.String()
	require.Contains(t, out, "Claude Code hooks: OUT OF DATE")
	require.Contains(t, out, doctorKeptNewerHooks)
	require.Contains(t, out, "run `entire agent add claude-code` to rewrite Entire's hooks to this version's.")
	require.NotContains(t, out, "Run `entire agent add claude-code` to update it.")
}

// An older config missing other hooks gets the same fix, without the intent
// line when its intent hook is present, and none when intent is off.
func TestCheckAgentSettings_IntentLine(t *testing.T) {
	tests := []struct {
		name       string
		remove     string
		intentOff  bool
		wantIntent bool
	}{
		{name: "intent hook missing", remove: "", wantIntent: true},
		{name: "other hook missing", remove: "Skill"},
		{name: "intent hook missing, intent off", remove: "", intentOff: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CLAUDE_PROJECT_DIR", "")         // answer for this repo, not a surrounding Claude session
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no user-level hooks to catch the intent instead
			t.Setenv(interactive.EnvTestTTY, "0")
			dir := setupGitRepoForPhaseTest(t)
			t.Chdir(dir)
			if tt.intentOff {
				writeSettings(t, `{"enabled": true, "disable_session_intent": true}`)
			}
			_, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false)
			require.NoError(t, err)
			removeClaudePostToolUseMatcher(t, filepath.Join(dir, claudeDirName, claudecode.ClaudeSettingsFileName), tt.remove)

			cmd, stdout := newTestCmd(t)
			runAgentSettings(t, cmd, false)
			out := stdout.String()
			require.Contains(t, out, "Claude Code hooks: MISSING HOOKS")
			require.Equal(t, tt.wantIntent, strings.Contains(out, "Session intents aren't sent live"), "output: %s", out)
		})
	}
}

// A Claude Code config from before hook timeouts existed is reported, left
// alone without an answer, and on --force repaired to exactly what
// `entire enable` writes today; a repaired config is left alone on the next run.
func TestCheckAgentSettings_RestoresTimeoutsEnableWrites(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "0")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	if _, err := (&claudecode.ClaudeCodeAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatalf("InstallHooks() error = %v", err)
	}
	settingsPath := filepath.Join(dir, claudeDirName, claudecode.ClaudeSettingsFileName)
	want, err := os.ReadFile(settingsPath)
	require.NoError(t, err)

	untimed := regexp.MustCompile(`,\s*"timeout": \d+`).ReplaceAll(want, nil)
	require.NotEqual(t, want, untimed, "fixture should have had timeouts to strip")
	require.NoError(t, os.WriteFile(settingsPath, untimed, 0o600))

	cmd, stdout := newTestCmd(t)
	pending := runAgentSettings(t, cmd, false)
	out := stdout.String()
	require.Contains(t, out, "Claude Code hooks: MISSING TIMEOUTS")
	require.Contains(t, out, doctorAskFromTerminal)
	require.NotContains(t, out, "✓ Fixed")
	got, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(untimed), string(got), "nothing changes without --force or a yes")

	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, pending, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), doctorApplyFixesFirst)

	cmd, stdout = newTestCmd(t)
	runAgentSettings(t, cmd, true)
	out = stdout.String()
	require.Contains(t, out, "Claude Code hooks: MISSING TIMEOUTS")
	require.Contains(t, out, "✓ Fixed: timeouts added (your own hooks and timeouts are untouched).")
	got, err = os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))

	cmd, stdout = newTestCmd(t)
	runAgentSettings(t, cmd, true)
	require.Empty(t, stdout.String())

	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "Claude Code hook config: OK")
}

// An unapplied fix must not hide other drift. An agy entry with a Stop
// handler lacking its timeout and no SessionStart hook: without a terminal the
// timeout is reported and left, and the drift check still says the config is
// out of date, pointing at the fixes above before `entire agent add`. After
// --force the missing SessionStart is all that is left, and the drift check
// names the reinstall as before: a timeout repair keeps no unknown hooks, so
// there is no newer-CLI caveat.
func TestCheckAgentSettings_UnappliedFixKeepsOtherDriftVisible(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "0")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	entry := map[string]any{"entire": map[string]any{
		"PreInvocation": []map[string]string{{"type": "command", "command": agent.WrapProductionSilentHookCommand("entire hooks antigravity pre-invocation")}},
		"Stop":          []map[string]string{{"type": "command", "command": agent.WrapProductionSilentHookCommand("entire hooks antigravity stop")}},
	}}
	data, err := json.Marshal(entry)
	require.NoError(t, err)
	hooksPath := filepath.Join(dir, ".agents", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(hooksPath), 0o750))
	require.NoError(t, os.WriteFile(hooksPath, data, 0o600))

	cmd, stdout := newTestCmd(t)
	pending := runAgentSettings(t, cmd, false)
	require.Contains(t, stdout.String(), "Antigravity hooks: MISSING TIMEOUTS")
	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, pending, newDoctorFixes(false)))
	out := stdout.String()
	require.Contains(t, out, "Antigravity hooks: OUT OF DATE")
	require.Contains(t, out, "Fix the settings reported above first. If this stays, run `entire agent add antigravity` to update it.")

	cmd, stdout = newTestCmd(t)
	pending = runAgentSettings(t, cmd, true)
	require.Contains(t, stdout.String(), "✓ Fixed: timeouts added")
	require.Equal(t, map[types.AgentName]settingsOutcome{antigravityName: settingsRepaired}, pending)
	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, pending, newDoctorFixes(false)))
	out = stdout.String()
	require.Contains(t, out, "Antigravity hooks: OUT OF DATE")
	require.Contains(t, out, "Run `entire agent add antigravity` to update it.")
	require.NotContains(t, out, "Fix the settings reported above first")
	require.NotContains(t, out, doctorKeptNewerHooks, "no hooks were added, so none were kept")
}

// Factory AI Droid shares only the deny-rule repair. It is asked for like the
// rest, and nothing else in its settings changes.
func TestCheckAgentSettings_DroidDenyRuleIsAsked(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "0")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	_, err := (&factoryaidroid.FactoryAIDroidAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
	settingsPath := filepath.Join(dir, ".factory", factoryaidroid.FactorySettingsFileName)
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	settings["permissions"] = map[string]any{"deny": []string{agent.MetadataDenyRule, "Bash(rm *)"}}
	broken, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, broken, 0o600))

	cmd, stdout := newTestCmd(t)
	runAgentSettings(t, cmd, false)
	out := stdout.String()
	require.Contains(t, out, "Factory AI Droid permissions: STALE RULE")
	require.Contains(t, out, doctorAskFromTerminal)
	require.NotContains(t, out, "✓ Fixed")
	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(broken), string(after))

	cmd, stdout = newTestCmd(t)
	runAgentSettings(t, cmd, true)
	require.Contains(t, stdout.String(), "✓ Fixed: rule removed (your other deny rules are untouched).")
	after, err = os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.NotContains(t, string(after), agent.MetadataDenyRule)
	require.Contains(t, string(after), "Bash(rm *)", "the user's own rule is kept")
}

// answerDoctorFixes puts doctor on the interactive path and swaps the picker
// seam, recording the titles each question listed and answering with the
// indexes choose returns. ENTIRE_TEST_TTY=1 is what gets past the no-terminal
// gate: `go test` is non-interactive, so without it nothing is queued. The
// form itself never runs, because the seam replaces it.
func answerDoctorFixes(t *testing.T, choose func(titles []string) ([]int, error)) *[][]string {
	t.Helper()
	t.Setenv(interactive.EnvTestTTY, "1")
	var asked [][]string
	prev := selectDoctorFixes
	selectDoctorFixes = func(_ context.Context, _ io.Writer, fixes []doctorFix) ([]int, error) {
		titles := make([]string, len(fixes))
		for i, fix := range fixes {
			titles[i] = fix.title
		}
		asked = append(asked, titles)
		return choose(titles)
	}
	t.Cleanup(func() { selectDoctorFixes = prev })
	return &asked
}

// chooseAllFixes and chooseNoFixes are the two plain answers to the picker.
func chooseAllFixes(titles []string) ([]int, error) {
	all := make([]int, len(titles))
	for i := range titles {
		all[i] = i
	}
	return all, nil
}

func chooseNoFixes([]string) ([]int, error) { return nil, nil }

// At a terminal the check only offers the repair: nothing changes until the
// run asks, and a yes then repairs everything reported and says what the
// repair left of the drift.
func TestCheckAgentSettings_YesRepairs(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	before, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	asked := answerDoctorFixes(t, chooseAllFixes)

	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	outcomes, err := checkAgentSettings(cmd, fixes)
	require.NoError(t, err)

	require.Empty(t, *asked, "the check itself never asks")
	require.Equal(t, map[types.AgentName]settingsOutcome{claudeCodeName: settingsPending}, outcomes)
	out := stdout.String()
	require.Contains(t, out, "Claude Code hooks: MISSING HOOKS")
	require.Contains(t, out, "Doctor offers this fix below.")
	require.NotContains(t, out, doctorAskFromTerminal)
	offered, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(offered), "offering a fix changes nothing")

	require.NoError(t, fixes.resolve(cmd, nil))

	require.Equal(t, [][]string{{"Fix Entire's Claude Code settings"}}, *asked)
	out = stdout.String()
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.Contains(t, out, "✓ Claude Code hook config: OK")
	require.Equal(t, claudecode.HooksCurrent, claudecode.CheckHookConfig(context.Background()))
}

// A no leaves the file alone, and the drift check points at the fix on offer
// instead of offering a second one over it.
func TestCheckAgentSettings_NoSkipsAndStaysPending(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	before, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	asked := answerDoctorFixes(t, chooseNoFixes)

	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	pending, err := checkAgentSettings(cmd, fixes)
	require.NoError(t, err)
	require.Equal(t, settingsPending, pending[claudeCodeName])
	require.NoError(t, checkHookDrift(cmd, pending, fixes))
	require.Contains(t, stdout.String(), doctorApplyFixesFirst)

	require.NoError(t, fixes.resolve(cmd, nil))

	require.Equal(t, [][]string{{"Fix Entire's Claude Code settings"}}, *asked, "one fix on offer, not a second for the drift")
	require.NotContains(t, stdout.String(), "✓ Fixed")
	require.Contains(t, stdout.String(), "No fixes applied.")
	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// The hooks are checked again after the answer: when another process added
// them while the question was open, nothing is written and doctor says so.
func TestCheckAgentSettings_HooksAddedWhileAskedWriteNothing(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	settingsPath := writeClaudeHooksMissingIntentHook(t, dir)
	answerDoctorFixes(t, func(titles []string) ([]int, error) {
		_, err := (&claudecode.ClaudeCodeAgent{}).InstallMissingHooks(context.Background())
		require.NoError(t, err)
		return chooseAllFixes(titles)
	})
	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	_, err := checkAgentSettings(cmd, fixes)
	require.NoError(t, err)
	require.NoError(t, fixes.resolve(cmd, nil))
	out := stdout.String()
	require.Contains(t, out, "Nothing added: the hooks are no longer missing. Run `entire doctor` again.")
	require.NotContains(t, out, "✓ Fixed: missing hooks added")
	require.NotContains(t, out, doctorSettingsChanged)
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "echo mine", "the user's own hook is kept")
}

// Two agents needing a repair are one question listing both, and each chosen
// one is repaired.
func TestCheckAgentSettings_TwoAgentsAreOneQuestion(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	writeClaudeHooksMissingIntentHook(t, dir)
	_, err := (&factoryaidroid.FactoryAIDroidAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
	droidPath := filepath.Join(dir, ".factory", factoryaidroid.FactorySettingsFileName)
	data, err := os.ReadFile(droidPath)
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	settings["permissions"] = map[string]any{"deny": []string{agent.MetadataDenyRule}}
	broken, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(droidPath, broken, 0o600))
	asked := answerDoctorFixes(t, chooseAllFixes)

	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	outcomes, err := checkAgentSettings(cmd, fixes)
	require.NoError(t, err)
	require.Len(t, outcomes, 2)
	require.NoError(t, fixes.resolve(cmd, nil))

	require.Len(t, *asked, 1, "one question for both agents")
	require.ElementsMatch(t, []string{"Fix Entire's Claude Code settings", "Fix Entire's Factory AI Droid settings"}, (*asked)[0])
	out := stdout.String()
	require.Contains(t, out, "✓ Fixed: missing hooks added")
	require.Contains(t, out, "✓ Fixed: rule removed")
	after, err := os.ReadFile(droidPath)
	require.NoError(t, err)
	require.NotContains(t, string(after), agent.MetadataDenyRule)
}

// TestCheckCodexHookTrust_FlagsStaleHooksFile — user enabled Codex on
// an older release that didn't ship PostToolUse. Their hooks.json has
// only the three legacy events. Doctor must surface the gap and tell
// them to run `entire agent add codex`.
func TestCheckCodexHookTrust_FlagsStaleHooksFile(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	codexDir := filepath.Join(dir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	// The install set of an older release: no PostToolUse, and no SessionEnd
	// either — both post-date it.
	staleHooksJSON := `{"hooks":{
		"SessionStart":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex session-start","timeout":30}]}],
		"UserPromptSubmit":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex user-prompt-submit","timeout":30}]}],
		"Stop":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex stop","timeout":30}]}]
	}}`
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, "hooks.json"), []byte(staleHooksJSON), 0o600))

	hooksPath := resolvedHooksPath(t, dir)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	require.NoError(t, os.MkdirAll(codexHome, 0o750))
	// Trust the three legacy events so the trust check itself stays quiet —
	// only the stale-file finding should fire.
	configTOML := `[hooks.state.'` + hooksPath + `:session_start:0:0']
trusted_hash = "sha256:aaa"

[hooks.state.'` + hooksPath + `:user_prompt_submit:0:0']
trusted_hash = "sha256:bbb"

[hooks.state.'` + hooksPath + `:stop:0:0']
trusted_hash = "sha256:ccc"
`
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(configTOML), 0o600))
	t.Setenv("CODEX_HOME", codexHome)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(false)))

	out := stdout.String()
	require.Contains(t, out, "Codex hooks: OUT OF DATE")
	require.Contains(t, out, "- session_end")
	require.Contains(t, out, "- post_tool_use")
	require.Contains(t, out, "Run `entire agent add codex` from this worktree")
	// Trust stays quiet: every event the stale file actually declares is trusted,
	// so only the out-of-date finding should fire.
	require.NotContains(t, out, "Codex hook trust: REVIEW NEEDED")
}

// antigravityHooksJSON returns a minimal .agents/hooks.json declaring the
// Entire PreInvocation hook, enough for AreHooksInstalled to report true.
func antigravityHooksJSON() string {
	return `{"entire":{"PreInvocation":[{"type":"command","command":"entire hooks antigravity pre-invocation"}]}}`
}

// stubAgyOnPath prepends a directory containing a fake executable `agy` to
// PATH so the doctor check's binary-presence guard passes deterministically.
func stubAgyOnPath(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "agy")
	if runtime.GOOS == "windows" {
		// exec.LookPath on Windows finds only names with a PATHEXT extension.
		stub += ".bat"
	}
	require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestCheckAntigravityTitleTee_SilentWhenAgyNotInstalled stays quiet for
// developers who don't use agy at all: .agents/hooks.json is committable, so
// a teammate's checkout can have Antigravity hooks "installed" on a machine
// with no agy binary — warning there (and suggesting a repair that writes
// agy's global settings) is a false positive.
func TestCheckAntigravityTitleTee_SilentWhenAgyNotInstalled(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	agentsDir := filepath.Join(dir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "hooks.json"),
		[]byte(antigravityHooksJSON()), 0o600))
	t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", filepath.Join(t.TempDir(), "agy"))
	t.Setenv("PATH", t.TempDir()) // no agy binary anywhere on PATH

	cmd, stdout := newTestCmd(t)
	checkAntigravityTitleTee(cmd)
	require.NotContains(t, stdout.String(), "Antigravity title-tee")
}

// TestCheckAntigravityTitleTee_SilentWhenHooksNotInstalled stays quiet when
// the repo has no Antigravity hooks — nothing to check.
func TestCheckAntigravityTitleTee_SilentWhenHooksNotInstalled(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", filepath.Join(t.TempDir(), "agy"))

	cmd, stdout := newTestCmd(t)
	checkAntigravityTitleTee(cmd)
	require.NotContains(t, stdout.String(), "Antigravity title-tee")
}

// TestCheckAntigravityTitleTee_OKWhenConfigured reports OK when hooks are
// installed and agy's title slot routes through the title-tee shim.
func TestCheckAntigravityTitleTee_OKWhenConfigured(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	stubAgyOnPath(t)

	agentsDir := filepath.Join(dir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "hooks.json"),
		[]byte(antigravityHooksJSON()), 0o600))

	cfgDir := filepath.Join(t.TempDir(), "agy")
	require.NoError(t, os.MkdirAll(cfgDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "settings.json"),
		[]byte(`{"title":{"type":"command","command":"entire hooks antigravity title-tee"}}`), 0o600))
	t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", cfgDir)

	cmd, stdout := newTestCmd(t)
	checkAntigravityTitleTee(cmd)
	require.Contains(t, stdout.String(), "✓ Antigravity title-tee: OK")
}

// TestCheckAntigravityTitleTee_WarnsWhenNotConfigured surfaces the missing
// token-usage surface when hooks are installed but the title slot is unclaimed.
func TestCheckAntigravityTitleTee_WarnsWhenNotConfigured(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	stubAgyOnPath(t)

	agentsDir := filepath.Join(dir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(agentsDir, "hooks.json"),
		[]byte(antigravityHooksJSON()), 0o600))

	// Empty agy config dir — no title slot claimed.
	t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", filepath.Join(t.TempDir(), "agy"))

	cmd, stdout := newTestCmd(t)
	checkAntigravityTitleTee(cmd)

	out := stdout.String()
	require.Contains(t, out, "Antigravity title-tee: NOT CONFIGURED")
	require.Contains(t, out, "token counts")
	require.Contains(t, out, "entire agent add antigravity")
}

// TestCheckAntigravityTitleTee_WindowsWarnsWhenOutdated reports a title tee
// an earlier version wrote on Windows, which still looks for `entire` in the
// folder agy was opened in, and names the reinstall that rewrites it. The
// title command is global, so the warning appears in a repository without
// Antigravity hooks too. Without agy on PATH the install skips the title
// command, so the warning would never clear and stays off.
func TestCheckAntigravityTitleTee_WindowsWarnsWhenOutdated(t *testing.T) {
	for _, agyOnPath := range []bool{true, false} {
		t.Run("agy on PATH "+strconv.FormatBool(agyOnPath), func(t *testing.T) {
			t.Cleanup(agent.SetWindowsHookProbeForTesting("windows", nil))
			dir := setupGitRepoForPhaseTest(t)
			// The check opens the worktree through the shared root registry,
			// which keeps the directory open; Windows cannot remove it until
			// that closes. Registered after t.TempDir, so it runs before the
			// removal.
			t.Cleanup(osroot.ResetShared)
			t.Chdir(dir)
			if agyOnPath {
				stubAgyOnPath(t)
			} else {
				t.Setenv("PATH", t.TempDir())
			}

			cfgDir := filepath.Join(t.TempDir(), "agy")
			require.NoError(t, os.MkdirAll(cfgDir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "settings.json"),
				[]byte(`{"title":{"type":"command","command":"entire hooks antigravity title-tee"}}`), 0o600))
			t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", cfgDir)

			cmd, stdout := newTestCmd(t)
			checkAntigravityTitleTee(cmd)

			out := stdout.String()
			if !agyOnPath {
				require.Empty(t, out)
				return
			}
			require.Contains(t, out, "Antigravity title-tee: OUT OF DATE")
			require.Contains(t, out, "In a repository that uses Antigravity, run `entire agent add antigravity`")
			require.NotContains(t, out, "✓ Antigravity title-tee: OK")
		})
	}
}

// TestConfirmDoctorFix_CancelledContext verifies that a cancelled command
// context makes the confirm prompt return (false, nil) rather than surfacing a
// wrapped error — doctor fixes are skipped cleanly on interrupt.
func TestConfirmDoctorFix_CancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before prompting

	var out bytes.Buffer
	proceed, err := confirmDoctorFix(ctx, &out, "Apply fix?")
	require.NoError(t, err)
	assert.False(t, proceed)
}

// TestConfirmDoctorFix_NonInteractive_DeclinesWithoutPrompt — the disconnected
// metadata check used to call confirmDoctorFix unguarded, so headless runs
// (agents, CI) crashed opening /dev/tty ("could not open TTY"). Under `go
// test` the environment is non-interactive by default, so the prompt must
// decline cleanly with (false, nil) and print nothing.
func TestConfirmDoctorFix_NonInteractive_DeclinesWithoutPrompt(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	proceed, err := confirmDoctorFix(context.Background(), &out, "Apply fix?")
	require.NoError(t, err)
	assert.False(t, proceed)
	assert.Empty(t, out.String())
}

// setupDivergedMetadata points local v1 and origin's tracking ref at two
// different children of one base commit, and returns both tips.
func setupDivergedMetadata(t *testing.T, repo *git.Repository) (local, remote plumbing.Hash) {
	t.Helper()
	base := writeRootlessMetadataCommit(t, repo, "shared base")
	local = writeRootlessMetadataCommit(t, repo, "local checkpoint", base)
	remote = writeRootlessMetadataCommit(t, repo, "remote checkpoint", base)

	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.NewBranchReferenceName(paths.MetadataBranchName), local)))
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName), remote)))
	return local, remote
}

func runCheckDisconnectedMetadata(t *testing.T) string {
	t.Helper()
	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkDisconnectedMetadata(cmd, newDoctorFixes(true)))
	return stdout.String()
}

// TestCheckDisconnectedMetadata_Diverged_ReportedAsSelfHealing covers the state
// that previously printed a bare "OK": local and remote both advanced, so the
// next fetch rewrites the local ref by replaying local commits. Nothing else
// surfaces that, since the replay itself only logs.
func TestCheckDisconnectedMetadata_Diverged_ReportedAsSelfHealing(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and IsolateGitConfigEnv modify globals.
	testutil.IsolateGitConfigEnv(t)
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	local, remote := setupDivergedMetadata(t, repo)

	// origin is the elected remote here, so the replay really will happen.
	testutil.AddRemote(t, dir, "origin", "https://example.com/origin.git")

	output := runCheckDisconnectedMetadata(t)

	assert.Contains(t, output, "Metadata branches: DIVERGED")
	assert.NotContains(t, output, "DISCONNECTED", "shared ancestry is not a disconnection")
	assert.Contains(t, output, local.String()[:12], "the local tip must be shown")
	assert.Contains(t, output, remote.String()[:12], "the remote tip must be shown")
	assert.Contains(t, output, "No action needed", "divergence against the elected remote self-heals")
	assert.Contains(t, output, "new hashes", "the user must learn the replayed commits are re-hashed")

	localRef, err := repo.Reference(plumbing.NewBranchReferenceName(paths.MetadataBranchName), true)
	require.NoError(t, err)
	assert.Equal(t, local, localRef.Hash(), "reporting must not move any ref")
}

// TestCheckDisconnectedMetadata_Diverged_LegacyTierWontReconcile is the other
// half: the confinement rule means a diverged legacy-tier ref never advances the
// local ref, so promising self-healing there would be a lie.
func TestCheckDisconnectedMetadata_Diverged_LegacyTierWontReconcile(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	setupDivergedMetadata(t, repo)

	// Election picks upstream; origin carries the diverged tracking ref.
	testutil.AddRemote(t, dir, "origin", "https://example.com/origin.git")
	testutil.AddRemote(t, dir, "upstream", "https://example.com/upstream.git")
	testutil.WriteCheckpointPushRemoteSetting(t, dir, "upstream")

	output := runCheckDisconnectedMetadata(t)

	assert.Contains(t, output, "Metadata branches: DIVERGED")
	assert.Contains(t, output, "legacy read tier")
	assert.Contains(t, output, "Nothing will reconcile this on its own.")
	assert.NotContains(t, output, "No action needed",
		"a legacy-tier divergence does not self-heal; saying so would be wrong")
}

// TestCheckDisconnectedMetadata_Aligned_StaysQuiet pins that the common case is
// unchanged — the divergence check must not add noise to a healthy repo.
func TestCheckDisconnectedMetadata_Aligned_StaysQuiet(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)

	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	tip := writeRootlessMetadataCommit(t, repo, "agreed metadata")
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.NewBranchReferenceName(paths.MetadataBranchName), tip)))
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.NewRemoteReferenceName("origin", paths.MetadataBranchName), tip)))
	testutil.AddRemote(t, dir, "origin", "https://example.com/origin.git")

	output := runCheckDisconnectedMetadata(t)

	assert.Contains(t, output, "✓ Metadata branches: OK")
	assert.NotContains(t, output, "DIVERGED")
}

// stubAgyHooksProbeOnPath installs a fake agy that answers `--version` with
// version and `-p /hooks` with a JSON envelope listing hooksSource as an
// enabled "entire" entry (or no hooks when hooksSource is empty).
func stubAgyHooksProbeOnPath(t *testing.T, version, hooksSource string) {
	t.Helper()
	binDir := t.TempDir()
	hooks := "[]"
	if hooksSource != "" {
		hooks = `[{"name":"entire","enabled":true,"source":"` + hooksSource + `"}]`
	}
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"  --version) echo '" + version + "' ;;\n" +
		"  -p) printf '%s' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"hooks\",\"data\":{\"hooks\":" + hooks + "}}}' ;;\n" +
		"  *) exit 0 ;;\n" +
		"esac\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "agy"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeAntigravityHooksForDoctor(t *testing.T, dir string) string {
	t.Helper()
	agentsDir := filepath.Join(dir, ".agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0o750))
	hooksPath := filepath.Join(agentsDir, "hooks.json")
	require.NoError(t, os.WriteFile(hooksPath, []byte(antigravityHooksJSON()), 0o600))
	return hooksPath
}

func TestCheckAntigravityHooksLoaded_OKWhenAgyListsWorkspaceHooks(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv(antigravity.DoctorProbeEnv, "1")
	hooksPath := writeAntigravityHooksForDoctor(t, dir)
	stubAgyHooksProbeOnPath(t, "1.1.22", hooksPath)

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.Contains(t, stdout.String(), "✓ Antigravity hooks: LOADED by agy")
}

func TestCheckAntigravityHooksLoaded_WarnsWhenAgyDoesNotLoadThem(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv(antigravity.DoctorProbeEnv, "1")
	writeAntigravityHooksForDoctor(t, dir)
	stubAgyHooksProbeOnPath(t, "1.1.22", "")

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.Contains(t, stdout.String(), "Antigravity hooks: NOT LOADED by agy")
	require.Contains(t, stdout.String(), "--add-dir")
}

// TestCheckAntigravityHooksLoaded_SkipsOldAgy pins the quota guard: before
// 1.1.12, `agy -p "/hooks"` is a real model turn, so doctor must not run it.
func TestCheckAntigravityHooksLoaded_SkipsOldAgy(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv(antigravity.DoctorProbeEnv, "1")
	hooksPath := writeAntigravityHooksForDoctor(t, dir)
	stubAgyHooksProbeOnPath(t, "1.1.1", hooksPath)

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.Contains(t, stdout.String(), "NOT VERIFIED")
	require.Contains(t, stdout.String(), "agy update")
	require.NotContains(t, stdout.String(), "LOADED by agy")
}

func TestCheckAntigravityHooksLoaded_SilentWithoutHooksOrAgy(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv("PATH", t.TempDir())

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.Empty(t, stdout.String())

	writeAntigravityHooksForDoctor(t, dir) // hooks present but no agy on PATH
	checkAntigravityHooksLoaded(cmd)
	require.Empty(t, stdout.String())
}

// A symlinked agent directory arrives by clone and is invisible everywhere else:
// enable refuses to write through it, then HookConfigFile.Exists() reports the
// config as absent, so status says hooks are missing without saying why and
// clean skips the directory on the grounds that doctor reports it.
func TestCheckAgentDirSymlinks_ReportsSymlinkedAgentDir(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dir, claudeDirName)); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)

	output := stdout.String()
	assert.Contains(t, output, "SYMLINKS PRESENT")
	assert.Contains(t, output, ".claude", "the report must name the path to fix")
	assert.Contains(t, output, elsewhere, "and where it currently points")
}

// The scaffold parents are Entire's to create too, and a link there is reported
// as itself rather than as the .claude above it.
func TestCheckAgentDirSymlinks_ReportsSymlinkedScaffoldParent(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, claudeDirName), 0o750))
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, claudeDirName, "skills")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)

	output := stdout.String()
	assert.Contains(t, output, ".claude/skills")
	assert.NotContains(t, output, "  .claude ->", "the real .claude must not be reported")
}

// The levels between an agent's own directory and its config file are Entire's
// to create and belong to no ProtectedDirs, so they went unchecked until this
// test: a symlink at either produced no doctor output at all.
func TestCheckAgentDirSymlinks_ReportsIntermediateHookConfigDirs(t *testing.T) {
	for _, tc := range []struct {
		parent string
		link   string
	}{
		{parent: ".pi", link: ".pi/extensions"},
		{parent: ".opencode", link: ".opencode/plugin"},
	} {
		t.Run(tc.link, func(t *testing.T) {
			dir := setupGitRepoForPhaseTest(t)
			t.Chdir(dir)
			paths.ClearWorktreeRootCache()
			t.Cleanup(paths.ClearWorktreeRootCache)
			t.Cleanup(osroot.ResetShared)

			require.NoError(t, os.MkdirAll(filepath.Join(dir, tc.parent), 0o750))
			if err := os.Symlink(t.TempDir(), filepath.Join(dir, filepath.FromSlash(tc.link))); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}

			cmd, stdout := newTestCmd(t)
			checkAgentDirSymlinks(cmd)

			assert.Contains(t, stdout.String(), tc.link)
		})
	}
}

// The config file itself is refused too (HookConfigFile reads it with
// ReadFileNoFollow and replaces it by pinned-parent rename), so a link there is
// as broken as one at the directory and must be reported the same way.
func TestCheckAgentDirSymlinks_ReportsSymlinkedConfigFile(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, claudeDirName), 0o750))
	if err := os.Symlink(filepath.Join(t.TempDir(), "settings.json"), filepath.Join(dir, claudeDirName, "settings.json")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)

	assert.Contains(t, stdout.String(), ".claude/settings.json")
}

// Every path an agent's hook config resolves through must be a candidate. The
// registry is the source, so this fails when a new agent's config nests below a
// directory nothing else declares.
func TestAgentSymlinkCheckPaths_CoversEveryHookConfigPath(t *testing.T) {
	t.Parallel()
	candidates := agentSymlinkCheckPaths()
	for _, relPath := range agent.AllHookConfigRelPaths() {
		assert.Contains(t, candidates, relPath,
			"%s is written by Entire, so every component above it needs checking", relPath)
	}
	assert.Contains(t, candidates, ".pi/extensions/entire/index.ts",
		"the nested agents are the reason this list is not just ProtectedDirs")
}

// A symlinked .claude is named once, not once per candidate path underneath it.
func TestCheckAgentDirSymlinks_NamesTheOutermostLinkOnce(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	if err := os.Symlink(t.TempDir(), filepath.Join(dir, claudeDirName)); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)

	assert.Equal(t, 1, strings.Count(stdout.String(), ".claude ->"),
		".claude, .claude/skills and .claude/agents are all candidates; the link is one finding")
}

// "We could not find out" is not "there is nothing here": Entire's own write
// fails on the same path, so a swallowed stat error would leave the user with
// hooks that never install and a doctor that says nothing.
func TestCheckAgentDirSymlinks_ReportsAnUnreadableComponent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this test removes")
	}
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	claude := filepath.Join(dir, claudeDirName)
	require.NoError(t, os.MkdirAll(filepath.Join(claude, "skills"), 0o750))
	require.NoError(t, os.Chmod(claude, 0o000))
	t.Cleanup(func() { _ = os.Chmod(claude, 0o750) }) //nolint:errcheck // best-effort restore so t.TempDir can clean up

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)

	output := stdout.String()
	assert.Contains(t, output, "NOT READABLE")
	assert.Contains(t, output, ".claude/")
	assert.NotContains(t, output, "SYMLINKS PRESENT", "an unreadable path is not a link")
}

// Entire writes nothing into .vogon or an external plugin's directories, so a
// link there is not this check's business — the list is what Entire creates.
func TestAgentSymlinkCheckPaths_ExcludesDirectoriesEntireNeverWritesTo(t *testing.T) {
	t.Parallel()
	assert.NotContains(t, agentSymlinkCheckPaths(), ".vogon",
		"vogon installs no hook config and no scaffold")
	for _, candidate := range agentSymlinkCheckPaths() {
		assert.Contains(t, candidate, "/",
			"%s is a bare agent directory; candidates are full paths Entire writes, "+
				"so that the components above them are what gets checked", candidate)
	}
}

// Silent on the happy path, including the common case of no agent directories at
// all, or the check trains users to skip doctor's output. A user's own symlink
// deeper inside an agent directory is deliberately not reported: Entire neither
// creates nor writes through it.
func TestCheckAgentDirSymlinks_SilentWhenClean(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	t.Run("no agent directories", func(t *testing.T) {
		cmd, stdout := newTestCmd(t)
		checkAgentDirSymlinks(cmd)
		assert.Empty(t, stdout.String())
	})

	t.Run("real directories and a user's own link inside one", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, claudeDirName, "skills"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, claudeDirName, "settings.json"), []byte("{}"), 0o600))
		if err := os.Symlink(t.TempDir(), filepath.Join(dir, claudeDirName, "skills", "my-own")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		cmd, stdout := newTestCmd(t)
		checkAgentDirSymlinks(cmd)
		assert.Empty(t, stdout.String(),
			"a shared skill symlinked into place is a real setup and none of Entire's business")
	})
}

// TestScanForSymlinkedComponent_RegularFileWhereDirectoryBelongs pins the split
// between BROKEN and NOT READABLE. A regular file at `.claude` used to arrive
// here as componentScanUnreadable, so doctor answered "check the ownership and
// permissions" for a condition only replacing the path fixes — the else-branch
// pattern the .entire scan separates two error values to avoid.
func TestScanForSymlinkedComponent_RegularFileWhereDirectoryBelongs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, claudeDirName), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No osroot.ResetShared here, unlike the t.Chdir tests below: the registry
	// is process-global and closing it mid-run breaks any test running in
	// parallel — it took out readCapped's, which opens a root of its own. A
	// registry entry for a unique temp dir needs no cleanup.
	root, err := worktreedir.OpenAt(dir)
	if err != nil {
		t.Fatal(err)
	}

	name, outcome := scanForSymlinkedComponent(root, claudeDirName+"/settings.json")
	if outcome != componentScanWrongType {
		t.Errorf("outcome = %v, want componentScanWrongType", outcome)
	}
	if name != claudeDirName {
		t.Errorf("name = %q, want %s — the component to replace, not the leaf", name, claudeDirName)
	}
}

// TestCheckAgentDirSymlinks_ReportsWrongTypedComponent checks the remedy the
// user actually reads, not just the classification.
func TestCheckAgentDirSymlinks_ReportsWrongTypedComponent(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)

	if err := os.WriteFile(filepath.Join(dir, claudeDirName), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)

	got := stdout.String()
	if !strings.Contains(got, "BROKEN") {
		t.Errorf("output should report BROKEN, got:\n%s", got)
	}
	if !strings.Contains(got, "replace each path above with a real directory") {
		t.Errorf("output should name the replace remedy, got:\n%s", got)
	}
	if strings.Contains(got, "ownership and permissions") {
		t.Errorf("output must not offer the permissions remedy for a wrong-typed path, got:\n%s", got)
	}
}

// TestAgentSymlinkCheckPaths_CoversLegacySubagentDir keeps .claude/agents/ in
// the scan. removeLegacySearchSubagent deletes through it with
// osroot.LstatNoSymlinks, which refuses a symlinked parent, so a link there is
// refused at enable and has to be diagnosable. .codex/agents was only ever
// covered as a side effect of the agent-help template living under it.
func TestAgentSymlinkCheckPaths_CoversLegacySubagentDir(t *testing.T) {
	t.Parallel()

	candidates := agentSymlinkCheckPaths()
	var found bool
	for _, c := range candidates {
		if strings.HasPrefix(c, ".claude/agents/") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no candidate under .claude/agents/; got %v", candidates)
	}
}

// A real directory is traversable and reports clean, so the allowlist has not
// become a blanket rejection.
func TestScanForSymlinkedComponent_DirectoryIsClean(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, claudeDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := worktreedir.OpenAt(dir)
	if err != nil {
		t.Fatal(err)
	}

	if name, outcome := scanForSymlinkedComponent(root, claudeDirName+"/settings.json"); outcome != componentScanClean {
		t.Errorf("outcome = %v (%q), want componentScanClean", outcome, name)
	}
}

// TestComponentHasExpectedShape pins each mode combination at both positions,
// including the Windows shapes that must not be rejected: a bare
// fs.ModeIrregular is how Go reports a directory junction, and
// ModeDir|ModeIrregular a cloud placeholder directory.
func TestComponentHasExpectedShape(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		mode                fs.FileMode
		wantLeaf, wantInner bool
	}{
		{mode: fs.ModeDir, wantLeaf: false, wantInner: true},
		{mode: fs.ModeIrregular, wantLeaf: true, wantInner: false},
		{mode: fs.ModeDir | fs.ModeIrregular, wantLeaf: false, wantInner: true},
		{mode: 0, wantLeaf: true, wantInner: false},
		{mode: fs.ModeNamedPipe, wantLeaf: false, wantInner: false},
		{mode: fs.ModeSocket, wantLeaf: false, wantInner: false},
		{mode: fs.ModeDevice, wantLeaf: false, wantInner: false},
		{mode: fs.ModeDevice | fs.ModeCharDevice, wantLeaf: false, wantInner: false},
		{mode: fs.ModeSymlink, wantLeaf: false, wantInner: false},
	} {
		if got := componentHasExpectedShape(tc.mode, true); got != tc.wantLeaf {
			t.Errorf("componentHasExpectedShape(%v, leaf) = %v, want %v", tc.mode, got, tc.wantLeaf)
		}
		if got := componentHasExpectedShape(tc.mode, false); got != tc.wantInner {
			t.Errorf("componentHasExpectedShape(%v, inner) = %v, want %v", tc.mode, got, tc.wantInner)
		}
	}
}

// A symlinked hooks directory stops installation, and nothing else says so:
// every other command reports the hooks as absent. Naming core.hooksPath in the
// remedy matters because git, not Entire, chose the path.
func TestCheckGitHookSymlinks_ReportsSymlinkedHooksDirectory(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	strategy.ClearHooksDirCache()
	t.Cleanup(strategy.ClearHooksDirCache)

	realHooks := filepath.Join(dir, "real-hooks")
	require.NoError(t, os.MkdirAll(realHooks, 0o750))
	link := filepath.Join(dir, "linked-hooks")
	if err := os.Symlink(realHooks, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	testutil.RunGit(t, dir, "config", "core.hooksPath", link)

	cmd, stdout := newTestCmd(t)
	checkGitHookSymlinks(cmd)

	output := stdout.String()
	assert.Contains(t, output, "Git hooks directory: SYMLINK")
	assert.Contains(t, output, realHooks, "the report must say where the link points")
	assert.Contains(t, output, "core.hooksPath", "and how to point git at the target instead")
}

// A symlinked hook file is not an error — Entire backs it up and chains to it —
// but the user should hear that the path they set up is no longer what git runs
// first.
func TestCheckGitHookSymlinks_ReportsSymlinkedHookFile(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	strategy.ClearHooksDirCache()
	t.Cleanup(strategy.ClearHooksDirCache)

	hooksDir := filepath.Join(dir, ".git", "hooks")
	require.NoError(t, os.MkdirAll(hooksDir, 0o750))
	testutil.RunGit(t, dir, "config", "core.hooksPath", hooksDir)

	elsewhere := filepath.Join(t.TempDir(), "shared-pre-push")
	require.NoError(t, os.WriteFile(elsewhere, []byte("#!/bin/sh\n"), 0o700))
	if err := os.Symlink(elsewhere, filepath.Join(hooksDir, "pre-push")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd, stdout := newTestCmd(t)
	checkGitHookSymlinks(cmd)

	output := stdout.String()
	assert.Contains(t, output, "Git hooks: SYMLINKS PRESENT")
	assert.Contains(t, output, elsewhere)
	assert.Contains(t, output, strategy.GitHookBackupSuffix, "the note must name where the link will end up")
}

// The common case must stay silent: a doctor section that fires on every healthy
// repo is one users learn to scroll past.
func TestCheckGitHookSymlinks_SilentOnAPlainHooksDirectory(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	strategy.ClearHooksDirCache()
	t.Cleanup(strategy.ClearHooksDirCache)

	hooksDir := filepath.Join(dir, ".git", "hooks")
	require.NoError(t, os.MkdirAll(hooksDir, 0o750))
	testutil.RunGit(t, dir, "config", "core.hooksPath", hooksDir)

	cmd, stdout := newTestCmd(t)
	checkGitHookSymlinks(cmd)

	assert.Empty(t, stdout.String())
}

// A vouched link is followed, so the components BENEATH it are the ones that can
// still block an install. Stopping the scan at the vouched link reported the one
// path that is fine and said nothing about the one that is not: scaffold
// installation follows `.claude` and then refuses `.claude/skills`, so the user
// saw a failed install and a doctor naming only the allowed link.
func TestCheckAgentDirSymlinks_ScansBeneathAVouchedLink(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)
	t.Cleanup(func() { agent.SetVouchedSymlinkedDirs("", nil) })

	dest := t.TempDir()
	if err := os.Symlink(dest, filepath.Join(dir, claudeDirName)); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dest, "skills")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	// git rev-parse --show-toplevel (what checkAgentDirSymlinks reads) resolves
	// symlinks, so on macOS the vouch must be keyed on the resolved path.
	vouchRoot, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	agent.SetVouchedSymlinkedDirs(vouchRoot, []string{claudeDirName})

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)
	got := stdout.String()

	assert.Contains(t, got, "FOLLOWING SYMLINKS", "the vouched link is still reported as followed")
	assert.Contains(t, got, claudeDirName+"/skills",
		"the nested link that actually blocks installation must be reported too")
	assert.Contains(t, got, "SYMLINKS PRESENT", "and reported as a fault, not as allowed")
}

// The common vouched case stays quiet about everything except the link it is
// following: a clean tree beneath a vouched directory is not a finding.
func TestCheckAgentDirSymlinks_VouchedLinkWithCleanTargetReportsOnlyTheLink(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	t.Cleanup(osroot.ResetShared)
	t.Cleanup(func() { agent.SetVouchedSymlinkedDirs("", nil) })

	dest := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dest, "skills"), 0o750))
	if err := os.Symlink(dest, filepath.Join(dir, claudeDirName)); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	// git rev-parse --show-toplevel (what checkAgentDirSymlinks reads) resolves
	// symlinks, so on macOS the vouch must be keyed on the resolved path.
	vouchRoot, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	agent.SetVouchedSymlinkedDirs(vouchRoot, []string{claudeDirName})

	cmd, stdout := newTestCmd(t)
	checkAgentDirSymlinks(cmd)
	got := stdout.String()

	assert.Contains(t, got, "FOLLOWING SYMLINKS")
	assert.NotContains(t, got, "SYMLINKS PRESENT", "a clean target is not a fault")
	assert.NotContains(t, got, "NOT READABLE")
}

// The `/hooks` probe spends quota on at least one platform (agy 1.2.7 on
// Windows ran a full model turn for it), so a default doctor run must not
// invoke it at all — only ENTIRE_ANTIGRAVITY_DOCTOR_PROBE=1 does.
func TestCheckAntigravityHooksLoaded_ProbeIsOptIn(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	writeAntigravityHooksForDoctor(t, dir)
	marker := filepath.Join(t.TempDir(), "probe-ran")
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"  --version) echo '1.2.7' ;;\n" +
		"  -p) : > '" + marker + "'; printf '%s' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"hooks\",\"data\":{\"hooks\":[]}}}' ;;\n" +
		"  *) exit 0 ;;\n" +
		"esac\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "agy"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(antigravity.DoctorProbeEnv, "")

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("doctor ran `agy -p /hooks` without the opt-in (stat err = %v)", err)
	}
	require.NotContains(t, stdout.String(), "LOADED by agy")
	require.NotContains(t, stdout.String(), "NOT VERIFIED")
}

// The zero-cost check that replaces the probe by default: an installed entry
// carrying the other host family's wrapper is reported with the reinstall
// remedy, and a freshly installed one is not.
func TestCheckAntigravityHooksLoaded_ReportsAnEntryStaleForThisHost(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", t.TempDir())
	stubAgyOnPath(t)
	writeAntigravityPreInvocationEntryForDoctor(t, dir, !agent.HookHostIsWindows())

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.Contains(t, stdout.String(), "Antigravity hooks: STALE FOR THIS HOST")
	require.Contains(t, stdout.String(), "entire agent add antigravity")

	// A current install is silent.
	_, err := (&antigravity.AntigravityAgent{}).InstallHooks(cmd.Context(), true)
	require.NoError(t, err)
	cmd, stdout = newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.NotContains(t, stdout.String(), "STALE FOR THIS HOST")
}

// An entry written for this host by an older release (no session-start) still
// tracks here, so it must not be reported as stale for this host.
func TestCheckAntigravityHooksLoaded_OutdatedEntryIsNotStaleForThisHost(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv("ENTIRE_ANTIGRAVITY_CONFIG_DIR", t.TempDir())
	stubAgyOnPath(t)
	writeAntigravityPreInvocationEntryForDoctor(t, dir, agent.HookHostIsWindows())

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.NotContains(t, stdout.String(), "STALE FOR THIS HOST")
}

// writeAntigravityPreInvocationEntryForDoctor writes an "entire" entry holding
// only the pre-invocation hook, wrapped as InstallHooks wraps it for a Windows
// or POSIX host.
func writeAntigravityPreInvocationEntryForDoctor(t *testing.T, dir string, windowsHost bool) {
	t.Helper()
	command := agent.WrapProductionSilentHookCommand("entire hooks antigravity pre-invocation")
	if windowsHost {
		command = agent.WrapWindowsProductionSilentHookCommandDirect("entire hooks antigravity pre-invocation")
	}
	entry, err := json.Marshal(map[string]any{"entire": map[string]any{
		"PreInvocation": []map[string]string{{"type": "command", "command": command}},
	}})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".agents"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".agents", "hooks.json"), entry, 0o600))
}

// A version string semver cannot parse is not "too old": the agy may be newer
// than the requirement, so the advice must not be `agy update`.
func TestCheckAntigravityHooksLoaded_UnparseableVersionSkipsProbeWithoutUpgradeAdvice(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	t.Setenv(antigravity.DoctorProbeEnv, "1")
	hooksPath := writeAntigravityHooksForDoctor(t, dir)
	stubAgyHooksProbeOnPath(t, "Antigravity CLI build 2026.09", hooksPath)

	cmd, stdout := newTestCmd(t)
	checkAntigravityHooksLoaded(cmd)
	require.Contains(t, stdout.String(), "could not determine the agy version")
	require.NotContains(t, stdout.String(), "agy update")
	require.NotContains(t, stdout.String(), "LOADED by agy")
}

// An agy entry from before the SessionStart hook leaves sessions idle until
// they are purged; doctor reports it and names the reinstall that fixes it.
func TestCheckHookDrift_AntigravityWarnsWithoutSessionStart(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	writeAntigravityPreInvocationEntryForDoctor(t, dir, agent.HookHostIsWindows())

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))

	out := stdout.String()
	require.Contains(t, out, "hooks: OUT OF DATE")
	require.Contains(t, out, "Run `entire agent add antigravity` to update it.")
}

// TestCheckHookDrift_DroidWrittenForAnotherOS pins the doctor's report for a
// hooks file installed on the other OS, such as one a teammate committed from
// a Windows checkout: it names the cause and the reinstall, says what that
// reinstall does to the committed file, and `entire status` still lists the
// agent. Mutates the shared host and the working directory, so no t.Parallel().
func TestCheckHookDrift_DroidWrittenForAnotherOS(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Cleanup(osroot.ResetShared)
	t.Chdir(dir)
	restore := agent.SetWindowsHookProbeForTesting("windows", nil)
	_, err := (&factoryaidroid.FactoryAIDroidAgent{}).InstallHooks(context.Background(), false)
	restore()
	require.NoError(t, err)
	t.Cleanup(agent.SetWindowsHookProbeForTesting("linux", nil))

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))

	out := stdout.String()
	require.Contains(t, out, "Factory AI Droid hooks: WRITTEN FOR ANOTHER OS")
	require.Contains(t, out, "Run `entire agent add factoryai-droid` to rewrite it for this OS.")
	require.Contains(t, out, "committed, that breaks it for teammates on the other OS.")
	require.NotContains(t, out, "OUT OF DATE")
	require.Contains(t, OutdatedHookAgents(context.Background()), types.AgentName("factoryai-droid"))
}

// oldEntirePrePushHook is the pre-push hook Entire wrote before it passed git's
// ref list, exactly as the release generated it.
const oldEntirePrePushHook = "#!/bin/sh\n# Entire CLI hooks\n# Pre-push hook: push session logs alongside user's push\n" +
	"# $1 is the remote name (e.g., \"origin\")\n" +
	"if command -v entire >/dev/null 2>&1; then entire hooks git pre-push \"$1\"; else :; fi\n"

// Entire's old pre-push hook is out of date for a reason of its own, so doctor
// must not describe it as the working-tree launcher that used to be the only
// cause. A hook the user edited is not out of date at all: --force leaves it,
// and the lines the user added, alone.
func TestCheckGitHooks_PrePushBeforeRefList(t *testing.T) {
	dir := setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	_, err := strategy.InstallGitHook(context.Background(), true, false)
	require.NoError(t, err)
	prePush := filepath.Join(dir, ".git", "hooks", "pre-push")

	require.NoError(t, os.WriteFile(prePush, []byte(oldEntirePrePushHook), 0o755))
	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkGitHooks(cmd, newDoctorFixes(false)))
	require.Contains(t, stdout.String(), "Git hooks: OUT OF DATE")
	require.Contains(t, stdout.String(), "pre-push hook from before Entire read the refs `git push` sends")

	edited := oldEntirePrePushHook + "git lfs pre-push \"$@\"\n"
	require.NoError(t, os.WriteFile(prePush, []byte(edited), 0o755))
	cmd, stdout = newTestCmd(t)
	require.NoError(t, checkGitHooks(cmd, newDoctorFixes(true)))
	require.Contains(t, stdout.String(), "✓ Git hooks: OK")
	data, err := os.ReadFile(prePush)
	require.NoError(t, err)
	require.Equal(t, edited, string(data), "doctor --force must keep the user's own lines")
}

// A --depth=1 fetch of the remote metadata tip hides the real merge base, so
// doctor sees DISCONNECTED. Its repair must deepen that branch and reconcile
// again rather than refuse.
func TestCheckDisconnectedMetadata_DeepFetchesWhenShallowHistoryHidesTheMergeBase(t *testing.T) {
	// Cannot use t.Parallel(): t.Chdir and IsolateGitConfigEnv (t.Setenv)
	// modify process-global state.
	testutil.IsolateGitConfigEnv(t)
	source := setupGitRepoForPhaseTest(t)
	testutil.WriteFile(t, source, "f.txt", "init")
	testutil.GitAdd(t, source, "f.txt")
	testutil.GitCommit(t, source, "init")
	defaultBranch := strings.TrimSpace(testutil.RunGit(t, source, "rev-parse", "--abbrev-ref", "HEAD"))
	testutil.RunGit(t, source, "checkout", "--orphan", paths.MetadataBranchName)
	testutil.RunGit(t, source, "rm", "-rf", ".")
	commitMetadata := func(content, message string) {
		testutil.WriteFile(t, source, "metadata.json", content)
		testutil.GitAdd(t, source, "metadata.json")
		testutil.GitCommit(t, source, message)
	}
	commitMetadata(`{"v":1}`, "Checkpoint: base")
	testutil.RunGit(t, source, "checkout", defaultBranch)

	dir := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, source, "clone", source, dir)
	trackingRef := "refs/remotes/origin/" + paths.MetadataBranchName
	testutil.RunGit(t, dir, "update-ref", "refs/heads/"+paths.MetadataBranchName, trackingRef)
	base := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", trackingRef))

	testutil.RunGit(t, source, "checkout", paths.MetadataBranchName)
	commitMetadata(`{"v":2}`, "Checkpoint: teammate 1")
	commitMetadata(`{"v":3}`, "Checkpoint: teammate 2")
	testutil.RunGit(t, source, "checkout", defaultBranch)
	testutil.RunGit(t, dir, "fetch", "--depth=1", "origin", "+refs/heads/"+paths.MetadataBranchName+":"+trackingRef)
	t.Chdir(dir)

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	require.NoError(t, checkDisconnectedMetadata(cmd, newDoctorFixes(true)), stderr.String())

	assert.Contains(t, stdout.String(), "Metadata branches: DISCONNECTED")
	assert.Contains(t, stdout.String(), "Fixed")
	testutil.RunGit(t, dir, "merge-base", "--is-ancestor", base, trackingRef)
}
