package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/copilotcli"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/stretchr/testify/require"
)

// recordingFix returns a fix that appends its title to applied when it runs
// and fails with err.
func recordingFix(title string, applied *[]string, err error) doctorFix {
	return doctorFix{title: title, apply: func() error {
		*applied = append(*applied, title)
		return err
	}}
}

// With --force a repair is made where the check offers it, and its error is
// the check's.
func TestDoctorFixes_ForceAppliesOnOffer(t *testing.T) {
	t.Parallel()
	var applied []string
	var out bytes.Buffer
	fixes := newDoctorFixes(true)

	require.NoError(t, fixes.offer(&out, recordingFix("one", &applied, nil)))
	require.ErrorContains(t, fixes.offer(&out, recordingFix("two", &applied, errors.New("boom"))), "boom")

	require.Equal(t, []string{"one", "two"}, applied)
	require.Empty(t, fixes.pending)
	require.Empty(t, out.String())
}

// Without a terminal nothing is applied or queued: the check says how to
// apply the repair, with its own wording where it has one.
func TestDoctorFixes_HeadlessOnlyNamesTheCommand(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "0")
	var applied []string
	var out bytes.Buffer
	fixes := newDoctorFixes(false)

	require.NoError(t, fixes.offer(&out, recordingFix("one", &applied, nil)))
	custom := recordingFix("two", &applied, nil)
	custom.headless = []string{"  Run `entire agent add x` to update it."}
	require.NoError(t, fixes.offer(&out, custom))

	require.Empty(t, applied)
	require.Empty(t, fixes.pending)
	require.Equal(t, doctorForceHint+"\n  Run `entire agent add x` to update it.\n", out.String())

	cmd, stdout := newTestCmd(t)
	require.NoError(t, fixes.resolve(cmd, nil))
	require.Empty(t, stdout.String(), "nothing queued, nothing asked")
}

// At a terminal the repairs are queued, asked about once, and the chosen ones
// applied in the order they were found. One failing does not stop the next,
// and becomes doctor's error.
func TestDoctorFixes_ResolveAppliesChosenAndKeepsGoingAfterAFailure(t *testing.T) {
	var applied []string
	asked := answerDoctorFixes(t, func([]string) ([]int, error) { return []int{0, 2, 3}, nil })
	cmd, stdout := newTestCmd(t)
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	fixes := newDoctorFixes(false)

	for _, fix := range []doctorFix{
		recordingFix("one", &applied, nil),
		recordingFix("two", &applied, nil),
		recordingFix("three", &applied, errors.New("boom")),
		recordingFix("four", &applied, nil),
	} {
		require.NoError(t, fixes.offer(cmd.OutOrStdout(), fix))
	}
	require.Empty(t, applied, "offering applies nothing")

	err := fixes.resolve(cmd, nil)

	require.ErrorContains(t, err, "three failed: boom")
	require.Equal(t, [][]string{{"one", "two", "three", "four"}}, *asked)
	require.Equal(t, []string{"one", "three", "four"}, applied)
	require.Contains(t, stderr.String(), "three failed: boom")
	require.Contains(t, stdout.String(), "Left 1 fix unapplied.")

	// Resolved once: a second resolve has nothing left to ask about.
	require.NoError(t, fixes.resolve(cmd, nil))
	require.Len(t, *asked, 1)
}

// Choosing nothing applies nothing and keeps the error the checks already had.
func TestDoctorFixes_ResolveNoneChosenKeepsPreviousError(t *testing.T) {
	var applied []string
	answerDoctorFixes(t, chooseNoFixes)
	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	require.NoError(t, fixes.offer(cmd.OutOrStdout(), recordingFix("one", &applied, nil)))

	prev := errors.New("earlier check failed")
	require.Equal(t, prev, fixes.resolve(cmd, prev))

	require.Empty(t, applied)
	require.Contains(t, stdout.String(), "No fixes applied.")
}

// A picker that fails (a real form failure, not Ctrl-C) applies nothing and is
// doctor's error.
func TestDoctorFixes_ResolveSelectionErrorAppliesNothing(t *testing.T) {
	var applied []string
	answerDoctorFixes(t, func([]string) ([]int, error) { return nil, errors.New("terminal went away") })
	cmd, _ := newTestCmd(t)
	fixes := newDoctorFixes(false)
	require.NoError(t, fixes.offer(cmd.OutOrStdout(), recordingFix("one", &applied, nil)))

	require.ErrorContains(t, fixes.resolve(cmd, nil), "terminal went away")
	require.Empty(t, applied)
}

