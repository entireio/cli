package settings

import (
	"context"
	"encoding/json"
	"fmt"
)

// UserPreferenceOverlapCheck is the key `entire configure --overlap-check`
// writes, in the user settings file's preferences or this repository's
// `repos` entries.
const UserPreferenceOverlapCheck = "overlap_check"

// resolveOverlapCheck decides overlap_check across every layer.
//
// The check puts other people's session intents into the agent's context, so
// only the person's own user settings may turn it on: preferences, then this
// repository's `repos` entries (as repoMatches orders them). A folder rule that
// covers only a sibling worktree, the local file, and the project file may
// only turn it off, and a project false wins over everything. When part of the
// user tier that may hold this person's false could not be read, the check is
// off whatever the rest of that tier says.
//
// The answer goes to unexported fields, never to OverlapCheck, which a merged
// Load followed by a save would write into a repository file.
func resolveOverlapCheck(settings *EntireSettings, project *bool, overlay userOverlay, matches []repoMatch, localData []byte) error {
	var on bool
	var by string
	if p := overlay.preferences; p != nil && p.OverlapCheck != nil {
		on, by = *p.OverlapCheck, "preferences in "+userSettingsDisplay()
	}
	for _, m := range matches {
		if m.prefs.OverlapCheck == nil || (m.sibling && *m.prefs.OverlapCheck) {
			continue
		}
		on, by = *m.prefs.OverlapCheck, fmt.Sprintf("%s[%q] in %s", userReposBlock, m.key, userSettingsDisplay())
	}
	if reason := overlay.overlapCheckUnknown; reason != "" {
		on, by = false, userSettingsDisplay()+": "+reason
	}
	local, err := localSettingsKeys(localData)
	if err != nil {
		return err
	}
	localOn, set, err := overlapCheckChoice(local)
	if err != nil {
		return fmt.Errorf("merging local settings: %w", err)
	}
	if set && !localOn {
		on, by = false, EntireSettingsLocalFile
	}
	if project != nil && !*project {
		on, by = false, EntireSettingsFile
	}
	settings.overlapCheckOn = on
	settings.overlapCheckBy = by
	return nil
}

// overlapCheckChoice reads overlap_check from one settings block, with set
// false when no spelling of it holds a value. Any spelling holding false
// turns the check off for the block, whatever the key order (see
// boolKeySpellings).
func overlapCheckChoice(raw map[string]json.RawMessage) (on, set bool, err error) {
	anyTrue, anyFalse, err := boolKeySpellings(raw, UserPreferenceOverlapCheck)
	return anyTrue && !anyFalse, anyTrue || anyFalse, err
}

// OverlapCheckChosen reports whether the person's settings turn the overlap
// check on here, before the session intent requirement IsOverlapCheckEnabled
// adds.
func (s *EntireSettings) OverlapCheckChosen() bool {
	return s != nil && s.overlapCheckOn
}

// OverlapCheckBy names the setting that decided the overlap check, such as
// preferences or a `repos` entry in the user settings file, or
// .entire/settings.json, or "" when it is off only by default.
func (s *EntireSettings) OverlapCheckBy() string {
	if s == nil {
		return ""
	}
	return s.overlapCheckBy
}

// IsOverlapCheckEnabled reports whether agent sessions get the other
// sessions' intents before planning: the person turned the check on and
// session intent is on.
func (s *EntireSettings) IsOverlapCheckEnabled() bool {
	return s.OverlapCheckChosen() && s.IsSessionIntentEnabled()
}

// IsOverlapCheckEnabled is EntireSettings.IsOverlapCheckEnabled for the
// current repository. Off when settings cannot be loaded.
func IsOverlapCheckEnabled(ctx context.Context) bool {
	s, err := Load(ctx)
	if err != nil {
		return false
	}
	return s.IsOverlapCheckEnabled()
}
