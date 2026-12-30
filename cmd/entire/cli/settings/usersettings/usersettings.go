// Package usersettings owns the user-global settings file,
// ~/.config/entire/settings.json.
//
// It exists as a leaf package, separate from settings, for one reason: the
// preference blocks this file carries are typed by the settings package, and
// settings cannot import a package that imports it. This package decodes no
// block itself; it hands every top-level block back as raw JSON through Block,
// which is how settings reads `preferences` and `repos`.
//
// Why the file is here at all. Every other settings tier lives somewhere a
// repository can reach: .entire/settings.json is committed, and
// .entire/settings.local.json sits in the working tree, which is what a clone
// materializes. Proving that a value in those files is the developer's own
// therefore has to be done at load time, by probing git — the apparatus in
// settings/opf_command_trust.go, which has been defeated four separate ways.
// A path under the user's config directory cannot be delivered by cloning at
// all, so the same property holds structurally and needs no probe.
package usersettings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// ErrOriginNotNormalizable is OriginKeys' error for an origin that exists and
// was read, but none of whose URLs names a repository. Unlike a read failure,
// it is a stable fact: a `repos` entry for this repository is then keyed by
// path.
var ErrOriginNotNormalizable = errors.New("origin remote cannot be normalized")

// FileName is the basename of the user-global settings file.
const FileName = "settings.json"

// GlobalEnableKey is the top-level key `entire enable --global` sets: true
// makes every repository behave as if `entire enable` had run there.
const GlobalEnableKey = "global_enable"

// caseInsensitivePaths mirrors the platforms whose filesystems fold case by
// default. Used only to compare a `repos` path key against a worktree root;
// getting it wrong costs an unmatched preference entry, never a grant.
var caseInsensitivePaths = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// Path returns the absolute user settings path for diagnostics, or "" when the
// config directory cannot be resolved.
//
// Deliberately NOT falling back to the unchecked plain-string config-dir
// accessor for a path to print. That resolver cannot report a rejected
// $ENTIRE_CONFIG_DIR override, which is why every caller of it has to be
// entered in the userDirConsumers ledger and argued for. The argument here
// would have been "diagnostics only, never creates" — true today and one edit
// away from false. Returning "" instead makes the file safe by construction,
// which is the shape that ledger says it wants to shrink toward, and costs
// nothing: the only thing an unchecked path could add to a message is the
// directory the user already gave us and that we already rejected.
func Path() string {
	path, err := resolvePath()
	if err != nil {
		return ""
	}
	return path
}

func resolvePath() (string, error) {
	configDir, err := userdirs.ConfigDirChecked()
	if err != nil {
		return "", fmt.Errorf("resolving user settings directory: %w", err)
	}
	return filepath.Join(configDir, FileName), nil
}

// UserSettings is the decoded user-global settings file.
type UserSettings struct {
	// extra holds every top-level block this package does not decode: the
	// blocks the settings package owns (`preferences`, `repos`,
	// `global_enable` — read them with Block) and any block a newer binary
	// wrote. Modify, the only writer, keeps all of them.
	extra map[string]json.RawMessage
	// repeated holds every top-level key the file holds more than once, of
	// which extra keeps only the last.
	repeated map[string]bool
}

// Block returns a top-level block this package does not decode, as raw JSON.
// The settings package reads its `preferences` and `repos` blocks this way.
func (us *UserSettings) Block(key string) (json.RawMessage, bool) {
	if us == nil {
		return nil, false
	}
	raw, ok := us.extra[key]
	return raw, ok
}

// Repeats reports whether the file holds the top-level block key more than
// once, so Block returns only its last occurrence.
func (us *UserSettings) Repeats(key string) bool {
	return us != nil && us.repeated[key]
}

// IsJSONNull reports whether raw is the JSON null literal. Exported because
// the settings package applies the same "null means unset" rule to the blocks
// it decodes itself.
func IsJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// UnmarshalJSON keeps every top-level block verbatim.
//
// This package decodes none of them itself. The preference blocks are typed by
// the settings package, which cannot be imported from here, and the blocks a
// newer binary writes are not ours to interpret — so all of them are kept
// verbatim and Block hands them to their owner. A block whose contents this
// binary must fail closed on (an executable name, say) would need a strict
// decoder registered here; there is none yet, and adding one before there is a
// consumer would be surface with nothing behind it.
func (us *UserSettings) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("user settings: %w", err)
	}
	*us = UserSettings{}
	for key, value := range raw {
		if us.extra == nil {
			us.extra = make(map[string]json.RawMessage, len(raw))
		}
		us.extra[key] = value
	}
	members, err := jsonutil.ObjectMembers(data)
	if err != nil {
		return fmt.Errorf("user settings: %w", err)
	}
	us.repeated = RepeatedKeys(members)
	return nil
}

