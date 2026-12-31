package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"

	"github.com/spf13/cobra"
)

const testAgentName = "claude-code"

func TestNewAgentHookVerbCmd_LogsInvocation(t *testing.T) {
	// Setup: Create a temp directory with git repo structure
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Initialize git repo (required for paths.WorktreeRoot to work)
	gitInit := exec.CommandContext(context.Background(), "git", "init")
	if err := gitInit.Run(); err != nil {
		t.Fatalf("failed to init git repo: %v", err)
	}

	// Create initial commit so repository is not empty
	gitConfig := exec.CommandContext(context.Background(), "git", "config", "user.email", "test@test.com")
	if err := gitConfig.Run(); err != nil {
		t.Fatalf("failed to configure git user.email: %v", err)
	}
	gitConfigName := exec.CommandContext(context.Background(), "git", "config", "user.name", "Test User")
	if err := gitConfigName.Run(); err != nil {
		t.Fatalf("failed to configure git user.name: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "README.md"), []byte("# Test"), 0o644); err != nil {
		t.Fatalf("failed to create README: %v", err)
	}
	gitAdd := exec.CommandContext(context.Background(), "git", "add", "README.md")
	if err := gitAdd.Run(); err != nil {
		t.Fatalf("failed to git add: %v", err)
	}
	gitCommit := exec.CommandContext(context.Background(), "git", "commit", "-m", "Initial commit")
	gitCommit.Env = testutil.GitIsolatedEnv()
	if err := gitCommit.Run(); err != nil {
		t.Fatalf("failed to git commit: %v", err)
	}

	// Create .entire directory
	entireDir := filepath.Join(tmpDir, paths.EntireDir)
	if err := os.MkdirAll(entireDir, 0o755); err != nil {
		t.Fatalf("failed to create .entire directory: %v", err)
	}

	// Create settings.json to indicate Entire is set up in this repo
	settingsFile := filepath.Join(entireDir, "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"enabled":true,"strategy":"manual-commit"}`), 0o644); err != nil {
		t.Fatalf("failed to create settings file: %v", err)
	}

	// Create logs directory
	logsDir := filepath.Join(entireDir, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatalf("failed to create logs directory: %v", err)
	}

	// Create session state file in .git/entire-sessions/
	sessionID := "test-claudecode-hook-session"
	writeTestSessionState(t, tmpDir, sessionID)

	// Enable debug logging
	t.Setenv(logging.LogLevelEnvVar, "DEBUG")

	// Open the log sink (normally done by the root PersistentPreRun)
	l, err := logging.New(logging.Config{Root: entiredir.OpenerAt(tmpDir), Dir: logging.LogsName, Level: resolveLogLevel(context.Background())})
	if err != nil {
		t.Fatalf("logging.New() error = %v", err)
	}
	defer func() { _ = l.Close() }()

	// Create a transcript file for the hook input
	transcriptPath := filepath.Join(tmpDir, "transcript.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(`{"type":"user","message":{"content":"test"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("failed to create transcript file: %v", err)
	}

	// Create stdin with session-start hook input
	hookInput := map[string]interface{}{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	}
	inputJSON, _ := json.Marshal(hookInput) //nolint:errcheck,errchkjson // Test code; JSON marshal of simple map never fails

	// Create the command with logging - use session-start hook which is a pass-through
	cmd := newAgentHookVerbCmdWithLogging(agent.AgentNameClaudeCode, claudecode.HookNameSessionStart)

	// Set stdin
	cmd.SetIn(bytes.NewReader(inputJSON))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	// Executing the verb directly skips the root PersistentPreRun, so inject the
	// logger it would have put in the context. Nothing resolves through package
	// state any more: a hook logs where its context says, or nowhere.
	cmd.SetContext(logging.WithLogger(context.Background(), l))

	// Execute the command
	if err := cmd.Execute(); err != nil {
		t.Fatalf("command execution failed: %v", err)
	}

	// Close logging to flush
	_ = l.Close()

	// Verify log file was created and contains expected content
	logFile := filepath.Join(logsDir, "entire.log")
	content, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("failed to read log file: %v", err)
	}

	logContent := string(content)
	t.Logf("log content: %s", logContent)

	// Parse each log line as JSON
	lines := strings.Split(strings.TrimSpace(logContent), "\n")
	if len(lines) == 0 {
		t.Fatal("expected at least one log line")
	}

	// Check for hook invocation log and perf span log
	foundInvocation := false
	foundPerfSpan := false
	for _, line := range lines {
		var entry map[string]interface{}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Errorf("failed to parse log line as JSON: %v", err)
			continue
		}

		msg, msgOK := entry["msg"].(string)

		// Hook invocation log: msg="hook invoked", hook="session-start"
		if msgOK && entry["hook"] == claudecode.HookNameSessionStart && strings.Contains(msg, "invoked") {
			foundInvocation = true
			// Verify component is set
			if entry["component"] != "hooks" {
				t.Errorf("expected component='hooks', got %v", entry["component"])
			}
		}

		// Perf span log: msg="perf", op="session-start", duration_ms present
		if msgOK && msg == "perf" && entry["op"] == claudecode.HookNameSessionStart {
			foundPerfSpan = true
			if _, ok := entry["duration_ms"]; !ok {
				t.Error("expected duration_ms in perf span log")
			}
		}
	}

	if !foundInvocation {
		t.Error("expected to find hook invocation log")
	}
	if !foundPerfSpan {
		t.Error("expected to find perf span log")
	}
}

