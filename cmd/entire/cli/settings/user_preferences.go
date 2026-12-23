package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// The user settings file (~/.config/entire/settings.json) carries two blocks
// this package owns. usersettings decodes the blocks whose contents it owns
// and hands these back as raw JSON, because their types live here and it
// cannot import this package.
//
//	preferences   machine-wide developer defaults           (UserPreferences)
//	repos         the same shape per repository, keyed by normalized origin
//	              or absolute worktree path
//
// Precedence, lowest to highest:
//
//	.entire/settings.json → clone preferences → preferences → repos[<origin>] →
//	repos[<sibling worktree path>] → repos[<this worktree path>] → .entire/settings.local.json
//
// disable_session_intent is the exception: a true in .entire/settings.json
// wins over every later layer. See resolveSessionIntent. overlap_check is
// another: only this tier turns it on, and a false in either .entire file
// wins. See resolveOverlapCheck.
//
// A failure in one of these blocks drops just that block, with the reason
// recorded for the consumer to report — a review preference must never be able
// to switch tracking off.
const (
	userPreferencesBlock = "preferences"
	userReposBlock       = "repos"
)

// UserPreferences is the allowlist of settings a developer may set for
// themselves, machine-wide (`preferences`) or per repository (`repos`).
//
// Every key here is one whose value is the developer's own business — which
// agents review, whether telemetry is on, how verbose the log is. The
// allowlist IS the boundary: an unknown key rejects the block rather than
// being merged, so widening what may live here is a deliberate edit to this
// struct and not something a settings file can do on its own.
type UserPreferences struct {
	Telemetry             *bool                          `json:"telemetry,omitempty"`
	LogLevel              string                         `json:"log_level,omitempty"`
	ReviewProfiles        map[string]ReviewProfileConfig `json:"review_profiles,omitempty"`
	ReviewDefaultProfile  string                         `json:"review_default_profile,omitempty"`
	ReviewFixAgent        string                         `json:"review_fix_agent,omitempty"`
	SummaryGeneration     *SummaryGenerationSettings     `json:"summary_generation,omitempty"`
	SummaryTimeoutSeconds int                            `json:"summary_timeout_seconds,omitempty"`

	// Enabled is "did this developer turn Entire on here", which is a fact
	// about a person and a repository and never about one worktree of it.
	// Pointer-shaped so an absent key stays distinguishable from an explicit
	// false: IsSetUpAny has to tell "never configured" from "configured off",
	// and a bool would collapse them.
	Enabled *bool `json:"enabled,omitempty"`

	// CheckpointRemote is where this repository's transcripts go. Typed rather
	// than reached through StrategyOptions, which is a map[string]any and so
	// would accept any key at all — the allowlist is the boundary, and a
	// free-form map inside it is a hole in that boundary. Applied into
	// StrategyOptions so every existing reader is unchanged.
	CheckpointRemote *CheckpointRemoteConfig `json:"checkpoint_remote,omitempty"`

	// Checkpoints is the developer's default checkpoint backend, the same
	// shape as the project file's block. Read only from `preferences`, and
	// only by LoadCheckpointsConfig, below both settings files: a repository
	// whose settings pin a backend keeps it.
	Checkpoints *CheckpointsConfig `json:"checkpoints,omitempty"`

	// DisableSessionIntent is this developer's session intent opt-out, for
	// every repository (`preferences`) or one (`repos`). Pointer-shaped so a
	// repository's false can turn intent back on over a machine-wide true.
	// See resolveSessionIntent.
	DisableSessionIntent *bool `json:"disable_session_intent,omitempty"`

	// OverlapCheck turns on the overlap check, which puts other people's
	// session intents into this developer's agent context. That is why it is
	// read only from this tier, which a repository cannot write: the
	// repository's own files may turn it off but never on. See
	// resolveOverlapCheck.
	OverlapCheck *bool `json:"overlap_check,omitempty"`

	// OverlapCheckMaxSessions is how many other sessions one overlap check
	// shows at most. Only this tier may raise it above the default; see
	// resolveOverlapCheckMaxSessions.
	OverlapCheckMaxSessions int `json:"overlap_check_max_sessions,omitempty"`
}

// userOverlay is everything the user tier contributes to one settings load.
type userOverlay struct {
	// globalEnable is the top-level `global_enable` key `entire enable
	// --global` writes; false when absent, null, or not a boolean.
	globalEnable bool
	// recordOrgs is the org rule (`record_orgs`); see orgRuleExcludes.
	recordOrgs   []string
	recordOrgsOK bool
	preferences  *UserPreferences
	repos        map[string]json.RawMessage
	// repeatedRepos holds the `repos` keys the file holds more than once, of
	// which repos keeps only the last.
	repeatedRepos map[string]bool
	rejections    []string
	// sessionIntentUnknown says why a block that may hold the session intent
	// opt-out could not be read, so the opt-out has to be assumed; "" when
	// nothing was lost.
	sessionIntentUnknown string
	// overlapCheckUnknown says why part of the user tier that may hold this
	// person's overlap_check: false here could not be read, so the check has
	// to stay off; "" when nothing was lost. Unlike sessionIntentUnknown it
	// does not look inside a rejected block.
	overlapCheckUnknown string
}