// The real picker never opens a form when there is nobody to ask.
func TestPromptDoctorFixes_NoTerminalSelectsNothing(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "0")
	var applied []string
	var out bytes.Buffer
	for _, fixes := range [][]doctorFix{
		{recordingFix("one", &applied, nil)},
		{recordingFix("one", &applied, nil), recordingFix("two", &applied, nil)},
	} {
		chosen, err := promptDoctorFixes(context.Background(), &out, fixes)
		require.NoError(t, err)
		require.Empty(t, chosen)
	}
}

// writeCopilotHooksMissingSubagentStart installs today's Copilot CLI hooks and
// drops the subagentStart one, as a config written before that hook existed.
func writeCopilotHooksMissingSubagentStart(t *testing.T, dir string) string {
	t.Helper()
	_, err := (&copilotcli.CopilotCLIAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
	hooksPath := filepath.Join(dir, ".github", "hooks", copilotcli.HooksFileName)
	data, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	var file map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &file))
	var hooks map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(file["hooks"], &hooks))
	require.Contains(t, hooks, "subagentStart")
	delete(hooks, "subagentStart")
	file["hooks"], err = json.Marshal(hooks)
	require.NoError(t, err)
	stale, err := json.Marshal(file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(hooksPath, stale, 0o600))
	require.Equal(t, agent.HooksOutdated, (&copilotcli.CopilotCLIAgent{}).CheckHookConfig(context.Background()))
	return hooksPath
}

// Out-of-date hooks are a fix doctor makes, not a command it names: at a
// terminal it is offered and, once chosen, the hooks are current.
func TestCheckHookDrift_OffersToUpdateOutdatedHooks(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	hooksPath := writeCopilotHooksMissingSubagentStart(t, dir)
	before, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	asked := answerDoctorFixes(t, chooseAllFixes)

	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	require.NoError(t, checkHookDrift(cmd, nil, fixes))

	out := stdout.String()
	require.Contains(t, out, "Copilot CLI hooks: OUT OF DATE")
	require.Contains(t, out, "Doctor offers this fix below.")
	require.NotContains(t, out, "entire agent add")
	offered, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(offered), "offering a fix changes nothing")

	require.NoError(t, fixes.resolve(cmd, nil))

	require.Equal(t, [][]string{{"Update Entire's Copilot CLI hooks"}}, *asked)
	require.Contains(t, stdout.String(), "✓ Fixed: hooks updated")
	require.Equal(t, agent.HooksCurrent, (&copilotcli.CopilotCLIAgent{}).CheckHookConfig(context.Background()))
}

// --force updates them without asking.
func TestCheckHookDrift_ForceUpdatesOutdatedHooks(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	writeCopilotHooksMissingSubagentStart(t, dir)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(true)))

	require.Contains(t, stdout.String(), "✓ Fixed: hooks updated")
	require.Equal(t, agent.HooksCurrent, (&copilotcli.CopilotCLIAgent{}).CheckHookConfig(context.Background()))
}

// Without a terminal nothing changes and doctor names the command that
// updates this one agent, since --force applies every other fix too.
func TestCheckHookDrift_HeadlessNamesAgentAdd(t *testing.T) {
	t.Setenv(interactive.EnvTestTTY, "0")
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	hooksPath := writeCopilotHooksMissingSubagentStart(t, dir)
	before, err := os.ReadFile(hooksPath)
	require.NoError(t, err)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(false)))

	require.Contains(t, stdout.String(), "Run `entire agent add copilot-cli` to update it.")
	after, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// Codex reports through its own check, and its out-of-date hooks are offered
// the same way: once chosen, the file Codex discovers declares every hook this
// CLI installs.
func TestCheckCodexHookTrust_OffersToUpdateOutdatedHooks(t *testing.T) {
	writeStaleCodexHooks(t)
	asked := answerDoctorFixes(t, chooseAllFixes)

	cmd, stdout := newTestCmd(t)
	fixes := newDoctorFixes(false)
	require.NoError(t, checkCodexHookTrust(cmd, fixes))

	out := stdout.String()
	require.Contains(t, out, "Codex hooks: OUT OF DATE")
	require.Contains(t, out, "Doctor offers this fix below.")
	require.NotContains(t, out, "entire agent add")

	require.NoError(t, fixes.resolve(cmd, nil))

	require.Equal(t, [][]string{{"Update Entire's Codex hooks"}}, *asked)
	require.Contains(t, stdout.String(), "✓ Fixed: hooks updated")
	discovered := codex.InspectHookDiagnostics(context.Background()).Discovered
	require.True(t, discovered.Current, "missing after the update: %v", discovered.Missing)
}

