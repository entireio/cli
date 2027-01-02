package checkpoint

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/go-git/go-git/v6"

	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// OpenOptions configures Open. The zero value uses the default committed-ref
// topology and attaches no blob fetcher.
type OpenOptions struct {
	// BlobFetcher is the CLI-level on-demand blob fetcher. The checkpoint
	// package cannot resolve it itself, so the CLI layer injects it here and
	// Open attaches it to the constructed store(s). nil leaves on-demand
	// fetching off.
	BlobFetcher BlobFetchFunc

	// RefFetcher is the CLI-level on-demand checkpoint-ref fetcher, used by the
	// git-refs backend to resolve a checkpoint ref missing locally. nil leaves
	// reads local-only; ignored by the git-branch backend.
	RefFetcher RefFetchFunc

	// LegacyCopyRefFetcher asks the remote for a pre-switch hex checkpoint's ref
	// before a write under a git-refs primary copies that checkpoint from the v1
	// branch into its own ref: copying when another clone already pushed the ref
	// would fork its history. Like RefFetcher, it reports a ref the remote does
	// not have with an error wrapping plumbing.ErrReferenceNotFound. nil skips
	// the question; set it on paths that write to existing checkpoints without
	// fetching their ref first. A backfill through a store with RefFetcher
	// already fetches the ref before it reports the checkpoint missing
	// (refBaseForBackfill), so this matters most for reserved writes.
	LegacyCopyRefFetcher RefFetchFunc

	// MetadataBranchFetcher is the CLI-level v1-metadata-branch fetcher, used by
	// the git-branch backend to resolve a metadata branch missing both locally
	// and on origin (the shape a fresh clone with a dedicated checkpoint_remote
	// has). nil leaves reads local-only; ignored by the git-refs backend. Wire it
	// only on foreground read paths — see MetadataBranchFetchFunc.
	MetadataBranchFetcher MetadataBranchFetchFunc

	// RemoteRefLister is the CLI-level checkpoint-ref enumerator, used by the
	// git-refs backend's List to discover checkpoints present on the checkpoint
	// remote but not yet local (see RemoteRefListFunc). It only fires on a
	// context marked by WithRemoteListDiscovery. nil (or an unmarked context)
	// leaves List local-only; ignored by the git-branch backend.
	RemoteRefLister RemoteRefListFunc

	// Refs overrides the default committed-ref topology. A non-nil value wins,
	// e.g. attach pins reads to Primary via PrimaryAsLocalRead().
	Refs *PersistentRefs

	// ReadRemotes is the ordered checkpoint read-candidate chain (elected sync
	// remote first, then the legacy origin tier). The checkpoint package
	// cannot resolve the election itself, so cli/strategy callers inject it
	// here (strategy.CheckpointReadRemotes). The git-branch store's committed
	// reads consult these remotes' tracking refs after the local tree, selecting
	// by requested checkpoint rather than branch existence. This is a pure read;
	// local refs are never written from the chain. nil keeps the legacy
	// origin-only fallback.
	ReadRemotes []string
}

// PrimaryIsRefs reports whether the configured primary backend is the git-refs
// per-checkpoint store. It centralizes the topology check so push/pre-push code
// does not compare backend-type strings itself. A nil config (default) is the
// git-branch backend, so this returns false.
func PrimaryIsRefs(cfg *settings.CheckpointsConfig) bool {
	return cfg != nil && cfg.Primary.Type == BackendTypeGitRefs
}

// Stores is the facade returned by Open: the persistent store plus the
// resolved committed-ref topology.
type Stores struct {
	// Persistent is the committed store that serves permanent reads and writes.
	Persistent PersistentStore

	refs          PersistentRefs
	primaryIsRefs bool
}

