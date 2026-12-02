package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"golang.org/x/mod/semver"
)

// Remote install orchestration: resolve tag → fetch metadata → download +
// verify + extract → place under pkg/<name>/ → link into bin/ → write
// manifest. The bin/ link goes through the same InstallPluginFromPath used
// by local-dev installs, so conflict handling, atomic replace, and the
// Windows symlink fallbacks are shared, not duplicated.

// maxTagFallbacks bounds how many tags we walk down when the newest tag has
// no published assets (tag pushed, release not finished).
const maxTagFallbacks = 3

// RemoteInstallOptions configures InstallPluginFromRepo. It holds only genuine
// options — the repository and the expected name are required arguments,
// because a caller that omits either is making a decision, not accepting a
// default.
type RemoteInstallOptions struct {
	// Pin, when non-empty, installs exactly this tag and marks the
	// manifest pinned so upgrade skips it.
	Pin string
	// Force replaces an existing managed entry with the same name.
	Force bool
	// AllowUnverified permits installing a release that publishes no
	// checksums.txt covering this platform. Off by default: downloading and
	// executing an unauthenticated binary is the supply-chain risk the
	// checksum path exists to remove, so it takes an explicit opt-in.
	AllowUnverified bool

	// heldPluginLock names the plugin whose lock the caller already holds
	// (UpgradeInstalledPlugin), so the install does not take it again: the
	// lock is not reentrant.
	heldPluginLock string
}

// RemoteInstallResult is what a successful remote install produced.
type RemoteInstallResult struct {
	Installed *InstalledPlugin
	Manifest  *PluginManifest
	Metadata  *PluginMetadata
	// SkippedTags lists newer tags that were passed over for missing
	// assets, newest first. Callers surface these as warnings.
	SkippedTags []string
	// ReplacedFrom is the repository a --force install displaced, set only
	// when it differs from the one just installed. --force is *for* replacing,
	// so this is not an error — but the confirmation for a URL install names a
	// URL, never the plugin it is about to overwrite, and the remote picks that
	// name. Surfacing it is what turns an uninformed replacement into an
	// informed one, and gives the user the URL to put things back.
	ReplacedFrom string
}

// InstallPluginFromRepo installs a plugin from a git repository URL.
// Dependency resolution deliberately does not happen here — callers
// (the install command) plan and confirm dependency installs first.
// expectedName is the plugin name the caller has already committed to — the
// index entry the user asked for, the requirement being satisfied, or the
// plugin being upgraded. Pass "" only for a bare `install <url>`, where the
// repository legitimately names itself; installRepoAtTag explains why a
// mismatch is otherwise fatal.
//
// It is a required argument rather than an options field on purpose. As a
// field it could be silently omitted, and omitting it reopens a no-prompt
// name-substitution hole; as an argument, passing "" is a visible choice at
// the call site.
func InstallPluginFromRepo(ctx context.Context, repoURL, expectedName string, opts RemoteInstallOptions) (*RemoteInstallResult, error) {
	repoURL = strings.TrimRight(repoURL, "/")

	var tags []string
	if opts.Pin != "" {
		tags = []string{opts.Pin}
	} else {
		var err error
		stopTags := startPluginStep(ctx, "Finding latest plugin release...")
		tags, err = listRemoteSemverTags(ctx, repoURL)
		stopTags()
		if err != nil {
			return nil, err
		}
		if len(tags) == 0 {
			return nil, fmt.Errorf("%s has no stable semver tags; prereleases are skipped, so pass --pin <tag> to install one (or a non-semver tag)", redactURL(repoURL))
		}
		if len(tags) > maxTagFallbacks {
			tags = tags[:maxTagFallbacks]
		}
	}

	var lastErr error
	for i, tag := range tags {
		res, err := installRepoAtTag(ctx, repoURL, expectedName, tag, opts)
		if err == nil {
			res.SkippedTags = tags[:i]
			return res, nil
		}
		lastErr = err
		if !errors.Is(err, errAssetNotFound) {
			return nil, err
		}
	}
	return nil, lastErr
}

