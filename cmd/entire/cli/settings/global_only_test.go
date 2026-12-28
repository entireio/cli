package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// loadGlobalOnlyCase writes the committed and local settings files (either may
// be empty, meaning absent), tracks the local file when asked, and loads the
// merged settings. "ROOT" in the user file is replaced with the quoted
// worktree root so a row can key a repos entry by path.
func loadGlobalOnlyCase(t *testing.T, committed, local string, trackLocal bool, user string) *EntireSettings {
	t.Helper()
	root := newNeverEnabledRepo(t)
	project := filepath.Join(root, EntireSettingsFile)
	localPath := filepath.Join(root, EntireSettingsLocalFile)
	if committed != "" || local != "" {
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
	}
	if committed != "" {
		require.NoError(t, os.WriteFile(project, []byte(committed), 0o644))
	}
	if local != "" {
		require.NoError(t, os.WriteFile(localPath, []byte(local), 0o644))
		if trackLocal {
			testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)
		}
	}
	if user != "" {
		writeUserSettings(t, strings.ReplaceAll(user, "ROOT", jsonString(root)))
	}
	s, err := loadMergedSettings(t.Context(), project, "", localPath)
	require.NoError(t, err)
	return s
}

// A repository is enabled only by global enable when global_enable is on, the
// result is enabled, and nothing the developer wrote for this repository says
// so: no matching repos entry that sets `enabled`, and no honored local file
// carrying `enabled`. A repos entry with only other preferences is not a claim.
// A committed enabled:true reads as normally enabled (its other keys are still
// withheld, see TestGlobalOnly_WithholdsCommittedActingKeys). Neither do the local
// keys Entire writes on its own (commit_linking and the like), which would
// otherwise make the first commit prompt read as the developer opting in.
func TestEnabledOnlyByGlobal(t *testing.T) {
	const global = `{"global_enable": true}`
	cases := map[string]struct {
		committed, local string
		trackLocal       bool
		user             string
		wantGlobalOnly   bool
		wantEnabled      bool
	}{
		"no files":                    {user: global, wantGlobalOnly: true, wantEnabled: true},
		"committed enabled only":      {committed: `{"enabled": true}`, user: global, wantEnabled: true},
		"committed without enabled":   {committed: `{"log_level": "debug"}`, user: global, wantGlobalOnly: true, wantEnabled: true},
		"local enabled true":          {local: `{"enabled": true}`, user: global, wantEnabled: true},
		"local enabled false":         {local: `{"enabled": false}`, user: global},
		"local without enabled":       {local: `{"commit_linking": "always"}`, user: global, wantGlobalOnly: true, wantEnabled: true},
		"local enabled null":          {local: `{"enabled": null}`, user: global, wantGlobalOnly: true, wantEnabled: true},
		"tracked local enabled":       {local: `{"enabled": true}`, trackLocal: true, user: global, wantGlobalOnly: true, wantEnabled: true},
		"repos entry without enabled": {user: `{"global_enable": true, "repos": {ROOT: {"log_level": "debug"}}}`, wantGlobalOnly: true, wantEnabled: true},
		"repos entry with enabled":    {user: `{"global_enable": true, "repos": {ROOT: {"enabled": true}}}`, wantEnabled: true},
		"repos entry null":            {user: `{"global_enable": true, "repos": {ROOT: null}}`, wantGlobalOnly: true, wantEnabled: true},
		"repos enabled false":         {user: `{"global_enable": true, "repos": {ROOT: {"enabled": false}}}`},
		"committed enabled false":     {committed: `{"enabled": false}`, user: global},
		// Committed false is a floor for global enable, but the developer's own
		// repos entry still raises it.
		"repos entry raises committed false": {committed: `{"enabled": false}`, user: `{"global_enable": true, "repos": {ROOT: {"enabled": true}}}`, wantEnabled: true},
		"global off":                         {committed: `{"enabled": true}`, user: `{"global_enable": false}`, wantEnabled: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := loadGlobalOnlyCase(t, tc.committed, tc.local, tc.trackLocal, tc.user)
			assert.Equal(t, tc.wantGlobalOnly, s.EnabledOnlyByGlobal(), "EnabledOnlyByGlobal")
			// A committed enabled:true changes only the label; the developer
			// still has not claimed the repository.
			wantUnclaimed := tc.wantGlobalOnly || name == "committed enabled only"
			assert.Equal(t, wantUnclaimed, s.UnclaimedByDeveloper(), "UnclaimedByDeveloper")
			assert.Equal(t, tc.wantEnabled, s.Enabled, "Enabled")
		})
	}
}

const committedWithIgnorableKeys = `{
  "enabled": true,
  "log_level": "debug",
  "telemetry": true,
  "summary_generation": {"provider": "codex", "model": "gpt-5"},
  "summary_timeout_seconds": 30,
  "strategy_options": {"summarize": {"enabled": true}, "push_sessions": false,
    "checkpoint_remote": {"provider": "github", "repo": "acme/checkpoints"}},
  "redaction": {"custom_redactions": {"codename": "falcon-[0-9]+"}}
}`

