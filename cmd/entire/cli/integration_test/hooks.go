//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// HookRunner executes CLI hooks in the test environment.
type HookRunner struct {
	RepoDir          string
	ClaudeProjectDir string
	// ExtraEnv is appended to every hook subprocess's environment (from
	// TestEnv.ExtraEnv), so per-test overrides reach agent hooks too.
	ExtraEnv []string
	T        interface {
		Helper()
		Fatalf(format string, args ...interface{})
		Logf(format string, args ...interface{})
	}
}

// NewHookRunner creates a new hook runner for the given repo directory.
func NewHookRunner(repoDir, claudeProjectDir string, t interface {
	Helper()
	Fatalf(format string, args ...interface{})
	Logf(format string, args ...interface{})
}) *HookRunner {
	return &HookRunner{
		RepoDir:          repoDir,
		ClaudeProjectDir: claudeProjectDir,
		T:                t,
	}
}

// SimulateUserPromptSubmit simulates the UserPromptSubmit hook.
// This captures pre-prompt state (untracked files).
func (r *HookRunner) SimulateUserPromptSubmit(sessionID string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": "", // Not used for user-prompt-submit
	}

	return r.runHookWithInput("user-prompt-submit", input)
}

// SimulateUserPromptSubmitWithPrompt simulates the UserPromptSubmit hook
// with an explicit user prompt. The prompt is passed to the lifecycle handler
// and appended to the filesystem prompt.txt.
func (r *HookRunner) SimulateUserPromptSubmitWithPrompt(sessionID, prompt string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": "",
		"prompt":          prompt,
	}

	return r.runHookWithInput("user-prompt-submit", input)
}

// SimulateUserPromptSubmitWithTranscriptPath simulates the UserPromptSubmit hook
// with an explicit transcript path. This is needed for mid-session commit detection
// which reads the live transcript to detect ongoing sessions.
func (r *HookRunner) SimulateUserPromptSubmitWithTranscriptPath(sessionID, transcriptPath string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	}

	return r.runHookWithInput("user-prompt-submit", input)
}

// SimulateUserPromptSubmitWithPromptAndTranscriptPath simulates the UserPromptSubmit
// hook with both an explicit prompt and transcript path. This combines the behavior
// of SimulateUserPromptSubmitWithPrompt and SimulateUserPromptSubmitWithTranscriptPath.
func (r *HookRunner) SimulateUserPromptSubmitWithPromptAndTranscriptPath(sessionID, prompt, transcriptPath string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
		"prompt":          prompt,
	}

	return r.runHookWithInput("user-prompt-submit", input)
}

// SimulateStop simulates the Stop hook with session transcript info.
func (r *HookRunner) SimulateStop(sessionID, transcriptPath string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	}

	return r.runHookWithInput("stop", input)
}

// SimulateStopFailure simulates Claude Code's StopFailure hook, which fires
// instead of Stop when a turn ends on an API error.
func (r *HookRunner) SimulateStopFailure(sessionID, transcriptPath, errorType string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
		"hook_event_name": "StopFailure",
		"error":           errorType,
	}

	return r.runHookWithInput("stop-failure", input)
}

// SimulateSessionEnd simulates the Claude Code session-end hook.
// This transitions a session from IDLE (or ACTIVE) to ENDED phase.
func (r *HookRunner) SimulateSessionEnd(sessionID string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": "",
	}

	return r.runHookWithInput("session-end", input)
}

// PreTaskInput contains the input for PreToolUse[Task] hook.
type PreTaskInput struct {
	SessionID      string
	TranscriptPath string
	ToolUseID      string
	SubagentType   string // Optional: type of subagent (e.g., "dev", "reviewer")
	Description    string // Optional: task description
}

// SimulatePreTask simulates the PreToolUse[Task] hook.
func (r *HookRunner) SimulatePreTask(sessionID, transcriptPath, toolUseID string) error {
	r.T.Helper()

	return r.SimulatePreTaskWithInput(PreTaskInput{
		SessionID:      sessionID,
		TranscriptPath: transcriptPath,
		ToolUseID:      toolUseID,
	})
}

// SimulatePreTaskWithInput simulates the PreToolUse[Task] hook with full input.
func (r *HookRunner) SimulatePreTaskWithInput(input PreTaskInput) error {
	r.T.Helper()

	hookInput := map[string]interface{}{
		"session_id":      input.SessionID,
		"transcript_path": input.TranscriptPath,
		"tool_use_id":     input.ToolUseID,
		"tool_input": map[string]string{
			"subagent_type": input.SubagentType,
			"description":   input.Description,
		},
	}

	return r.runHookWithInput("pre-task", hookInput)
}

// PostTaskInput contains the input for PostToolUse[Task] hook.
type PostTaskInput struct {
	SessionID      string
	TranscriptPath string
	ToolUseID      string
	AgentID        string
	// Background, when true, sends the response Claude Code returns for an
	// async launch (status "async_launched", isAsync) instead of a foreground
	// completion (status "completed"). Real Agent calls rarely carry
	// run_in_background, so the payload deliberately omits it either way.
	Background bool
}

// SimulatePostTask simulates the PostToolUse[Task] hook.
func (r *HookRunner) SimulatePostTask(input PostTaskInput) error {
	r.T.Helper()

	toolResponse := map[string]interface{}{
		"status":  "completed",
		"agentId": input.AgentID,
	}
	if input.Background {
		toolResponse = map[string]interface{}{
			"status":  "async_launched",
			"isAsync": true,
			"agentId": input.AgentID,
		}
	}
	hookInput := map[string]interface{}{
		"session_id":      input.SessionID,
		"transcript_path": input.TranscriptPath,
		"tool_use_id":     input.ToolUseID,
		"tool_name":       "Agent",
		"tool_input":      map[string]interface{}{},
		"tool_response":   toolResponse,
	}

	return r.runHookWithInput("post-task", hookInput)
}

// SubagentStartInput contains the input for Claude Code's SubagentStart hook.
// Like SubagentStop it carries no tool_use_id; AgentType is what the installed
// matcher filters on ("workflow-subagent" for agents a Workflow launched).
type SubagentStartInput struct {
	SessionID      string // Parent session ID.
	TranscriptPath string // Parent session's transcript path.
	AgentID        string
	AgentType      string
}