// RepeatedKeys returns the keys that occur more than once among members.
func RepeatedKeys(members []jsonutil.Member) map[string]bool {
	var repeated map[string]bool
	seen := make(map[string]bool, len(members))
	for _, m := range members {
		if seen[m.Key] {
			if repeated == nil {
				repeated = map[string]bool{}
			}
			repeated[m.Key] = true
		}
		seen[m.Key] = true
	}
	return repeated
}

// Load reads the user-global settings file. A missing file is an unconfigured
// tier, not an error; an unreadable file or one that is not a single JSON
// object returns an error. The blocks themselves are validated by their owner
// when it reads them through Block.
//
// Note what this does NOT need: a git repository, or `git` on $PATH. Every
// other settings path in the CLI resolves through paths.WorktreeRoot, which
// shells out to `git rev-parse --show-toplevel`. The machine-wide tier is
// readable when none of that is available.
func Load(_ context.Context) (*UserSettings, error) {
	data, err := readFile()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &UserSettings{}, nil
		}
		return nil, err
	}
	us, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Path(), err)
	}
	return us, nil
}

// DeclaresBlock reports whether the user settings file may hold a top-level
// block named key, read raw for callers whose typed read just failed. A file
// that cannot be read counts as declaring it: it could. A missing file does
// not.
func DeclaresBlock(key string) bool {
	data, err := readFile()
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return bytes.Contains(data, []byte(`"`+key+`"`))
}

// decode parses the file's contents. A second value after the first means the
// file is not one JSON object — concatenated writes, or an editor that
// appended. Reading only the first would silently honor half a configuration,
// and writing it back would discard the rest.
func decode(data []byte) (*UserSettings, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var settings UserSettings
	if err := decoder.Decode(&settings); err != nil {
		return nil, fmt.Errorf("parsing user settings: %w", err)
	}
	if err := jsonutil.RequireEOF(decoder); err != nil {
		return nil, fmt.Errorf("parsing user settings: %w", err)
	}
	return &settings, nil
}

// SetGlobalEnable writes GlobalEnableKey into the user settings file, keeping
// every other block, and returns the file's path. Used by `entire enable
// --global` and `entire disable --global`.
func SetGlobalEnable(ctx context.Context, enabled bool) (string, error) {
	return Modify(ctx, func(blocks map[string]json.RawMessage) error {
		value, err := json.Marshal(enabled)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", GlobalEnableKey, err)
		}
		blocks[GlobalEnableKey] = value
		return nil
	})
}

