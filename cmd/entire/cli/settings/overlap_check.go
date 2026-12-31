package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
)

// UserPreferenceOverlapCheck is the key `entire configure --overlap-check`
// writes, in the user settings file's preferences or this repository's
// `repos` entries.
const UserPreferenceOverlapCheck = "overlap_check"

// UserPreferenceOverlapCheckMaxSessions is the key for how many other
// sessions one overlap check shows at most.
const UserPreferenceOverlapCheckMaxSessions = "overlap_check_max_sessions"

const (
	// DefaultOverlapCheckMaxSessions is how many other sessions one overlap
	// check shows when overlap_check_max_sessions is unset.
	DefaultOverlapCheckMaxSessions = 10
	// MaxOverlapCheckMaxSessions is the most overlap_check_max_sessions may
	// ask for. Each session costs the agent's context a line of up to a few
	// hundred characters, and strategy.OverlapCheckCacheMaxBytes must hold
	// this many rows.
	MaxOverlapCheckMaxSessions = 50
)

// resolveOverlapCheck decides overlap_check across every layer.
//
// The check puts other people's session intents into the agent's context, so
// only two settings may turn it on, both in the person's own user settings:
// preferences, and the `repos` entry keyed by this repository's primary origin
// key (see grantsOverlapCheck). Every other `repos` entry that names this
// checkout, the local file, and the project file may only turn it off. The
// `repos` entries apply as repoMatches orders them, a false beating a true in
// its own group, and a project false wins over everything. When part of the
// user tier that may hold this person's false could not be read, the check is
// off whatever the rest of that tier says.
//
// The answer goes to unexported fields, never to OverlapCheck, which a merged
// Load followed by a save would write into a repository file.
func resolveOverlapCheck(ctx context.Context, settings *EntireSettings, project *bool, overlay userOverlay, matches []repoMatch, localData []byte, worktreeRoot string) error {
	var on bool
	var by string
	if p := overlay.preferences; p != nil && p.OverlapCheck != nil {
		on, by = *p.OverlapCheck, "preferences in "+userSettingsDisplay()
	}
	offGroups := map[repoKeyGroup]bool{}
	for _, m := range matches {
		if v := m.prefs.OverlapCheck; v != nil && !*v {
			offGroups[m.group] = true
		}
	}
	grants := grantsOverlapCheck(ctx, worktreeRoot)
	for _, m := range matches {
		v := m.prefs.OverlapCheck
		if v == nil || (*v && (offGroups[m.group] || !grants(m))) {
			continue
		}
		on, by = *v, fmt.Sprintf("%s[%q] in %s", userReposBlock, m.key, userSettingsDisplay())
	}
	if reason := overlay.overlapCheckUnknown; reason != "" {
		on, by = false, userSettingsDisplay()+": "+reason
	}
	localOn, set, err := overlapCheckChoice(localData)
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

// grantsOverlapCheck returns whether a `repos` entry may turn the check on:
// only the one keyed by the primary origin key, the identity of origin's first
// fetch URL, which is the repository the check fetches session intents for.
// Any other key that names this checkout (a push URL or a second fetch URL of
// origin, a path, a folder rule) could turn it on for a repository other than
// the one the person chose. The key is read only when an entry needs it.
func grantsOverlapCheck(ctx context.Context, worktreeRoot string) func(repoMatch) bool {
	var primary string
	var read bool
	return func(m repoMatch) bool {
		if m.group != repoKeyOrigin {
			return false
		}
		if !read {
			read = true
			key, err := primaryOriginKeyCached(ctx, worktreeRoot)
			if err != nil {
				logging.Debug(ctx, "overlap check: origin unreadable; no repos entry turns it on",
					slog.String("error", err.Error()))
			}
			primary = key
		}
		return primary != "" && strings.ToLower(strings.TrimSpace(m.key)) == primary
	}
}

// overlapCheckChoice reads overlap_check from one settings object, with set
// false when no occurrence of it holds a value. Any occurrence holding false
// turns the check off for the object, whatever its spelling and wherever it
// stands: the settings decoder keeps only the last of a repeated key, and a
// save reorders keys.
func overlapCheckChoice(data []byte) (on, set bool, err error) {
	if data == nil {
		return false, false, nil
	}
	members, err := jsonutil.ObjectMembers(data)
	if err != nil {
		return false, false, fmt.Errorf("parsing %s field: %w", UserPreferenceOverlapCheck, err)
	}
	var anyTrue, anyFalse bool
	for _, m := range members {
		if !strings.EqualFold(m.Key, UserPreferenceOverlapCheck) {
			continue
		}
		var v *bool
		if err := unmarshalField(UserPreferenceOverlapCheck, m.Value, &v); err != nil {
			return false, false, err
		}
		if v != nil {
			anyTrue, anyFalse = anyTrue || *v, anyFalse || !*v
		}
	}
	return anyTrue && !anyFalse, anyTrue || anyFalse, nil
}

// keepOverlapCheckOff keeps an off through a rewrite of the settings object
// raw, decoded as block: decoding keeps only the last of a repeated key, so a
// later true would otherwise survive alone where the reader saw a false and
// kept the check off. Writers call it before setting their own key.
func keepOverlapCheckOff(raw json.RawMessage, block map[string]json.RawMessage) error {
	on, set, err := overlapCheckChoice(raw)
	if err != nil {
		return err
	}
	if set && !on {
		replaceKey(block, UserPreferenceOverlapCheck, json.RawMessage("false"))
	}
	return nil
}

// resolveOverlapCheckMaxSessions decides overlap_check_max_sessions. The
// count is how much of other people's text reaches the agent, so, as with
// overlap_check itself, only the person's own user settings may raise it:
// `preferences`, then this repository's `repos` entries, else the default.
// .entire/settings.json and .entire/settings.local.json may only lower it. A
// value out of range is clamped rather than refused: refusing would fail the
// whole load, or drop the user settings block holding it, which turns the
// check itself off.
func resolveOverlapCheckMaxSessions(settings *EntireSettings, project int, overlay userOverlay, repoPrefs []*UserPreferences, localData []byte) error {
	limit := DefaultOverlapCheckMaxSessions
	for _, prefs := range append([]*UserPreferences{overlay.preferences}, repoPrefs...) {
		if prefs != nil && prefs.OverlapCheckMaxSessions > 0 {
			limit = prefs.OverlapCheckMaxSessions
		}
	}
	var local int
	if localData != nil {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(localData, &raw); err != nil {
			return fmt.Errorf("merging local settings: %w", err)
		}
		if err := mergeRawInt(raw, UserPreferenceOverlapCheckMaxSessions, &local); err != nil {
			return fmt.Errorf("merging local settings: %w", err)
		}
	}
	for _, lower := range []int{project, local} {
		if lower > 0 {
			limit = min(limit, lower)
		}
	}
	settings.overlapCheckMaxSessions = min(limit, MaxOverlapCheckMaxSessions)
	return nil
}

// OverlapCheckMaxSessionsValue returns how many other sessions one overlap
// check shows at most (see resolveOverlapCheckMaxSessions), or
// DefaultOverlapCheckMaxSessions for settings not from a merged load.
func (s *EntireSettings) OverlapCheckMaxSessionsValue() int {
	if s == nil || s.overlapCheckMaxSessions <= 0 {
		return DefaultOverlapCheckMaxSessions
	}
	return s.overlapCheckMaxSessions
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
