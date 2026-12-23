//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// gitPushAsTerminal pushes HEAD through the real pre-push hook with
// ENTIRE_TEST_TTY set to tty ("1" is a person at a terminal). Under the test
// override the question is logged but not read, and counts as "not now".
func gitPushAsTerminal(t *testing.T, env *TestEnv, tty string) string {
	t.Helper()
	env.InstallRealPrePushHook()
	cmd := execx.NonInteractive(t.Context(), "git", "push", "origin", "HEAD")
	cmd.Dir = env.RepoDir
	cmd.Env = append(env.cliEnv(), "ENTIRE_TEST_TTY="+tty)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "the code push must succeed: %s", output)
	return string(output)
}

// checkpointPushQuestionsAsked counts the hook's log lines for the question.
func checkpointPushQuestionsAsked(t *testing.T, env *TestEnv) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(env.RepoDir, ".entire", "logs", "entire.log"))
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return strings.Count(string(data), strategy.CheckpointPushQuestionLogMsg)
}

func TestCheckpointPushQuestion_AskedOnTerminalPushWithCheckpointsWaiting(t *testing.T) {
	t.Parallel()
	env := newOutgoingEnv(t)
	bareDir := env.SetupBareRemote()
	work := createCheckpointedCommit(t, env, "Some work", "work.go", "package work", "Some work")

	gitPushAsTerminal(t, env, "1")

	require.Equal(t, 1, checkpointPushQuestionsAsked(t, env))
	// "Not now" saves nothing and behaves as today.
	require.NoFileExists(t, gitCommonDirFile(t, env, settings.CheckpointPushPolicyFile))
	require.NoFileExists(t, gitCommonDirFile(t, env, settings.ClonePreferencesFile))
	require.Equal(t, []string{work}, remoteCheckpointIDs(t, bareDir))
}

func TestCheckpointPushQuestion_NotAsked(t *testing.T) {
	t.Parallel()
	inFuture := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name string
		tty  string
		// policy is the stored checkpoint push policy, if any.
		policy string
		// prefs is the clone preferences file content, if any.
		prefs string
		// noCheckpoint pushes a plain commit, leaving nothing waiting.
		noCheckpoint bool
	}{
		{name: "no terminal", tty: "0"},
		{name: "automatic chosen", tty: "1", policy: "automatic"},
		{name: "manual chosen", tty: "1", policy: "manual"},
		{name: "unreadable policy", tty: "1", policy: "stricter"},
		{name: "backing off", tty: "1", prefs: `{"checkpoint_push_question_backoff_until":"` + inFuture + `"}`},
		{name: "nothing waiting", tty: "1", noCheckpoint: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newOutgoingEnv(t)
			env.SetupBareRemote()
			if tc.policy != "" {
				setCheckpointPushPolicy(t, env, tc.policy)
			}
			if tc.prefs != "" {
				writeGitCommonDirFile(t, env, settings.ClonePreferencesFile, tc.prefs)
			}
			if tc.noCheckpoint {
				env.WriteFile("plain.go", "package plain")
				env.GitAdd("plain.go")
				env.GitCommit("Plain commit")
			} else {
				createCheckpointedCommit(t, env, "Some work", "work.go", "package work", "Some work")
			}

			gitPushAsTerminal(t, env, tc.tty)

			require.Zero(t, checkpointPushQuestionsAsked(t, env))
		})
	}
}

func TestCheckpointPushQuestion_BackoffOverAsksAgain(t *testing.T) {
	t.Parallel()
	env := newOutgoingEnv(t)
	env.SetupBareRemote()
	inPast := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	writeGitCommonDirFile(t, env, settings.ClonePreferencesFile, `{"checkpoint_push_question_backoff_until":"`+inPast+`"}`)
	createCheckpointedCommit(t, env, "Some work", "work.go", "package work", "Some work")

	gitPushAsTerminal(t, env, "1")

	require.Equal(t, 1, checkpointPushQuestionsAsked(t, env))
}

// Settings that still enable the removed OpenAI Privacy Filter asked for
// checkpoints to be scrubbed as they are pushed. The code push goes through,
// the checkpoints stay local, and the push says which setting to change.
func TestGitPush_RemovedPrivacyFilterHoldsCheckpoints(t *testing.T) {
	t.Parallel()
	env := newOutgoingEnv(t)
	bareDir := env.SetupBareRemote()
	local, err := jsonutil.MarshalIndentWithNewline(map[string]any{
		"redaction": map[string]any{
			"openai_privacy_filter": map[string]any{"enabled": true},
		},
	}, "", "  ")
	require.NoError(t, err)
	localPath := filepath.Join(env.RepoDir, ".entire", "settings.local.json")
	require.NoError(t, os.WriteFile(localPath, local, 0o644))

	work := createCheckpointedCommit(t, env, "First", "first.go", "package first", "First")
	output := gitPushAsTerminal(t, env, "0")
	require.Contains(t, output, settings.RemovedPrivacyFilterSetting)
	require.Empty(t, remoteCheckpointIDs(t, bareDir), "no checkpoint may be pushed while the setting is on")

	// With the setting gone, the held checkpoint goes out with the next push.
	require.NoError(t, os.Remove(localPath))
	env.WriteFile("second.go", "package second")
	env.GitAdd("second.go")
	env.GitCommit("Plain commit")
	gitPushAsTerminal(t, env, "0")
	require.Equal(t, []string{work}, remoteCheckpointIDs(t, bareDir))
}

// A local override can release the hold, but only the developer's own: a
// settings.local.json that is tracked in git arrives with the repository, so
// the whole layer is ignored and the checkpoints stay held. This also runs the
// real binary through a hook while the settings loader records that rejection.
func TestGitPush_TrackedLocalSettingsCannotReleaseHeldCheckpoints(t *testing.T) {
	t.Parallel()
	env := newOutgoingEnv(t)
	bareDir := env.SetupBareRemote()
	env.PatchSettings(map[string]any{"redaction": map[string]any{
		"openai_privacy_filter": map[string]any{"enabled": true},
	}})
	env.WriteFile(".entire/settings.local.json", `{"redaction":{"openai_privacy_filter":{"enabled":false}}}`)
	// Force-add past .entire/.gitignore, as a pull request carrying it would.
	testutil.GitAddForce(t, env.RepoDir, ".entire/settings.json", ".entire/settings.local.json")
	env.GitCommit("Add settings")

	createCheckpointedCommit(t, env, "First", "first.go", "package first", "First")
	output := gitPushAsTerminal(t, env, "0")
	require.Contains(t, output, settings.RemovedPrivacyFilterSetting)
	require.Empty(t, remoteCheckpointIDs(t, bareDir), "a tracked local file must not release the hold")
}

// A push of the user's own that carries checkpoint refs is refused while the
// setting is on, rather than sending what Entire itself holds back.
func TestGitPush_RemovedPrivacyFilterRefusesMirrorPush(t *testing.T) {
	t.Parallel()
	env := newOutgoingEnv(t)
	bareDir := env.SetupBareRemote()
	env.WriteFile(".entire/settings.local.json", removedPrivacyFilterSettings)
	createCheckpointedCommit(t, env, "First", "first.go", "package first", "First")

	output, err := gitPushArgs(t, env, "--mirror", "origin")

	require.Error(t, err, "a mirror push must not send held checkpoints: %s", output)
	require.Contains(t, output, settings.RemovedPrivacyFilterSetting)
	require.Empty(t, remoteCheckpointIDs(t, bareDir))
}
