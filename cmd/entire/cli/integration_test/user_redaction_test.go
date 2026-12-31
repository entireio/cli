//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// A pattern only the developer's user settings file names (user_redaction),
// with nothing in the repository's settings.
const (
	userOnlyRedactionFile  = `{"user_redaction":{"all":{"custom_redactions":{"MINE":"MINETOK-[0-9]{6}"}}}}`
	userOnlyRedactionMatch = "MINETOK-482913"
)

// The user's rule reaches every stored and exported copy of a checkpoint
// transcript: full.jsonl on the metadata branch, and explain's transcript
// stream.
func TestUserRedaction_CheckpointAndExplain(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	extra, _ := userTierEnv(t, userOnlyRedactionFile)
	env.ExtraEnv = append(env.ExtraEnv, extra...)
	session := env.NewSession()

	prompt := "look up " + userOnlyRedactionMatch
	lines := []string{
		`{"uuid":"u1","type":"user","message":{"role":"user","content":"` + prompt + `"},"timestamp":"2026-01-01T00:00:00Z"}`,
		`{"uuid":"a1","type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Write","input":{"file_path":"feature.go","content":"package main // ` + userOnlyRedactionMatch + `\n"}}]},"timestamp":"2026-01-01T00:00:01Z"}`,
		`{"uuid":"u2","type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"Success"}]},"timestamp":"2026-01-01T00:00:02Z"}`,
	}
	require.NoError(t, os.WriteFile(session.TranscriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644))

	require.NoError(t, env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(session.ID, prompt, session.TranscriptPath))
	env.WriteFile("feature.go", "package main\n")
	env.GitCommitWithHooks("add feature", "feature.go")

	cpID := env.GetLatestCheckpointIDFromHistory()
	require.NotEmpty(t, cpID, "no checkpoint id found in history")

	stored, found := checkpointBlob(env, cpID, "0/"+paths.TranscriptFileName)
	require.True(t, found, "checkpoint has no full.jsonl")
	require.Contains(t, stored, "look up", "the transcript was stored")
	require.NotContains(t, stored, userOnlyRedactionMatch, "full.jsonl must be redacted with the user's rule")

	exported := env.RunCLI("checkpoint", "explain", "--checkpoint", cpID, "--transcript")
	require.Contains(t, exported, "look up")
	require.NotContains(t, exported, userOnlyRedactionMatch, "explain --transcript must not carry the user's match")

	status := env.RunCLI("status")
	require.Contains(t, status, "user:all: 1 custom pattern(s)", "status must show the user rule set and its source")

	var js struct {
		Redaction struct {
			RuleSets []struct {
				Source string `json:"source"`
				Rules  string `json:"rules"`
			} `json:"rule_sets"`
		} `json:"redaction"`
	}
	require.NoError(t, json.Unmarshal([]byte(env.RunCLI("status", "--json")), &js))
	require.Len(t, js.Redaction.RuleSets, 2, "status --json must list the repo and user rule sets")
	require.Equal(t, "repo", js.Redaction.RuleSets[0].Source)
	require.Equal(t, "user:all", js.Redaction.RuleSets[1].Source)
	require.Equal(t, "1 custom pattern(s)", js.Redaction.RuleSets[1].Rules)
}

// An entry with one invalid pattern still applies its valid one to the
// checkpoint transcript, and status reports the invalid one.
func TestUserRedaction_InvalidPatternKeepsRestOfEntry(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	extra, _ := userTierEnv(t, `{"user_redaction":{"all":{"custom_redactions":{"BAD":"a*","MINE":"MINETOK-[0-9]{6}"}}}}`)
	env.ExtraEnv = append(env.ExtraEnv, extra...)
	session := env.NewSession()

	prompt := "look up " + userOnlyRedactionMatch
	lines := []string{
		`{"uuid":"u1","type":"user","message":{"role":"user","content":"` + prompt + `"},"timestamp":"2026-01-01T00:00:00Z"}`,
		`{"uuid":"a1","type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Write","input":{"file_path":"feature.go","content":"package main\n"}}]},"timestamp":"2026-01-01T00:00:01Z"}`,
		`{"uuid":"u2","type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"Success"}]},"timestamp":"2026-01-01T00:00:02Z"}`,
	}
	require.NoError(t, os.WriteFile(session.TranscriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644))

	require.NoError(t, env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(session.ID, prompt, session.TranscriptPath))
	env.WriteFile("feature.go", "package main\n")
	env.GitCommitWithHooks("add feature", "feature.go")

	cpID := env.GetLatestCheckpointIDFromHistory()
	require.NotEmpty(t, cpID, "no checkpoint id found in history")
	stored, found := checkpointBlob(env, cpID, "0/"+paths.TranscriptFileName)
	require.True(t, found, "checkpoint has no full.jsonl")
	require.Contains(t, stored, "look up", "the transcript was stored")
	require.NotContains(t, stored, userOnlyRedactionMatch, "the entry's valid pattern must still redact full.jsonl")

	status := env.RunCLI("status")
	require.Contains(t, status, "user:all: 1 custom pattern(s)")
	require.Contains(t, status, `ignoring user redaction: user_redaction.all: custom_redactions["BAD"]`)
}

// A user_redaction entry that cannot be applied makes doctor bundle refuse
// to write a redacted bundle: the main promise of the fail-closed path.
func TestUserRedaction_BadEntryRefusesDoctorBundle(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	extra, _ := userTierEnv(t, `{"user_redaction":{"all":{"custom_redaction":{"MINE":"MINETOK-[0-9]{6}"}}}}`)
	env.ExtraEnv = append(env.ExtraEnv, extra...)

	outZip := filepath.Join(t.TempDir(), "bundle.zip")
	out, err := env.RunCLIWithError("doctor", "bundle", "--out", outZip)
	require.Error(t, err, "doctor bundle must refuse while a user rule is not applied")
	require.Contains(t, out, "refusing to write a bundle without your custom redaction rules")
	require.Contains(t, out, "user_redaction")
	_, statErr := os.Stat(outZip)
	require.ErrorIs(t, statErr, os.ErrNotExist, "no bundle may be written")
}

// The session intent is redacted with the user's rule before it is recorded.
func TestUserRedaction_SessionIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	// The auth harness gives this env its own user config directory.
	configDir := filepath.Join(env.RepoDir, ".entire-test-config")
	require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(userOnlyRedactionFile), 0o600))
	sessionID := startClaudeSession(t, env)

	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("rotate key "+userOnlyRedactionMatch))

	si := sessionIntentState(t, env, sessionID)
	require.NotNil(t, si, "the hook recorded no intent")
	require.Contains(t, si.Text, "rotate key")
	require.NotContains(t, si.Text, userOnlyRedactionMatch)
}