// Modify is the user settings file's one writer: it hands fn every top-level
// block as raw JSON, writes back whatever fn leaves, and returns the file's
// path. Blocks fn does not touch, including ones a newer binary wrote, keep
// their values. An error from fn writes nothing.
//
// The read and the write happen under one lock and through one root, so two
// concurrent writers cannot lose each other's change and a symlink swapped in
// between cannot redirect the write. A file that does not parse is refused
// rather than replaced.
func Modify(_ context.Context, fn func(blocks map[string]json.RawMessage) error) (string, error) {
	root, err := userdirs.ConfigRoot()
	if err != nil {
		return "", fmt.Errorf("opening user settings directory: %w", err)
	}
	path := filepath.Join(root.Name(), FileName)
	release, err := flock.AcquireIn(root, FileName+".lock")
	if err != nil {
		return path, fmt.Errorf("locking user settings %s: %w", path, err)
	}
	defer release()

	settings := &UserSettings{}
	data, err := readFileIn(root)
	switch {
	case err == nil:
		if settings, err = decode(data); err != nil {
			return path, fmt.Errorf("%s: %w", path, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return path, err
	}

	// Decoding keeps only the last of a repeated block, so writing the file
	// back would drop the others, and with them an off the reader honors.
	if repeated := slices.Sorted(maps.Keys(settings.repeated)); len(repeated) > 0 {
		return path, fmt.Errorf("%s: %q appears more than once; remove the duplicate before Entire changes this file", path, repeated[0])
	}
	blocks := settings.extra
	if blocks == nil {
		blocks = map[string]json.RawMessage{}
	}
	if err := fn(blocks); err != nil {
		return path, fmt.Errorf("%s: %w", path, err)
	}
	out, err := jsonutil.MarshalIndentWithNewline(blocks, "", "  ")
	if err != nil {
		return path, fmt.Errorf("encoding user settings: %w", err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, FileName, out, 0o600); err != nil {
		return path, fmt.Errorf("writing user settings %s: %w", path, err)
	}
	return path, nil
}

// readFile reads the settings file through the per-user config root, without
// creating the directory. A symlinked file is refused, as a symlinked
// .entire/settings.local.json is: nothing documents an exception for this
// file, and following the link would read whatever it names.
func readFile() ([]byte, error) {
	root, err := userdirs.ConfigRootForRead()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err //nolint:wrapcheck // the caller classifies a missing directory as an unconfigured tier
		}
		return nil, fmt.Errorf("opening user settings directory: %w", err)
	}
	return readFileIn(root)
}

// readFileIn reads the settings file from root, refusing a symlink.
func readFileIn(root *os.Root) ([]byte, error) {
	data, err := osroot.ReadFileNoFollow(root, FileName)
	if err == nil {
		return data, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err //nolint:wrapcheck // the caller classifies a missing file as an unconfigured tier
	}
	path := filepath.Join(root.Name(), FileName)
	if errors.Is(err, osroot.ErrSymlinkedPath) {
		if target, linkErr := os.Readlink(path); linkErr == nil {
			return nil, fmt.Errorf("user settings %s is a symbolic link to %s; it must be a regular file: %w", path, target, err)
		}
		return nil, fmt.Errorf("user settings %s is a symbolic link; it must be a regular file: %w", path, err)
	}
	return nil, fmt.Errorf("reading user settings %s: %w", path, err)
}

// NormalizeOrigin reduces a git remote URL to the lowercase key shape `repos`
// entries use: forge/owner/repo for recognized Entire forge namespaces, or
// canonical-host/owner/repo for everything else.
func NormalizeOrigin(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	info, err := gitremote.ParseURL(rawURL)
	if err != nil {
		return ""
	}
	return originKey(info)
}

func originKey(info *gitremote.Info) string {
	if info == nil || info.Owner == "" || info.Repo == "" {
		return ""
	}
	if !plainPathSegments(info.Owner + "/" + info.Repo) {
		return ""
	}
	prefix, ok := forgePrefix(info)
	if !ok {
		return ""
	}
	return strings.ToLower(prefix + "/" + info.Owner + "/" + info.Repo)
}

// plainPathSegments reports whether every segment of an owner/repo path names
// itself: not empty, "." or "..", and no "/" once percent-decoded. A remote
// like host/myorg/../evil/x would otherwise key under myorg while git talks
// to evil.
func plainPathSegments(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		decoded, err := url.PathUnescape(seg)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\") {
			return false
		}
	}
	return true
}

