package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/redact"
)

// userRedactionKey is the top-level user settings block holding the
// developer's own redaction rules:
//
//	"user_redaction": {
//	  "all":   {<rules>},              every repository, and outside any repository
//	  "repos": {"<repos key>": {<rules>}}
//	}
//
// It is top level, not inside `preferences` or a `repos` entry, because
// releases up to v0.13.7 decode those strictly and would drop the whole block
// (telemetry, review profiles and all) on an unknown key. Unknown top-level
// blocks are kept and ignored by every release.
//
// The rules are a rule set of their own, applied in addition to the
// repository's: they can add patterns, PII categories and scanners, and can
// never remove or replace anything the repository configures.
const userRedactionKey = "user_redaction"

// Sources of user redaction rules, as status and doctor show them.
const (
	userRedactionSourceAll  = "user:all"
	userRedactionSourceRepo = "user:repo"
)

// Scanner names, as the settings keys spell them.
const (
	scannerBetterleaks = "betterleaks"
	scannerGoredact    = "goredact"
)

// userRedactionRules is what one user_redaction entry may set: the additive
// subset of RedactionSettings. openai_privacy_filter runs a program and is
// refused; image handling is not redaction and stays per repository.
type userRedactionRules struct {
	PII              *PIISettings      `json:"pii,omitempty"`
	CustomRedactions map[string]string `json:"custom_redactions,omitempty"`
	Betterleaks      *ScannerSettings  `json:"betterleaks,omitempty"`
	Goredact         *ScannerSettings  `json:"goredact,omitempty"`
}

// userRedactionEntry is one applied entry and where it came from.
type userRedactionEntry struct {
	// Source is userRedactionSourceAll, or "user:repo <key>".
	Source string
	Rules  *userRedactionRules
}

// UserRedactionPattern is one user pattern, labeled with its source.
type UserRedactionPattern struct {
	Source  string
	Label   string
	Pattern string
}

// UserRedaction is the developer's rule set for one repository (or for no
// repository), resolved from the user settings file.
type UserRedaction struct {
	entries []userRedactionEntry
	// Rejections are the parts of user_redaction that were not applied, one
	// human-readable line each.
	Rejections []string
	// Unloaded is non-nil when a rule the developer wrote is not in effect:
	// a malformed entry, or a user settings file that may declare
	// user_redaction but could not be read. Redaction consumers treat it as
	// they treat a repository's unloadable rules, failing closed where output
	// leaves the machine.
	Unloaded error
	// Ignored is non-nil when the user settings file is a symlink, which
	// settings reads refuse to follow. The file is skipped, as it is for
	// every other user setting, so no user rule applies, but redaction is
	// not blocked: the repository's and the built-in rules still run.
	Ignored error
}

// userRedactionBlock is the outer shape of the block, decoded strictly.
type userRedactionBlock struct {
	All   json.RawMessage            `json:"all,omitempty"`
	Repos map[string]json.RawMessage `json:"repos,omitempty"`
}

// LoadUserRedactionHere resolves the user rule set for the current worktree:
// the `all` entry, then every `repos` entry naming this repository (keys
// matched as the `repos` block matches them). Never fails: problems are
// recorded in Rejections, Unloaded and Ignored.
//
// Only "not a git repository" means outside any repository, which yields
// `all` alone. Any other failure to resolve the worktree (missing git, dubious
// ownership, a bare repository) leaves `all` applied but fails closed when
// `repos` entries exist, since one of them may name this repository.
func LoadUserRedactionHere(ctx context.Context) *UserRedaction {
	root, err := paths.WorktreeRoot(context.WithoutCancel(ctx))
	if err != nil {
		root = ""
		if errors.Is(err, paths.ErrNotARepository) {
			err = nil
		}
	}
	return loadUserRedaction(ctx, root, err)
}

