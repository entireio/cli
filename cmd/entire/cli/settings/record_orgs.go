package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// RecordOrgsKey is the user settings block that narrows global enable to the
// repositories in the developer's organizations: a list of org keys
// ("gh/entireio", "gitlab.example.com/team"). Absent or empty records every
// repository. It is read only from the user settings file, which a repository
// cannot write to, and it only narrows global enable: a repository the
// developer turned on with `entire enable` (or a `repos` entry or folder rule
// with enabled:true) is recorded whatever its org.
const RecordOrgsKey = "record_orgs"

// NormalizeOrg turns "github.com/entireio", "https://github.com/entireio" or
// "gh/entireio" into the key shape origin keys start with ("gh/entireio"), or
// "" when it names no owner.
func NormalizeOrg(org string) string {
	org = strings.Trim(strings.TrimSpace(org), "/")
	if org == "" {
		return ""
	}
	for _, candidate := range []string{org + "/x", "https://" + org + "/x"} {
		if key := usersettings.NormalizeOrigin(candidate); key != "" {
			return strings.TrimSuffix(key, "/x")
		}
	}
	return ""
}

// DisplayKey shows an org or repository key the way a developer types it:
// "gh/entireio/cli" as "github.com/entireio/cli". Keys of other forms (a
// host already, a folder rule, a forge with no public host) are unchanged.
func DisplayKey(key string) string {
	forge, rest, ok := strings.Cut(key, "/")
	if !ok || !gitremote.IsForgePathToken(forge) {
		return key
	}
	host, known := (&gitremote.Info{Forge: forge}).UpstreamHost()
	if !known {
		return key
	}
	return host + "/" + rest
}

// DisplayKeys is DisplayKey over keys, joined with ", ".
func DisplayKeys(keys []string) string {
	shown := make([]string, len(keys))
	for i, key := range keys {
		shown[i] = DisplayKey(key)
	}
	return strings.Join(shown, ", ")
}

// loadRecordOrgs decodes the org rule. A block that does not decode, or names
// something that is not an org, is rejected and records nothing that global
// enable alone would have recorded: failing open would record repositories
// the developer meant to leave out.
func (o *userOverlay) loadRecordOrgs(ctx context.Context, us *usersettings.UserSettings) {
	o.recordOrgsOK = true
	raw, ok := us.Block(RecordOrgsKey)
	if !ok || usersettings.IsJSONNull(raw) {
		return
	}
	var orgs []string
	if err := json.Unmarshal(raw, &orgs); err != nil {
		o.recordOrgsOK = false
		o.reject(ctx, RecordOrgsKey+": must be a list of orgs like github.com/entireio")
		return
	}
	for _, org := range orgs {
		key := NormalizeOrg(org)
		if key == "" {
			o.recordOrgsOK = false
			o.reject(ctx, fmt.Sprintf("%s: %q is not an org like github.com/entireio", RecordOrgsKey, org))
			return
		}
		o.recordOrgs = append(o.recordOrgs, key)
	}
}

// orgRuleExcludes is why the org rule leaves the repository at root out, or
// "" when there is no org rule or the repository's origin lies in one of its
// orgs. Origin keys come from the per-root cache repoMatches also uses.
func (o *userOverlay) orgRuleExcludes(ctx context.Context, root string) string {
	if !o.recordOrgsOK {
		return "the " + RecordOrgsKey + " setting in your user settings is invalid"
	}
	if len(o.recordOrgs) == 0 {
		return ""
	}
	originKeys, err := originKeysCached(ctx, root)
	if err == nil && slices.ContainsFunc(originKeys, func(key string) bool {
		return slices.ContainsFunc(o.recordOrgs, func(org string) bool { return strings.HasPrefix(key, org+"/") })
	}) {
		return ""
	}
	return "not in your organizations (" + DisplayKeys(o.recordOrgs) + "); run `entire enable` here to record it"
}

// lastEnabledKey is the key of the `repos` entry or folder rule that decides
// `enabled` for these matches when it turns the repository off, else "".
func lastEnabledKey(matches []repoMatch) string {
	for i := len(matches) - 1; i >= 0; i-- {
		if enabled := matches[i].prefs.Enabled; enabled != nil {
			if *enabled {
				return ""
			}
			return matches[i].key
		}
	}
	return ""
}

// NotRecordedReason is why the developer's own user settings leave this
// repository unrecorded, or "": the org rule, or the `repos` entry or folder
// rule that sets enabled:false.
func (s *EntireSettings) NotRecordedReason() string {
	if s == nil || s.Enabled {
		return ""
	}
	return s.notRecordedReason
}

// RecordingRule is the global recording rule as the user settings file
// states it, read without touching any repository.
type RecordingRule struct {
	GlobalEnable bool     `json:"global_enable"`
	Orgs         []string `json:"orgs,omitempty"`
	// OrgsInvalid is set when the record_orgs block does not decode: global
	// enable then records no repository on its own (fail closed).
	OrgsInvalid bool `json:"orgs_invalid,omitempty"`
	// TurnedOff are the `repos` keys (repositories and folder rules) that set
	// enabled:false, sorted.
	TurnedOff []string `json:"turned_off,omitempty"`
}

// LoadRecordingRule reads the recording rule from the user settings file.
func LoadRecordingRule(ctx context.Context) RecordingRule {
	overlay := loadUserOverlay(ctx)
	rule := RecordingRule{GlobalEnable: overlay.globalEnable, Orgs: overlay.recordOrgs, OrgsInvalid: !overlay.recordOrgsOK}
	for key, raw := range overlay.repos {
		prefs, err := decodeUserPreferences(raw)
		if err == nil && prefs != nil && prefs.Enabled != nil && !*prefs.Enabled {
			rule.TurnedOff = append(rule.TurnedOff, key)
		}
	}
	slices.Sort(rule.TurnedOff)
	return rule
}

// SetRecordOrgs writes the org rule; no orgs removes it (record every
// repository). Each org is normalized; one that names no org is refused.
func SetRecordOrgs(ctx context.Context, orgs []string) error {
	var keys []string
	for _, org := range orgs {
		key := NormalizeOrg(org)
		if key == "" {
			return fmt.Errorf("%q does not name an org; use host/org, e.g. github.com/entireio", org)
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	_, err := usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		if len(keys) == 0 {
			delete(blocks, RecordOrgsKey)
			return nil
		}
		out, err := json.Marshal(keys)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", RecordOrgsKey, err)
		}
		blocks[RecordOrgsKey] = out
		return nil
	})
	return err //nolint:wrapcheck // usersettings names the file and the reason
}