func installRepoAtTag(ctx context.Context, repoURL, expectedName, tag string, opts RemoteInstallOptions) (*RemoteInstallResult, error) {
	stopMetadata := startPluginStep(ctx, fmt.Sprintf("Fetching plugin metadata for %s...", tag))
	meta, err := fetchPluginMetadataAtTag(ctx, repoURL, tag)
	stopMetadata()
	if err != nil {
		return nil, err
	}
	name, err := remotePluginName(meta, repoURL, expectedName)
	if err != nil {
		return nil, err
	}
	// Decide under the plugin's lock, and keep it through placement: the
	// checks below would otherwise go stale during the download (a remove
	// completing, another install landing first).
	if opts.heldPluginLock != name {
		release, err := lockPlugin(ctx, name, true)
		if err != nil {
			return nil, err
		}
		defer release()
	}

	existing, err := FindInstalledPlugin(name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !opts.Force {
		return nil, fmt.Errorf("plugin %q already installed at %s; use --force to replace", name, existing.Path)
	}
	// Note a --force replace that changes where the plugin comes from. A repo
	// move is legitimate (entire-sem → entire-graph), which is why this is not
	// refused — but the caller should be able to tell the user what was
	// displaced and from where.
	var replacedFrom string
	if existing != nil {
		if prev, prevErr := LoadPluginManifest(name); prevErr == nil && prev != nil &&
			normalizeRepoURL(prev.RepoURL) != normalizeRepoURL(repoURL) {
			replacedFrom = prev.RepoURL
		}
	}

	staging, err := os.MkdirTemp("", "entire-plugin-fetch-")
	if err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	// Best-effort cleanup of our own temp dir. Forget before RemoveAll: the
	// staging root below is memoized under this path, and a cached root that
	// outlives its directory is a handle to an unlinked inode — one leaked fd
	// and one dead registry entry per plugin installed, N per `plugin upgrade`.
	// plugin_fetch.go opens the same directory, so this one Forget covers both.
	defer func() {
		osroot.Forget(staging)
		_ = os.RemoveAll(staging)
	}()
	// The staging directory gets a root too. It holds a downloaded archive and
	// whatever the extractor pulls out of it, and it is the one place a future
	// change that honours archive entry names would write.
	stagingRoot, err := osroot.Shared(staging)
	if err != nil {
		return nil, fmt.Errorf("open staging dir: %w", err)
	}

	asset, err := downloadPluginAsset(ctx, meta, repoURL, name, tag, staging, opts.AllowUnverified)
	if err != nil {
		return nil, err
	}

	stopInstall := startPluginStep(ctx, fmt.Sprintf("Installing entire-%s %s...", name, tag))
	defer stopInstall()
	binBase := pluginBinaryName(name)
	stagedName := "extracted-" + binBase
	if err := extractPluginBinary(asset.Path, name, stagingRoot, stagedName); err != nil {
		return nil, err
	}

	// BinarySHA256 is filled in by placeStagedBinary once the binary is placed.
	manifest := &PluginManifest{
		Name:        name,
		RepoURL:     repoURL,
		Tag:         tag,
		Asset:       asset.Asset,
		SHA256:      asset.SHA256,
		Unverified:  !asset.Verified,
		Pinned:      opts.Pin != "",
		InstalledAt: time.Now().UTC(),
	}
	// Recorded either way, so a no-op upgrade never fetches it again.
	agentHelp := meta != nil && bool(meta.AgentHelp)
	manifest.AgentHelp = &agentHelp
	if meta != nil {
		manifest.Requires = meta.Requires
		manifest.Description = meta.Description
	}
	// End the step before placement: it may wait for the plugin tree lock,
	// which announces that wait on the same writer, and two spinners would
	// take turns redrawing one terminal line. Placement itself is quick.
	stopInstall()
	if err := placeStagedBinary(ctx, stagingRoot, stagedName, manifest); err != nil {
		return nil, err
	}
	entry, err := FindInstalledPlugin(name)
	if err != nil {
		return nil, err
	}
	return &RemoteInstallResult{Installed: entry, Manifest: manifest, Metadata: meta, ReplacedFrom: replacedFrom}, nil
}

// remotePluginName is the name a remote install lands under, checked against
// the name the caller committed to.
func remotePluginName(meta *PluginMetadata, repoURL, expectedName string) (string, error) {
	// The installed name comes from the *remote* — entire-plugin.yml's name:,
	// else the repo basename.
	var name string
	if meta != nil && meta.Name != "" {
		name = meta.Name
	} else {
		var err error
		if name, err = pluginNameFromRepoURL(repoURL); err != nil {
			return "", err
		}
	}

	// Reconcile it with what the caller asked for. Unchecked, the remote chose
	// the name unilaterally, which broke three things:
	//
	//  - `install <index-name>` could install something else entirely: the
	//    index entry says "safe", the repo declares "hijack", and the user gets
	//    entire-hijack on PATH with no prompt (index installs never prompt).
	//  - --force escalated across plugins: the already-installed check below
	//    tests the *remote-declared* name, so reinstalling A let A's repo
	//    declare name: B and replace an unrelated installed B.
	//  - A dependency installed under a different name never satisfied the
	//    requirement, so dependencySatisfied/doctor reported it missing forever
	//    and every future parent install re-attempted it.
	//
	// Fatal rather than a warning: every caller that sets ExpectedName has
	// already made a trust decision about *that* name, and silently honoring a
	// different one voids it. A legitimate rename is a catalog or requirement
	// to fix, and the message says so.
	if expectedName != "" && name != expectedName {
		return "", fmt.Errorf(
			"%s declares plugin name %q but %q was requested; refusing to install under a name that was not asked for (update the plugin index entry or the requirement if the plugin was renamed)",
			redactURL(repoURL), name, expectedName)
	}
	return name, nil
}

// placeStagedBinary moves the extracted binary into pkg/<name>/, records
// manifest (setting its BinarySHA256) and swaps the bin/ entry onto it. It
// either completes or leaves the previous install in place, holding the
// plugin tree's lock throughout so no concurrent install sweeps its backup.
func placeStagedBinary(ctx context.Context, stagingRoot *os.Root, stagedName string, manifest *PluginManifest) (retErr error) {
	release, err := lockPluginTree(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	name := manifest.Name
	binBase := pluginBinaryName(name)
	pkgDir, err := EnsurePluginPkgDir(name)
	if err != nil {
		return err
	}
	pkgName, err := pluginPkgName(name)
	if err != nil {
		return err
	}
	pluginTreeRoot, err := pluginRoot(true)
	if err != nil {
		return err
	}
	sweepOldBinaries(pluginTreeRoot, pkgName)
	pkgBinName := pkgName + "/" + binBase
	pkgBin := filepath.Join(pkgDir, binBase)
	// pkg/<name>/ is what upgrade compares against, so it must not record the
	// new tag unless the bin/ entry — what actually runs — moved to it too.
	// Otherwise a failed bin/ swap (a running .exe on Windows) leaves the
	// manifest on the new tag and the entry on the old one, and every later
	// `plugin upgrade` reports "up to date" over a stale binary. Keep the
	// previous binary and manifest restorable until the swap has succeeded.
	prev, err := stashPreviousPkgInstall(pluginTreeRoot, pkgName, binBase)
	if err != nil {
		return err
	}
	installed := false
	defer func() {
		if installed {
			prev.discard()
			return
		}
		if rbErr := prev.restore(); rbErr != nil {
			retErr = errors.Join(retErr, rbErr)
		}
	}()
	if err := replaceBinary(stagingRoot, stagedName, pluginTreeRoot, pkgBinName); err != nil {
		return fmt.Errorf("place plugin binary: %w", err)
	}

	// Digest the binary we actually placed, not just the archive it came from.
	// asset.SHA256 covers the downloaded asset, which is discarded with the
	// staging dir — so it records provenance but can never detect later
	// tampering. binDigest is what `plugin doctor` re-checks.
	binDigest, err := fileSHA256(pkgBin)
	if err != nil {
		return fmt.Errorf("hash installed plugin binary: %w", err)
	}

	manifest.BinarySHA256 = binDigest
	// The manifest is written before the bin/ link, immediately after the
	// binary swap. Ordering matters because replaceBinary has already mutated
	// pkg/<name>/: until the manifest catches up, it records the *previous*
	// tag and binary_sha256 while the new binary is on disk, and
	// checkManagedBinaryIntegrity reads that as tampering — a permanent false
	// alarm on a perfectly good install. Writing it here leaves only the local
	// re-hash above in that window.
	//
	// If the bin/ link then fails, the deferred restore puts the previous
	// binary and manifest back together, so pkg/ and bin/ agree on the old
	// version and the next upgrade retries.
	if err := SavePluginManifest(manifest); err != nil {
		return err
	}
	prev.newManifestWritten = true

	if _, err := placeManagedEntry(InstallPluginOptions{SourcePath: pkgBin, Force: true}); err != nil {
		return err
	}
	// The bin/ entry now runs the new binary: from here on pkg/ must stay on
	// the new version too, whatever else fails.
	installed = true
	return nil
}

// pkgInstallBackup is the previous contents of pkg/<name>/ held during a
// remote install: the binary moved aside to a .old- name, and the manifest's
// bytes. Both are nil/empty when there was nothing to keep.
type pkgInstallBackup struct {
	root         *os.Root
	binName      string
	asideName    string // "" when there was no previous binary
	linked       bool   // asideName is a second hard link, binName untouched by the stash
	manifestName string
	manifest     []byte // nil when there was no previous manifest
	// newManifestWritten is set once the install has written its own
	// manifest; until then the manifest on disk is still the previous one.
	newManifestWritten bool
}

// pkgBackupLink creates the hard link stashPreviousPkgInstall prefers; a seam
// so tests can force the rename fallback used where hard links are unavailable.
var pkgBackupLink = func(root *os.Root, oldName, newName string) error { return root.Link(oldName, newName) }

// stashPreviousPkgInstall keeps the current pkg binary under a .old- name and
// reads the current manifest so restore can put both back. The binary gets a
// second hard link under that name, so it stays in place — and the Unix bin/ symlink to it
// stays valid — until replaceBinary swaps it atomically. Where hardlinks are
// unavailable it is moved instead, which also works on Windows while the
// binary runs: a running executable can be renamed, just not replaced.
func stashPreviousPkgInstall(root *os.Root, pkgName, binBase string) (*pkgInstallBackup, error) {
	b := &pkgInstallBackup{
		root:         root,
		binName:      pkgName + "/" + binBase,
		manifestName: pkgName + "/" + pluginManifestFileName,
	}
	data, err := readFileLimitedIn(root, b.manifestName, maxPluginManifestSize)
	switch {
	case err == nil:
		b.manifest = data
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read previous plugin manifest: %w", err)
	}
	aside := oldBinaryAsideName(b.binName)
	if _, err := root.Lstat(b.binName); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return b, nil
		}
		return nil, fmt.Errorf("stat previous plugin binary: %w", err)
	}
	b.linked = pkgBackupLink(root, b.binName, aside) == nil
	if !b.linked {
		if err := root.Rename(b.binName, aside); err != nil {
			return nil, fmt.Errorf("move previous plugin binary aside: %w", err)
		}
	}
	b.asideName = aside
	return b, nil
}