func loadUserRedaction(ctx context.Context, worktreeRoot string, rootErr error) *UserRedaction {
	ur := &UserRedaction{}
	us, err := usersettings.Load(ctx)
	if err != nil {
		// A symlinked file is skipped, as loadUserOverlay skips it for
		// global_enable, preferences and repos: settings reads refuse to
		// follow the link, so nothing in the file is known, and treating it
		// as unloaded rules would block every doctor bundle and session
		// intent on a dotfile-managed machine. Redaction proceeds with the
		// repository's and the built-in rules, and status and doctor say the
		// user rules are not applied.
		if errors.Is(err, osroot.ErrSymlinkedPath) {
			ur.Ignored = err
			ur.reject(ctx, fmt.Sprintf("%s: not checked, the user settings file is skipped (%v), so any rules there are not applied", userRedactionKey, err))
			return ur
		}
		if usersettings.DeclaresBlock(userRedactionKey) {
			ur.fail(ctx, fmt.Errorf("%s: user settings unreadable: %w", userRedactionKey, err))
		}
		return ur
	}
	raw, ok := us.Block(userRedactionKey)
	if !ok || usersettings.IsJSONNull(raw) {
		return ur
	}
	var block userRedactionBlock
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&block); err != nil {
		ur.fail(ctx, fmt.Errorf("%s: must be an object with \"all\" and \"repos\": %w", userRedactionKey, err))
		return ur
	}

	if rules, err := ur.decodeEntry(ctx, userRedactionKey+".all", block.All); err != nil {
		ur.fail(ctx, err)
	} else if rules != nil {
		ur.entries = append(ur.entries, userRedactionEntry{Source: userRedactionSourceAll, Rules: rules})
	}

	if rootErr != nil && len(block.Repos) > 0 {
		ur.fail(ctx, fmt.Errorf("%s.repos: cannot tell which repository this is: %w", userRedactionKey, rootErr))
	}
	repoKeys, originErr := userRedactionRepoKeys(ctx, block.Repos, worktreeRoot)
	if originErr != nil {
		ur.fail(ctx, fmt.Errorf("%s.repos: origin-keyed entries not applied, the origin could not be read: %w", userRedactionKey, originErr))
	}
	for _, key := range repoKeys {
		name := fmt.Sprintf("%s.repos[%q]", userRedactionKey, key)
		rules, err := ur.decodeEntry(ctx, name, block.Repos[key])
		if err != nil {
			ur.fail(ctx, err)
			continue
		}
		if rules != nil {
			ur.entries = append(ur.entries, userRedactionEntry{Source: userRedactionSourceRepo + " " + DisplayKey(key), Rules: rules})
		}
	}
	return ur
}

// userRedactionRepoKeys returns the keys of repos that name worktreeRoot, in a
// stable order. A folder key covers the repositories beneath it, and, as in
// `repos`, another worktree of the same clone (the main checkout or a linked
// worktree placed outside the folder, as the Codex app does). The worktree
// list comes from the repository's own git directory, which `repos` trusts
// only for rules that turn recording off; these rules only ever add
// redaction, so a sibling match can only redact more.
//
// The error is set when the origin could not be read and an origin key might
// name this repository; path and folder keys still match. An origin that was
// read but names no forge repository is not an error: no origin key can match
// it.
func userRedactionRepoKeys(ctx context.Context, repos map[string]json.RawMessage, worktreeRoot string) ([]string, error) {
	if len(repos) == 0 || worktreeRoot == "" {
		return nil, nil
	}
	originKeys, err := originKeysCached(ctx, worktreeRoot)
	var originErr error
	// An origin read but naming no forge repository can match no origin key.
	if err != nil && !errors.Is(err, usersettings.ErrOriginNotNormalizable) {
		originKeys = nil
		for key := range repos {
			if !usersettings.IsFolderKey(key) && !IsPathKey(key) {
				originErr = err
				break
			}
		}
	}
	var matched []repoMatch
	for key := range repos {
		if usersettings.IsFolderKey(key) && !usersettings.NamesWorktreeOfClone(ctx, key, worktreeRoot) {
			if depth, ok := usersettings.FolderCovers(key, worktreeRoot); ok {
				matched = append(matched, repoMatch{key: key, group: repoKeyFolder, depth: depth})
			} else if depth, ok := usersettings.FolderCoversSibling(ctx, key, worktreeRoot); ok {
				matched = append(matched, repoMatch{key: key, group: repoKeyFolder, depth: depth, sibling: true})
			}
			continue
		}
		if group, ok := repoKeyMatchGroup(ctx, key, originKeys, worktreeRoot); ok {
			matched = append(matched, repoMatch{key: key, group: group})
		}
	}
	rankSiblingFolders(matched)
	slices.SortFunc(matched, compareRepoMatches)
	keys := make([]string, 0, len(matched))
	for _, m := range matched {
		keys = append(keys, m.key)
	}
	return keys, originErr
}