// SimulateSubagentStart simulates Claude Code's SubagentStart hook, which fires
// as each subagent launches. For a Workflow's agents it is the only launch
// signal: the Workflow call's PostToolUse names a run, not its agents.
func (r *HookRunner) SimulateSubagentStart(input SubagentStartInput) error {
	r.T.Helper()

	hookInput := map[string]interface{}{
		"session_id":      input.SessionID,
		"transcript_path": input.TranscriptPath,
		"hook_event_name": "SubagentStart",
		"agent_id":        input.AgentID,
		"agent_type":      input.AgentType,
	}

	return r.runHookWithInput("subagent-start", hookInput)
}

// SimulateSubagentStart is a convenience method on TestEnv.
func (env *TestEnv) SimulateSubagentStart(input SubagentStartInput) error {
	env.T.Helper()
	runner := NewHookRunner(env.RepoDir, env.ClaudeProjectDir, env.T)
	return runner.SimulateSubagentStart(input)
}

// SubagentStopInput contains the input for the SubagentStop hook. There is no
// ToolUseID: Claude Code's SubagentStop payload never carries one, so the
// lifecycle must correlate on AgentID.
type SubagentStopInput struct {
	SessionID           string // Parent session ID.
	TranscriptPath      string // Parent session's transcript path.
	AgentID             string
	AgentType           string // Optional; Claude Code sends it, e.g. "workflow-subagent".
	AgentTranscriptPath string // Path to the subagent's own transcript.
}

// SimulateSubagentStop simulates Claude Code's SubagentStop hook: the true
// completion signal for a subagent. For a background subagent it fires long
// after the launch-time PostToolUse (post-task); for a foreground subagent it
// fires just BEFORE that PostToolUse.
func (r *HookRunner) SimulateSubagentStop(input SubagentStopInput) error {
	r.T.Helper()

	hookInput := map[string]interface{}{
		"session_id":            input.SessionID,
		"transcript_path":       input.TranscriptPath,
		"hook_event_name":       "SubagentStop",
		"agent_id":              input.AgentID,
		"agent_transcript_path": input.AgentTranscriptPath,
	}
	if input.AgentType != "" {
		hookInput["agent_type"] = input.AgentType
	}

	return r.runHookWithInput("subagent-stop", hookInput)
}

// SimulateSubagentStop is a convenience method on TestEnv.
func (env *TestEnv) SimulateSubagentStop(input SubagentStopInput) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateSubagentStop(input)
}

func (r *HookRunner) runHookWithInput(flag string, input interface{}) error {
	r.T.Helper()

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("failed to marshal hook input: %w", err)
	}

	return r.runHookInRepoDir(flag, inputJSON)
}

func (r *HookRunner) runHookInRepoDir(hookName string, inputJSON []byte) error {
	return r.runHookInRepoDirWithExtraEnv(hookName, inputJSON, nil)
}

// runHookInRepoDirWithExtraEnv is like runHookInRepoDir but appends additional
// env vars to the subprocess environment. Used by review-env adoption tests that
// need ENTIRE_REVIEW_* vars present in the hook child process.
func (r *HookRunner) runHookInRepoDirWithExtraEnv(hookName string, inputJSON []byte, extraEnv []string) error {
	// Run using the shared test binary
	// Command structure: entire hooks claude-code <hook-name>
	cmd := exec.CommandContext(context.Background(), getTestBinary(), "hooks", agentClaudeCode, hookName)
	cmd.Dir = r.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_CLAUDE_PROJECT_DIR="+r.ClaudeProjectDir,
	)
	cmd.Env = append(cmd.Env, r.ExtraEnv...)
	cmd.Env = append(cmd.Env, extraEnv...)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hook %s failed: %w\nInput: %s\nOutput: %s",
			hookName, err, inputJSON, output)
	}

	r.T.Logf("Hook %s output: %s", hookName, output)
	return nil
}

// SimulateUserPromptSubmitWithReviewEnvVars simulates the UserPromptSubmit
// hook with ENTIRE_REVIEW_* env vars set on the subprocess, as `entire review`
// would set them on the spawned agent process. The hook child process inherits
// these vars, triggering env-based review adoption in the lifecycle handler.
func (r *HookRunner) SimulateUserPromptSubmitWithReviewEnvVars(sessionID, prompt string, extraEnv []string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": "",
		"prompt":          prompt,
	}

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("failed to marshal hook input: %w", err)
	}

	return r.runHookInRepoDirWithExtraEnv("user-prompt-submit", inputJSON, extraEnv)
}

// Session represents a simulated Claude Code session.
type Session struct {
	ID                string // Raw model session ID (e.g., "test-session-1")
	TranscriptPath    string
	TranscriptBuilder *TranscriptBuilder
	env               *TestEnv
}

// FileChange represents a file modification in a session.
type FileChange struct {
	Path    string
	Content string
}

// NewSession creates a new simulated session.
func (env *TestEnv) NewSession() *Session {
	env.T.Helper()

	env.SessionCounter++
	sessionID := fmt.Sprintf("test-session-%d", env.SessionCounter)

	transcriptPath := filepath.Join(env.RepoDir, ".entire", "tmp", sessionID+".jsonl")

	return &Session{
		ID:                sessionID,
		TranscriptPath:    transcriptPath,
		TranscriptBuilder: NewTranscriptBuilder(),
		env:               env,
	}
}

// CreateTranscript builds and writes a transcript for the session.
func (s *Session) CreateTranscript(prompt string, changes []FileChange) string {
	s.TranscriptBuilder.AddUserMessage(prompt)
	s.TranscriptBuilder.AddAssistantMessage("I'll help you with that.")

	for _, change := range changes {
		toolID := s.TranscriptBuilder.AddToolUse("mcp__acp__Write", change.Path, change.Content)
		s.TranscriptBuilder.AddToolResult(toolID)
	}

	s.TranscriptBuilder.AddAssistantMessage("Done!")

	if err := s.TranscriptBuilder.WriteToFile(s.TranscriptPath); err != nil {
		s.env.T.Fatalf("failed to write transcript: %v", err)
	}

	return s.TranscriptPath
}

