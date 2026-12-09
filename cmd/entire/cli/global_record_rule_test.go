package cli

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/stretchr/testify/require"
)

// `entire enable --global` without a prompt: --yes keeps the saved rule (none
// saved records every repository; one kept from before `disable --global`
// survives); --org sets the org rule; --all clears it and leaves repos
// entries alone.
func TestEnableGlobal_RecordingRuleFlags(t *testing.T) {
	const offEntry = `"repos": {"gh/x/y": {"enabled": false}}`
	for name, tc := range map[string]struct {
		file string
		args []string
		want string
	}{
		"--yes first run records all":    {args: []string{"--yes"}, want: `{"global_enable": true}`},
		"--yes after disable keeps rule": {file: `{"global_enable": false, "record_orgs": ["gh/acme"]}`, args: []string{"--yes"}, want: `{"global_enable": true, "record_orgs": ["gh/acme"]}`},
		"--yes re-run keeps the rule":    {file: `{"global_enable": true, "record_orgs": ["gh/acme"]}`, args: []string{"--yes"}, want: `{"global_enable": true, "record_orgs": ["gh/acme"]}`},
		"--org sets the rule":            {args: []string{"--yes", "--org", "github.com/acme", "--org", "gh/other"}, want: `{"global_enable": true, "record_orgs": ["gh/acme", "gh/other"]}`},
		"--all clears only the org rule": {file: `{"global_enable": true, "record_orgs": ["gh/acme"], ` + offEntry + `}`, args: []string{"--all"}, want: `{"global_enable": true, ` + offEntry + `}`},
	} {
		t.Run(name, func(t *testing.T) {
			entireDir, _, _, out, err := runGlobalCmd(t, false, tc.file, append([]string{"enable", "--global"}, tc.args...)...)
			require.NoError(t, err, out)
			assert.JSONEq(t, tc.want, readUserSettingsFile(t, entireDir))
		})
	}
}

func TestEnableGlobal_RecordingRuleFlagErrors(t *testing.T) {
	for want, args := range map[string][]string{
		"is not an org":            {"enable", "--global", "--yes", "--org", "nope"},
		"name at least one org":    {"enable", "--global", "--yes", "--org", ""},
		`"" is not an org`:         {"enable", "--global", "--yes", "--org", "gh/acme,,gh/other"},
		"cannot be combined":       {"enable", "--global", "--yes", "--org", "gh/acme", "--all"},
		"apply only with --global": {"enable", "--org", "gh/acme"},
	} {
		t.Run(want, func(t *testing.T) {
			entireDir, _, _, out, err := runGlobalCmd(t, false, "", args...)
			require.ErrorContains(t, err, want, out)
			assert.NoFileExists(t, entireDir+"/settings.json")
		})
	}
}

// The end of `entire enable --global` lists the rule and what is turned off,
// from the user settings file alone.
func TestEnableGlobal_ListsWhatIsTurnedOff(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, false,
		`{"global_enable": true, "record_orgs": ["gh/acme"], "repos": {"gh/x/y": {"enabled": false}, "~/scratch/": {"enabled": false}, "gh/x/z": {"enabled": true}}}`,
		"enable", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Recording: only repositories in github.com/acme.\nTurned off: 1 repository, 1 folder — see `entire status --global`.\n")
	assert.NotContains(t, out, "gh/")
	assert.NotContains(t, out, "github.com/x/y", "enable prints a count, not the list")
}

func TestTurnedOffCount(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "2 repositories", turnedOffCount([]string{"gh/a/b", "gh/a/c"}))
	assert.Equal(t, "2 folders", turnedOffCount([]string{"~/a/", "/b/"}))
	assert.Equal(t, "1 repository, 2 folders", turnedOffCount([]string{"gh/a/b", "~/a/", "/b/"}))
}

// Nothing turned off prints no Turned off line.
func TestEnableGlobal_NothingTurnedOff(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, false, `{"global_enable": true}`, "enable", "--global")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Turned off")
}

func TestDisplayHomePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	assert.Equal(t, filepath.Join("~", ".config", "entire", "settings.json"), displayHomePath(filepath.Join(home, ".config", "entire", "settings.json")))
	assert.Equal(t, "~", displayHomePath(home))
	assert.Equal(t, home+"x", displayHomePath(home+"x"), "a sibling with the same prefix is not under home")
}