// decodeEntry strictly decodes one entry. An error means the entry is not
// applied at all and redaction must fail closed. An invalid pattern is
// dropped from the entry and fails closed on its own. A scanner the entry tries to
// turn off is dropped from it with a recorded reason, and the rest applies:
// refusing to narrow coverage loses none of the developer's rules.
func (ur *UserRedaction) decodeEntry(ctx context.Context, name string, raw json.RawMessage) (*userRedactionRules, error) {
	if len(raw) == 0 || usersettings.IsJSONNull(raw) {
		return nil, nil //nolint:nilnil // nil is the documented "entry unset" value
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, fmt.Errorf("%s: must be an object: %w", name, err)
	}
	if _, ok := keys["openai_privacy_filter"]; ok {
		return nil, fmt.Errorf("%s: openai_privacy_filter is not allowed here, because its command runs a program; set it in .entire/settings.local.json", name)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var rules userRedactionRules
	if err := decoder.Decode(&rules); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	// A pattern redact would skip is dropped and fails closed, as an invalid
	// repository inline rule does; the entry's other rules still apply, so
	// one typo does not leave pushed content without the developer's
	// valid patterns.
	var pii map[string]string
	if rules.PII != nil {
		pii = rules.PII.CustomPatterns
	}
	for _, group := range []struct {
		key      string
		patterns map[string]string
	}{{"custom_redactions", rules.CustomRedactions}, {"pii.custom_patterns", pii}} {
		for _, label := range sortedLabels(group.patterns) {
			if err := redact.ValidatePattern(group.patterns[label]); err != nil {
				ur.fail(ctx, fmt.Errorf("%s: %s[%q]: pattern not applied: %w", name, group.key, label, err))
				delete(group.patterns, label)
			}
		}
	}
	ur.normalizePII(ctx, name, keys["pii"], &rules)
	for _, sc := range []struct {
		label string
		field **ScannerSettings
	}{{scannerBetterleaks, &rules.Betterleaks}, {scannerGoredact, &rules.Goredact}} {
		if s := *sc.field; s != nil && s.Enabled != nil && !*s.Enabled {
			ur.reject(ctx, fmt.Sprintf("%s: %s.enabled=false is ignored; user settings can turn a scanner on but never off", name, sc.label))
			*sc.field = nil
		}
	}
	return &rules, nil
}

// normalizePII makes an entry's pii block additive, recording every part of
// it that has no effect. Its custom_patterns always apply: a block that does
// not set "enabled": true turns PII detection on for those patterns alone,
// with none of the built-in categories. A category set false cannot turn
// that category off (the repository's settings or another entry may turn it
// on), and without "enabled": true a category or "enabled": false does
// nothing.
func (ur *UserRedaction) normalizePII(ctx context.Context, name string, raw json.RawMessage, rules *userRedactionRules) {
	p := rules.PII
	if p == nil {
		return
	}
	var set map[string]json.RawMessage
	if err := json.Unmarshal(raw, &set); err != nil {
		set = nil // decoded above, so this cannot fail; treat as no explicit keys
	}
	categories := []struct {
		key   string
		value *bool
	}{{"email", p.Email}, {"phone", p.Phone}, {"address", p.Address}, {"ip", p.IP}}
	if p.Enabled {
		for _, c := range categories {
			if c.value != nil && !*c.value {
				ur.reject(ctx, fmt.Sprintf("%s: pii.%s=false has no effect; user settings can turn a PII category on but never off", name, c.key))
			}
		}
		return
	}
	if _, ok := set["enabled"]; ok {
		ur.reject(ctx, name+": pii.enabled=false is ignored; user settings can turn PII detection on but never off")
	}
	for _, c := range categories {
		if c.value != nil {
			ur.reject(ctx, fmt.Sprintf(`%s: pii.%s has no effect without "enabled": true`, name, c.key))
		}
	}
	if len(p.CustomPatterns) == 0 {
		rules.PII = nil
		return
	}
	off := false
	rules.PII = &PIISettings{Enabled: true, Email: &off, Phone: &off, Address: &off, IP: &off, CustomPatterns: p.CustomPatterns}
}

func (ur *UserRedaction) reject(ctx context.Context, reason string) {
	ur.Rejections = append(ur.Rejections, reason)
	logging.Debug(ctx, "user_redaction entry partly ignored", slog.String("reason", reason))
}

// fail records a rejected entry and makes the rule set fail closed, keeping
// err's chain in Unloaded.
func (ur *UserRedaction) fail(ctx context.Context, err error) {
	ur.reject(ctx, err.Error())
	ur.Unloaded = errors.Join(ur.Unloaded, err)
}

// Empty reports whether no user rule applies.
func (ur *UserRedaction) Empty() bool {
	return ur == nil || len(ur.entries) == 0
}

// CustomRedactions returns every user custom_redactions pattern, sorted by
// source then label.
func (ur *UserRedaction) CustomRedactions() []UserRedactionPattern {
	if ur == nil {
		return nil
	}
	var out []UserRedactionPattern
	for _, e := range ur.entries {
		out = append(out, sortedPatterns(e.Source, e.Rules.CustomRedactions)...)
	}
	return out
}

// PIIEnabled reports whether any applied entry turns PII detection on.
func (ur *UserRedaction) PIIEnabled() bool {
	if ur == nil {
		return false
	}
	for _, e := range ur.entries {
		if e.Rules.PII != nil && e.Rules.PII.Enabled {
			return true
		}
	}
	return false
}

// PIICategories ORs the categories (PIISettings.Categories) of every entry
// that turns PII on.
func (ur *UserRedaction) PIICategories() (email, phone, address, ip bool) {
	if ur == nil {
		return false, false, false, false
	}
	for _, e := range ur.entries {
		p := e.Rules.PII
		if p == nil || !p.Enabled {
			continue
		}
		em, ph, ad, i := p.Categories()
		email, phone, address, ip = email || em, phone || ph, address || ad, ip || i
	}
	return email, phone, address, ip
}

// PIIPatterns returns the custom PII patterns of every entry that turns PII
// on, sorted by source then label.
func (ur *UserRedaction) PIIPatterns() []UserRedactionPattern {
	if ur == nil {
		return nil
	}
	var out []UserRedactionPattern
	for _, e := range ur.entries {
		if p := e.Rules.PII; p != nil && p.Enabled {
			out = append(out, sortedPatterns(e.Source, p.CustomPatterns)...)
		}
	}
	return out
}

// EnablesBetterleaks and EnablesGoredact report whether any entry turns that
// scanner on. A user entry can only add a scanner; see decodeEntry.
func (ur *UserRedaction) EnablesBetterleaks() bool {
	return ur.enablesScanner(func(r *userRedactionRules) *ScannerSettings { return r.Betterleaks })
}

// EnablesGoredact: see EnablesBetterleaks.
func (ur *UserRedaction) EnablesGoredact() bool {
	return ur.enablesScanner(func(r *userRedactionRules) *ScannerSettings { return r.Goredact })
}

func (ur *UserRedaction) enablesScanner(field func(*userRedactionRules) *ScannerSettings) bool {
	if ur == nil {
		return false
	}
	for _, e := range ur.entries {
		if s := field(e.Rules); s != nil && s.Enabled != nil && *s.Enabled {
			return true
		}
	}
	return false
}

// RedactionRuleSetSummary is one rule set in effect and what it adds, for
// status and doctor. Patterns are counted, never printed.
type RedactionRuleSetSummary struct {
	Source string `json:"source"`
	Rules  string `json:"rules"`
}

// RedactionRuleSetSourceRepo is the source of the repository's own rules.
const RedactionRuleSetSourceRepo = "repo"

// Summary describes each applied entry.
func (ur *UserRedaction) Summary() []RedactionRuleSetSummary {
	if ur == nil {
		return nil
	}
	out := make([]RedactionRuleSetSummary, 0, len(ur.entries))
	for _, e := range ur.entries {
		out = append(out, RedactionRuleSetSummary{Source: e.Source, Rules: describeRedactionRules(e.Rules.CustomRedactions, e.Rules.PII, e.Rules.Betterleaks, e.Rules.Goredact)})
	}
	return out
}

// RepoRedactionSummary describes the repository's settings-file rules in the
// same form as UserRedaction.Summary.
func (s *EntireSettings) RepoRedactionSummary() RedactionRuleSetSummary {
	sum := RedactionRuleSetSummary{Source: RedactionRuleSetSourceRepo}
	if s == nil || s.Redaction == nil {
		sum.Rules = describeRedactionRules(nil, nil, nil, nil)
	} else {
		r := s.Redaction
		sum.Rules = describeRedactionRules(r.CustomRedactions, r.PII, r.Betterleaks, r.Goredact)
		if !s.BetterleaksEnabled() {
			sum.Rules += ", betterleaks off"
		}
	}
	sum.Rules += " (rule packs in .entire/redactors/ not listed)"
	return sum
}

func describeRedactionRules(custom map[string]string, pii *PIISettings, betterleaks, goredact *ScannerSettings) string {
	var parts []string
	if n := len(custom); n > 0 {
		parts = append(parts, fmt.Sprintf("%d custom pattern(s)", n))
	}
	if pii != nil && pii.Enabled {
		email, phone, address, ip := pii.Categories()
		var cats []string
		for _, c := range []struct {
			name string
			on   bool
		}{{"email", email}, {"phone", phone}, {"address", address}, {"ip", ip}} {
			if c.on {
				cats = append(cats, c.name)
			}
		}
		var desc string
		n := len(pii.CustomPatterns)
		switch {
		case len(cats) == 0 && n > 0:
			desc = fmt.Sprintf("%d PII pattern(s)", n)
		case n > 0:
			desc = "PII (" + strings.Join(cats, ", ") + ")" + fmt.Sprintf(" + %d PII pattern(s)", n)
		default:
			desc = "PII (" + strings.Join(cats, ", ") + ")"
		}
		parts = append(parts, desc)
	}
	for _, sc := range []struct {
		name string
		s    *ScannerSettings
	}{{scannerBetterleaks, betterleaks}, {scannerGoredact, goredact}} {
		if sc.s != nil && sc.s.Enabled != nil && *sc.s.Enabled {
			parts = append(parts, sc.name+" on")
		}
	}
	if len(parts) == 0 {
		return "built-in rules only"
	}
	return strings.Join(parts, ", ")
}

func sortedLabels(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

func sortedPatterns(source string, m map[string]string) []UserRedactionPattern {
	labels := sortedLabels(m)
	out := make([]UserRedactionPattern, 0, len(labels))
	for _, label := range labels {
		out = append(out, UserRedactionPattern{Source: source, Label: label, Pattern: m[label]})
	}
	return out
}