// Open resolves the checkpoint storage topology and constructs the backing
// store(s). It keeps ref resolution, backend selection, and blob-fetcher wiring
// in one place. The primary is built through the backend registry; with no
// checkpoints config it resolves to the git-branch backend with no mirrors, so
// default behavior is unchanged. When mirrors are configured, the persistent
// store is a fan-out wrapper (reads from primary, best-effort writes to mirrors).
//
// Backend selection is read via settings.LoadCheckpointsConfig, which resolves
// like settings.Load: from the context's worktree root if set, else relative to
// the current working directory — not from repo. Callers opening a repository
// that is not the cwd should wrap ctx with that worktree root (as dispatch does).
// Resolution is fail-soft about settings CONTENT: a missing settings file, a
// whole-file JSON syntax error, or unrelated invalid fields all yield the
// default git-branch backend with no mirrors, preserving default behavior.
//
// It is not fail-soft about which repository this is. A worktree root that will
// not resolve is returned as an error rather than defaulted, because the backend
// choice would then be made for a repo we could not identify — and the settings
// file that names it is the one we failed to find. That failure is unreachable
// from a command in practice: the root pre-run refuses to run at all when the
// worktree root does not resolve. LoadCheckpointsConfig draws the same line.
//
// Open is for a CLI checkout. Its writes sign checkpoint commits as that
// checkout's settings and the host's git configuration say, and enqueue refs for
// the CLI's pre-push. A writer outside any checkout, such as a server, uses
// NewStandaloneRefsStore instead.
func Open(ctx context.Context, repo *git.Repository, opts OpenOptions) (*Stores, error) {
	refs := resolveOpenRefs(ctx, opts)
	env := OpenEnv{Repo: repo, BlobFetcher: opts.BlobFetcher, RefFetcher: opts.RefFetcher, RemoteRefLister: opts.RemoteRefLister, MetadataBranchFetcher: opts.MetadataBranchFetcher, Refs: refs, ReadRemotes: opts.ReadRemotes}

	cfg, source, err := settings.LoadCheckpointsConfigWithSource(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve checkpoints config: %w", err)
	}

	primaryType := resolvePrimaryType(cfg)
	primary, err := buildPrimary(ctx, env, primaryType, primaryConfig(cfg))
	if err != nil {
		return nil, err
	}
	mirrors, err := buildMirrors(ctx, env, cfg, primaryType)
	if err != nil {
		return nil, err
	}
	writer := newFanoutStore(primary, mirrors)

	// Kind routing: resolve id-keyed reads and backfill writes by the
	// checkpoint's format across both git backends (a ULID lives in refs, a hex
	// ID on the branch or a migrated ref), so a coexisting / mid-migration repo
	// handles either format without reconfiguring. Creates still go through
	// writer (configured primary + mirrors).
	branchStore, refsStore, err := buildKindReadStores(ctx, env, primaryType, primary)
	if err != nil {
		return nil, err
	}

	persistent := wrapKindRoutingStore(&kindRoutingStore{
		writer: writer, branch: branchStore, refs: refsStore, primaryType: primaryType,
		// The repository's settings pin git-refs; only this process writes to
		// the branch. Keep reading hex checkpoints from refs first, like every
		// other process in this repository does.
		hexReadsRefsFirst: source == settings.CheckpointsSourceClaudeCloud,
	}, opts.LegacyCopyRefFetcher)

	return &Stores{
		Persistent:    persistent,
		refs:          refs,
		primaryIsRefs: primaryType == BackendTypeGitRefs,
	}, nil
}

// buildKindReadStores returns the git-branch and git-refs read stores used for
// id-kind read routing, reusing the already-built primary for whichever kind it
// is and constructing the sibling. A non-branch/refs git-backed primary (not a
// real configuration today, since buildPrimary only accepts git-backed backends)
// yields both freshly built git stores.
func buildKindReadStores(ctx context.Context, env OpenEnv, primaryType string, primary PersistentStore) (branch, refs PersistentStore, err error) {
	switch primaryType {
	case BackendTypeGitBranch:
		branch = primary
		refs, err = build(ctx, env, BackendTypeGitRefs, nil)
	case BackendTypeGitRefs:
		refs = primary
		branch, err = build(ctx, env, BackendTypeGitBranch, nil)
	default:
		if branch, err = build(ctx, env, BackendTypeGitBranch, nil); err == nil {
			refs, err = build(ctx, env, BackendTypeGitRefs, nil)
		}
	}
	return branch, refs, err
}