func TestStatusGlobal(t *testing.T) {
	const file = `{"global_enable": true, "repos": {"~/scratch/": {"enabled": false}, "gh/acme/app": {"enabled": false}}}`
	_, _, _, out, err := runGlobalCmd(t, false, file, "status", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Global enable: on\nUser-level hooks: not installed yet\nRecording: all repositories.\nTurned off:\n  github.com/acme/app\n  ~/scratch/\n")

	_, _, _, out, err = runGlobalCmd(t, false, file, "status", "--global", "--json")
	require.NoError(t, err, out)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, map[string]any{"global_enable": true, "user_hooks": []any{}, "turned_off": []any{"gh/acme/app", "~/scratch/"}}, got)

	_, _, _, out, err = runGlobalCmd(t, false, "", "status", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Global enable: off")
	assert.NotContains(t, out, "Recording:")
}

// With global enable off, status --global does not claim it records anything,
// even with an org rule saved from before `entire disable --global`.
func TestStatusGlobal_OffRecordsNothing(t *testing.T) {
	const file = `{"global_enable": false, "record_orgs": ["gh/acme"]}`
	_, _, _, out, err := runGlobalCmd(t, false, file, "status", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Global enable: off")
	assert.NotContains(t, out, "Recording:")
	assert.NotContains(t, out, "User-level hooks")

	_, _, _, out, err = runGlobalCmd(t, false, file, "status", "--global", "--json")
	require.NoError(t, err, out)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, false, got["global_enable"])
	assert.Equal(t, []any{}, got["user_hooks"])
}

// In a repository, status names only it: the org rule leaving it out reads
// as one "Not recorded" line with the reason.
func TestStatus_NotRecordedByOrgRule(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, false, `{"global_enable": true, "record_orgs": ["gh/acme"]}`, "status")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not recorded (not in your organizations (github.com/acme)")
}

// An invalid record_orgs block records no repository on global enable alone;
// status says so instead of "all repositories", in text and JSON.
func TestStatusGlobal_InvalidOrgRule(t *testing.T) {
	const file = `{"global_enable": true, "record_orgs": "gh/acme"}`
	_, _, _, out, err := runGlobalCmd(t, false, file, "status", "--global")
	require.NoError(t, err, out)
	assert.Contains(t, out, "the record_orgs setting in your user settings is invalid")
	assert.NotContains(t, out, "Recording: all repositories.")

	_, _, _, out, err = runGlobalCmd(t, false, file, "status", "--global", "--json")
	require.NoError(t, err, out)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, true, got["orgs_invalid"])
}

// An unreadable user settings file is reported by --json too, as
// user_settings_error, matching `entire status --json`.
func TestStatusGlobal_JSONReportsUserSettingsError(t *testing.T) {
	_, _, _, out, err := runGlobalCmd(t, false, `{"global_enable": `, "status", "--global", "--json")
	require.NoError(t, err, out)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.NotEmpty(t, got["user_settings_error"], out)
}

// The interactive choice's input: the org list splits on commas and spaces
// and must name at least one org.
func TestOrgListInput(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"github.com/acme", "gh/other"}, splitOrgList(" github.com/acme, gh/other ,"))
	for text, wantErr := range map[string]bool{
		"github.com/acme":           false,
		"github.com/acme, gh/other": false,
		"":                          true,
		" , ":                       true,
		"github.com/acme, nope":     true,
	} {
		assert.Equal(t, wantErr, validateOrgList(text) != nil, "validateOrgList(%q)", text)
	}
}

// The prompt prefills the org of the repository the command runs in.
func TestCurrentRepoOrg(t *testing.T) {
	// Not parallel: t.Chdir.
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://github.com/acme/app.git")
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	assert.Equal(t, "github.com/acme", currentRepoOrg(t.Context()))

	bare := t.TempDir()
	testutil.InitRepo(t, bare)
	t.Chdir(bare)
	paths.ClearWorktreeRootCache()
	assert.Empty(t, currentRepoOrg(t.Context()))
}

// `entire enable --global --org` run outside any repository saves the rule
// without warning that it cannot read "this repository's" remotes: there is
// no repository. Not parallel: uses t.Setenv, t.Chdir and slog.SetDefault.
func TestEnableGlobal_OrgOutsideRepoDoesNotWarn(t *testing.T) {
	entireDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "claude"))
	isolateAgentUserHomes(t)
	clearAgentCallerEnv(t)
	pinTestHookBinary(t)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(settings.ClearOriginKeyCache)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"enable", "--global", "--yes", "--org", "gh/acme"})
	require.NoError(t, root.Execute(), out.String())

	assert.NotContains(t, out.String(), "cannot read this repository's remotes")
	assert.NotContains(t, logs.String(), "cannot read this repository's remotes")
	assert.JSONEq(t, `{"global_enable": true, "record_orgs": ["gh/acme"]}`, readUserSettingsFile(t, entireDir))
}