// OriginKeys returns the normalized origin keys for a worktree, derived from
// every fetch and push URL of `origin`.
//
// present distinguishes "this repository has no origin" (false, nil error —
// the caller falls back to matching by path) from "origin exists but could not
// be read, or no URL of it normalizes" (an error). Collapsing the two would let an
// unreadable remote config read as an unconfigured repository.
func OriginKeys(ctx context.Context, worktreeRoot string) (keys []string, present bool, err error) {
	// The environment is scrubbed because this runs on the hook path:
	// IsSetUpAndEnabled reaches here, git exports GIT_DIR and GIT_WORK_TREE to
	// its hooks, and those outrank cmd.Dir. An unscrubbed child would read the
	// hook's repository and match another repository's `repos` entry.
	env := gitrepo.EnvWithoutRepoOverrides()
	fetchURLs, fetchFound, err := gitremote.GetRemoteURLsInDirIfSet(ctx, worktreeRoot, env, "origin")
	if err != nil {
		return nil, false, fmt.Errorf("reading origin remote: %w", err)
	}
	pushURLs, pushFound, err := gitremote.GetRemotePushURLsInDirIfSet(ctx, worktreeRoot, env, "origin")
	if err != nil {
		return nil, false, fmt.Errorf("reading origin pushurl: %w", err)
	}
	if !fetchFound && !pushFound {
		return nil, false, nil
	}
	// A URL that names no forge repository (a local mirror, a `no_push` guard)
	// is skipped rather than fatal: the other URLs still identify this
	// repository, and aborting would drop the developer's `repos` entry for it.
	ctx = gitremote.EnsureResolutionCache(ctx)
	for _, origin := range append(fetchURLs, pushURLs...) {
		info, err := gitremote.ResolveInfo(ctx, worktreeRoot, env, origin)
		if info == nil {
			continue
		}
		if err != nil {
			return nil, true, fmt.Errorf("resolving origin identity: %w", err)
		}
		// New entries use the resolved forge. Keep matching settings saved
		// under the SSH alias before the forge was known.
		for _, key := range []string{originKey(info), NormalizeOrigin(origin)} {
			if key != "" && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	if len(keys) == 0 {
		return nil, true, ErrOriginNotNormalizable
	}
	return keys, true, nil
}

// PrimaryOriginKey returns the normalized key of origin's first fetch URL:
// the repository `git fetch` and Entire's repository requests name. It is ""
// when origin has no fetch URL or its first one names no repository Entire
// recognises; an error means origin could not be read.
func PrimaryOriginKey(ctx context.Context, worktreeRoot string) (string, error) {
	// The hook path; see OriginKeys.
	urls, found, err := gitremote.GetRemoteURLsInDirIfSet(ctx, worktreeRoot, gitrepo.EnvWithoutRepoOverrides(), "origin")
	if err != nil {
		return "", fmt.Errorf("reading origin remote: %w", err)
	}
	if !found || len(urls) == 0 {
		return "", nil
	}
	return NormalizeOrigin(urls[0]), nil
}

// RemoteKeys returns the normalized keys of every fetch and push URL of every
// remote git recognizes in the worktree (origin, upstream, a fork's
// parent...), from any config scope and with git's URL rewrites applied, for
// rules that ask whether a repository belongs somewhere rather than which
// repository it is. A URL that names no forge repository contributes nothing;
// a git failure is returned.
func RemoteKeys(ctx context.Context, worktreeRoot string) ([]string, error) {
	// The hook path; see OriginKeys. Untranslated messages, appended last so
	// they win: callers match git's "not a git repository" in stderr.
	env := append(gitrepo.EnvWithoutRepoOverrides(), "LC_ALL=C", "LANGUAGE=")
	urls, err := gitremote.RemoteURLsAllScopesInDir(ctx, worktreeRoot, env)
	if err != nil {
		return nil, err //nolint:wrapcheck // gitremote names the command
	}
	var keys []string
	for _, url := range urls {
		if key := NormalizeOrigin(url); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// ExpandTilde expands a `repos` path key to an absolute, slash-separated path.
// A relative path is refused rather than resolved against the process working
// directory, which would make one key mean different repositories depending on
// where the command ran.
func ExpandTilde(pattern string) (string, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return "", nil
	}
	if pattern == "~" || strings.HasPrefix(pattern, "~/") || strings.HasPrefix(pattern, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding ~: %w", err)
		}
		suffix := strings.TrimPrefix(pattern, "~")
		suffix = strings.TrimLeft(strings.ReplaceAll(suffix, `\`, "/"), "/")
		return filepath.ToSlash(filepath.Join(home, filepath.FromSlash(suffix))), nil
	}
	if strings.HasPrefix(pattern, "~") {
		return "", errors.New("unsupported ~user form")
	}
	if !filepath.IsAbs(pattern) {
		return "", errors.New("path key must be absolute (a drive-rooted path on Windows)")
	}
	return filepath.ToSlash(filepath.Clean(pattern)), nil
}

// PathNamesThisClone reports whether a `repos` path key names this repository,
// matching any worktree of the clone rather than only the one it spells.
//
// A path key exists for a repository with no usable origin, and every worktree
// of a clone has a DIFFERENT path — so comparing paths alone made a path-keyed
// entry apply to exactly one worktree and leave every other one unconfigured.
// That is the same per-worktree divergence this whole tier exists to remove,
// reintroduced through the fallback meant to cover repositories that cannot
// use the primary key.
//
// So the path comparison is tried first, because it is free, and a miss falls
// through to comparing git common directories: every worktree of one clone
// shares one, and no two clones do. A key that is not a repository at all
// fails that lookup and is simply not a match.
func PathNamesThisClone(ctx context.Context, key, worktreeRoot string) bool {
	if PathIsRoot(key, worktreeRoot) {
		return true
	}
	expanded, err := ExpandTilde(key)
	if err != nil || expanded == "" {
		return false
	}
	keyCommon, err := commonDirCached(ctx, expanded)
	if err != nil {
		return false
	}
	ourCommon, err := commonDirCached(ctx, worktreeRoot)
	if err != nil {
		return false
	}
	return pathsEquivalent(keyCommon, ourCommon)
}

// commonDirByPath memoizes gitdir.CommonDirForPath for the process lifetime.
// settings.Load runs several times per hook and checks every path-keyed
// `repos` entry each time, so without it N such entries cost 2N git
// subprocesses per Load. Only successes are cached: a failure may be a
// directory that becomes a repository later in a long-lived process.
var (
	commonDirMu     sync.Mutex
	commonDirByPath = map[string]string{}
)

// ClearCommonDirCache drops the memoized common directories. Tests that
// create or remove repositories at a reused path within one process call it.
func ClearCommonDirCache() {
	commonDirMu.Lock()
	clear(commonDirByPath)
	commonDirMu.Unlock()
	pathFormsMu.Lock()
	clear(pathFormsByPath)
	pathFormsMu.Unlock()
	worktreesMu.Lock()
	clear(worktreesByRoot)
	worktreesMu.Unlock()
}

func commonDirCached(ctx context.Context, dir string) (string, error) {
	key := filepath.Clean(dir)
	commonDirMu.Lock()
	cached, ok := commonDirByPath[key]
	commonDirMu.Unlock()
	if ok {
		return cached, nil
	}
	common, err := gitdir.CommonDirForPath(ctx, key)
	if err != nil {
		return "", err //nolint:wrapcheck // the caller treats any failure as "not a match"
	}
	commonDirMu.Lock()
	commonDirByPath[key] = common
	commonDirMu.Unlock()
	return common, nil
}

func pathsEquivalent(a, b string) bool {
	aForms, bForms := pathForms(a), pathForms(b)
	if caseInsensitivePaths {
		foldForms(aForms)
		foldForms(bForms)
	}
	for _, x := range aForms {
		if slices.Contains(bForms, x) {
			return true
		}
	}
	return false
}

// PathIsRoot reports whether a `repos` path key names this worktree root
// exactly. Both sides are compared in raw and symlink-resolved form, because
// the key and the root can reach the same directory by different spellings — a
// worktree under a symlinked parent is the ordinary case on macOS (/tmp) and
// in dotfile-managed checkouts.
func PathIsRoot(key, worktreeRoot string) bool {
	expanded, err := ExpandTilde(key)
	if err != nil || expanded == "" {
		return false
	}
	keyForms := pathForms(expanded)
	rootForms := pathForms(worktreeRoot)
	if caseInsensitivePaths {
		foldForms(keyForms)
		foldForms(rootForms)
	}
	for _, k := range keyForms {
		if slices.Contains(rootForms, k) {
			return true
		}
	}
	return false
}

func pathForms(path string) []string {
	forms := []string{filepath.ToSlash(filepath.Clean(path))}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if slashed := filepath.ToSlash(resolved); slashed != forms[0] {
			forms = append(forms, slashed)
		}
	}
	return forms
}

func foldForms(forms []string) {
	for i := range forms {
		forms[i] = strings.ToLower(forms[i])
	}
}

// forgePrefix is the first segment of a `repos` key for info: the Entire
// forge token when there is one, otherwise the canonical host.
func forgePrefix(info *gitremote.Info) (string, bool) {
	prefix := info.Forge
	if !gitremote.IsForgePathToken(prefix) {
		prefix = info.CanonicalHost()
	}
	return prefix, prefix != ""
}

// IsFolderKey reports whether a `repos` key is a folder rule: an absolute or
// ~-relative path ending in a separator, which covers every repository at or
// under that folder rather than naming one.
func IsFolderKey(key string) bool {
	key = strings.TrimSpace(key)
	if !strings.HasSuffix(key, "/") && !strings.HasSuffix(key, `\`) {
		return false
	}
	return strings.HasPrefix(key, "/") || strings.HasPrefix(key, "~") || filepath.IsAbs(key) || filepath.VolumeName(key) != ""
}

// NamesWorktreeOfClone reports whether a trailing-slash path key names the
// root of any worktree of the clone worktreeRoot belongs to. Such a key was a
// path key before folder rules existed and keeps that meaning, so a key for a
// sibling worktree still matches this one. Worktree lists are memoized per
// root for the process; failures are not cached.
func NamesWorktreeOfClone(ctx context.Context, key, worktreeRoot string) bool {
	if PathIsRoot(key, worktreeRoot) {
		return true
	}
	return slices.ContainsFunc(cloneWorktreeRoots(ctx, worktreeRoot), func(root string) bool { return PathIsRoot(key, root) })
}

// FolderCoversSibling reports whether the folder rule key covers another
// worktree of the clone worktreeRoot belongs to (the main checkout or a linked
// worktree, which tools such as the Codex app put outside the repository's
// folder), with FolderCovers' depth. The list comes from the repository's own
// git directory, so callers apply it only to rules that turn recording off.
func FolderCoversSibling(ctx context.Context, key, worktreeRoot string) (int, bool) {
	for _, root := range cloneWorktreeRoots(ctx, worktreeRoot) {
		if depth, ok := FolderCovers(key, root); ok {
			return depth, true
		}
	}
	return 0, false
}

// cloneWorktreeRoots lists the roots of every worktree of the clone
// worktreeRoot belongs to, memoized per root for the process; failures are
// not cached and yield none.
func cloneWorktreeRoots(ctx context.Context, worktreeRoot string) []string {
	worktreesMu.Lock()
	roots, ok := worktreesByRoot[worktreeRoot]
	worktreesMu.Unlock()
	if ok {
		return roots
	}
	listed, err := gitrepo.ListWorktreePaths(ctx, worktreeRoot)
	if err != nil {
		// Not cached: the failure may be transient.
		logging.Debug(ctx, "repos: cannot list worktrees; matching this worktree only",
			slog.String("error", err.Error()))
		return nil
	}
	worktreesMu.Lock()
	worktreesByRoot[worktreeRoot] = listed
	worktreesMu.Unlock()
	return listed
}

var (
	worktreesMu     sync.Mutex
	worktreesByRoot = map[string][]string{}
)

// FolderCovers reports whether the folder rule key covers worktreeRoot (the
// root is the folder or lies under it, on a separator boundary), and how
// specific it is: the length of the folder's symlink-resolved path, so the
// closest of several matching folders is the longest. Both sides are compared in raw and
// symlink-resolved form, case-folded where the filesystem folds case.
func FolderCovers(key, worktreeRoot string) (int, bool) {
	expanded, err := ExpandTilde(key)
	if err != nil || expanded == "" {
		return 0, false
	}
	rootForms := cachedPathForms(worktreeRoot)
	folderForms := cachedPathForms(expanded)
	for _, folder := range folderForms {
		prefix := strings.TrimSuffix(folder, "/") + "/"
		for _, root := range rootForms {
			if root == folder || strings.HasPrefix(root, prefix) {
				// Ranked by the symlink-resolved spelling (the last form), so
				// every rule is measured in one coordinate system and a long
				// alias of an outer folder cannot outrank a closer one.
				return len(folderForms[len(folderForms)-1]), true
			}
		}
	}
	return 0, false
}

// pathFormsByPath memoizes pathForms (one EvalSymlinks per path) for the
// process lifetime, folded where the filesystem folds case: folder rules are
// checked on every settings.Load, several times per hook.
var (
	pathFormsMu     sync.Mutex
	pathFormsByPath = map[string][]string{}
)

func cachedPathForms(path string) []string {
	key := filepath.Clean(path)
	pathFormsMu.Lock()
	defer pathFormsMu.Unlock()
	if forms, ok := pathFormsByPath[key]; ok {
		return forms
	}
	forms := pathForms(key)
	if caseInsensitivePaths {
		foldForms(forms)
	}
	pathFormsByPath[key] = forms
	return forms
}