// loadUserOverlay reads the user settings file. An unreadable or invalid file
// yields an empty overlay rather than failing the load: a repository must keep
// loading its own settings regardless of the state of a machine-wide file, and
// `entire status` reports that file separately. A bad preference block is
// dropped on its own, with the reason recorded.
func loadUserOverlay(ctx context.Context) userOverlay {
	var overlay userOverlay
	us, err := usersettings.Load(ctx)
	if err != nil {
		logging.Debug(ctx, "user settings unreadable; skipping user tier",
			slog.String("error", err.Error()))
		overlay.sessionIntentUnknown = "it could not be read"
		overlay.overlapCheckUnknown = overlay.sessionIntentUnknown
		return overlay
	}
	if enabled, err := decodeGlobalEnable(us); err != nil {
		overlay.reject(ctx, usersettings.GlobalEnableKey+": must be true or false")
	} else {
		overlay.globalEnable = enabled
	}
	overlay.loadRecordOrgs(ctx, us)
	if raw, ok := us.Block(userPreferencesBlock); ok {
		prefs, err := decodeUserPreferences(raw)
		if err != nil {
			overlay.reject(ctx, fmt.Sprintf("%s: %v", userPreferencesBlock, err))
			overlay.noteRejectedOptOut(userPreferencesBlock, raw)
		} else {
			overlay.preferences = overlay.withoutPerRepoKeys(ctx, prefs)
		}
	}
	if raw, ok := us.Block(userReposBlock); ok && !usersettings.IsJSONNull(raw) {
		var repos map[string]json.RawMessage
		if err := json.Unmarshal(raw, &repos); err != nil {
			overlay.reject(ctx, fmt.Sprintf("%s: must be an object keyed by forge/owner/repo, host/owner/repo, or absolute path: %v", userReposBlock, err))
			overlay.noteRejectedOptOut(userReposBlock, nil)
		} else {
			overlay.repos = repos
			if members, err := jsonutil.ObjectMembers(raw); err == nil {
				overlay.repeatedRepos = usersettings.RepeatedKeys(members)
			}
		}
	}
	// The decoder keeps only the last of a repeated block, so a false in an
	// earlier one would be lost.
	for _, block := range []string{userPreferencesBlock, userReposBlock} {
		if us.Repeats(block) {
			overlay.noteUnknown(block+" appears more than once, which may turn it off", false)
		}
	}
	return overlay
}

// withoutPerRepoKeys drops the keys `preferences` must not carry, each on its
// own with a reported reason, so the rest of the block still applies. Whether
// Entire is on would make every repository on the machine read as set up, and
// a checkpoint_remote would route every repository's transcripts to one store;
// both are per-repository facts and are read only from `repos`.
func (o *userOverlay) withoutPerRepoKeys(ctx context.Context, prefs *UserPreferences) *UserPreferences {
	if prefs == nil {
		return nil
	}
	if prefs.Enabled != nil {
		o.reject(ctx, fmt.Sprintf("%s: enabled is not read here; set it for one repository under %s, or run `entire enable --global` to set %s",
			userPreferencesBlock, userReposBlock, usersettings.GlobalEnableKey))
		prefs.Enabled = nil
	}
	if prefs.CheckpointRemote != nil {
		o.reject(ctx, fmt.Sprintf("%s: checkpoint_remote is not read here; set it for one repository under %s",
			userPreferencesBlock, userReposBlock))
		prefs.CheckpointRemote = nil
	}
	return prefs
}

// reject records a dropped block for the consumers that surface it. Debug, not
// Warn: settings.Load is uncached and runs several times per command, so a
// Warn here prints the same line once per Load, raw on stderr, before any
// logger is initialized.
func (o *userOverlay) reject(ctx context.Context, reason string) {
	o.rejections = append(o.rejections, reason)
	logging.Debug(ctx, "user settings block ignored",
		slog.String("file", usersettings.Path()),
		slog.String("reason", reason))
}