// restore puts the previous binary and manifest back, replacing whatever the
// failed install wrote. With no previous install, it removes the new ones so
// a failed first install leaves no manifest claiming success.
//
// The manifest is only touched if the install wrote its own; before that the
// one on disk is still the previous one. When it was written, it is restored
// first and the binary put back only once that succeeded: a manifest that
// could not be restored still records the new tag, and pairing that with the
// old binary is the mismatch the stash exists to prevent (`plugin upgrade`
// would call the stale binary up to date). The new binary under the new tag is
// consistent; the .old- copy is swept on a later install. A failure before the
// manifest was written always gets the previous binary back: returning early
// there would strand it under its .old- name and leave the plugin unrunnable.
func (b *pkgInstallBackup) restore() error {
	untouched := b.binaryUntouched()
	if untouched {
		// The install failed before replacing binName, so it is still the
		// previous binary: drop the extra link. Renaming the link back would
		// fail on Windows while that binary runs ("Access is denied"), and
		// on Unix renaming a link onto its own file is a no-op that leaves
		// the .old- link behind.
		_ = b.root.Remove(b.asideName) //nolint:errcheck // swept on a later install
	}
	if b.newManifestWritten {
		if err := b.restoreManifest(); err != nil {
			return err
		}
	}
	switch {
	case untouched:
	case b.asideName != "":
		if err := b.root.Rename(b.asideName, b.binName); err != nil {
			return fmt.Errorf("restore previous plugin binary: %w", err)
		}
	default:
		if err := b.root.Remove(b.binName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove plugin binary: %w", err)
		}
	}
	return nil
}