// TestExecuteAgentHookShortCircuitsWhenDisabled is a regression test for #524:
// a hook must not perform any dispatch/strategy work when Entire is
// disabled. Asserted via a "session was never claimed" signal rather than a
// timing assertion.
func TestExecuteAgentHookShortCircuitsWhenDisabled(t *testing.T) {
	setupStopTestRepo(t)
	repoRoot := mustGetwd(t)

	entireDir := filepath.Join(repoRoot, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{"enabled":false}`), 0o600))

	sessionID := "disabled-session-start"
	payload, err := json.Marshal(map[string]string{
		"session_id":      sessionID,
		"transcript_path": filepath.Join(repoRoot, "transcript.jsonl"),
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewReader(payload))
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(context.Background())

	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameSessionStart, false))

	hintPath := filepath.Join(repoRoot, ".git", session.SessionStateDirName, sessionID+".agent")
	_, statErr := os.Stat(hintPath)
	require.True(t, os.IsNotExist(statErr), "disabled hook must not dispatch or claim the session")
}

// TestExecuteAgentHookShortCircuitsWhenSettingsMissing is a regression test
// for #524: a repo that was never `entire enable`d (no .entire/settings.json)
// must short-circuit rather than falling through to full lifecycle dispatch.
func TestExecuteAgentHookShortCircuitsWhenSettingsMissing(t *testing.T) {
	setupStopTestRepo(t)
	repoRoot := mustGetwd(t)
	// Deliberately do NOT create .entire/settings.json.

	sessionID := "missing-settings-session-start"
	payload, err := json.Marshal(map[string]string{
		"session_id":      sessionID,
		"transcript_path": filepath.Join(repoRoot, "transcript.jsonl"),
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewReader(payload))
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(context.Background())

	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameSessionStart, false))

	hintPath := filepath.Join(repoRoot, ".git", session.SessionStateDirName, sessionID+".agent")
	_, statErr := os.Stat(hintPath)
	require.True(t, os.IsNotExist(statErr), "hook must not dispatch when Entire was never enabled in this repo")
}

// TestExecuteAgentHookShortCircuitsWhenSettingsCorrupted is a regression test
// for #524. Before this fix, IsEnabled() failed OPEN on a settings.Load()
// error (the caller's `err == nil && !enabled` check only short-circuited
// when the read succeeded), so a corrupted settings file made every hook
// invocation pay the full dispatch cost — including, for Stop hooks, a
// multi-second wait on the transcript-flush sentinel (see
// ClaudeCodeAgent.ParseHookEvent) — instead of exiting fast. The gate must
// fail closed on any settings read error.
func TestExecuteAgentHookShortCircuitsWhenSettingsCorrupted(t *testing.T) {
	setupStopTestRepo(t)
	repoRoot := mustGetwd(t)

	entireDir := filepath.Join(repoRoot, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{ enabled: false, not valid json`), 0o600))

	sessionID := "corrupted-settings-session-start"
	payload, err := json.Marshal(map[string]string{
		"session_id":      sessionID,
		"transcript_path": filepath.Join(repoRoot, "transcript.jsonl"),
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewReader(payload))
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(context.Background())

	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameSessionStart, false))

	hintPath := filepath.Join(repoRoot, ".git", session.SessionStateDirName, sessionID+".agent")
	_, statErr := os.Stat(hintPath)
	require.True(t, os.IsNotExist(statErr), "hook must fail closed (not dispatch) when settings are unreadable")
}

