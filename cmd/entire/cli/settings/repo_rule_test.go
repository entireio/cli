package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every key kind and the combinations that used to disagree, read through the
// one resolver: enabled, claim, the disable shortcut, the committed keys
// withheld and the status label all come from RepoRule.
func TestRepoRule_KeyKinds(t *testing.T) {
	const committedActing = `{"telemetry": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "acme/cp"}}}`
	withheld := []string{"telemetry"}
	for name, tc := range map[string]struct {
		user      string // OUTER/INNER/ALIAS: folder keys; ROOTSLASH: this repo with a trailing slash; ROOT: this repo's path
		committed string // replaces committedActing when set
		local     string
		alias     bool // create base/alias -> base/outer
		worktree  bool // read from a linked worktree at base/elsewhere/wt, outside OUTER
		enabled   bool
		source    RuleSource
		claimed   bool
		exactOff  bool
		withheld  bool
		label     bool // EnabledOnlyByGlobal
		unclaimed bool // UnclaimedByDeveloper (hook guards, disable via user settings)
		userOn    bool // UserTierTurnsOn (disable and uninstall write an exclusion)
	}{
		"none":                        {user: `{}`, enabled: true},
		"global only":                 {user: `{"global_enable": true}`, enabled: true, source: RuleGlobal, withheld: true, label: true, unclaimed: true, userOn: true},
		"exact origin on":             {user: `{"global_enable": true, "repos": {"gh/acme/widgets": {"enabled": true}}}`, enabled: true, source: RuleExact, claimed: true, userOn: true},
		"exact origin off":            {user: `{"repos": {"gh/acme/widgets": {"enabled": false}}}`, source: RuleExact, claimed: true, exactOff: true},
		"exact path on":               {user: `{"global_enable": true, "repos": {ROOT: {"enabled": true}}}`, enabled: true, source: RuleExact, claimed: true, userOn: true},
		"trailing-slash worktree key": {user: `{"global_enable": true, "repos": {ROOTSLASH: {"enabled": false}}}`, source: RuleExact, claimed: true, exactOff: true},
		"folder on":                   {user: `{"repos": {OUTER: {"enabled": true}}}`, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
		"folder on under global":      {user: `{"global_enable": true, "repos": {OUTER: {"enabled": true}}}`, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
		"folder off":                  {user: `{"repos": {OUTER: {"enabled": false}}}`, source: RuleFolder, withheld: true},
		"folder via symlink alias":    {user: `{"repos": {ALIAS: {"enabled": true}}}`, alias: true, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
		"org include":                 {user: `{"global_enable": true, "record_orgs": ["gh/acme"]}`, enabled: true, source: RuleGlobal, withheld: true, label: true, unclaimed: true, userOn: true},
		"org exclude":                 {user: `{"global_enable": true, "record_orgs": ["gh/other"]}`, source: RuleOrg, withheld: true, userOn: true},
		"local enabled":               {user: `{"global_enable": true}`, local: `{"enabled": true}`, enabled: true, source: RuleLocal, claimed: true, userOn: true},
		"committed enabled:true":      {user: `{"global_enable": true}`, committed: `{"enabled": true, "telemetry": true}`, enabled: true, source: RuleGlobal, withheld: true, unclaimed: true, userOn: true},
		"folder on + exact off":       {user: `{"repos": {OUTER: {"enabled": true}, "gh/acme/widgets": {"enabled": false}}}`, source: RuleExact, claimed: true, exactOff: true},
		"folder off + exact on":       {user: `{"repos": {OUTER: {"enabled": false}, "gh/acme/widgets": {"enabled": true}}}`, enabled: true, source: RuleExact, claimed: true, userOn: true},
		"org exclude + folder on":     {user: `{"global_enable": true, "record_orgs": ["gh/other"], "repos": {OUTER: {"enabled": true}}}`, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
		"alias folder vs closer real": {user: `{"repos": {ALIAS: {"enabled": true}, INNER: {"enabled": false}}}`, alias: true, source: RuleFolder, withheld: true},
		// A linked worktree outside the folder (the Codex app's, herdr's)
		// inherits a folder rule that turns its clone off; a rule that turns
		// recording on covers only worktrees inside the folder.
		"worktree outside folder off":           {user: `{"global_enable": true, "repos": {OUTER: {"enabled": false}}}`, worktree: true, source: RuleFolder, withheld: true},
		"worktree outside folder on":            {user: `{"repos": {OUTER: {"enabled": true}}}`, worktree: true, enabled: true},
		"worktree's own folder beats sibling's": {user: `{"repos": {ELSEWHERE: {"enabled": true}, INNER: {"enabled": false}}}`, worktree: true, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
		// A broader rule containing the sibling's exclusion loses to it; a
		// rule naming where the worktree lives (~/.codex/worktrees/) does not.
		"worktree: broad on, deeper sibling off":     {user: `{"repos": {BASE: {"enabled": true}, OUTER: {"enabled": false}}}`, worktree: true, source: RuleFolder, withheld: true},
		"worktree: own folder on, broad on, sib off": {user: `{"repos": {BASE: {"enabled": true}, ELSEWHERE: {"enabled": true}, OUTER: {"enabled": false}}}`, worktree: true, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
		"worktree: closest folder across all":        {user: `{"repos": {OUTER: {"enabled": true}, INNER: {"enabled": false}}}`, worktree: true, source: RuleFolder, withheld: true},
		"folder on beats committed off":              {user: `{"repos": {OUTER: {"enabled": true}}}`, committed: `{"enabled": false, "telemetry": true}`, enabled: true, source: RuleFolder, withheld: true, unclaimed: true, userOn: true},
	} {
		t.Run(name, func(t *testing.T) {
			base, root := newFolderRepo(t)
			if tc.alias {
				require.NoError(t, os.Symlink(filepath.Join(base, "outer"), filepath.Join(base, "alias")))
			}
			if tc.worktree {
				testutil.RunGit(t, root, "commit", "--allow-empty", "-m", "init")
				wt := filepath.Join(base, "elsewhere", "wt")
				testutil.RunGit(t, root, "worktree", "add", wt)
				root = wt
			}
			user := strings.NewReplacer(
				"OUTER", jsonString(filepath.Join(base, "outer")+"/"),
				"INNER", jsonString(filepath.Join(base, "outer", "inner")+"/"),
				"ELSEWHERE", jsonString(filepath.Join(base, "elsewhere")+"/"),
				"BASE", jsonString(base+"/"),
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
			assert.Equal(t, tc.unclaimed, s.UnclaimedByDeveloper(), "unclaimed")
			assert.Equal(t, tc.withheld, s.RepoRule().UnclaimedBroadRule(), "unclaimed broad rule (log outside the working tree)")
			assert.Equal(t, tc.userOn, rule.UserTierTurnsOn(), "user tier on")
			assert.Equal(t, tc.userOn, UserTierRepoRule(t.Context(), root).UserTierTurnsOn(), "user tier on, user file only")
			if tc.withheld {
				assert.NotEmpty(t, s.CommittedKeysIgnoredForGlobalEnable(), "withheld")
				if tc.committed == "" {
					assert.Equal(t, withheld, s.CommittedKeysIgnoredForGlobalEnable())
					// The ownership gate, not the claim, decides a committed
					// checkpoint_remote, so it still applies here.
					assert.NotNil(t, s.GetCheckpointRemote(), "committed checkpoint_remote applies")
				}
			} else {
				assert.Empty(t, s.CommittedKeysIgnoredForGlobalEnable(), "withheld")
			}
		})
	}
}