// restoreManifest puts the previous manifest back, or removes the failed
// first install's.
func (b *pkgInstallBackup) restoreManifest() error {
	if b.manifest != nil {
		if err := jsonutil.WriteFileAtomicIn(b.root, b.manifestName, b.manifest, 0o644); err != nil {
			return fmt.Errorf("restore previous plugin manifest: %w", err)
		}
		return nil
	}
	if err := b.root.Remove(b.manifestName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove plugin manifest: %w", err)
	}
	return nil
}

// binaryUntouched reports whether binName is still the very file the stash
// hard-linked aside, i.e. nothing replaced it.
func (b *pkgInstallBackup) binaryUntouched() bool {
	if !b.linked {
		return false
	}
	aside, err := b.root.Lstat(b.asideName)
	if err != nil {
		return false
	}
	cur, err := b.root.Lstat(b.binName)
	return err == nil && os.SameFile(aside, cur)
}

// discard drops the previous binary once the new install is complete. On
// Windows it fails while the old version still runs; sweepOldBinaries removes
// it on a later install.
func (b *pkgInstallBackup) discard() {
	if b.asideName != "" {
		_ = b.root.Remove(b.asideName) //nolint:errcheck // swept on a later install
	}
}

// UpgradeOutcome describes what UpgradeInstalledPlugin did.
type UpgradeOutcome struct {
	Name string
	// Pinned: skipped because the manifest is pinned.
	Pinned bool
	// UpToDate: already at the newest tag.
	UpToDate bool
	// FromTag/ToTag are set when an upgrade actually happened.
	FromTag, ToTag string
}