// TestExecuteAgentHookStopReturnsFastWhenSettingsCorrupted directly
// regression-tests the reported symptom: `entire hooks claude-code stop`
// against a corrupted settings file must return in well under the
// multi-second transcript-flush-sentinel timeout it used to hit, not just
// skip dispatch. The bound is intentionally generous (this repo has no
// other timing-based tests to match precedent against) — it only needs to
// distinguish "short-circuited" from "waited on the sentinel timeout".
func TestExecuteAgentHookStopReturnsFastWhenSettingsCorrupted(t *testing.T) {
	setupStopTestRepo(t)
	repoRoot := mustGetwd(t)

	entireDir := filepath.Join(repoRoot, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(`{ enabled: false, not valid json`), 0o600))

	transcriptPath := filepath.Join(repoRoot, "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcriptPath, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600))

	payload, err := json.Marshal(map[string]string{
		"session_id":      "corrupted-settings-stop",
		"transcript_path": transcriptPath,
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewReader(payload))
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(context.Background())

	start := time.Now()
	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameStop, false))
	elapsed := time.Since(start)

	require.Lessf(t, elapsed, 1*time.Second,
		"stop hook took %s against a corrupted settings file; want a fast short-circuit, not the transcript-flush-sentinel timeout path", elapsed)
}

// TestExecuteAgentHookCapturesWhenEnabledViaLocalSettingsOnly guards against a
// regression in the #524 fix: `entire enable --local` writes only
// .entire/settings.local.json and never creates the base .entire/settings.json
// (see determineSettingsTarget in setup.go). The disabled-hook gate must
// recognize that local-only enablement — gating on the base file alone
// (settings.IsSetUp) would silently no-op every agent hook for that repo and
// drop all checkpoint capture. Asserted via the same "session was claimed"
// signal (the .agent hint StoreAgentTypeHint writes during SessionStart
// dispatch) the short-circuit tests above assert the *absence* of.
func TestExecuteAgentHookCapturesWhenEnabledViaLocalSettingsOnly(t *testing.T) {
	setupStopTestRepo(t)
	repoRoot := mustGetwd(t)

	entireDir := filepath.Join(repoRoot, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o750))
	// Local-only enablement: settings.local.json present, base settings.json absent.
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte(`{"enabled":true}`), 0o600))
	require.NoFileExists(t, filepath.Join(entireDir, "settings.json"))

	transcriptPath := filepath.Join(repoRoot, "transcript.jsonl")
	require.NoError(t, os.WriteFile(transcriptPath, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600))

	sessionID := "local-only-session-start"
	payload, err := json.Marshal(map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewReader(payload))
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(context.Background())

	require.NoError(t, executeAgentHook(cmd, agent.AgentNameClaudeCode, claudecode.HookNameSessionStart, false))

	hintPath := filepath.Join(repoRoot, ".git", session.SessionStateDirName, sessionID+".agent")
	require.FileExists(t, hintPath, "SessionStart must dispatch and claim the session when Entire is enabled via settings.local.json only")
}

// TestAgentHooksCmd_AttachesHookSessionContext pins where each agent hook tree
// gets its context and where flushing happens. PersistentPreRun attaches the
// hook session context; PersistentPostRun/E must stay unset, because the log
// sink is opened by the root PersistentPreRun and closed by main.go, which is
// the only close site.
//
// Both variants are asserted because cobra picks PersistentPreRunE over
// PersistentPreRun when both are set, so a stray E would silently shadow this
// one.
func TestAgentHooksCmd_AttachesHookSessionContext(t *testing.T) {
	hooksCmd := newHooksCmd()

	for _, agentSubcommand := range []string{testAgentName, string(agent.AgentNameCodex)} {
		t.Run(agentSubcommand, func(t *testing.T) {
			var agentCmd *cobra.Command
			for _, sub := range hooksCmd.Commands() {
				if sub.Use == agentSubcommand {
					agentCmd = sub
					break
				}
			}
			require.NotNil(t, agentCmd, "expected to find %s subcommand under hooks", agentSubcommand)

			// The shared agent command must stay clear. cobra.EnableTraverseRunHooks
			// runs every ancestor's PersistentPreRun, so anything attached to this
			// command that is not a lifecycle verb — Antigravity's title-tee, which
			// agy fires on every state change — would inherit the session scan and
			// redactor construction with no way to opt out.
			require.Nil(t, agentCmd.PersistentPreRun,
				"the shared agent command must not define a PersistentPreRun; it is set per verb")

			verbs := agentCmd.Commands()
			require.NotEmpty(t, verbs, "expected hook verbs under %s", agentSubcommand)
			for _, verb := range verbs {
				require.NotNil(t, verb.PersistentPreRun,
					"%s: PersistentPreRun must attach the hook session context", verb.Name())
				require.Nil(t, verb.PersistentPreRunE,
					"%s: PersistentPreRunE must stay unset: cobra would run it instead of PersistentPreRun", verb.Name())
				require.Nil(t, verb.PersistentPostRun,
					"%s: PersistentPostRun must stay unset: main.go flushes the log sink", verb.Name())
				require.Nil(t, verb.PersistentPostRunE,
					"%s: PersistentPostRunE must stay unset: main.go flushes the log sink", verb.Name())
			}
		})
	}
}