// writeStaleCodexHooks puts the test in a repo whose Codex hooks are the
// install set of an older release, with an empty Codex home.
func writeStaleCodexHooks(t *testing.T) {
	t.Helper()
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	codexDir := filepath.Join(dir, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o750))
	// The install set of an older release: no PostToolUse and no SessionEnd.
	stale := `{"hooks":{
		"SessionStart":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex session-start","timeout":30}]}],
		"UserPromptSubmit":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex user-prompt-submit","timeout":30}]}],
		"Stop":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex stop","timeout":30}]}]
	}}`
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, "hooks.json"), []byte(stale), 0o600))
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	require.NoError(t, os.MkdirAll(codexHome, 0o750))
	t.Setenv("CODEX_HOME", codexHome)
}

// --force updates Codex's hooks where the report finds them.
func TestCheckCodexHookTrust_ForceUpdatesOutdatedHooks(t *testing.T) {
	writeStaleCodexHooks(t)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(true)))

	out := stdout.String()
	require.Contains(t, out, "Codex hooks: OUT OF DATE")
	require.Contains(t, out, "✓ Fixed: hooks updated")
	require.Contains(t, out, "✓ Codex hooks: INSTALLED")
	discovered := codex.InspectHookDiagnostics(context.Background()).Discovered
	require.True(t, discovered.Current, "missing after the update: %v", discovered.Missing)
}

// Accepting the picker as shown must never delete anything: an optIn fix
// starts unselected, every other one selected.
func TestDoctorFixOptions_OptInStartsUnselected(t *testing.T) {
	t.Parallel()
	noop := func() error { return nil }
	tests := []struct {
		name  string
		fixes []doctorFix
		want  []int
	}{
		{"all plain", []doctorFix{{title: "a", apply: noop}, {title: "b", apply: noop}}, []int{0, 1}},
		{"opt-in in the middle", []doctorFix{{title: "a", apply: noop}, {title: "delete", optIn: true, apply: noop}, {title: "c", apply: noop}}, []int{0, 2}},
		{"only opt-in", []doctorFix{{title: "delete", optIn: true, apply: noop}, {title: "delete more", optIn: true, apply: noop}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			options, selected := doctorFixOptions(tt.fixes)
			require.Len(t, options, len(tt.fixes))
			require.Equal(t, tt.want, selected)
			for i, option := range options {
				require.Equal(t, tt.fixes[i].title, option.Key)
				require.Equal(t, i, option.Value)
			}
		})
	}
}

// Antigravity's install replaces Entire's whole entry, the user's handlers and
// timeouts in it included, so doctor never makes that update itself: not even
// under --force. It names the command and what the command costs.
func TestCheckHookDrift_AntigravityIsNeverUpdatedByDoctor(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Chdir(dir)
	writeAntigravityPreInvocationEntryForDoctor(t, dir, agent.HookHostIsWindows())
	hooksPath := filepath.Join(dir, ".agents", "hooks.json")
	before, err := os.ReadFile(hooksPath)
	require.NoError(t, err)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkHookDrift(cmd, nil, newDoctorFixes(true)))

	out := stdout.String()
	require.Contains(t, out, "hooks: OUT OF DATE")
	require.Contains(t, out, "Run `entire agent add antigravity` to update it. That replaces Entire's whole entry,")
	require.NotContains(t, out, "Fixed")
	after, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

// Codex hooks holding the commands Entire writes on another OS are usually a
// teammate's committed file, so doctor reports them and rewrites nothing, not
// even under --force. Mutates the shared host and the working directory, so no
// t.Parallel().
func TestCheckCodexHookTrust_WrittenForAnotherOSIsNotUpdated(t *testing.T) {
	dir := setupGitRepoForPhaseTest(t)
	t.Cleanup(osroot.ResetShared)
	t.Chdir(dir)
	t.Setenv("CODEX_HOME", t.TempDir())
	noSh := func(context.Context, string) bool { return false }
	restore := agent.SetWindowsHookProbeForTesting("windows", noSh)
	_, err := (&codex.CodexAgent{}).InstallHooks(context.Background(), false)
	restore()
	require.NoError(t, err)
	t.Cleanup(agent.SetWindowsHookProbeForTesting("linux", nil))
	hooksPath := filepath.Join(dir, ".codex", "hooks.json")
	before, err := os.ReadFile(hooksPath)
	require.NoError(t, err)

	cmd, stdout := newTestCmd(t)
	require.NoError(t, checkCodexHookTrust(cmd, newDoctorFixes(true)))

	out := stdout.String()
	require.Contains(t, out, "Codex hooks: OUT OF DATE")
	require.Contains(t, out, "Run `entire agent add codex` to rewrite it for this OS.")
	require.Contains(t, out, "committed, that breaks it for teammates on the other OS.")
	require.NotContains(t, out, "Fixed")
	after, err := os.ReadFile(hooksPath)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}