// UpgradeInstalledPlugin re-resolves the newest tag for a remote-installed
// plugin and reinstalls when it differs from the manifest's tag. Plugins
// without a manifest (local-dev symlinks) are not upgradable.
//
// The plugin's lock is held from reading the manifest to the end of the
// install, so the decision — still installed? pinned? which tag? — cannot be
// overtaken by a concurrent `plugin remove` or `plugin install --pin`.
func UpgradeInstalledPlugin(ctx context.Context, name string) (*UpgradeOutcome, error) {
	release, err := lockPlugin(ctx, name, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("plugin %q is not installed", name)
	}
	if err != nil {
		return nil, err
	}
	defer release()
	m, err := LoadPluginManifest(name)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, noUpgradeManifestError(name)
	}
	if m.Pinned {
		backfillManifestMetadata(ctx, m)
		return &UpgradeOutcome{Name: name, Pinned: true}, nil
	}
	tags, err := listRemoteSemverTags(ctx, m.RepoURL)
	if err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		return nil, fmt.Errorf("%s has no stable semver tags; prereleases are skipped, so pass --pin <tag> to move to one", redactURL(m.RepoURL))
	}
	// Semver comparison, not string equality: "v0.2.0" and "0.2.0" are the
	// same version, and a remote that re-tagged with the other spelling
	// must not trigger a reinstall.
	if semver.Compare(canonicalSemver(tags[0]), canonicalSemver(m.Tag)) <= 0 {
		backfillManifestMetadata(ctx, m)
		return &UpgradeOutcome{Name: name, UpToDate: true}, nil
	}
	// Inherit the install-time trust decision: a plugin the user knowingly
	// installed unverified shouldn't start failing on upgrade, and one
	// installed verified must not silently downgrade to unverified.
	res, err := InstallPluginFromRepo(ctx, m.RepoURL, name, RemoteInstallOptions{
		Force: true, AllowUnverified: m.Unverified, heldPluginLock: name,
	})
	if err != nil {
		return nil, err
	}
	// The install may have fallen back past an asset-less newest tag and
	// landed on the version already installed — that's up-to-date, not an
	// upgrade line claiming X → X.
	if semver.Compare(canonicalSemver(res.Manifest.Tag), canonicalSemver(m.Tag)) <= 0 {
		return &UpgradeOutcome{Name: name, UpToDate: true}, nil
	}
	return &UpgradeOutcome{Name: name, FromTag: m.Tag, ToTag: res.Manifest.Tag}, nil
}