// In a repository the developer never claimed (global enable on, no repos
// entry or local enabled), the committed file's other keys apply, but the
// ones that act on the developer's behalf (summarization, telemetry) are
// withheld, even though the committed enabled:true makes the repository read
// as normally enabled. The committed checkpoint_remote applies: its ownership
// gate decides it in every repository, claimed or not.
func TestGlobalOnly_WithholdsCommittedActingKeys(t *testing.T) {
	s := loadGlobalOnlyCase(t, committedWithIgnorableKeys, "", false, `{"global_enable": true}`)
	assert.False(t, s.EnabledOnlyByGlobal(), "committed enabled:true reads as normally enabled")

	assert.Equal(t, "debug", s.LogLevel, "other committed keys apply")
	assert.Equal(t, false, s.StrategyOptions["push_sessions"], "other strategy options still apply")
	require.NotNil(t, s.Redaction)
	assert.Equal(t, map[string]string{"codename": "falcon-[0-9]+"}, s.Redaction.CustomRedactions)

	assert.False(t, s.IsSummarizeEnabled())
	assert.Nil(t, s.SummaryGeneration)
	assert.Zero(t, s.SummaryTimeoutSeconds)
	assert.Nil(t, s.Telemetry)
	require.NotNil(t, s.GetCheckpointRemote())
	assert.Equal(t, "acme/checkpoints", s.GetCheckpointRemote().Repo)
	assert.ElementsMatch(t,
		[]string{"strategy_options.summarize", "summary_generation", "summary_timeout_seconds", "telemetry"},
		s.CommittedKeysIgnoredForGlobalEnable())
}

// A committed telemetry:false is kept: it only ever turns something off.
func TestGlobalOnly_KeepsACommittedTelemetryFalse(t *testing.T) {
	s := loadGlobalOnlyCase(t, `{"enabled": true, "telemetry": false}`, "", false, `{"global_enable": true}`)
	require.NotNil(t, s.Telemetry)
	assert.False(t, *s.Telemetry)
	assert.Empty(t, s.CommittedKeysIgnoredForGlobalEnable())
}

// The developer's own layers still apply after the committed keys are set
// aside, including in a global-only repository.
func TestGlobalOnly_UserPreferencesStillApply(t *testing.T) {
	s := loadGlobalOnlyCase(t, committedWithIgnorableKeys, "", false,
		`{"global_enable": true, "preferences": {"summary_generation": {"provider": "claude-code"}, "telemetry": true}}`)
	require.NotNil(t, s.SummaryGeneration)
	assert.Equal(t, "claude-code", s.SummaryGeneration.Provider)
	require.NotNil(t, s.Telemetry)
	assert.True(t, *s.Telemetry)
}

// Once the developer has enabled the repository themselves, or with global
// enable off, the committed file applies in full.
func TestGlobalOnly_CommittedKeysApplyOnceClaimedOrGlobalOff(t *testing.T) {
	for name, tc := range map[string]struct{ local, user string }{
		"claimed":    {local: `{"enabled": true}`, user: `{"global_enable": true}`},
		"global off": {user: `{"global_enable": false}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := loadGlobalOnlyCase(t, committedWithIgnorableKeys, tc.local, false, tc.user)
			assert.False(t, s.EnabledOnlyByGlobal())
			assert.True(t, s.IsSummarizeEnabled())
			require.NotNil(t, s.SummaryGeneration)
			assert.Equal(t, "codex", s.SummaryGeneration.Provider)
			assert.Equal(t, 30, s.SummaryTimeoutSeconds)
			require.NotNil(t, s.Telemetry)
			assert.True(t, *s.Telemetry)
			assert.Empty(t, s.CommittedKeysIgnoredForGlobalEnable())
		})
	}
}

// A local null leaves the repository unclaimed, so the committed keys stay
// withheld.
func TestGlobalOnly_LocalEnabledNullIsNotAClaim(t *testing.T) {
	s := loadGlobalOnlyCase(t, committedWithIgnorableKeys, `{"enabled": null}`, false, `{"global_enable": true}`)
	assert.True(t, s.Enabled)
	assert.True(t, s.UnclaimedByDeveloper())
	assert.Nil(t, s.Telemetry)
	assert.Nil(t, s.SummaryGeneration)
	assert.False(t, s.IsSummarizeEnabled())
}

func TestLocalClaimsSetUp(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		local string
		want  bool
	}{
		"true":   {`{"enabled": true}`, true},
		"false":  {`{"enabled": false}`, true},
		"null":   {`{"enabled": null}`, false},
		"absent": {`{"commit_linking": "always"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _, local := newOPFRepo(t)
			writeSettingsFile(t, local, tc.local)
			assert.Equal(t, tc.want, LocalClaimsSetUp(t.Context(), root))
		})
	}
}
