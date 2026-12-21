package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// SetRepoEnabled writes `enabled` into this repository's `repos` entries in
// the user settings file, which is how `entire enable` and `entire disable`
// turn one repository on or off for every clone and worktree of it when it
// was on only through global enable. It returns every key it wrote, sorted.
func SetRepoEnabled(ctx context.Context, worktreeRoot string, enabled bool) ([]string, error) {
	return setRepoFlag(ctx, worktreeRoot, "enabled", enabled)
}

// SetRepoSessionIntentDisabled writes disable_session_intent into this
// repository's `repos` entries, which is how `entire configure
// --session-intent` opts this developer out, or back in, for every clone and
// worktree of the repository. It returns every key it wrote, sorted.
//
// Unlike `enabled`, the choice is meant for every clone, so:
//   - it always writes the repository's own key as well (its origin, else its
//     main worktree's path), since an entry that already matches may name only
//     this clone's path;
//   - it refuses when git cannot read the origin, rather than keying the
//     choice by this clone's path;
//   - it never writes a folder rule, even one whose path is this worktree,
//     since that rule also covers every repository below it.
func SetRepoSessionIntentDisabled(ctx context.Context, worktreeRoot string, disabled bool) ([]string, error) {
	return setRepoFlagWith(ctx, worktreeRoot, UserPreferenceDisableSessionIntent, disabled, true)
}

// errOverlapCheckNeedsOrigin is SetRepoOverlapCheck's refusal when no `repos`
// key could turn the check on here.
var errOverlapCheckNeedsOrigin = errors.New("--overlap-check needs an origin remote Entire recognises; use --global to turn it on in every repository")

// SetRepoOverlapCheck writes overlap_check into this repository's `repos`
// entries, which is how `entire configure --overlap-check` turns the check on
// or off for this developer in every clone and worktree of the repository. It
// returns every key it wrote true or false under, sorted.
//
// Off is written with the same rules as SetRepoSessionIntentDisabled. On is
// written only under the primary origin key, the one key that may turn the
// check on (see grantsOverlapCheck). Every other entry that names this
// repository, and that an earlier off wrote false into, has that false
// removed: it could never be overwritten with true, so it would keep the check
// off for good. Folder rules are left as they are, since they cover other
// repositories too. With no primary origin key there is nothing to write,
// which is an error.
func SetRepoOverlapCheck(ctx context.Context, worktreeRoot string, on bool) ([]string, error) {
	if !on {
		return setRepoFlagWith(ctx, worktreeRoot, UserPreferenceOverlapCheck, on, true)
	}
	if worktreeRoot == "" {
		return nil, errors.New("no repository to configure")
	}
	primary, err := usersettings.PrimaryOriginKey(ctx, worktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("cannot tell which repository this is: %w", err)
	}
	if primary == "" {
		return nil, errOverlapCheckNeedsOrigin
	}
	// The keys whose offs are cleared; as for an off, an origin URL that does
	// not normalize still leaves the path keys to match.
	originKeys, _, err := usersettings.OriginKeys(ctx, worktreeRoot)
	if err != nil && !errors.Is(err, usersettings.ErrOriginNotNormalizable) {
		return nil, fmt.Errorf("cannot tell which repository this is: %w", err)
	}
	return writeRepoFlag(ctx, UserPreferenceOverlapCheck, on, func(repos map[string]json.RawMessage) ([]string, error) {
		var keys []string
		for name := range repos {
			switch {
			case strings.ToLower(strings.TrimSpace(name)) == primary:
				keys = append(keys, name)
			case !usersettings.IsFolderKey(name) && repoKeyMatches(ctx, name, originKeys, worktreeRoot):
				if err := clearRepoOverlapCheckOff(repos, name); err != nil {
					return nil, err
				}
			}
		}
		if len(keys) == 0 {
			keys = append(keys, primary)
		}
		return keys, nil
	})
}

// clearRepoOverlapCheckOff removes overlap_check from repos[name] when any
// spelling of it holds false there, and removes the entry when nothing else is
// left in it.
func clearRepoOverlapCheckOff(repos map[string]json.RawMessage, name string) error {
	raw := repos[name]
	if raw == nil || usersettings.IsJSONNull(raw) {
		return nil
	}
	on, set, err := overlapCheckChoice(raw)
	if err != nil || !set || on {
		return nil //nolint:nilerr // an entry that cannot be read is left as written
	}
	entry := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil //nolint:nilerr // as above
	}
	DeleteKeyInAnyCase(entry, UserPreferenceOverlapCheck)
	if len(entry) == 0 {
		delete(repos, name)
		return nil
	}
	out, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encoding %s[%q]: %w", userReposBlock, name, err)
	}
	repos[name] = out
	return nil
}