// backfillManifestMetadata records the description and the agent_help
// declaration from entire-plugin.yml at the installed tag in a manifest that
// lacks either, for the upgrade branches that return without reinstalling
// (pinned, up to date). Installs made before manifests recorded them would
// otherwise stay out of root help and agent-help's pointers until their
// author tagged a new release, and a pinned one forever.
//
// The tag is the installed one, not the newest, so the text describes the
// binary that runs. Best effort: the upgrade outcome must not depend on it, so
// failures are logged and dropped, to be retried on the next upgrade.
// agent_help is recorded true or false, so an install fetches for it at most
// once; a plugin whose metadata has no description still pays one fetch per
// upgrade for that, as before. Metadata naming another plugin is not this
// plugin's: nothing is taken from it, and agent_help is recorded false.
// The caller holds the plugin's lock.
func backfillManifestMetadata(ctx context.Context, m *PluginManifest) {
	if m.Description != "" && m.AgentHelp != nil {
		return
	}
	meta, err := pluginMetadataBackfillFetch(ctx, m.RepoURL, m.Tag)
	if err != nil {
		logging.Debug(ctx, "plugin upgrade: metadata backfill fetch failed", "plugin", m.Name, "error", err.Error())
		return
	}
	if meta != nil && meta.Name != "" && meta.Name != m.Name {
		meta = nil
	}
	changed := false
	if m.Description == "" && meta != nil && meta.Description != "" {
		m.Description, changed = meta.Description, true
	}
	if m.AgentHelp == nil {
		// Recorded true or false, so the tag isn't fetched for it again.
		agentHelp := meta != nil && bool(meta.AgentHelp)
		m.AgentHelp, changed = &agentHelp, true
	}
	if !changed {
		return
	}
	if err := SavePluginManifest(m); err != nil {
		logging.Debug(ctx, "plugin upgrade: metadata backfill save failed", "plugin", m.Name, "error", err.Error())
	}
}

// pluginMetadataBackfillFetch is backfillManifestMetadata's fetch, a seam
// for tests.
var pluginMetadataBackfillFetch = fetchPluginMetadataAtTag

// noUpgradeManifestError explains why name, which has no install manifest,
// cannot be upgraded: it is not installed at all (perhaps removed meanwhile),
// or it is a local-dev install.
func noUpgradeManifestError(name string) error {
	if existing, err := FindInstalledPlugin(name); err == nil && existing == nil {
		return fmt.Errorf("plugin %q is not installed", name)
	}
	return fmt.Errorf("plugin %q has no install manifest (local-dev install?); reinstall it from its repository URL to make it upgradable", name)
}

