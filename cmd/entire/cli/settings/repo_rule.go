package settings

import (
	"context"
	"encoding/json"
)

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
	// global is global_enable, kept so UserTierTurnsOn does not depend on
	// whether a local file decided.
	global bool
}

// ExactOff reports that this repository's own `repos` entry turns it off
// (and no local file outranks it): `entire disable` has nothing to add.
func (r RepoRule) ExactOff() bool {
	return r.Source == RuleExact && !*r.Enabled
}

// ExactEntryOff reports that this repository's own `repos` entry says
// `enabled: false`, whichever tier decides here: a local file can outrank it
// in this worktree while it still turns every other clone off, so `entire
// enable` must flip it too.
func (r RepoRule) ExactEntryOff() bool {
	return r.exact != nil && !*r.exact
}

// UserTierTurnsOn reports that the user settings file alone (this
// repository's entry, else the closest folder rule, else global enable)
// turns the repository on, whatever a local file says. The org rule is not
// consulted: uninstall and disable write an exclusion either way.
func (r RepoRule) UserTierTurnsOn() bool {
	switch {
	case r.exact != nil:
		return *r.exact
	case r.folder != nil:
		return *r.folder
	}
	return r.global
}

// UnclaimedBroadRule reports that a broad rule (global enable, the org rule
// or a folder rule) decides this repository, on or off, and the developer
// never claimed it. Entire must then leave its working tree untouched.
func (r RepoRule) UnclaimedBroadRule() bool {
	return !r.Claimed && (r.global || r.folder != nil)
}

// resolveRepoRule decides the RepoRule from this repository's `repos` matches
// (in repoMatches order: folder rules, closest last, then exact keys, most
// specific last), the honored local file and global enable. The org rule is
// applied by the caller, since it reads git remotes and is needed only when
// global enable alone would decide.
func resolveRepoRule(matches []repoMatch, localData []byte, globalEnable bool) RepoRule {
	rule := RepoRule{global: globalEnable}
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
	// A local `"enabled": null` is still what `entire enable` wrote:
	// it claims the repository, as localSetsEnabled has always counted it.
	rule.Claimed = rule.Source == RuleExact || localSetsEnabled(localData)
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

// UserTierRepoRule resolves the RepoRule from the user settings file alone
// (no local or committed file), for callers that must work when the merged
// settings do not load.
func UserTierRepoRule(ctx context.Context, worktreeRoot string) RepoRule {
	overlay := loadUserOverlay(ctx)
	return resolveRepoRule(overlay.repoMatches(ctx, worktreeRoot), nil, overlay.globalEnable)
}
