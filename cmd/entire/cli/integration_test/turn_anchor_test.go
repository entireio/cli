//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/session"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

// runTurnStartHookOutput runs `entire hooks <agent> <hook>` and returns its
// stdout, which the agent reads as the hook's single response payload.
func runTurnStartHookOutput(t *testing.T, env *TestEnv, agentName, hookName string, input map[string]any, extraEnv ...string) []byte {
	t.Helper()
	inputJSON, err := json.Marshal(input)
	require.NoError(t, err)

	runner := NewHookRunner(env.RepoDir, env.ClaudeProjectDir, t)
	out := runner.runAgentHookWithOutput(agentName, hookName, inputJSON,
		append([]string{"ENTIRE_TEST_CODEX_SESSION_DIR=" + filepath.Join(env.RepoDir, ".entire", "tmp")}, extraEnv...)...)
	require.NoError(t, out.Err, "hook %s %s failed; stderr: %s", agentName, hookName, out.Stderr)
	return out.Stdout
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

// requireAnchorThenIntent checks a later prompt's text: its anchor, then the
// session intent request, which is on by default.
func requireAnchorThenIntent(t *testing.T, text, anchor string) {
	t.Helper()
	first, rest, ok := strings.Cut(text, "\n\n")
	require.True(t, ok, "later prompts carry the anchor and the intent request: %q", text)
	require.Equal(t, anchor, first)
	require.Contains(t, rest, transcriptlib.SessionIntentMarker)
	require.NotContains(t, rest, "entire agent-help", "the pointer text goes out once")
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
	requireAnchorThenIntent(t, second, secondAnchor)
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
	requireAnchorThenIntent(t, second, wantTurnAnchor(t, env, "codex", sessionID))
}

func TestTurnAnchor_Pi(t *testing.T) {
	t.Parallel()
	env := NewRepoWithCommit(t)
	const sessionID = "0198c2d4-5e6f-7a8b-9c0d-1e2f3a4b5c6d"
	input := map[string]any{"type": "before_agent_start", "cwd": env.RepoDir, "session_id": sessionID, "prompt": "hello"}

	first := piInjectedContextFrom(t, runTurnStartHookOutput(t, env, "pi", "before_agent_start", input))
	requireAnchorThenPointer(t, first, wantTurnAnchor(t, env, "pi", sessionID))

	second := piInjectedContextFrom(t, runTurnStartHookOutput(t, env, "pi", "before_agent_start", input))
	requireAnchorThenIntent(t, second, wantTurnAnchor(t, env, "pi", sessionID))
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

// insertAfterFirstLine puts line after the first line of the transcript at
// path: where Claude Code stores a hook's context, right after the prompt.
func insertAfterFirstLine(t *testing.T, path, line string) {
	t.Helper()
	content := readTranscriptFile(t, path)
	first, rest, ok := strings.Cut(content, "\n")
	require.True(t, ok, "transcript has no complete line")
	require.NoError(t, os.WriteFile(path, []byte(first+"\n"+line+"\n"+rest), 0o644))
}

// TestTurnAnchor_ClaudeCheckpointCarriesAnchorLine follows the anchor from the
// hook that injects it to the committed checkpoint: the stored transcript
// keeps the anchor (and only the anchor) of the context Claude Code recorded,
// and the converted transcript has an anchor line naming the session and the
// checkpoint's turn.
func TestTurnAnchor_ClaudeCheckpointCarriesAnchorLine(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	session := env.NewSession()

	// No transcript path, as SimulateUserPromptSubmit sends: one outside
	// Claude Code's project directory reads as a hook forwarded by another agent.
	input := map[string]any{"session_id": session.ID, "transcript_path": "", "prompt": "add feature.txt"}
	injected := additionalContextFrom(t, runTurnStartHookOutput(t, env, agentClaudeCode, "user-prompt-submit", input))
	requireAnchorThenPointer(t, injected, wantTurnAnchor(t, env, agentClaudeCode, session.ID))
	state, err := env.GetSessionState(session.ID)
	require.NoError(t, err)
	turnID := state.TurnID

	env.WriteFile("feature.txt", "hi\n")
	session.CreateTranscript("add feature.txt", []FileChange{{Path: "feature.txt", Content: "hi\n"}})
	// Claude Code records the hook's context, here with private text from
	// another hook after it, as an attachment after the prompt.
	content, err := json.Marshal([]string{injected, claudeMemoryNote})
	require.NoError(t, err)
	insertAfterFirstLine(t, session.TranscriptPath, `{"type":"attachment","uuid":"hook-ctx-1","timestamp":"2026-11-29T10:00:00Z","attachment":{"type":"hook_additional_context","content":`+string(content)+`,"hookName":"UserPromptSubmit","hookEvent":"UserPromptSubmit"}}`)

	require.NoError(t, env.SimulateStop(session.ID, session.TranscriptPath))
	env.GitCommitWithHooks("add feature.txt", "feature.txt")
	checkpointID := env.GetLatestCheckpointIDFromHistory()
	require.NotEmpty(t, checkpointID, "commit produced no checkpoint")

	stored, found := checkpointBlob(env, checkpointID, "0/"+paths.TranscriptFileName)
	require.True(t, found, "checkpoint has no stored transcript")
	require.NotContains(t, stored, claudeMemoryNote)
	require.NotContains(t, stored, "entire agent-help", "the pointer text after the anchor is blanked")
	require.Contains(t, stored, turnID)

	compact, found := checkpointBlob(env, checkpointID, "0/"+paths.CompactTranscriptFileName)
	require.True(t, found, "checkpoint has no converted transcript")
	lines, err := transcriptlib.Decode([]byte(compact))
	require.NoError(t, err)
	var anchors []transcriptlib.TurnAnchor
	for i, line := range lines {
		if a, ok := line.Anchor(); ok {
			anchors = append(anchors, a)
			require.Positive(t, i, "the anchor line follows the turn's user line")
			require.Equal(t, transcriptlib.TypeUser, lines[i-1].Type)
		}
	}
	require.Equal(t, []transcriptlib.TurnAnchor{{Session: agentClaudeCode + ":" + session.ID, Turn: turnID}}, anchors)

	metadata, found := checkpointBlob(env, checkpointID, "0/"+paths.MetadataFileName)
	require.True(t, found, "checkpoint has no session metadata")
	var meta struct {
		TurnID string `json:"turn_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(metadata), &meta))
	require.Equal(t, turnID, meta.TurnID, "the anchor's turn is the checkpoint's turn_id")
}