func TestHookCommand_SetsCurrentHookAgentName(t *testing.T) {
	// Verify that newAgentHookVerbCmdWithLogging sets currentHookAgentName
	// correctly for the handler, and clears it after

	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// Initialize git repo (required for paths.WorktreeRoot to work)
	gitInit := exec.CommandContext(context.Background(), "git", "init")
	if err := gitInit.Run(); err != nil {
		t.Fatalf("failed to init git repo: %v", err)
	}

	// Create initial commit so repository is not empty
	gitConfig := exec.CommandContext(context.Background(), "git", "config", "user.email", "test@test.com")
	if err := gitConfig.Run(); err != nil {
		t.Fatalf("failed to configure git user.email: %v", err)
	}
	gitConfigName := exec.CommandContext(context.Background(), "git", "config", "user.name", "Test User")
	if err := gitConfigName.Run(); err != nil {
		t.Fatalf("failed to configure git user.name: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "README.md"), []byte("# Test"), 0o644); err != nil {
		t.Fatalf("failed to create README: %v", err)
	}
	gitAdd := exec.CommandContext(context.Background(), "git", "add", "README.md")
	if err := gitAdd.Run(); err != nil {
		t.Fatalf("failed to git add: %v", err)
	}
	gitCommit := exec.CommandContext(context.Background(), "git", "commit", "-m", "Initial commit")
	gitCommit.Env = testutil.GitIsolatedEnv()
	if err := gitCommit.Run(); err != nil {
		t.Fatalf("failed to git commit: %v", err)
	}

	// Create .entire directory to enable Entire
	entireDir := filepath.Join(tmpDir, paths.EntireDir)
	if err := os.MkdirAll(entireDir, 0o755); err != nil {
		t.Fatalf("failed to create .entire directory: %v", err)
	}

	// Create session state file
	sessionID := "test-agent-name-session"
	writeTestSessionState(t, tmpDir, sessionID)

	// Create transcript file
	transcriptPath := filepath.Join(tmpDir, "transcript.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(`{"type":"user","message":{"content":"test"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("failed to create transcript file: %v", err)
	}

	// Create stdin input
	hookInput := map[string]interface{}{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	}
	inputJSON, _ := json.Marshal(hookInput) //nolint:errcheck,errchkjson // Test code; JSON marshal of simple map never fails

	// Test with Claude Code using session-start hook (pass-through but sets agent name)
	cmd := newAgentHookVerbCmdWithLogging(agent.AgentNameClaudeCode, claudecode.HookNameSessionStart)
	cmd.SetIn(bytes.NewReader(inputJSON))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("command execution failed: %v", err)
	}

	// After handler completes, currentHookAgentName should be cleared
	if currentHookAgentName != "" {
		t.Errorf("after handler: currentHookAgentName = %q, want empty", currentHookAgentName)
	}
}

// writeTestSessionState creates a session state file in .git/entire-sessions/ for testing.
func writeTestSessionState(t *testing.T, repoDir, sessionID string) {
	t.Helper()
	stateDir := filepath.Join(repoDir, ".git", session.SessionStateDirName)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("failed to create session state directory: %v", err)
	}

	now := time.Now()
	state := session.State{
		SessionID:           sessionID,
		StartedAt:           now,
		LastInteractionTime: &now,
		Phase:               session.PhaseActive,
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("failed to marshal state: %v", err)
	}
	stateFile := filepath.Join(stateDir, sessionID+".json")
	if err := os.WriteFile(stateFile, data, 0o600); err != nil {
		t.Fatalf("failed to write session state file: %v", err)
	}
	t.Cleanup(func() { os.Remove(stateFile) })
}