// decodeUserPreferences strictly decodes one preferences object. A JSON null
// is "unset". Cross-field validation (a summary model without a provider) is
// deferred to the merged result, as it is for the project and local files —
// the provider may legitimately come from another layer.
func decodeUserPreferences(raw json.RawMessage) (*UserPreferences, error) {
	if usersettings.IsJSONNull(raw) {
		return nil, nil //nolint:nilnil // nil is the documented "block unset" value, not an error
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var prefs UserPreferences
	if err := decoder.Decode(&prefs); err != nil {
		return nil, err //nolint:wrapcheck // the caller prefixes the block name
	}
	if prefs.SummaryTimeoutSeconds < 0 {
		return nil, fmt.Errorf("summary_timeout_seconds must be greater than or equal to 0 (got %d)", prefs.SummaryTimeoutSeconds)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err //nolint:wrapcheck // the caller prefixes the block name
	}
	disabled, set, err := sessionIntentOptOut(obj)
	if err != nil {
		return nil, err
	}
	if set {
		prefs.DisableSessionIntent = &disabled
	}
	overlapOn, set, err := overlapCheckChoice(raw)
	if err != nil {
		return nil, err
	}
	if set {
		prefs.OverlapCheck = &overlapOn
	}
	return &prefs, nil
}

// repoKeyGroup orders the kinds of `repos` key that can name one repository.
// Groups apply in ascending order, so a later group overrides an earlier one
// field by field.
type repoKeyGroup int

const (
	// repoKeyFolder is a folder rule (a path key ending in a separator): it
	// covers every repository under the folder, so it applies before any
	// key naming this repository, the closest folder last.
	repoKeyFolder repoKeyGroup = iota
	// repoKeyOrigin is a normalized origin: it names every clone of the
	// repository, so it is the least specific and applies first.
	repoKeyOrigin
	// repoKeySiblingPath is the path of another worktree of this clone,
	// which names every worktree sharing its git common directory.
	repoKeySiblingPath
	// repoKeyExactPath is this worktree's own path, the most specific key.
	repoKeyExactPath
)

// repoMatch is one `repos` entry that names this worktree.
type repoMatch struct {
	key   string
	group repoKeyGroup
	depth int // folder rules: length of the matching folder path
	// sibling marks a folder rule that covers only another worktree of
	// this clone.
	sibling bool
	prefs   *UserPreferences
}

// repoPreferences returns the decoded preferences of the `repos` entries that
// name this worktree, in the order they apply. See repoMatches.
func (o *userOverlay) repoPreferences(ctx context.Context, worktreeRoot string) []*UserPreferences {
	return matchPreferences(o.repoMatches(ctx, worktreeRoot))
}

// matchPreferences is the preferences of matches, in order.
func matchPreferences(matches []repoMatch) []*UserPreferences {
	if len(matches) == 0 {
		return nil
	}
	prefs := make([]*UserPreferences, 0, len(matches))
	for _, m := range matches {
		prefs = append(prefs, m.prefs)
	}
	return prefs
}

// siblingFolderPenalty ranks a folder rule that covers only a sibling worktree
// below every folder rule covering this worktree that does not also contain it
// (depths are path lengths). See rankSiblingFolders.
const siblingFolderPenalty = 1 << 20

// repoMatches returns the `repos` entries that name this worktree, each decoded
// like `preferences`. An entry is keyed either by a normalized origin
// (forge/owner/repo for recognized Entire forges, otherwise host/owner/repo,
// derived from every fetch and push URL of `origin`) or by an absolute
// worktree path. Nothing is resolved unless the block has entries, so a user
// file without `repos` costs no git reads at all.
//
// Several entries can match one repository (an origin with two URLs, or a path
// and an origin). They apply from least to most specific: folder rules (keys
// ending in a separator, covering every repository under the folder; the
// closest folder last), then origin keys,
// then paths of sibling worktrees of this clone, then this worktree's exact
// path; within a group, in sorted key order. The order of keys in the file
// never matters, and neither does how a path is spelled (`~/x` and `/home/u/x`
// are the same group). Entries that fail to decode are dropped individually.
func (o *userOverlay) repoMatches(ctx context.Context, worktreeRoot string) []repoMatch {
	if len(o.repos) == 0 || worktreeRoot == "" {
		return nil
	}
	originKeys, err := originKeysCached(ctx, worktreeRoot)
	if err != nil {
		// Present but unnormalizable, or unreadable: fall back to matching by
		// path. Treating this as "no origin" would silently drop an entry the
		// user can see in their own file.
		logging.Debug(ctx, "repos: origin keys unavailable; matching by path only",
			slog.String("error", err.Error()))
		originKeys = nil
		if !errors.Is(err, usersettings.ErrOriginNotNormalizable) {
			o.noteUnmatchedOriginOptOuts()
		}
	}

	var matched []repoMatch
	var rejected []string
	for name, raw := range o.repos {
		group, depth := repoKeyFolder, 0
		var ok, siblingOnly bool
		if usersettings.IsFolderKey(name) && !usersettings.NamesWorktreeOfClone(ctx, name, worktreeRoot) {
			depth, ok = usersettings.FolderCovers(name, worktreeRoot)
			if !ok {
				depth, ok = usersettings.FolderCoversSibling(ctx, name, worktreeRoot)
				siblingOnly = ok
			}
		} else {
			group, ok = repoKeyMatchGroup(ctx, name, originKeys, worktreeRoot)
		}
		if !ok {
			continue
		}
		if o.repeatedRepos[name] {
			o.noteUnknown(fmt.Sprintf("%s[%q] appears more than once, which may turn it off", userReposBlock, name), false)
		}
		prefs, err := decodeUserPreferences(raw)
		if err != nil {
			rejected = append(rejected, fmt.Sprintf("%s[%q]: %v", userReposBlock, name, err))
			o.noteRejectedOptOut(fmt.Sprintf("%s[%q]", userReposBlock, name), raw)
			continue
		}
		if prefs != nil && prefs.Checkpoints != nil {
			rejected = append(rejected, fmt.Sprintf("%s[%q]: checkpoints is not read here; set it under %s", userReposBlock, name, userPreferencesBlock))
			prefs.Checkpoints = nil
		}
		if siblingOnly {
			prefs = siblingFolderPrefs(prefs)
		}
		if prefs != nil {
			matched = append(matched, repoMatch{key: name, group: group, depth: depth, sibling: siblingOnly, prefs: prefs})
		}
	}
	rankSiblingFolders(matched)
	slices.SortFunc(matched, compareRepoMatches)
	// Sorted so the reported reasons do not follow map order.
	slices.Sort(rejected)
	for _, reason := range rejected {
		o.reject(ctx, reason)
	}
	return matched
}

// siblingFolderPrefs is what a folder rule covering only another worktree of
// this clone applies here: it turns things off, never on, because the worktree
// list comes from the repository's own git directory (see
// rankSiblingFolders). A rule with enabled:false applies whole (the resolvers
// still skip what it would turn on); otherwise it carries only a session
// intent opt-out and an overlap check off. Nil means the rule is skipped.
func siblingFolderPrefs(prefs *UserPreferences) *UserPreferences {
	switch {
	case prefs == nil:
		return nil
	case prefs.Enabled != nil && !*prefs.Enabled:
		return prefs
	}
	var off UserPreferences
	if d := prefs.DisableSessionIntent; d != nil && *d {
		off.DisableSessionIntent = d
	}
	if o := prefs.OverlapCheck; o != nil && !*o {
		off.OverlapCheck = o
	}
	if off.DisableSessionIntent == nil && off.OverlapCheck == nil {
		return nil
	}
	return &off
}

// noteRejectedOptOut records a block Entire rejected that may carry the
// session intent opt-out or an overlap_check false. A nil raw is a block that
// is not an object at all.
func (o *userOverlay) noteRejectedOptOut(block string, raw json.RawMessage) {
	o.noteUnknown("Entire rejects "+block+", which may turn it off", raw == nil || mayDisableSessionIntent(raw))
}

// noteUnmatchedOriginOptOuts handles an origin that could not be read: an
// origin-keyed entry may name this repository and carry its session intent
// opt-out or an overlap_check false, and skipping it would send intents the
// developer turned off, or fetch other people's they turned off.
func (o *userOverlay) noteUnmatchedOriginOptOuts() {
	for _, name := range slices.Sorted(maps.Keys(o.repos)) {
		if !IsPathKey(name) {
			reason := fmt.Sprintf("this repository's origin could not be read to match %s[%q]", userReposBlock, name)
			o.noteUnknown(reason, mayDisableSessionIntent(o.repos[name]))
		}
	}
}

// noteUnknown records the first reason each setting has to assume its off
// value: always for the overlap check, and for session intent only when
// mayDisableIntent.
func (o *userOverlay) noteUnknown(reason string, mayDisableIntent bool) {
	if o.overlapCheckUnknown == "" {
		o.overlapCheckUnknown = reason
	}
	if o.sessionIntentUnknown == "" && mayDisableIntent {
		o.sessionIntentUnknown = reason
	}
}

// compareRepoMatches orders matches by group, then depth (closest last).
func compareRepoMatches(a, b repoMatch) int {
	if a.group != b.group {
		return int(a.group) - int(b.group)
	}
	if a.depth != b.depth {
		return a.depth - b.depth
	}
	if a.sibling != b.sibling {
		// Equal depth after rankSiblingFolders: the sibling rule is
		// the deeper one, so it applies last.
		if a.sibling {
			return 1
		}
		return -1
	}
	return strings.Compare(a.key, b.key)
}

// rankSiblingFolders places each sibling-only folder rule just above the
// deepest folder rule covering this worktree that also contains the sibling
// rule's folder (that rule is broader, so the deeper exclusion wins), and
// below every other folder rule covering this worktree, such as one naming
// where a tool keeps its worktrees. Folders covering this worktree form one
// ancestor chain, so the containing ones are exactly the shallowest.
func rankSiblingFolders(matched []repoMatch) {
	for i := range matched {
		s := &matched[i]
		if !s.sibling {
			continue
		}
		folder, err := usersettings.ExpandTilde(s.key)
		best := -1
		for _, n := range matched {
			if err != nil || n.sibling || n.group != repoKeyFolder || n.depth <= best {
				continue
			}
			if _, ok := usersettings.FolderCovers(n.key, folder); ok {
				best = n.depth
			}
		}
		if best >= 0 {
			s.depth = best
		} else {
			s.depth -= siblingFolderPenalty
		}
	}
}

// RepoEnabledConflict reports an origin-keyed and a path-keyed `repos` entry
// that both name this repository and disagree on `enabled`, or ok=false when
// there is none. The path entry wins (see repoMatches), but a developer who
// wrote both probably expects one of them to be in force, so `entire status`
// names them.
func RepoEnabledConflict(ctx context.Context, worktreeRoot string) (originKey, pathKey string, ok bool) {
	overlay := loadUserOverlay(ctx)
	var origin, path *repoMatch
	for _, m := range overlay.repoMatches(ctx, worktreeRoot) {
		if m.prefs.Enabled == nil || m.group == repoKeyFolder {
			continue
		}
		if m.group == repoKeyOrigin {
			origin = &m
		} else {
			path = &m
		}
	}
	if origin == nil || path == nil || *origin.prefs.Enabled == *path.prefs.Enabled {
		return "", "", false
	}
	return origin.key, path.key, true
}

// originKeysByRoot memoizes usersettings.OriginKeys for the process lifetime.
//
// settings.Load has no caching of its own and runs ~5 times per hook, and
// resolving origin keys shells out to git twice (fetch + push URLs) — so once a
// repository has a `repos` block, an unmemoized resolve turns two subprocess
// spawns into ten per hook. A repository's origin URLs cannot change inside a
// single short-lived hook process. Only successful determinations are cached;
// an error means "could not read the remote config" and may be transient.
//
// Same shape, and the same long-lived-process caveat, as versionedPaths in
// opf_command_trust.go.
type originKeysResult struct {
	keys []string
}

var (
	originKeysMu     sync.Mutex
	originKeysByRoot = map[string]originKeysResult{}
)

// ClearOriginKeyCache drops the memoized origin keys. Tests that change a
// repository's remotes within one process must call it; every other
// process-wide cache in this codebase ships the same seam.
func ClearOriginKeyCache() {
	originKeysMu.Lock()
	defer originKeysMu.Unlock()
	clear(originKeysByRoot)
	usersettings.ClearCommonDirCache()
}

// primaryOriginKeyCached is usersettings.PrimaryOriginKey, memoized like
// originKeysCached.
func primaryOriginKeyCached(ctx context.Context, worktreeRoot string) (string, error) {
	keys, err := keysCached(filepath.Clean(worktreeRoot)+"\x00primary", func() ([]string, error) {
		key, err := usersettings.PrimaryOriginKey(ctx, worktreeRoot)
		return []string{key}, err //nolint:wrapcheck // the caller logs it and grants nothing
	})
	if err != nil || len(keys) == 0 {
		return "", err
	}
	return keys[0], nil
}

func originKeysCached(ctx context.Context, worktreeRoot string) ([]string, error) {
	return keysCached(filepath.Clean(worktreeRoot), func() ([]string, error) {
		keys, _, err := usersettings.OriginKeys(ctx, worktreeRoot)
		return keys, err //nolint:wrapcheck // the caller logs and degrades to path matching
	})
}

// remoteKeysCached is originKeysCached over every remote (the org rule).
func remoteKeysCached(ctx context.Context, worktreeRoot string) ([]string, error) {
	return keysCached(filepath.Clean(worktreeRoot)+"\x00remotes", func() ([]string, error) {
		return usersettings.RemoteKeys(ctx, worktreeRoot)
	})
}

func keysCached(cacheKey string, load func() ([]string, error)) ([]string, error) {
	originKeysMu.Lock()
	cached, ok := originKeysByRoot[cacheKey]
	originKeysMu.Unlock()
	if ok {
		return cached.keys, nil
	}

	keys, err := load()
	if err != nil {
		return nil, err
	}

	originKeysMu.Lock()
	originKeysByRoot[cacheKey] = originKeysResult{keys: keys}
	originKeysMu.Unlock()
	return keys, nil
}

// repoKeyMatches decides whether one `repos` key names this worktree. A key
// that reads as a filesystem path is compared as a path; anything else is an
// origin key, compared case-folded because normalization lower-cases.
func repoKeyMatches(ctx context.Context, key string, originKeys []string, worktreeRoot string) bool {
	_, ok := repoKeyMatchGroup(ctx, key, originKeys, worktreeRoot)
	return ok
}

// repoKeyMatchGroup is repoKeyMatches plus which group a matching key is in.
func repoKeyMatchGroup(ctx context.Context, key string, originKeys []string, worktreeRoot string) (repoKeyGroup, bool) {
	if usersettings.IsFolderKey(key) {
		// A path to this worktree written with a trailing slash was an
		// exact-path entry before folder rules existed; it keeps that rank, for
		// reading and for writing, so an origin entry cannot override it.
		if usersettings.PathIsRoot(key, worktreeRoot) {
			return repoKeyExactPath, true
		}
		// So does a path to a sibling worktree of this clone.
		if usersettings.NamesWorktreeOfClone(ctx, key, worktreeRoot) {
			return repoKeySiblingPath, true
		}
		// Any other folder rule names no single repository; repoMatches
		// handles it.
		return repoKeyFolder, false
	}
	if IsPathKey(key) {
		if usersettings.PathIsRoot(key, worktreeRoot) {
			return repoKeyExactPath, true
		}
		return repoKeySiblingPath, usersettings.PathNamesThisClone(ctx, key, worktreeRoot)
	}
	return repoKeyOrigin, slices.Contains(originKeys, strings.ToLower(strings.TrimSpace(key)))
}

// IsPathKey reports whether a `repos` key names a filesystem path (absolute,
// or starting with ~) rather than an origin.
func IsPathKey(key string) bool {
	key = strings.TrimSpace(key)
	return strings.HasPrefix(key, "/") || strings.HasPrefix(key, "~") ||
		filepath.IsAbs(key) || filepath.VolumeName(key) != ""
}

// applyUserPreferences overlays one preferences object onto the merged
// settings with the same per-key semantics the local file gets from mergeJSON:
// scalars override when set, review profiles merge by name, and the summary
// provider goes through SetProvider so a provider switch drops a model that
// belonged to the old provider.
func applyUserPreferences(settings *EntireSettings, prefs *UserPreferences) {
	if settings == nil || prefs == nil {
		return
	}
	if prefs.Telemetry != nil {
		v := *prefs.Telemetry
		settings.Telemetry = &v
	}
	if prefs.LogLevel != "" {
		settings.LogLevel = prefs.LogLevel
	}
	if prefs.ReviewProfiles != nil {
		settings.ReviewProfiles = mergeReviewProfiles(settings.ReviewProfiles, prefs.ReviewProfiles)
	}
	if prefs.ReviewDefaultProfile != "" {
		settings.ReviewDefaultProfile = prefs.ReviewDefaultProfile
	}
	if prefs.ReviewFixAgent != "" {
		settings.ReviewFixAgent = prefs.ReviewFixAgent
	}
	if prefs.SummaryGeneration != nil {
		if settings.SummaryGeneration == nil {
			settings.SummaryGeneration = &SummaryGenerationSettings{}
		}
		settings.SummaryGeneration.SetProvider(prefs.SummaryGeneration.Provider, prefs.SummaryGeneration.Model)
	}
	if prefs.SummaryTimeoutSeconds > 0 {
		settings.SummaryTimeoutSeconds = prefs.SummaryTimeoutSeconds
	}
	if prefs.Enabled != nil {
		settings.Enabled = *prefs.Enabled
	}
	if prefs.CheckpointRemote != nil {
		if settings.StrategyOptions == nil {
			settings.StrategyOptions = map[string]any{}
		}
		// Written as the same map shape GetCheckpointRemote already decodes,
		// rather than the struct: that reader type-asserts map[string]any, and
		// handing it a *CheckpointRemoteConfig would make it return nil — a
		// configured destination silently reading as unconfigured.
		settings.StrategyOptions["checkpoint_remote"] = map[string]any{
			"provider": prefs.CheckpointRemote.Provider,
			"repo":     prefs.CheckpointRemote.Repo,
		}
	}
}

// UserTierSuppliesCheckpointRemote reports whether config is the
// checkpoint_remote this repository's `repos` entry supplied. Callers check
// CheckpointRemoteIsLocalOnly first, so a higher-precedence local destination
// short-circuits before this lower layer.
//
// This is the user-tier half of the ownership question CheckpointRemoteIsLocalOnly
// answers for .entire/settings.local.json: "did this developer choose this
// destination, or did they inherit it from a repository they cloned?" The user
// file needs no probe to answer it — a repository cannot deliver content to
// ~/.config, so a destination found there is the developer's by construction.
// It vouches only for that destination: a later layer that overrides it with
// a different one needs its own proof.
func (s *EntireSettings) UserTierSuppliesCheckpointRemote(config *CheckpointRemoteConfig) bool {
	if s == nil || s.userCheckpointRemote == nil || config == nil {
		return false
	}
	// Compared as GetCheckpointRemote reads it (repo trimmed), so a padded
	// user-tier entry still vouches for the destination it names.
	return s.userCheckpointRemote.Provider == config.Provider &&
		strings.TrimSpace(s.userCheckpointRemote.Repo) == config.Repo
}

// UserSettingsReadError reports why the user settings file cannot be read,
// or nil when it is readable or absent. Load skips an unreadable file so a
// repository keeps working; this is how a consumer tells the user it did.
func UserSettingsReadError(ctx context.Context) error {
	_, err := usersettings.Load(ctx)
	return err //nolint:wrapcheck // usersettings names the file and the reason
}

// UserTierConfiguresRepo reports whether the user settings file turns Entire on
// or off for this repository: `global_enable: true`, or a matching `repos`
// entry that sets `enabled`. Machine-wide preferences configure no repository
// in particular, so they never count, and neither does an entry carrying only
// preferences such as log_level — Enabled defaults to true, so counting it
// would start capture in a repository the developer never enabled. A false
// global_enable is the absence of the switch and configures nothing.
//
// IsSetUpAny uses this. Without it, a linked worktree of a repository enabled
// only through this tier has no .entire directory of its own, reads as "never
// set up", and every hook becomes a silent no-op — the exact failure the
// IsSetUpAny guard exists to prevent, reached through a different door.
func UserTierConfiguresRepo(ctx context.Context, worktreeRoot string) bool {
	overlay := loadUserOverlay(ctx)
	if overlay.globalEnable {
		return true
	}
	return reposSetEnabled(overlay.repoPreferences(ctx, worktreeRoot))
}

// applyUserTier applies the machine-wide preferences and then this
// repository's `repos` entries, recording anything dropped on the settings for
// the consumer to report.
//
// Called between the clone-preferences layer and the local-file merge, which
// is what puts the user tier above a preference the developer set for the
// clone and below one they set for this worktree. repoPrefs is
// overlay.repoPreferences for this worktree, resolved once by the caller.
//
// global_enable is deliberately not applied here. It makes every repository
// set up (UserTierConfiguresRepo), and a repository with no settings of its
// own is enabled by default, but it never raises a committed enabled:false: a
// team that turned Entire off in its repository did not agree to it coming
// back on for everyone who flips the machine-wide switch.
func applyUserTier(settings *EntireSettings, overlay userOverlay, repoPrefs []*UserPreferences) {
	owned := userPromptOwnership{profiles: map[string]bool{}}

	apply := func(prefs *UserPreferences) {
		if prefs == nil {
			return
		}
		applyUserPreferences(settings, prefs)
		owned.note(prefs)
		if prefs.CheckpointRemote != nil {
			settings.userCheckpointRemote = prefs.CheckpointRemote
		}
	}

	apply(overlay.preferences)
	for _, prefs := range repoPrefs {
		apply(prefs)
	}
	settings.userPromptOwnership = owned
	settings.userLayerRejections = overlay.rejections
}

// userPromptOwnership records which agent instruction fields came from the
// user settings file.
//
// enforceAgentPromptTrust drops any instruction field it cannot attribute to a
// developer-owned layer, and it knew about exactly two: a verified
// settings.local.json and clone preferences. The user file is developer-owned
// by a stronger argument than either — a repository cannot deliver content to
// ~/.config at all — but an unrecognised source is indistinguishable from an
// untrusted one, so every review profile task or prompt set there was silently
// dropped with a reason naming two files the developer had not used.
type userPromptOwnership struct {
	profiles map[string]bool
}

func (o *userPromptOwnership) note(prefs *UserPreferences) {
	for name := range prefs.ReviewProfiles {
		if o.profiles == nil {
			o.profiles = map[string]bool{}
		}
		o.profiles[name] = true
	}
}

func (o *userPromptOwnership) ownsProfile(name string) bool {
	return o.profiles[name]
}

// UserLayerRejections reports the user-settings preference blocks (or this
// repository's repos entries) that Load dropped, one human-readable line each,
// or nil.
//
// Consumers that would have applied a dropped block should surface these,
// because it is the only signal that a setting the user can see in their own
// file is not in effect. A file that cannot be read at all is not here; see
// UserSettingsReadError.
func (s *EntireSettings) UserLayerRejections() []string {
	if s == nil {
		return nil
	}
	return s.userLayerRejections
}

// UserTierLogLevel returns the log level the user settings file's
// `preferences` block sets, or "" when it sets none. It reads no repository
// settings, so a caller outside any repository spawns no git for it.
func UserTierLogLevel(ctx context.Context) string {
	overlay := loadUserOverlay(ctx)
	if overlay.preferences == nil {
		return ""
	}
	return overlay.preferences.LogLevel
}

// UserTierEnablesEverywhere reports whether the user settings file turns
// Entire on machine-wide (`global_enable: true`, set by `entire enable
// --global`). That is the one flag that sets up every repository the user
// touches.
//
// It reads only global_enable: every command asks, and most developers have
// it off, so preferences and repos entries are not decoded for it.
func UserTierEnablesEverywhere(ctx context.Context) bool {
	us, err := usersettings.Load(ctx)
	if err != nil {
		return false
	}
	enabled, err := decodeGlobalEnable(us)
	return err == nil && enabled
}

// decodeGlobalEnable reads the top-level `global_enable` key: false when
// absent or null, an error when it is not a boolean.
func decodeGlobalEnable(us *usersettings.UserSettings) (bool, error) {
	raw, ok := us.Block(usersettings.GlobalEnableKey)
	if !ok {
		return false, nil
	}
	var enabled *bool // absorbs null
	if err := json.Unmarshal(raw, &enabled); err != nil {
		return false, fmt.Errorf("decoding %s: %w", usersettings.GlobalEnableKey, err)
	}
	return enabled != nil && *enabled, nil
}

// EnabledOnlyByGlobal reports whether this repository is on only because of
// `global_enable`: the developer never enabled it here. That is, no matching
// `repos` entry that sets `enabled` and no honored settings.local.json
// carrying `enabled`, and no committed `"enabled": true`. A committed
// enabled:true makes the repository read as normally enabled, but does not
// count as the developer's claim for the keys ignoreCommittedForGlobalOnly
// withholds. The other keys Entire writes to the local file on its own
// (commit_linking and the like) never count.
//
// A `repos` entry that sets `enabled` claims every clone and worktree, which
// is what `entire enable` and `entire disable` write in such a repository; a
// local file carrying `enabled` claims only its own worktree.
//
// It decides only user-facing wording (the status label); safety guards and
// the push notice use UnclaimedByDeveloper, which a committed file cannot
// change.
func (s *EntireSettings) EnabledOnlyByGlobal() bool {
	return s != nil && s.enabledOnlyByGlobal
}

// UnclaimedByDeveloper reports that a broad rule (global enable or a folder
// rule) turns this repository on and the developer never claimed it (no
// exact repos entry or honored local file setting `enabled`, no `entire
// enable`). See RepoRule. Unlike EnabledOnlyByGlobal, a committed
// `"enabled": true` does not clear it: anyone who can push may write that
// file, so it must not unlock hook installs, working-tree writes, or the
// withheld committed keys, nor silence the push notice.
func (s *EntireSettings) UnclaimedByDeveloper() bool {
	return s != nil && s.unclaimedByDeveloper
}

// CommittedKeysIgnoredForGlobalEnable names the keys of the committed
// settings.json that Load set aside because the developer never claimed the
// repository (global_enable on, no repos entry or local `enabled`), or nil. See ignoreCommittedForGlobalOnly.
func (s *EntireSettings) CommittedKeysIgnoredForGlobalEnable() []string {
	if s == nil {
		return nil
	}
	return s.committedKeysIgnoredForGlobalEnable
}

// ignoreCommittedForGlobalOnly clears the committed settings that would act on
// the developer's behalf in a repository they never enabled, and returns the
// keys it cleared. Summarization sends transcripts to a model provider and
// telemetry reports usage; neither should start because a repository's
// committed file asks for it. A committed telemetry:false is kept, since it
// only turns something off. Redaction is kept as committed: it chooses how
// transcripts are scrubbed, and a secret scanner stays on whatever it says
// (validateScannerSettings), so a repository may, say, swap betterleaks for
// goredact for speed. checkpoint_remote is kept as committed: it has its own
// ownership gate (checkpointRemoteIsInherited in checkpoint/remote), which
// applies in every repository and refuses a store whose owner differs from
// the owner of origin and of every push URL. That compares owners, not
// repositories: a well-formed committed value can name any store under that
// owner, not only repositories this developer pushes to.
//
// Applies whenever the developer never claimed the repository, including
// when the committed file sets `enabled: true` (which only changes how the
// repository is labelled, see EnabledOnlyByGlobal).
//
// Called with only the committed layer (and clone preferences, which set none
// of these) applied, so the developer's own layers still apply on top.
func ignoreCommittedForGlobalOnly(settings *EntireSettings) []string {
	var ignored []string
	if _, ok := settings.StrategyOptions["summarize"]; ok {
		delete(settings.StrategyOptions, "summarize")
		ignored = append(ignored, "strategy_options.summarize")
	}
	if settings.SummaryGeneration != nil {
		settings.SummaryGeneration = nil
		ignored = append(ignored, "summary_generation")
	}
	if settings.SummaryTimeoutSeconds != 0 {
		settings.SummaryTimeoutSeconds = 0
		ignored = append(ignored, "summary_timeout_seconds")
	}
	if settings.Telemetry != nil && *settings.Telemetry {
		settings.Telemetry = nil
		ignored = append(ignored, "telemetry")
	}
	return ignored
}

// reposSetEnabled reports whether a matching `repos` entry sets `enabled`. An
// entry that only sets, say, a log level or a review profile is a preference
// for the repository, not the developer turning Entire on there.
func reposSetEnabled(repoPrefs []*UserPreferences) bool {
	for _, prefs := range repoPrefs {
		if prefs.Enabled != nil {
			return true
		}
	}
	return false
}

// committedSetsEnabledTrue reports whether the committed settings file itself
// carries `"enabled": true`. Read raw, since the merged Enabled defaults to
// true for a file that omits the key. An unreadable file reports false; the
// load that follows reports it.
func committedSetsEnabledTrue(settingsFileAbs string) bool {
	data, err := readConfined(settingsFileAbs)
	if err != nil {
		return false
	}
	var raw struct {
		Enabled *bool `json:"enabled"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return false
	}
	return raw.Enabled != nil && *raw.Enabled
}

// localSetsEnabled reports whether an honored local settings file carries an
// `enabled` value, which is what `entire enable` and `entire disable` write. A
// null is unset. A file that does not parse is reported by the merge that
// follows.
func localSetsEnabled(localData []byte) bool {
	if localData == nil {
		return false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(localData, &raw); err != nil {
		return false
	}
	return rawHasValue(raw, "enabled")
}

// Preference keys `entire enable --global` and the first summary-provider
// choice in a repository that is on only through global enable record in the
// user settings file's preferences block, so they apply in every repository.
const (
	UserPreferenceTelemetry         = "telemetry"
	UserPreferenceSummaryGeneration = "summary_generation"
)

// UserPreferenceDisableSessionIntent is the preferences key `entire configure
// --global --session-intent` writes.
const UserPreferenceDisableSessionIntent = "disable_session_intent"

// UserPreferenceSet reports whether the user settings file's preferences
// block sets key to a non-null value. An unreadable file reads as unset.
func UserPreferenceSet(ctx context.Context, key string) bool {
	us, err := usersettings.Load(ctx)
	if err != nil {
		return false
	}
	raw, ok := us.Block(userPreferencesBlock)
	if !ok || usersettings.IsJSONNull(raw) {
		return false
	}
	var prefs map[string]json.RawMessage
	if json.Unmarshal(raw, &prefs) != nil {
		return false
	}
	value, ok := prefs[key]
	return ok && !usersettings.IsJSONNull(value)
}

// replaceKey sets key in a settings block, first removing every other
// spelling of it: the settings decoder matches field names in any case, so a
// spelling left behind could still decide the value.
func replaceKey(block map[string]json.RawMessage, key string, value json.RawMessage) {
	DeleteKeyInAnyCase(block, key)
	block[key] = value
}

// hasKeyValue reports whether a settings block sets key, in any spelling, to
// something other than null.
func hasKeyValue(block map[string]json.RawMessage, key string) bool {
	for k, v := range block {
		if strings.EqualFold(k, key) && !usersettings.IsJSONNull(v) {
			return true
		}
	}
	return false
}

// SetUserPreference writes key into the user settings file's preferences
// block, keeping every other key and block, and returns the file's path. With
// overwrite false an existing value is kept and written reports false: only
// the user's own answer may replace a value they already set. The result must
// still pass the preferences allowlist, so no key outside it can be written.
func SetUserPreference(ctx context.Context, key string, value any, overwrite bool) (path string, written bool, err error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", false, fmt.Errorf("encoding %s: %w", key, err)
	}
	path, err = usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		prefs := map[string]json.RawMessage{}
		if raw, ok := blocks[userPreferencesBlock]; ok && !usersettings.IsJSONNull(raw) {
			if err := json.Unmarshal(raw, &prefs); err != nil {
				return fmt.Errorf("%s: %w", userPreferencesBlock, err)
			}
			if err := keepOverlapCheckOff(raw, prefs); err != nil {
				return fmt.Errorf("%s: %w", userPreferencesBlock, err)
			}
		}
		if !overwrite && hasKeyValue(prefs, key) {
			return nil
		}
		replaceKey(prefs, key, encoded)
		out, err := json.Marshal(prefs)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", userPreferencesBlock, err)
		}
		if _, err := decodeUserPreferences(out); err != nil {
			return fmt.Errorf("%s: %w", userPreferencesBlock, err)
		}
		blocks[userPreferencesBlock] = out
		written = true
		return nil
	})
	if err != nil {
		return path, false, err //nolint:wrapcheck // usersettings names the file and the reason
	}
	return path, written, nil
}
