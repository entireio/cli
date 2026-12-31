package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/logging"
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
// "" when it names no owner, names a repository rather than an org, or has
// no host.
func NormalizeOrg(org string) string {
	org = strings.Trim(strings.TrimSpace(org), "/")
	if org == "" {
		return ""
	}
	for _, candidate := range []string{org + "/x", "https://" + org + "/x"} {
		if key := usersettings.NormalizeOrigin(candidate); key != "" {
			return orgKeyOrEmpty(strings.TrimSuffix(key, "/x"))
		}
	}
	return ""
}

// orgKeyOrEmpty keeps key only when it is exactly host/owner with a real
// host (a known forge token, or a name with a dot or port). A repository path
// ("github.com/entireio/cli") or a host-less "entireio/cli" would be saved as
// an org that matches no repository.
func orgKeyOrEmpty(key string) string {
	host, owner, ok := strings.Cut(key, "/")
	if !ok || owner == "" || strings.Contains(owner, "/") {
		return ""
	}
	if !gitremote.IsForgePathToken(host) && !strings.ContainsAny(host, ".:") {
		return ""
	}
	return key
}

// ErrNoOrgs is ParseRecordOrgs' error for an empty list.
var ErrNoOrgs = errors.New("name at least one org, e.g. github.com/entireio")

// ParseRecordOrgs normalizes and dedupes orgs for the org rule. It is the one
// check every way of setting the rule goes through (--org, the prompt, the
// settings file): an entry that names no org, a blank one included, is
// refused, as is an empty list.
func ParseRecordOrgs(orgs []string) ([]string, error) {
	if len(orgs) == 0 {
		return nil, ErrNoOrgs
	}
	var keys []string
	for _, org := range orgs {
		key := NormalizeOrg(org)
		if key == "" {
			return nil, fmt.Errorf("%q is not an org; use host/org, e.g. github.com/entireio", org)
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys, nil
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
	if len(orgs) == 0 {
		return
	}
	keys, err := ParseRecordOrgs(orgs)
	if err != nil {
		o.recordOrgsOK = false
		o.reject(ctx, RecordOrgsKey+": "+err.Error())
		return
	}
	o.recordOrgs = keys
}

// orgRuleExcludes is why the org rule leaves the repository at root out, or
// "" when there is no org rule or any of the repository's remotes (origin,
// upstream, a fork's parent) lies in one of its orgs.
func (o *userOverlay) orgRuleExcludes(ctx context.Context, root string) string {
	if !o.recordOrgsOK {
		return "the " + RecordOrgsKey + " setting in your user settings is invalid"
	}
	if len(o.recordOrgs) == 0 {
		return ""
	}
	remoteKeys, err := remoteKeysCached(ctx, root)
	if err != nil && !notARepository(err) {
		logging.Warn(ctx, "org rule: cannot read this repository's remotes; not recording it",
			slog.String("error", err.Error()))
	}
	if err == nil && slices.ContainsFunc(remoteKeys, func(key string) bool {
		return slices.ContainsFunc(o.recordOrgs, func(org string) bool { return strings.HasPrefix(key, org+"/") })
	}) {
		return ""
	}
	return "not in your organizations (" + DisplayKeys(o.recordOrgs) + "); run `entire enable` here to record it"
}

// notARepository reports git's positive verdict, from reading the remotes of
// the root being evaluated, that it is in no repository (e.g. `entire enable
// --global` run from $HOME), where there are no remotes to read and nothing
// to warn about. Any other failure is not treated as outside.
func notARepository(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) &&
		bytes.Contains(bytes.ToLower(exitErr.Stderr), []byte("not a git repository"))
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

// SetRecordOrgs writes the org rule; nil removes it (record every
// repository). Orgs go through ParseRecordOrgs.
func SetRecordOrgs(ctx context.Context, orgs []string) error {
	var keys []string
	if orgs != nil {
		var err error
		if keys, err = ParseRecordOrgs(orgs); err != nil {
			return err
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
