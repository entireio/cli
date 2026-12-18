package settings

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// resolveSessionIntent decides disable_session_intent across every layer.
//
// A team's opt-out in the project file always wins: a person cannot share
// intents from a repository whose team turned sharing off. Otherwise the
// person's most specific choice wins, in the order preferences, then this
// repository's `repos` entries (as repoMatches orders them), then the local
// file. When part of the user tier that may hold the opt-out could not be
// read, intent is off whatever the local file says, so a mistake in the user
// file never turns sharing back on.
//
// The answer goes to unexported fields, never to DisableSessionIntent: some
// writers save a merged Load to a repository file, and a person's opt-out
// written there would turn intent off for the whole team.
func resolveSessionIntent(settings *EntireSettings, projectOff bool, overlay userOverlay, matches []repoMatch, localData []byte) error {
	var off bool
	var by string
	if p := overlay.preferences; p != nil && p.DisableSessionIntent != nil {
		off, by = *p.DisableSessionIntent, "preferences in "+userSettingsDisplay()
	}
	for _, m := range matches {
		// A folder rule covering only another worktree of this clone applies
		// here only to turn things off.
		if m.sibling && m.prefs.DisableSessionIntent != nil && !*m.prefs.DisableSessionIntent {
			continue
		}
		if m.prefs.DisableSessionIntent != nil {
			off, by = *m.prefs.DisableSessionIntent, fmt.Sprintf("%s[%q] in %s", userReposBlock, m.key, userSettingsDisplay())
		}
	}
	localKeys, err := localSettingsKeys(localData)
	if err != nil {
		return err
	}
	local, set, err := sessionIntentOptOut(localKeys)
	if err != nil {
		return fmt.Errorf("merging local settings: %w", err)
	}
	if set {
		off, by = local, EntireSettingsLocalFile
	}
	if reason := overlay.sessionIntentUnknown; reason != "" {
		off, by = true, userSettingsDisplay()+": "+reason
	}
	if projectOff {
		off, by = true, EntireSettingsFile
	}
	settings.sessionIntentOff = off
	settings.sessionIntentBy = by
	return nil
}

// localSettingsKeys decodes the local file's top-level keys, nil when there
// is no honored local file.
func localSettingsKeys(localData []byte) (map[string]json.RawMessage, error) {
	if localData == nil {
		return nil, nil //nolint:nilnil // no local file has no keys
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(localData, &raw); err != nil {
		return nil, fmt.Errorf("merging local settings: %w", err)
	}
	return raw, nil
}

// sessionIntentOptOut reads disable_session_intent from one settings block,
// with set false when no spelling of it holds a value. Any spelling holding
// true turns intent off (see boolKeySpellings).
func sessionIntentOptOut(raw map[string]json.RawMessage) (disabled, set bool, err error) {
	anyTrue, anyFalse, err := boolKeySpellings(raw, UserPreferenceDisableSessionIntent)
	return anyTrue, anyTrue || anyFalse, err
}

// boolKeySpellings reports which values the spellings of a boolean key in one
// settings block hold, null counting as neither. The settings decoder accepts
// the key in any case and keeps the last one, so key order would decide
// between spellings that disagree, and a save reorders keys. Every layer reads
// these keys here instead, and each key's caller decides which value a
// disagreement resolves to.
func boolKeySpellings(raw map[string]json.RawMessage, key string) (anyTrue, anyFalse bool, err error) {
	for k, value := range raw {
		if !strings.EqualFold(k, key) {
			continue
		}
		var v *bool
		if err := unmarshalField(key, value, &v); err != nil {
			return false, false, err
		}
		if v != nil {
			anyTrue, anyFalse = anyTrue || *v, anyFalse || !*v
		}
	}
	return anyTrue, anyFalse, nil
}

// mayDisableSessionIntent reports whether a user-tier block that failed to
// decode could carry the session intent opt-out: it is not an object, or a key
// the decoder would read as disable_session_intent (it matches field names
// case-insensitively) holds anything but false or null. A block rejected for
// some other key, without the opt-out, leaves session intent alone.
func mayDisableSessionIntent(raw json.RawMessage) bool {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return true
	}
	for key, v := range obj {
		if !strings.EqualFold(key, UserPreferenceDisableSessionIntent) {
			continue
		}
		var b *bool
		if err := json.Unmarshal(v, &b); err != nil || (b != nil && *b) {
			return true
		}
	}
	return false
}

func userSettingsDisplay() string {
	if path := usersettings.Path(); path != "" {
		return "your user settings (" + path + ")"
	}
	return "your user settings"
}

// SessionIntentOffBy names what turned session intent off, such as
// .entire/settings.json or a `repos` entry in the user settings file, or ""
// when it is on.
func (s *EntireSettings) SessionIntentOffBy() string {
	if s == nil || s.IsSessionIntentEnabled() {
		return ""
	}
	return s.sessionIntentBy
}

// SessionIntentOnBy names the setting that turned session intent on over a
// broader opt-out, such as a `repos` entry storing false, or "" when it is
// off or on only by default.
func (s *EntireSettings) SessionIntentOnBy() string {
	if s == nil || !s.IsSessionIntentEnabled() {
		return ""
	}
	return s.sessionIntentBy
}