// setRepoFlag sets field on EVERY `repos` entry that names this repository —
// several can (an origin with two URLs, an origin and a path), and leaving one
// at the old value could keep it in force: repoMatches applies the most
// specific entry (this worktree's path, then a sibling path, then origin). With no matching
// entry it creates one under the first origin key, or the main worktree's path
// when the repository has no usable origin. Sibling keys of each entry are
// kept as written; entries for other repositories are not decoded at all.
func setRepoFlag(ctx context.Context, worktreeRoot, field string, value bool) ([]string, error) {
	return setRepoFlagWith(ctx, worktreeRoot, field, value, false)
}

// setRepoFlagWith is setRepoFlag, or with everyClone set the stricter write
// SetRepoSessionIntentDisabled describes.
func setRepoFlagWith(ctx context.Context, worktreeRoot, field string, value, everyClone bool) ([]string, error) {
	if worktreeRoot == "" {
		return nil, errors.New("no repository to configure")
	}
	// Uncached: a write is rare, and the cache is cleared after it anyway.
	originKeys, _, err := usersettings.OriginKeys(ctx, worktreeRoot)
	if err != nil {
		if everyClone && !errors.Is(err, usersettings.ErrOriginNotNormalizable) {
			return nil, fmt.Errorf("cannot tell which repository this is: %w", err)
		}
		originKeys = nil // unnormalizable or unreadable: key by path, as repoPreferences matches
	}
	fallbackKey, err := repoEntryKey(ctx, worktreeRoot, originKeys)
	if err != nil {
		return nil, err
	}
	return writeRepoFlag(ctx, field, value, func(repos map[string]json.RawMessage) ([]string, error) {
		var matched []string
		for name := range repos {
			if everyClone && usersettings.IsFolderKey(name) {
				continue
			}
			if repoKeyMatches(ctx, name, originKeys, worktreeRoot) {
				matched = append(matched, name)
			}
		}
		if len(matched) == 0 || (everyClone && !slices.Contains(matched, fallbackKey)) {
			matched = append(matched, fallbackKey)
		}
		return matched, nil
	})
}

// writeRepoFlag sets field to value in the `repos` entries keysFor picks from
// the current block, creating missing ones, and returns their keys, sorted.
// keysFor may also change other entries of the block it is given.
func writeRepoFlag(ctx context.Context, field string, value bool, keysFor func(repos map[string]json.RawMessage) ([]string, error)) ([]string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encoding %s: %w", field, err)
	}

	var written []string
	_, err = usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		repos, err := decodeReposForWrite(blocks[userReposBlock])
		if err != nil {
			return err
		}
		matched, err := keysFor(repos)
		if err != nil {
			return err
		}
		slices.Sort(matched)
		for _, name := range matched {
			if err := setRepoEntryField(repos, name, field, encoded); err != nil {
				return err
			}
		}
		out, err := json.Marshal(repos)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", userReposBlock, err)
		}
		blocks[userReposBlock] = out
		written = matched
		return nil
	})
	ClearOriginKeyCache()
	if err != nil {
		return nil, err //nolint:wrapcheck // usersettings names the file and the reason
	}
	return written, nil
}

// decodeReposForWrite decodes the `repos` block, absent or null being empty.
// Entries stay raw, so ones this write does not touch are kept as written. A
// block naming one key more than once is refused: decoding keeps only the
// last occurrence, so rewriting it would drop the others, and with them an
// off the reader honors (see overlapCheckUnknown).
func decodeReposForWrite(raw json.RawMessage) (map[string]json.RawMessage, error) {
	repos := map[string]json.RawMessage{}
	if raw == nil || usersettings.IsJSONNull(raw) {
		return repos, nil
	}
	if err := json.Unmarshal(raw, &repos); err != nil || repos == nil {
		return nil, fmt.Errorf("%s is not an object; not changing it", userReposBlock)
	}
	if members, err := jsonutil.ObjectMembers(raw); err == nil {
		if repeated := slices.Sorted(maps.Keys(usersettings.RepeatedKeys(members))); len(repeated) > 0 {
			return nil, fmt.Errorf("%s[%q] appears more than once; remove the duplicate before changing it", userReposBlock, repeated[0])
		}
	}
	return repos, nil
}

