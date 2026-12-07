package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every key kind and the combinations that used to disagree, read through the
// one resolver: enabled, claim, the disable shortcut, the committed keys
// withheld and the status label all come from RepoRule.
func TestRepoRule_KeyKinds(t *testing.T) {
	const committedActing = `{"telemetry": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/cp"}}}`
	withheld := []string{"telemetry", committedCheckpointRemoteKey}
	for name, tc := range map[string]struct {
		user      string // OUTER/INNER/ALIAS: folder keys; ROOTSLASH: this repo with a trailing slash; ROOT: this repo's path
		committed string // replaces committedActing when set
		local     string
		alias     bool // create base/alias -> base/outer
		enabled   bool
		source    RuleSource
		claimed   bool
		exactOff  bool
		withheld  bool
		label     bool // EnabledOnlyByGlobal
	}{
		"none":                          {user: `{}`, enabled: true},
		"global only":                   {user: `{"global_enable": true}`, enabled: true, source: RuleGlobal, withheld: true, label: true},
		"exact origin on":               {user: `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": true}}}`, enabled: true, source: RuleExact, claimed: true},
		"exact origin off":              {user: `{"repos": {"gh/acme/widgets": {"enabled": false}}}`, source: RuleExact, claimed: true, exactOff: true},
		"exact path on":                 {user: `{"global_enable": true, "repos": {ROOT: {"enabled": true}}}`, enabled: true, source: RuleExact, claimed: true},
		"trailing-slash worktree key":   {user: `{"global_enable": true, "repos": {ROOTSLASH: {"enabled": false}}}`, source: RuleExact, claimed: true, exactOff: true},
		"folder on":                     {user: `{"repos": {OUTER: {"enabled": true}}}`, enabled: true, source: RuleFolder, withheld: true},
		"folder on under global":        {user: `{"global_enable": true, "repos": {OUTER: {"enabled": true}}}`, enabled: true, source: RuleFolder, withheld: true},
		"folder off":                    {user: `{"repos": {OUTER: {"enabled": false}}}`, source: RuleFolder, withheld: true},
		"folder via symlink alias":      {user: `{"repos": {ALIAS: {"enabled": true}}}`, alias: true, enabled: true, source: RuleFolder, withheld: true},
		"org include":                   {user: `{"global_enable": true, "record_orgs": ["gh/acme"]}`, enabled: true, source: RuleGlobal, withheld: true, label: true},
		"org exclude":                   {user: `{"global_enable": true, "record_orgs": ["gh/other"]}`, source: RuleOrg, withheld: true},
		"local enabled":                 {user: `{"global_enable": true}`, local: `{"enabled": true}`, enabled: true, source: RuleLocal, claimed: true},
		"committed enabled:true":        {user: `{"global_enable": true}`, committed: `{"enabled": true, "telemetry": true}`, enabled: true, source: RuleGlobal, withheld: true},
		"folder on + exact off":         {user: `{"repos": {OUTER: {"enabled": true}, "gh/acme/widgets": {"enabled": false}}}`, source: RuleExact, claimed: true, exactOff: true},
		"folder off + exact on":         {user: `{"repos": {OUTER: {"enabled": false}, "gh/acme/widgets": {"enabled": true}}}`, enabled: true, source: RuleExact, claimed: true},
		"org exclude + folder on":       {user: `{"global_enable": true, "record_orgs": ["gh/other"], "repos": {OUTER: {"enabled": true}}}`, enabled: true, source: RuleFolder, withheld: true},
		"alias folder vs closer real":   {user: `{"repos": {ALIAS: {"enabled": true}, INNER: {"enabled": false}}}`, alias: true, source: RuleFolder, withheld: true},
		"folder on beats committed off": {user: `{"repos": {OUTER: {"enabled": true}}}`, committed: `{"enabled": false, "telemetry": true}`, enabled: true, source: RuleFolder, withheld: true},
	} {
		t.Run(name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			if tc.alias {
				require.NoError(t, os.Symlink(filepath.Join(base, "outer"), filepath.Join(base, "alias")))
			}
			user := strings.NewReplacer(
				"OUTER", jsonString(filepath.Join(base, "outer")+"/"),
				"INNER", jsonString(filepath.Join(base, "outer", "inner")+"/"),
				"ALIAS", jsonString(filepath.Join(base, "alias")+"/"),
				"ROOTSLASH", jsonString(root+"/"),
				"ROOT", jsonString(root),
			).Replace(tc.user)
			writeUserSettings(t, user)
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
			committed := tc.committed
			if committed == "" {
				committed = committedActing
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, EntireSettingsFile), []byte(committed), 0o644))
			if tc.local != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, EntireSettingsLocalFile), []byte(tc.local), 0o644))
			}

			s := loadAt(t, root)
			rule := s.RepoRule()
			assert.Equal(t, tc.enabled, s.Enabled, "enabled")
			assert.Equal(t, tc.source, rule.Source, "source")
			assert.Equal(t, tc.claimed, rule.Claimed, "claimed")
			assert.Equal(t, tc.exactOff, rule.ExactOff(), "exact off")
			assert.Equal(t, tc.label, s.EnabledOnlyByGlobal(), "label")
			if tc.withheld {
				assert.NotEmpty(t, s.CommittedKeysIgnoredForGlobalEnable(), "withheld")
				assert.Nil(t, s.GetCheckpointRemote(), "committed checkpoint_remote must not apply")
				if tc.committed == "" {
					assert.Equal(t, withheld, s.CommittedKeysIgnoredForGlobalEnable())
				}
			} else {
				assert.Empty(t, s.CommittedKeysIgnoredForGlobalEnable(), "withheld")
			}
		})
	}
}
