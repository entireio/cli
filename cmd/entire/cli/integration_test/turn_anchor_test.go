//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// runTurnStartHookOutput runs `entire hooks <agent> <hook>` and returns its
// stdout, which the agent reads as the hook's single response payload.
func runTurnStartHookOutput(t *testing.T, env *TestEnv, agentName, hookName string, input map[string]any, extraEnv ...string) []byte {
	t.Helper()
	inputJSON, err := json.Marshal(input)
	require.NoError(t, err)

	cmd := exec.CommandContext(context.Background(), getTestBinary(), "hooks", agentName, hookName)
	cmd.Dir = env.RepoDir
	cmd.Stdin = bytes.NewReader(inputJSON)
	cmd.Env = append(testutil.GitIsolatedEnv(),
		"ENTIRE_TEST_CLAUDE_PROJECT_DIR="+env.ClaudeProjectDir,
		"ENTIRE_TEST_CODEX_SESSION_DIR="+filepath.Join(env.RepoDir, ".entire", "tmp"),
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "hook %s %s failed; stderr: %s", agentName, hookName, stderr.String())
	return stdout.Bytes()
}

// decodeSinglePayload decodes stdout as exactly one JSON object: the agent
// reads one payload, so a second object would be ignored or break parsing.
func decodeSinglePayload(t *testing.T, stdout []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(stdout))
	require.NoError(t, dec.Decode(v), "stdout: %s", stdout)
	var extra json.RawMessage
	require.ErrorIs(t, dec.Decode(&extra), io.EOF, "hook stdout must hold exactly one JSON payload: %s", stdout)
}

func additionalContextFrom(t *testing.T, stdout []byte) string {
	t.Helper()
	var payload struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	decodeSinglePayload(t, stdout, &payload)
	require.Equal(t, "UserPromptSubmit", payload.HookSpecificOutput.HookEventName)
	return payload.HookSpecificOutput.AdditionalContext
}

func piInjectedContextFrom(t *testing.T, stdout []byte) string {
	t.Helper()
	var payload struct {
		InjectContext string `json:"inject_context"`
	}
	decodeSinglePayload(t, stdout, &payload)
	return payload.InjectContext
}

func wantTurnAnchor(t *testing.T, env *TestEnv, agentName, sessionID string) string {
	t.Helper()
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.NotEmpty(t, state.TurnID)
	return `<entire-anchor v="1" session="` + agentName + ":" + sessionID + `" turn="` + state.TurnID + `"/>`
}

// requireAnchorThenPointer checks the first turn's text: the anchor on its own
// first line, then Entire's one-time pointer text.
func requireAnchorThenPointer(t *testing.T, text, anchor string) {
	t.Helper()
	first, rest, ok := strings.Cut(text, "\n\n")
	require.True(t, ok, "first turn combines anchor and pointer text: %q", text)
	require.Equal(t, anchor, first)
	require.Contains(t, rest, "entire agent-help")
}

func TestTurnAnchor_ClaudeCodeEveryPrompt(t *testing.T) {
	t.Parallel()
	env := NewRepoWithCommit(t)
	const sessionID = "6f1d0c2e-9b7a-4c1e-8d2f-0a1b2c3d4e5f"
	input := map[string]any{"session_id": sessionID, "transcript_path": "", "prompt": "hello"}

	first := additionalContextFrom(t, runTurnStartHookOutput(t, env, agentClaudeCode, "user-prompt-submit", input))
	firstAnchor := wantTurnAnchor(t, env, agentClaudeCode, sessionID)
	requireAnchorThenPointer(t, first, firstAnchor)

	second := additionalContextFrom(t, runTurnStartHookOutput(t, env, agentClaudeCode, "user-prompt-submit", input))
	secondAnchor := wantTurnAnchor(t, env, agentClaudeCode, sessionID)
	require.NotEqual(t, firstAnchor, secondAnchor, "each prompt carries its own turn ID")
	require.Equal(t, secondAnchor, second, "later prompts carry the anchor alone")
}

func TestTurnAnchor_Codex(t *testing.T) {
	t.Parallel()
	env := NewRepoWithCommit(t)
	const sessionID = "019a7c1e-2b3d-7f40-9e8a-1c2d3e4f5a6b"
	input := map[string]any{
		"session_id":      sessionID,
		"turn_id":         "codex-turn-1",
		"transcript_path": nil,
		"cwd":             env.RepoDir,
		"hook_event_name": "UserPromptSubmit",
		"model":           "gpt-5",
		"prompt":          "hello",
	}

	first := additionalContextFrom(t, runTurnStartHookOutput(t, env, "codex", "user-prompt-submit", input))
	requireAnchorThenPointer(t, first, wantTurnAnchor(t, env, "codex", sessionID))

	input["turn_id"] = "codex-turn-2"
	second := additionalContextFrom(t, runTurnStartHookOutput(t, env, "codex", "user-prompt-submit", input))
	require.Equal(t, wantTurnAnchor(t, env, "codex", sessionID), second)
}

func TestTurnAnchor_Pi(t *testing.T) {
	t.Parallel()
	env := NewRepoWithCommit(t)
	const sessionID = "0198c2d4-5e6f-7a8b-9c0d-1e2f3a4b5c6d"
	input := map[string]any{"type": "before_agent_start", "cwd": env.RepoDir, "session_id": sessionID, "prompt": "hello"}

	first := piInjectedContextFrom(t, runTurnStartHookOutput(t, env, "pi", "before_agent_start", input))
	requireAnchorThenPointer(t, first, wantTurnAnchor(t, env, "pi", sessionID))

	second := piInjectedContextFrom(t, runTurnStartHookOutput(t, env, "pi", "before_agent_start", input))
	require.Equal(t, wantTurnAnchor(t, env, "pi", sessionID), second)
}

// A review session skips Entire's pointer text but still gets the anchor on
// its first prompt.
func TestTurnAnchor_ReviewSession(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	enableReviewAgent(t, env, agentClaudeCode)
	const sessionID = "a7c3e9f1-0b2d-4e6f-8a1c-3e5f7a9b1d2f"
	skillsJSON, err := review.EncodeSkills([]string{reviewSkillPR})
	require.NoError(t, err)
	reviewPrompt := composeReviewPromptForTest([]string{reviewSkillPR})
	reviewEnv := []string{
		review.EnvSession + "=1",
		review.EnvAgent + "=claude-code",
		review.EnvSkills + "=" + skillsJSON,
		review.EnvPrompt + "=" + reviewPrompt,
		review.EnvStartingSHA + "=" + env.GetHeadHash(),
	}
	input := map[string]any{"session_id": sessionID, "transcript_path": "", "prompt": reviewPrompt}

	text := additionalContextFrom(t, runTurnStartHookOutput(t, env, agentClaudeCode, "user-prompt-submit", input, reviewEnv...))

	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.Equal(t, session.KindAgentReview, state.Kind)
	require.Equal(t, wantTurnAnchor(t, env, agentClaudeCode, sessionID), text,
		"review sessions get the anchor but not the pointer text")
}