// setRepoEntryField sets field in repos[name], creating the entry and keeping
// its other keys. An entry that is not an object is refused, not replaced.
func setRepoEntryField(repos map[string]json.RawMessage, name, field string, value json.RawMessage) error {
	entry := map[string]json.RawMessage{}
	if raw, ok := repos[name]; ok && !usersettings.IsJSONNull(raw) {
		if err := json.Unmarshal(raw, &entry); err != nil || entry == nil {
			return fmt.Errorf("%s[%q] is not an object; not changing it", userReposBlock, name)
		}
		if err := keepOverlapCheckOff(raw, entry); err != nil {
			return fmt.Errorf("%s[%q]: %w", userReposBlock, name, err)
		}
	}
	replaceKey(entry, field, value)
	out, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encoding %s[%q]: %w", userReposBlock, name, err)
	}
	// Reading drops an entry that fails to decode as a whole (see
	// repoMatches), so a flag written into one would be silently ignored.
	if _, err := decodeUserPreferences(out); err != nil {
		return fmt.Errorf("%s[%q] in your user settings has a setting Entire rejects (%w); fix it before changing %s", userReposBlock, name, err, field)
	}
	repos[name] = out
	return nil
}

// RepoKey names the repository at worktreeRoot the way a `repos` entry
// would: its normalized origin, else its main worktree's path.
func RepoKey(ctx context.Context, worktreeRoot string) (string, error) {
	keys, _, err := usersettings.OriginKeys(ctx, worktreeRoot)
	if err != nil {
		keys = nil
	}
	return repoEntryKey(ctx, worktreeRoot, keys)
}

// repoEntryKey is the key a new `repos` entry for this repository gets: its
// first origin key, or else the path of its main worktree — not this one, so
// the entry reads the same from every worktree and PathNamesThisClone matches
// it from all of them.
func repoEntryKey(ctx context.Context, worktreeRoot string, originKeys []string) (string, error) {
	if len(originKeys) > 0 {
		return originKeys[0], nil
	}
	common, err := gitdir.CommonDirForPath(ctx, worktreeRoot)
	if err != nil {
		return "", fmt.Errorf("resolving the repository to key it by path: %w", err)
	}
	if filepath.Base(common) == ".git" {
		return filepath.ToSlash(filepath.Dir(common)), nil
	}
	// A bare repository's worktrees have no main checkout to name.
	return filepath.ToSlash(filepath.Clean(worktreeRoot)), nil
}

// UserReposEnableAny reports whether any `repos` entry in the user settings
// file sets `enabled: true`, for any repository.
func UserReposEnableAny(ctx context.Context) bool {
	overlay := loadUserOverlay(ctx)
	for _, raw := range overlay.repos {
		prefs, err := decodeUserPreferences(raw)
		if err == nil && prefs != nil && prefs.Enabled != nil && *prefs.Enabled {
			return true
		}
	}
	return false
}

// EnableGlobalWithCheckpointBackend turns `global_enable` on and writes
// `preferences.checkpoints`, selecting backendType as the primary for every
// repository with no .entire settings file, in one write: when the backend
// cannot be recorded, global enable is not turned on either. The rest of the
// preferences block is kept as written. It returns the file's path.
func EnableGlobalWithCheckpointBackend(ctx context.Context, backendType string) (string, error) {
	cfg := CheckpointsConfig{Primary: BackendConfig{Type: backendType}}
	if err := cfg.validate(); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encoding checkpoints: %w", err)
	}
	path, err := usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		prefs := map[string]json.RawMessage{}
		if raw, ok := blocks[userPreferencesBlock]; ok && !usersettings.IsJSONNull(raw) {
			if err := json.Unmarshal(raw, &prefs); err != nil || prefs == nil {
				return fmt.Errorf("%s is not an object; not changing it", userPreferencesBlock)
			}
		}
		prefs["checkpoints"] = encoded
		out, err := json.Marshal(prefs)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", userPreferencesBlock, err)
		}
		// Reading drops a block that fails to decode as a whole, so the
		// backend written into it would be silently ignored.
		if _, err := decodeUserPreferences(out); err != nil {
			return fmt.Errorf("%s in your user settings has a setting Entire rejects (%w); fix it before choosing a checkpoint backend", userPreferencesBlock, err)
		}
		blocks[userPreferencesBlock] = out
		blocks[usersettings.GlobalEnableKey] = json.RawMessage("true")
		return nil
	})
	if err != nil {
		return path, err //nolint:wrapcheck // usersettings names the file and the reason
	}
	return path, nil
}

// UserCheckpointBackend returns the primary type `preferences.checkpoints`
// selects, or "" when it selects none.
func UserCheckpointBackend(ctx context.Context) string {
	prefs := loadUserOverlay(ctx).preferences
	if prefs == nil || prefs.Checkpoints == nil {
		return ""
	}
	return prefs.Checkpoints.Primary.Type
}