// Git hooks create a missing .entire/.gitignore but never rewrite an existing
// (possibly tracked) one, so a commit leaves no modified file behind.
func TestEnsureGitHookGitignore_CreatesButNeverRewrites(t *testing.T) {
	root := t.TempDir()
	testutil.InitRepo(t, root)
	t.Chdir(root)
	paths.ClearWorktreeRootCache()
	entiredir.Reset()
	t.Cleanup(entiredir.Reset)
	gitignore := filepath.Join(root, ".entire", ".gitignore")

	ensureGitHookGitignore(t.Context())
	created, err := os.ReadFile(gitignore)
	require.NoError(t, err)
	require.Contains(t, string(created), "logs/")

	const old = "tmp/\n"
	require.NoError(t, os.WriteFile(gitignore, []byte(old), 0o644))
	ensureGitHookGitignore(t.Context())
	after, err := os.ReadFile(gitignore)
	require.NoError(t, err)
	require.Equal(t, old, string(after))
}

func TestCodexPluginCaptureRequiresEnabledCheckoutAndOptIn(t *testing.T) {
	root := t.TempDir()
	for _, name := range agent.CallerSessionEnvVars() {
		t.Setenv(name, "")
	}
	testutil.InitRepo(t, root)
	testutil.WriteFile(t, root, "file", "initial")
	testutil.GitAdd(t, root, "file")
	testutil.GitCommit(t, root, "initial")
	t.Chdir(root)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	paths.ClearWorktreeRootCache()
	entiredir.Reset()
	t.Cleanup(entiredir.Reset)
	t.Cleanup(paths.ClearWorktreeRootCache)

	t.Setenv("ENTIRE_CODEX_CAPTURE", "plugin")
	require.False(t, allowPluginHook(t.Context(), agent.AgentNameCodex))
	require.NoError(t, settings.Save(t.Context(), &settings.EntireSettings{Enabled: true}))
	ag, err := agent.Get(agent.AgentNameCodex)
	require.NoError(t, err)
	policy, ok := agent.AsPluginHookPolicy(ag)
	require.True(t, ok)
	require.NoError(t, policy.SwitchCapture(t.Context(), "plugin"))
	t.Setenv(pluginHookProbeEnv, string(agent.AgentNameCodex))
	probe := func() string {
		cmd := newHooksCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--print-binary"})
		require.NoError(t, cmd.ExecuteContext(t.Context()))
		return strings.TrimSpace(out.String())
	}
	require.Equal(t, `""`, probe())
	require.False(t, pluginReport(t.Context(), policy, true).Recent, "probes must not mark a hook seen")
	require.True(t, allowPluginHook(t.Context(), agent.AgentNameCodex))
	require.True(t, pluginReport(t.Context(), policy, true).Recent)
	for _, mode := range []string{"", "off", "unknown"} {
		t.Setenv("ENTIRE_CODEX_CAPTURE", mode)
		require.False(t, allowPluginHook(t.Context(), agent.AgentNameCodex), "mode %q", mode)
		require.False(t, pluginReport(t.Context(), policy, true).Recent)
		require.Equal(t, "false", probe())
		require.True(t, pluginReport(t.Context(), policy, false).Recent, "profile health is independent of this checkout")
	}

	t.Setenv("ENTIRE_CODEX_CAPTURE", "plugin")
	const id = "11111111-aaaa-4aaa-8aaa-111111111111"
	state := filepath.Join(root, ".git", session.SessionStateDirName, id+".json")
	run := func(scope ...string) {
		cmd := newHooksCmd()
		args := append([]string{"codex", "--plugin-capture"}, scope...)
		cmd.SetArgs(append(args, "user-prompt-submit"))
		cmd.SetIn(strings.NewReader(`{"session_id":"` + id + `","hook_event_name":"UserPromptSubmit","prompt":"test"}`))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		require.NoError(t, cmd.ExecuteContext(t.Context()))
	}
	run()
	require.NoFileExists(t, state)
	userFile := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
	projectDir := filepath.Join(root, ".codex")
	require.NoError(t, os.MkdirAll(projectDir, 0o700))
	for _, f := range []string{userFile, filepath.Join(projectDir, "hooks.json")} {
		require.NoError(t, os.WriteFile(f, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"entire hooks codex stop"}]}]}}`), 0o600))
		run("--scope=user/v1")
		require.NoFileExists(t, state)
		require.NoError(t, os.Remove(f))
	}
	run("--scope=user/v1")
	require.FileExists(t, state)
}