// resolvePrimaryType returns the configured primary backend type, defaulting to
// the git-branch backend when none is configured.
func resolvePrimaryType(cfg *settings.CheckpointsConfig) string {
	if cfg != nil && cfg.Primary.Type != "" {
		return cfg.Primary.Type
	}
	return BackendTypeGitBranch
}

// primaryConfig returns the primary backend's config block, if any.
func primaryConfig(cfg *settings.CheckpointsConfig) json.RawMessage {
	if cfg == nil {
		return nil
	}
	return cfg.Primary.Config
}

// buildPrimary constructs the primary persistent store. The primary must be a
// git-backed backend: attach, resume, push, doctor, cleanup, and OPF all drive
// the primary's record through the repo and its refs, so a non-git-backed
// primary is rejected rather than silently half-supported.
func buildPrimary(ctx context.Context, env OpenEnv, typ string, raw json.RawMessage) (PersistentStore, error) {
	if err := ValidatePrimaryBackend(typ); err != nil {
		return nil, fmt.Errorf("checkpoints.primary: %w", err)
	}
	return build(ctx, env, typ, raw)
}

// buildMirrors constructs the mirror writers. Each backend type may appear at
// most once across the topology (primary + mirrors), so a mirror cannot reuse
// the primary's type or another mirror's. This is the conservative form of "no
// two backends may write the same target": today two backends of the same type
// share the same refs/storage, so a duplicate type is a guaranteed collision
// (e.g. a git-branch mirror under a git-branch primary would double-write the v1
// branch). A future per-mirror config (same backend type pointed at a distinct
// repo/refs) could relax this; for now it is one of each type.
func buildMirrors(ctx context.Context, env OpenEnv, cfg *settings.CheckpointsConfig, primaryType string) ([]Writer, error) {
	if cfg == nil || len(cfg.Mirrors) == 0 {
		return nil, nil
	}
	seen := map[string]bool{primaryType: true}
	mirrors := make([]Writer, 0, len(cfg.Mirrors))
	for i, m := range cfg.Mirrors {
		if _, err := lookupBackend(m.Type); err != nil {
			return nil, fmt.Errorf("checkpoints.mirrors[%d]: %w", i, err)
		}
		if seen[m.Type] {
			return nil, fmt.Errorf("checkpoints.mirrors[%d]: backend type %q is already used by the primary or another mirror; each backend type may appear at most once", i, m.Type)
		}
		seen[m.Type] = true
		// Mirrors are best-effort write-only copies whose failures are logged
		// and dropped; never pay on-demand ref-fetch network probes for them.
		mirrorEnv := env
		mirrorEnv.RefFetcher = nil
		store, err := build(ctx, mirrorEnv, m.Type, m.Config)
		if err != nil {
			return nil, fmt.Errorf("checkpoints.mirrors[%d]: %w", i, err)
		}
		mirrors = append(mirrors, store)
	}
	return mirrors, nil
}

func resolveOpenRefs(ctx context.Context, opts OpenOptions) PersistentRefs {
	if opts.Refs != nil {
		return *opts.Refs
	}
	return ResolveRefs(ctx)
}

// Refs returns the resolved committed-ref topology.
func (s *Stores) Refs() PersistentRefs { return s.refs }

// PrimaryIsRefs reports whether these stores write new checkpoints to the git-refs
// primary, i.e. whether a new checkpoint ID must be a ULID (see
// GenerateCheckpointID). It reflects the config Open resolved, so a caller that
// derives its own IDs matches the store it writes to.
func (s *Stores) PrimaryIsRefs() bool { return s.primaryIsRefs }