// replaceBinary moves src over dest atomically. On Windows, a running
// executable can't be replaced (sharing violation) but it *can* be renamed:
// move the old binary aside to a .old-<rand> file and retry; leftovers are
// swept on the next install. os.Rename fails across filesystems (staging is
// in the system temp dir), so a copy fallback covers that case.
// srcName is a name inside srcRoot (the staging dir); destName a name inside
// destRoot (the managed tree). The two are separate roots because staging is in
// the system temp dir, which is also why the cross-device copy fallback exists.
func replaceBinary(srcRoot *os.Root, srcName string, destRoot *os.Root, destName string) error {
	// os.Rename across two roots has no root-scoped form, so the cross-root move
	// uses absolute paths built from each root's own name. Both halves are still
	// resolved through their roots for every other operation, and the copy
	// fallback below — the path that actually runs whenever /tmp is a different
	// filesystem — is fully rooted on both sides.
	src := filepath.Join(srcRoot.Name(), filepath.FromSlash(srcName))
	dest := filepath.Join(destRoot.Name(), filepath.FromSlash(destName))
	err := os.Rename(src, dest)
	if err == nil {
		return nil
	}
	if runtime.GOOS == windowsGOOS {
		if asideErr := destRoot.Rename(destName, oldBinaryAsideName(destName)); asideErr == nil {
			if err = os.Rename(src, dest); err == nil {
				return nil
			}
		}
	}
	// Cross-device rename: copy + fsync-free write, then remove src.
	in, openErr := srcRoot.Open(srcName)
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	defer in.Close()
	if writeErr := writeExecutable(destRoot, destName, in); writeErr != nil {
		return errors.Join(err, writeErr)
	}
	_ = srcRoot.Remove(srcName) //nolint:errcheck // best-effort cleanup of our own staging file
	return nil
}

// oldBinaryAsideName returns a unique .old- sibling name for the rename-aside
// trick. Random suffix so concurrent upgrades can't collide.
func oldBinaryAsideName(destName string) string {
	return destName + ".old-" + asideSuffix()
}

// asideSuffix is the random part of a rename-aside name, shared by the pkg/
// (oldBinaryAsideName) and bin/ (oldManagedEntryName) schemes.
func asideSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "fallback"
	}
	return hex.EncodeToString(b[:])
}

// sweepOldBinaries best-effort removes .old-* leftovers from the Windows
// rename-aside fallback in a pkg dir.
func sweepOldBinaries(root *os.Root, pkgName string) {
	sweepAsideLeftovers(root, pkgName, func(name string) bool { return strings.Contains(name, ".old-") })
}

// sweepAsideLeftovers best-effort removes the entries of dir that isLeftover
// matches. Failures are ignored: the files are inert, and one still held by a
// running process on Windows is swept again on the next install.
func sweepAsideLeftovers(root *os.Root, dir string, isLeftover func(name string) bool) {
	entries, err := osroot.ReadDirNoSymlinks(root, dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if isLeftover(e.Name()) {
			_ = root.Remove(dir + "/" + e.Name()) //nolint:errcheck // inert leftovers; swept again next install
		}
	}
}

// RemoveManagedPlugin removes a plugin's bin entries and its pkg dir.
// The dependency guard lives in the command layer so --force can bypass it.
// ctx bounds the wait for another install holding the plugin tree, and
// carries the writer that wait is announced on (see lockPluginTree).
func RemoveManagedPlugin(ctx context.Context, name string) error {
	// Lock order: the plugin's own lock, then the tree's.
	releasePlugin, err := lockPluginIfNamed(ctx, name, false)
	if err != nil {
		return err
	}
	defer releasePlugin()
	release, err := lockPluginTree(ctx, false)
	switch {
	case err == nil:
		defer release()
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	// No plugin tree at all: RemoveInstalledPlugin reports "not installed".
	if err := RemoveInstalledPlugin(name); err != nil {
		return err
	}
	return RemovePluginPkg(name)
}