// CreateSubagentTranscript writes a transcript for a subagent of this session,
// where current agent versions store it: paths.SubagentsDir/agent-<agentID>.jsonl.
// Returns the path.
//
// A subagent's Write/Edit tool uses appear only in its own transcript, never in the
// main one, so tests that exercise subagent file extraction or task-checkpoint
// storage need this rather than CreateTranscript.
func (s *Session) CreateSubagentTranscript(agentID string, changes []FileChange) string {
	s.env.T.Helper()

	dir := paths.SubagentsDir(filepath.Dir(s.TranscriptPath), s.ID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		s.env.T.Fatalf("failed to create subagents dir: %v", err)
	}
	path := filepath.Join(dir, paths.AgentTranscriptFileName(agentID))
	s.writeSubagentTranscriptTo(path, changes)
	return path
}

// CreateLegacySubagentTranscript writes a subagent transcript in the pre-nesting
// layout — agent-<agentID>.jsonl as a sibling of the main transcript — for tests
// that must keep older sessions resolving.
func (s *Session) CreateLegacySubagentTranscript(agentID string, changes []FileChange) string {
	s.env.T.Helper()

	path := filepath.Join(filepath.Dir(s.TranscriptPath), paths.AgentTranscriptFileName(agentID))
	s.writeSubagentTranscriptTo(path, changes)
	return path
}

// writeSubagentTranscriptTo builds a minimal subagent transcript (its own builder,
// so it never pollutes the main session transcript) and writes it to path.
func (s *Session) writeSubagentTranscriptTo(path string, changes []FileChange) {
	s.env.T.Helper()

	builder := NewTranscriptBuilder()
	builder.AddUserMessage("subagent task")
	for _, change := range changes {
		toolID := builder.AddToolUse("mcp__acp__Write", change.Path, change.Content)
		builder.AddToolResult(toolID)
	}
	builder.AddAssistantMessage("Done!")

	if err := builder.WriteToFile(path); err != nil {
		s.env.T.Fatalf("failed to write subagent transcript %s: %v", path, err)
	}
}

// SimulateUserPromptSubmit is a convenience method on TestEnv.
func (env *TestEnv) SimulateUserPromptSubmit(sessionID string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateUserPromptSubmit(sessionID)
}

// SimulateUserPromptSubmitWithPrompt is a convenience method on TestEnv.
func (env *TestEnv) SimulateUserPromptSubmitWithPrompt(sessionID, prompt string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateUserPromptSubmitWithPrompt(sessionID, prompt)
}

// SimulateUserPromptSubmitWithReviewEnvVars is a convenience method on TestEnv.
// It simulates the UserPromptSubmit hook with ENTIRE_REVIEW_* env vars set on
// the subprocess, reproducing what `entire review` does before spawning the agent.
func (env *TestEnv) SimulateUserPromptSubmitWithReviewEnvVars(sessionID, prompt string, extraEnv []string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateUserPromptSubmitWithReviewEnvVars(sessionID, prompt, extraEnv)
}

// SimulateUserPromptSubmitWithTranscriptPath is a convenience method on TestEnv.
// This is needed for mid-session commit detection which reads the live transcript.
func (env *TestEnv) SimulateUserPromptSubmitWithTranscriptPath(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateUserPromptSubmitWithTranscriptPath(sessionID, transcriptPath)
}

// SimulateUserPromptSubmitWithPromptAndTranscriptPath is a convenience method on TestEnv.
func (env *TestEnv) SimulateUserPromptSubmitWithPromptAndTranscriptPath(sessionID, prompt, transcriptPath string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sessionID, prompt, transcriptPath)
}

// SimulateStop is a convenience method on TestEnv.
func (env *TestEnv) SimulateStop(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateStop(sessionID, transcriptPath)
}

// SimulateStopFailure is a convenience method on TestEnv.
func (env *TestEnv) SimulateStopFailure(sessionID, transcriptPath, errorType string) error {
	env.T.Helper()
	runner := NewHookRunner(env.RepoDir, env.ClaudeProjectDir, env.T)
	return runner.SimulateStopFailure(sessionID, transcriptPath, errorType)
}

// SimulateSessionEnd is a convenience method on TestEnv.
func (env *TestEnv) SimulateSessionEnd(sessionID string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateSessionEnd(sessionID)
}

// SimulatePreTask is a convenience method on TestEnv.
func (env *TestEnv) SimulatePreTask(sessionID, transcriptPath, toolUseID string) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulatePreTask(sessionID, transcriptPath, toolUseID)
}

// SimulatePostTask is a convenience method on TestEnv.
func (env *TestEnv) SimulatePostTask(input PostTaskInput) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulatePostTask(input)
}

