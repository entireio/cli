package settings

import "encoding/json"

// RuleSource is the tier of the developer's own settings that decides whether
// a repository is on. From highest to lowest: an honored settings.local.json
// `enabled` (what `entire enable` writes), an exact `repos` entry, the
// closest folder rule, the org rule, global enable. RuleNone is none of them:
// the committed file (or the default) decides.
type RuleSource int

const (
	RuleNone RuleSource = iota
	RuleGlobal
	RuleOrg
	RuleFolder
	RuleExact
	RuleLocal
)

// RepoRule is how the developer's own settings decide this repository. It is
// resolved once per settings load (resolveRepoRule) and every consumer reads
// it: whether committed keys are withheld, the status label, `entire
// disable`'s shortcut, uninstall. Deciding these separately let them drift.
type RepoRule struct {
	// Source is the highest tier that sets `enabled` here (or the org rule
	// or global enable when none does).
	Source RuleSource
	// Key is the `repos` key that decided it, for RuleExact and RuleFolder.
	Key string
	// Enabled is Source's verdict; nil for RuleNone.
	Enabled *bool
	// Claimed is the developer having turned this repository on or off
	// themselves: a local `enabled` or an exact `repos` entry setting it.
	// A folder rule, the org rule, global enable and the committed file
	// never claim a repository: they cover repositories the developer may
	// never have looked at, so committed keys that act on the developer's
	// behalf stay withheld (see ignoreCommittedForGlobalOnly).
	Claimed bool
	// exact and folder are the `enabled` of the deciding exact entry and
	// folder rule, if any.
	exact, folder *bool
}

// ExactOff reports that this repository's own `repos` entry turns it off
// (and no local file outranks it): `entire disable` has nothing to add.
func (r RepoRule) ExactOff() bool {
	return r.Source == RuleExact && !*r.Enabled
}

// ExactOn reports that this repository's own `repos` entry turns it on,
// whatever a local file says.
func (r RepoRule) ExactOn() bool {
	return r.exact != nil && *r.exact
}

// UserTierTurnsOn reports that the user settings file (global enable, a
// folder rule, or this repository's entry) would keep the repository on
// without a local file.
func (r RepoRule) UserTierTurnsOn() bool {
	switch {
	case r.exact != nil:
		return *r.exact
	case r.folder != nil:
		return *r.folder
	}
	return r.Source == RuleGlobal
}

// resolveRepoRule decides the RepoRule from this repository's `repos` matches
// (in repoMatches order: folder rules, closest last, then exact keys, most
// specific last), the honored local file and global enable. The org rule is
// applied by the caller, since it reads git remotes and is needed only when
// global enable alone would decide.
func resolveRepoRule(matches []repoMatch, localData []byte, globalEnable bool) RepoRule {
	var rule RepoRule
	var exactKey, folderKey string
	for _, m := range matches {
		if m.prefs.Enabled == nil {
			continue
		}
		if m.group == repoKeyFolder {
			rule.folder, folderKey = m.prefs.Enabled, m.key
		} else {
			rule.exact, exactKey = m.prefs.Enabled, m.key
		}
	}
	switch {
	case localEnabled(localData) != nil:
		rule.Source, rule.Enabled = RuleLocal, localEnabled(localData)
	case rule.exact != nil:
		rule.Source, rule.Key, rule.Enabled = RuleExact, exactKey, rule.exact
	case rule.folder != nil:
		rule.Source, rule.Key, rule.Enabled = RuleFolder, folderKey, rule.folder
	case globalEnable:
		on := true
		rule.Source, rule.Enabled = RuleGlobal, &on
	}
	rule.Claimed = rule.Source == RuleLocal || rule.Source == RuleExact
	return rule
}

// RepoRule is how the developer's own settings decide this repository.
func (s *EntireSettings) RepoRule() RepoRule {
	if s == nil {
		return RepoRule{}
	}
	return s.repoRule
}

// localEnabled is the `enabled` an honored local settings file carries, or
// nil. A file that does not parse is reported by the merge that follows.
func localEnabled(localData []byte) *bool {
	if localData == nil {
		return nil
	}
	var raw struct {
		Enabled *bool `json:"enabled"`
	}
	if json.Unmarshal(localData, &raw) != nil {
		return nil
	}
	return raw.Enabled
}