// Todo represents a single todo item in the PostTodoInput.
type Todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"activeForm"`
}

// PostTodoInput contains the input for PostToolUse[TodoWrite] hook.
type PostTodoInput struct {
	SessionID      string
	TranscriptPath string
	ToolUseID      string // The TodoWrite tool use ID
	Todos          []Todo // The todo list
}

// SimulatePostTodo simulates the PostToolUse[TodoWrite] hook.
func (r *HookRunner) SimulatePostTodo(input PostTodoInput) error {
	r.T.Helper()

	hookInput := map[string]interface{}{
		"session_id":      input.SessionID,
		"transcript_path": input.TranscriptPath,
		"tool_name":       "TodoWrite",
		"tool_use_id":     input.ToolUseID,
		"tool_input": map[string]interface{}{
			"todos": input.Todos,
		},
		"tool_response": map[string]interface{}{},
	}

	return r.runHookWithInput("post-todo", hookInput)
}

// SimulatePostTodo is a convenience method on TestEnv.
func (env *TestEnv) SimulatePostTodo(input PostTodoInput) error {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulatePostTodo(input)
}

// ClearSessionState removes the session state file for the given session ID.
// This simulates what happens when a user commits their changes (session is "completed").
// Used in tests to allow sequential sessions to run without triggering concurrent session warnings.
func (env *TestEnv) ClearSessionState(sessionID string) error {
	env.T.Helper()

	// Session state is stored in .git/entire-sessions/<session-id>.json
	stateFile := filepath.Join(env.RepoDir, ".git", "entire-sessions", sessionID+".json")

	if err := os.Remove(stateFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to clear session state: %w", err)
	}
	return nil
}

// HookOutput contains the result of running a hook.
type HookOutput struct {
	Stdout []byte
	Stderr []byte
	Err    error
}

// runAgentHookWithOutput runs a hook for the given agent and returns stdout/stderr separately.
func (r *HookRunner) runAgentHookWithOutput(agentName, hookName string, inputJSON []byte, extraEnv ...string) HookOutput {
	cmd := execx.NonInteractive(context.Background(), getTestBinary(), "hooks", agentName, hookName)
	cmd.Dir = r.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_CLAUDE_PROJECT_DIR="+r.ClaudeProjectDir,
		"GOCACHE=/tmp/go-build",
	)
	cmd.Env = append(cmd.Env, r.ExtraEnv...)
	cmd.Env = append(cmd.Env, extraEnv...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	return HookOutput{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
		Err:    err,
	}
}

// runShellHookCommandWithOutput runs an installed hook shell command exactly as written
// in the hook file and returns stdout/stderr separately.
func (r *HookRunner) runShellHookCommandWithOutput(command string, inputJSON []byte, extraEnv ...string) HookOutput {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", command)
	cmd.Dir = r.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_CLAUDE_PROJECT_DIR="+r.ClaudeProjectDir,
		"GOCACHE=/tmp/go-build",
	)
	cmd.Env = append(cmd.Env, extraEnv...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	return HookOutput{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
		Err:    err,
	}
}

// runHookWithOutput runs a hook and returns both stdout and stderr separately.
func (r *HookRunner) runHookWithOutput(hookName string, inputJSON []byte) HookOutput {
	return r.runAgentHookWithOutput(agentClaudeCode, hookName, inputJSON)
}

// SimulateSessionStartWithOutput simulates the SessionStart hook and returns the output.
func (r *HookRunner) SimulateSessionStartWithOutput(sessionID string) HookOutput {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": "",
	}

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return HookOutput{Err: fmt.Errorf("failed to marshal hook input: %w", err)}
	}

	return r.runHookWithOutput("session-start", inputJSON)
}

// SimulateSessionStartWithOutput is a convenience method on TestEnv.
func (env *TestEnv) SimulateSessionStartWithOutput(sessionID string) HookOutput {
	env.T.Helper()
	runner := env.newHookRunner()
	return runner.SimulateSessionStartWithOutput(sessionID)
}

// GetSessionState reads and returns the session state for the given session ID.
// A missing state file is a normal outcome, not an error: sessions get cleaned
// up (e.g. ENDED with an empty LastCheckpointID), and callers check for a nil
// state to detect it.
//
//nolint:nilnil // (nil, nil) means "no state file", which callers rely on
func (env *TestEnv) GetSessionState(sessionID string) (*strategy.SessionState, error) {
	env.T.Helper()

	// The common dir, not RepoDir/.git: in a linked worktree .git is a file.
	commonDir := strings.TrimSpace(testutil.RunGit(env.T, env.RepoDir, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	stateFile := filepath.Join(commonDir, "entire-sessions", sessionID+".json")

	data, err := os.ReadFile(stateFile)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read session state: %w", err)
	}

	var state strategy.SessionState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to parse session state: %w", err)
	}
	return &state, nil
}

// WriteSessionState writes the session state for the given session ID.
// This is useful for tests that need to manipulate session state directly.
func (env *TestEnv) WriteSessionState(sessionID string, state *strategy.SessionState) error {
	env.T.Helper()

	stateDir := filepath.Join(env.RepoDir, ".git", "entire-sessions")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("failed to create session state dir: %w", err)
	}

	stateFile := filepath.Join(stateDir, sessionID+".json")

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal session state: %w", err)
	}

	if err := os.WriteFile(stateFile, data, 0o644); err != nil {
		return fmt.Errorf("failed to write session state: %w", err)
	}
	return nil
}

// CodexHookRunner executes Codex hooks in the test environment.
type CodexHookRunner struct {
	RepoDir string
	// ExtraEnv is appended to every Codex hook subprocess's environment.
	ExtraEnv []string
	T        interface {
		Helper()
		Fatalf(format string, args ...interface{})
		Logf(format string, args ...interface{})
	}
}

// NewCodexHookRunner creates a new Codex hook runner for the given repo directory.
func NewCodexHookRunner(repoDir string, t interface {
	Helper()
	Fatalf(format string, args ...interface{})
	Logf(format string, args ...interface{})
}) *CodexHookRunner {
	return &CodexHookRunner{
		RepoDir: repoDir,
		T:       t,
	}
}

// runCodexHook runs a Codex hook subcommand with the given JSON stdin.
func (r *CodexHookRunner) runCodexHook(hookName string, inputJSON []byte) error {
	r.T.Helper()
	cmd := exec.CommandContext(context.Background(), getTestBinary(), "hooks", "codex", hookName)
	cmd.Dir = r.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = append(testutil.GitIsolatedEnv(), "ENTIRE_TEST_CODEX_SESSION_DIR="+filepath.Join(r.RepoDir, ".entire", "tmp"))
	cmd.Env = append(cmd.Env, r.ExtraEnv...)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hook %s failed: %w\nInput: %s\nOutput: %s",
			hookName, err, inputJSON, output)
	}
	r.T.Logf("Codex hook %s output: %s", hookName, output)
	return nil
}

// SimulateCodexPostToolUseApplyPatch simulates the Codex PostToolUse hook for an
// apply_patch tool invocation. The patch envelope is the canonical Codex
// plain-text format ("*** Add File: …", etc.) carried in tool_input.command,
// matching the on-wire shape of codex-rs PostToolUseCommandInput. The
// lifecycle dispatcher routes it to handleLifecycleToolUse, which merges the
// extracted paths into the session's FilesTouched.
func (r *CodexHookRunner) SimulateCodexPostToolUseApplyPatch(sessionID, cwd, patch string) error {
	r.T.Helper()
	input := map[string]any{
		"session_id":      sessionID,
		"turn_id":         "test-turn",
		"transcript_path": nil,
		"cwd":             cwd,
		"hook_event_name": "PostToolUse",
		"model":           "gpt-5",
		"permission_mode": "default",
		"tool_name":       "apply_patch",
		"tool_use_id":     "test-call",
		"tool_input":      map[string]string{"command": patch},
		"tool_response":   "Success.",
	}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("marshal hook input: %w", err)
	}
	return r.runCodexHook("post-tool-use", inputJSON)
}

// --- Factory AI Droid Hook Runner ---

// FactoryDroidHookRunner executes Factory AI Droid hooks in the test environment.
type FactoryDroidHookRunner struct {
	RepoDir string
	T       interface {
		Helper()
		Fatalf(format string, args ...interface{})
		Logf(format string, args ...interface{})
	}
}

// NewFactoryDroidHookRunner creates a new Factory Droid hook runner.
func NewFactoryDroidHookRunner(repoDir string, t interface {
	Helper()
	Fatalf(format string, args ...interface{})
	Logf(format string, args ...interface{})
}) *FactoryDroidHookRunner {
	return &FactoryDroidHookRunner{
		RepoDir: repoDir,
		T:       t,
	}
}

// runDroidHookWithInput runs a Factory Droid hook with the given input.
func (r *FactoryDroidHookRunner) runDroidHookWithInput(hookName string, input interface{}) error {
	r.T.Helper()

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("failed to marshal hook input: %w", err)
	}

	return r.runDroidHookInRepoDir(hookName, inputJSON)
}

func (r *FactoryDroidHookRunner) runDroidHookInRepoDir(hookName string, inputJSON []byte) error {
	cmd := exec.CommandContext(context.Background(), getTestBinary(), "hooks", "factoryai-droid", hookName)
	cmd.Dir = r.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = os.Environ()

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hook %s failed: %w\nInput: %s\nOutput: %s",
			hookName, err, inputJSON, output)
	}

	r.T.Logf("Droid hook %s output: %s", hookName, output)
	return nil
}

// SimulateUserPromptSubmit simulates the UserPromptSubmit hook for Factory Droid.
func (r *FactoryDroidHookRunner) SimulateUserPromptSubmit(sessionID string) error {
	r.T.Helper()
	return r.SimulateUserPromptSubmitWithTranscript(sessionID, "")
}

// SimulateUserPromptSubmitWithTranscript simulates UserPromptSubmit with the
// transcript path Droid reports, so turn start records the transcript offset.
func (r *FactoryDroidHookRunner) SimulateUserPromptSubmitWithTranscript(sessionID, transcriptPath string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
		"prompt":          "test prompt",
	}

	return r.runDroidHookWithInput("user-prompt-submit", input)
}

// SimulateStop simulates the Stop hook for Factory Droid.
func (r *FactoryDroidHookRunner) SimulateStop(sessionID, transcriptPath string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	}

	return r.runDroidHookWithInput("stop", input)
}

func (r *FactoryDroidHookRunner) SimulateSessionEnd(sessionID, transcriptPath string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	}

	return r.runDroidHookWithInput("session-end", input)
}

// FactoryDroidSession represents a simulated Factory AI Droid session.
type FactoryDroidSession struct {
	ID             string
	TranscriptPath string
	env            *TestEnv
}

// NewFactoryDroidSession creates a new simulated Factory Droid session.
func (env *TestEnv) NewFactoryDroidSession() *FactoryDroidSession {
	env.T.Helper()

	env.SessionCounter++
	sessionID := fmt.Sprintf("droid-session-%d", env.SessionCounter)
	transcriptPath := filepath.Join(env.RepoDir, ".entire", "tmp", sessionID+".jsonl")

	return &FactoryDroidSession{
		ID:             sessionID,
		TranscriptPath: transcriptPath,
		env:            env,
	}
}

// CreateDroidTranscript creates a Droid-envelope JSONL transcript file.
// Droid wraps messages as {"type":"message","id":"...","message":{"role":"...","content":[...]}},
// unlike Claude Code which uses {"type":"assistant","uuid":"...","message":{"content":[...]}}.
func (s *FactoryDroidSession) CreateDroidTranscript(prompt string, changes []FileChange) {
	var lines []map[string]interface{}

	// User message with prompt
	lines = append(lines, map[string]interface{}{
		"type": entryTypeMessage,
		"id":   "m1",
		"message": map[string]interface{}{
			"role": roleUser,
			"content": []map[string]interface{}{
				{"type": blockTypeText, "text": prompt},
			},
		},
	})

	// Assistant message with tool uses
	assistantContent := []interface{}{
		map[string]interface{}{"type": blockTypeText, "text": "I'll help you with that."},
	}
	for i, change := range changes {
		assistantContent = append(assistantContent, map[string]interface{}{
			"type":  blockTypeToolUse,
			"id":    fmt.Sprintf("toolu_%d", i+1),
			"name":  "Write",
			"input": map[string]string{"file_path": change.Path, "content": change.Content},
		})
	}
	lines = append(lines, map[string]interface{}{
		"type": entryTypeMessage,
		"id":   "m2",
		"message": map[string]interface{}{
			"role":    roleAssistant,
			"content": assistantContent,
		},
	})

	// Tool results
	toolResultContent := make([]map[string]interface{}, 0, len(changes))
	for i := range changes {
		toolResultContent = append(toolResultContent, map[string]interface{}{
			"type":        blockTypeToolResult,
			"tool_use_id": fmt.Sprintf("toolu_%d", i+1),
			"content":     "Success",
		})
	}
	lines = append(lines, map[string]interface{}{
		"type": entryTypeMessage,
		"id":   "m3",
		"message": map[string]interface{}{
			"role":    roleUser,
			"content": toolResultContent,
		},
	})

	// Final assistant message
	lines = append(lines, map[string]interface{}{
		"type": entryTypeMessage,
		"id":   "m4",
		"message": map[string]interface{}{
			"role": roleAssistant,
			"content": []map[string]interface{}{
				{"type": blockTypeText, "text": "Done!"},
			},
		},
	})

	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(s.TranscriptPath), 0o755); err != nil {
		s.env.T.Fatalf("failed to create transcript dir: %v", err)
	}

	// Write as JSONL
	file, err := os.Create(s.TranscriptPath)
	if err != nil {
		s.env.T.Fatalf("failed to create transcript file: %v", err)
	}
	defer func() { _ = file.Close() }()

	encoder := json.NewEncoder(file)
	for _, line := range lines {
		if err := encoder.Encode(line); err != nil {
			s.env.T.Fatalf("failed to encode transcript line: %v", err)
		}
	}
}

// MarkAsWorkerSession prepends the session_start entry Droid writes at the head
// of a Worker transcript, naming the session and tool use that spawned it.
// Droid dispatches Workers as detached sessions, so this line is what ties the
// Worker's work back to its parent turn.
//
// Call after CreateDroidTranscript — it rewrites the file in place.
func (s *FactoryDroidSession) MarkAsWorkerSession(parentSessionID, toolUseID, sessionTitle string) {
	s.env.T.Helper()

	existing, err := os.ReadFile(s.TranscriptPath)
	if err != nil {
		s.env.T.Fatalf("failed to read transcript to mark as worker: %v", err)
	}

	sessionStart, err := json.Marshal(map[string]interface{}{
		"type":             "session_start",
		"id":               s.ID,
		"title":            "# Task Tool Invocation Subagent type: worker",
		"sessionTitle":     sessionTitle,
		"callingSessionId": parentSessionID,
		"callingToolUseId": toolUseID,
		"version":          2,
	})
	if err != nil {
		s.env.T.Fatalf("failed to encode session_start: %v", err)
	}

	updated := append(append(sessionStart, '\n'), existing...)
	if err := os.WriteFile(s.TranscriptPath, updated, 0o600); err != nil {
		s.env.T.Fatalf("failed to write worker transcript: %v", err)
	}
}

// SimulateFactoryDroidUserPromptSubmit is a convenience method on TestEnv.
func (env *TestEnv) SimulateFactoryDroidUserPromptSubmit(sessionID string) error {
	env.T.Helper()
	runner := NewFactoryDroidHookRunner(env.RepoDir, env.T)
	return runner.SimulateUserPromptSubmit(sessionID)
}

// SimulateFactoryDroidUserPromptSubmitWithTranscript is a convenience method on TestEnv.
func (env *TestEnv) SimulateFactoryDroidUserPromptSubmitWithTranscript(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := NewFactoryDroidHookRunner(env.RepoDir, env.T)
	return runner.SimulateUserPromptSubmitWithTranscript(sessionID, transcriptPath)
}

// SimulateFactoryDroidStop is a convenience method on TestEnv.
func (env *TestEnv) SimulateFactoryDroidStop(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := NewFactoryDroidHookRunner(env.RepoDir, env.T)
	return runner.SimulateStop(sessionID, transcriptPath)
}

// SimulateFactoryDroidSessionEnd is a convenience method on TestEnv.
func (env *TestEnv) SimulateFactoryDroidSessionEnd(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := NewFactoryDroidHookRunner(env.RepoDir, env.T)
	return runner.SimulateSessionEnd(sessionID, transcriptPath)
}

// --- OpenCode Hook Runner ---

// OpenCodeHookRunner executes OpenCode hooks in the test environment.
type OpenCodeHookRunner struct {
	RepoDir            string
	OpenCodeProjectDir string
	T                  interface {
		Helper()
		Fatalf(format string, args ...interface{})
		Logf(format string, args ...interface{})
	}
}

// NewOpenCodeHookRunner creates a new OpenCode hook runner for the given repo directory.
func NewOpenCodeHookRunner(repoDir, openCodeProjectDir string, t interface {
	Helper()
	Fatalf(format string, args ...interface{})
	Logf(format string, args ...interface{})
}) *OpenCodeHookRunner {
	return &OpenCodeHookRunner{
		RepoDir:            repoDir,
		OpenCodeProjectDir: openCodeProjectDir,
		T:                  t,
	}
}

func (r *OpenCodeHookRunner) runOpenCodeHookWithInput(hookName string, input interface{}) error {
	r.T.Helper()

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("failed to marshal hook input: %w", err)
	}

	return r.runOpenCodeHookInRepoDir(hookName, inputJSON)
}

func (r *OpenCodeHookRunner) runOpenCodeHookInRepoDir(hookName string, inputJSON []byte) error {
	// Command structure: entire hooks opencode <hook-name>
	cmd := exec.CommandContext(context.Background(), getTestBinary(), "hooks", "opencode", hookName)
	cmd.Dir = r.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_OPENCODE_PROJECT_DIR="+r.OpenCodeProjectDir,
		"ENTIRE_TEST_OPENCODE_MOCK_EXPORT=1", // Use pre-written mock transcript instead of calling opencode export
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hook %s failed: %w\nInput: %s\nOutput: %s",
			hookName, err, inputJSON, output)
	}

	r.T.Logf("OpenCode hook %s output: %s", hookName, output)
	return nil
}

// SimulateOpenCodeSessionStart simulates the session-start hook for OpenCode.
// Note: The plugin now sends only session_id, not transcript_path.
func (r *OpenCodeHookRunner) SimulateOpenCodeSessionStart(sessionID, _ string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id": sessionID,
	}

	return r.runOpenCodeHookWithInput("session-start", input)
}

// SimulateOpenCodeTurnStart simulates the turn-start hook for OpenCode.
// This is equivalent to Claude Code's UserPromptSubmit.
// Note: The plugin now sends only session_id and prompt, not transcript_path.
func (r *OpenCodeHookRunner) SimulateOpenCodeTurnStart(sessionID, _, prompt string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id": sessionID,
		"prompt":     prompt,
	}

	return r.runOpenCodeHookWithInput("turn-start", input)
}

// SimulateOpenCodeTurnEnd simulates the turn-end hook for OpenCode.
// This is equivalent to Claude Code's Stop hook.
// Note: The plugin now sends only session_id. The Go handler calls `opencode export`
// to get the transcript. For tests, we write a mock export JSON file first.
func (r *OpenCodeHookRunner) SimulateOpenCodeTurnEnd(sessionID, transcriptPath string) error {
	r.T.Helper()

	// For integration tests, write the mock transcript to the location where the
	// lifecycle handler expects it (.entire/tmp/<session_id>.json)
	if transcriptPath != "" {
		srcData, err := os.ReadFile(transcriptPath)
		if err != nil {
			r.T.Fatalf("SimulateOpenCodeTurnEnd: failed to read transcript from %q: %v", transcriptPath, err)
		}
		destDir := filepath.Join(r.RepoDir, ".entire", "tmp")
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			r.T.Fatalf("SimulateOpenCodeTurnEnd: failed to create directory %q: %v", destDir, err)
		}
		destPath := filepath.Join(destDir, sessionID+".json")
		if err := os.WriteFile(destPath, srcData, 0o644); err != nil {
			r.T.Fatalf("SimulateOpenCodeTurnEnd: failed to write transcript to %q: %v", destPath, err)
		}
	}

	input := map[string]string{
		"session_id": sessionID,
	}

	return r.runOpenCodeHookWithInput("turn-end", input)
}

// SimulateOpenCodeSessionEnd simulates the session-end hook for OpenCode.
// Note: The plugin now sends only session_id, not transcript_path.
func (r *OpenCodeHookRunner) SimulateOpenCodeSessionEnd(sessionID, _ string) error {
	r.T.Helper()

	input := map[string]string{
		"session_id": sessionID,
	}

	return r.runOpenCodeHookWithInput("session-end", input)
}

// SimulateOpenCodeSubagentStart simulates the subagent-start hook: the parent's
// task part bound callID to the child session. startedAtMs is the plugin's
// tool.execute.before clock for the call; 0 means the plugin did not see it.
func (r *OpenCodeHookRunner) SimulateOpenCodeSubagentStart(parentID, toolUseID, childID, subagentType, description string, startedAtMs int64) error {
	r.T.Helper()
	return r.runOpenCodeHookWithInput("subagent-start", map[string]any{
		"session_id":       parentID,
		"tool_use_id":      toolUseID,
		"subagent_id":      childID,
		"subagent_type":    subagentType,
		"task_description": description,
		"started_at":       startedAtMs,
	})
}

// SimulateOpenCodeSubagentStop simulates the subagent-stop hook. The Go handler
// exports the child with `opencode export`; under ENTIRE_TEST_OPENCODE_MOCK_EXPORT
// it reads .entire/tmp/<childID>.json instead, so callers copy the child's
// transcript there first with env.CopyTranscriptToEntireTmp (the same helper
// mid-turn tests use for the parent). Omitting that copy exercises the
// export-failure path.
func (r *OpenCodeHookRunner) SimulateOpenCodeSubagentStop(parentID, toolUseID, childID, subagentType, description string, startedAtMs int64) error {
	r.T.Helper()
	return r.runOpenCodeHookWithInput("subagent-stop", map[string]any{
		"session_id":       parentID,
		"tool_use_id":      toolUseID,
		"subagent_id":      childID,
		"subagent_type":    subagentType,
		"task_description": description,
		"started_at":       startedAtMs,
	})
}

// OpenCodeSession represents a simulated OpenCode session.
type OpenCodeSession struct {
	ID             string // Raw session ID (e.g., "opencode-session-1")
	TranscriptPath string
	env            *TestEnv
	msgCounter     int
	// messages accumulates all messages across turns, matching real `opencode export`
	// behavior where each export returns the full session history.
	messages []map[string]interface{}
	// TimeBase is the message clock in Unix ms (default 1708300000); message
	// n is created at TimeBase+n. Set it to now for a record whose freshness
	// is judged against the wall clock.
	TimeBase int64
}

// NewOpenCodeSession creates a new simulated OpenCode session.
func (env *TestEnv) NewOpenCodeSession() *OpenCodeSession {
	env.T.Helper()

	env.SessionCounter++
	sessionID := fmt.Sprintf("opencode-session-%d", env.SessionCounter)
	transcriptPath := filepath.Join(env.OpenCodeProjectDir, sessionID+".json")

	return &OpenCodeSession{
		ID:             sessionID,
		TranscriptPath: transcriptPath,
		env:            env,
	}
}

// CreateOpenCodeTranscript creates an OpenCode export JSON transcript file for the session.
// Each call appends new messages to the accumulated session history, matching real
// `opencode export` behavior where each export returns the full session history.
func (s *OpenCodeSession) CreateOpenCodeTranscript(prompt string, changes []FileChange) string {
	base := s.TimeBase
	if base == 0 {
		base = 1708300000
	}
	// User message
	s.msgCounter++
	s.messages = append(s.messages, map[string]interface{}{
		"info": map[string]interface{}{
			"id":   fmt.Sprintf("msg-%d", s.msgCounter),
			"role": roleUser,
			"time": map[string]interface{}{"created": base + int64(s.msgCounter)},
		},
		"parts": []map[string]interface{}{
			{"type": blockTypeText, "text": prompt},
		},
	})

	// Assistant message with tool calls for file changes
	s.msgCounter++
	var parts []map[string]interface{}
	parts = append(parts, map[string]interface{}{
		"type": blockTypeText,
		"text": "I'll help you with that.",
	})
	for i, change := range changes {
		parts = append(parts, map[string]interface{}{
			"type":   "tool",
			"tool":   "write",
			"callID": fmt.Sprintf("call-%d", i+1),
			"state": map[string]interface{}{
				"status": "completed",
				"input":  map[string]string{"filePath": change.Path},
				"output": "File written: " + change.Path,
			},
		})
	}
	parts = append(parts, map[string]interface{}{
		"type": blockTypeText,
		"text": "Done!",
	})

	s.messages = append(s.messages, map[string]interface{}{
		"info": map[string]interface{}{
			"id":   fmt.Sprintf("msg-%d", s.msgCounter),
			"role": roleAssistant,
			"time": map[string]interface{}{
				"created":   base + int64(s.msgCounter),
				"completed": base + int64(s.msgCounter) + 5,
			},
			"tokens": map[string]interface{}{
				"input":     150,
				"output":    80,
				"reasoning": 10,
				"cache":     map[string]int{"read": 5, "write": 15},
			},
			"cost": 0.003,
		},
		"parts": parts,
	})

	// Build export session format with accumulated messages
	exportSession := map[string]interface{}{
		"info": map[string]interface{}{
			"id": s.ID,
		},
		"messages": s.messages,
	}

	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(s.TranscriptPath), 0o755); err != nil {
		s.env.T.Fatalf("failed to create transcript dir: %v", err)
	}

	// Write export JSON transcript
	data, err := json.MarshalIndent(exportSession, "", "  ")
	if err != nil {
		s.env.T.Fatalf("failed to marshal transcript: %v", err)
	}
	if err := os.WriteFile(s.TranscriptPath, data, 0o644); err != nil {
		s.env.T.Fatalf("failed to write transcript: %v", err)
	}

	return s.TranscriptPath
}

// SimulateOpenCodeSessionStart is a convenience method on TestEnv.
func (env *TestEnv) SimulateOpenCodeSessionStart(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := NewOpenCodeHookRunner(env.RepoDir, env.OpenCodeProjectDir, env.T)
	return runner.SimulateOpenCodeSessionStart(sessionID, transcriptPath)
}

// SimulateOpenCodeTurnStart is a convenience method on TestEnv.
func (env *TestEnv) SimulateOpenCodeTurnStart(sessionID, transcriptPath, prompt string) error {
	env.T.Helper()
	runner := NewOpenCodeHookRunner(env.RepoDir, env.OpenCodeProjectDir, env.T)
	return runner.SimulateOpenCodeTurnStart(sessionID, transcriptPath, prompt)
}

// SimulateOpenCodeTurnEnd is a convenience method on TestEnv.
func (env *TestEnv) SimulateOpenCodeTurnEnd(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := NewOpenCodeHookRunner(env.RepoDir, env.OpenCodeProjectDir, env.T)
	return runner.SimulateOpenCodeTurnEnd(sessionID, transcriptPath)
}

// SimulateOpenCodeSessionEnd is a convenience method on TestEnv.
func (env *TestEnv) SimulateOpenCodeSessionEnd(sessionID, transcriptPath string) error {
	env.T.Helper()
	runner := NewOpenCodeHookRunner(env.RepoDir, env.OpenCodeProjectDir, env.T)
	return runner.SimulateOpenCodeSessionEnd(sessionID, transcriptPath)
}

// SimulateOpenCodeSubagentStart is a convenience method on TestEnv, for a
// call whose start the plugin did not report.
func (env *TestEnv) SimulateOpenCodeSubagentStart(parentID, toolUseID, childID, subagentType, description string) error {
	env.T.Helper()
	return env.SimulateOpenCodeSubagentStartAt(parentID, toolUseID, childID, subagentType, description, 0)
}

// SimulateOpenCodeSubagentStartAt is SimulateOpenCodeSubagentStart with the
// plugin's call start, in Unix ms.
func (env *TestEnv) SimulateOpenCodeSubagentStartAt(parentID, toolUseID, childID, subagentType, description string, startedAtMs int64) error {
	env.T.Helper()
	runner := NewOpenCodeHookRunner(env.RepoDir, env.OpenCodeProjectDir, env.T)
	return runner.SimulateOpenCodeSubagentStart(parentID, toolUseID, childID, subagentType, description, startedAtMs)
}

// SimulateOpenCodeSubagentStop is a convenience method on TestEnv, for a call
// whose start the plugin did not report.
func (env *TestEnv) SimulateOpenCodeSubagentStop(parentID, toolUseID, childID, subagentType, description string) error {
	env.T.Helper()
	return env.SimulateOpenCodeSubagentStopAt(parentID, toolUseID, childID, subagentType, description, 0)
}

// SimulateOpenCodeSubagentStopAt is SimulateOpenCodeSubagentStop with the
// plugin's call start, in Unix ms.
func (env *TestEnv) SimulateOpenCodeSubagentStopAt(parentID, toolUseID, childID, subagentType, description string, startedAtMs int64) error {
	env.T.Helper()
	runner := NewOpenCodeHookRunner(env.RepoDir, env.OpenCodeProjectDir, env.T)
	return runner.SimulateOpenCodeSubagentStop(parentID, toolUseID, childID, subagentType, description, startedAtMs)
}

// CopyTranscriptToEntireTmp copies an OpenCode transcript to .entire/tmp/<sessionID>.json.
// This simulates what `opencode export` does in production. Required for mid-turn commits
// where PrepareTranscript calls fetchAndCacheExport, which in mock mode expects the file
// to already exist at .entire/tmp/<sessionID>.json.
func (env *TestEnv) CopyTranscriptToEntireTmp(sessionID, transcriptPath string) {
	env.T.Helper()

	srcData, err := os.ReadFile(transcriptPath)
	if err != nil {
		env.T.Fatalf("CopyTranscriptToEntireTmp: failed to read transcript from %q: %v", transcriptPath, err)
	}
	destDir := filepath.Join(env.RepoDir, ".entire", "tmp")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		env.T.Fatalf("CopyTranscriptToEntireTmp: failed to create directory %q: %v", destDir, err)
	}
	destPath := filepath.Join(destDir, sessionID+".json")
	if err := os.WriteFile(destPath, srcData, 0o644); err != nil {
		env.T.Fatalf("CopyTranscriptToEntireTmp: failed to write transcript to %q: %v", destPath, err)
	}
}

// newHookRunner returns a HookRunner carrying this env's ExtraEnv.
func (env *TestEnv) newHookRunner() *HookRunner {
	r := NewHookRunner(env.RepoDir, env.ClaudeProjectDir, env.T)
	r.ExtraEnv = env.ExtraEnv
	return r
}
