package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/clusterdiscovery"
	"github.com/entireio/cli/internal/entireclient/discovery"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// An entire:// origin gets its checkpoint URL by swapping the checkpoint repo
// into origin's own cluster address (deriveCheckpointURLFromInfo). That is a
// guess: a cluster mirrors the repositories someone onboarded to it, and the
// code repository being mirrored on a cluster says nothing about its checkpoint
// repository. A cluster without the checkpoint mirror answers every checkpoint
// push and fetch with a 404.
//
// So the derived address is checked against the clusters that do mirror the
// checkpoint repository, as core lists them. Origin's cluster is kept when it is
// one of them. Otherwise any cluster that mirrors it serves: a mirror pushes
// through to the forge and holds the same data wherever it is placed, so which
// cluster carries the traffic changes nothing about where the data goes. With no
// mirror anywhere the caller routes to the provider's own host, as for any
// remote it cannot derive a URL from.
//
// The check is opt-in on the context (WithMirrorPlacementLookup, installed by
// main) so in-process unit tests stay off the network, and its answer is
// cached beside the other discovery caches (discovery.MirrorPlacementsCache)
// so that only the first resolution in a cache window dials. Core lists only
// the mirrors the caller may pull, so an answer is cached per login: another
// account, or a fresh `entire login`, asks again.
// When core cannot be asked, the derived address is used unchanged: that was
// the behaviour before this check, and a failed lookup proves nothing about the
// cluster.

// mirrorPlacementTimeout bounds one lookup. It runs inside git hooks.
const mirrorPlacementTimeout = 3 * time.Second

// mirrorPlacementLookup lists the hosts of the clusters serving a pullable
// mirror of the GitHub repository owner/repo, asking the core that fronts
// clusterHost. An empty list means it is mirrored nowhere the caller can pull.
type mirrorPlacementLookup func(ctx context.Context, clusterHost, owner, repo string) ([]string, error)

// mirrorPlacementResolver answers which cluster serves a checkpoint mirror. It
// lives on the context for the life of one process.
type mirrorPlacementResolver struct {
	lookup mirrorPlacementLookup
	// identity names the login the lookup acts as (auth.LoginSetCacheKey).
	// Nil means one fixed, unnamed identity.
	identity func() (string, error)
	// cacheDir names the directory holding the shared cache file
	// (discovery.LoadMirrorPlacements). Nil disables the on-disk cache; the
	// in-process one still applies.
	cacheDir func() (string, error)
	now      func() time.Time

	mu sync.Mutex
	// mem holds this process's answers, so a cache directory that cannot be
	// written does not turn every resolution into a lookup.
	mem map[string]discovery.MirrorPlacementsEntry
}

type mirrorPlacementResolverKey struct{}

// WithMirrorPlacementLookup returns a context on which checkpoint URLs derived
// from an entire:// remote are checked against the clusters that actually
// mirror the checkpoint repository, asking core and caching its answer in the
// per-user cache directory. Without it the derived URL always stays on the
// remote's own cluster. main installs it on the root context.
func WithMirrorPlacementLookup(ctx context.Context) context.Context {
	if _, ok := ctx.Value(mirrorPlacementResolverKey{}).(*mirrorPlacementResolver); ok {
		return ctx
	}
	return withMirrorPlacementResolver(ctx, &mirrorPlacementResolver{
		lookup:   coreMirrorPlacements,
		identity: auth.LoginSetCacheKey,
		cacheDir: userdirs.CacheDirChecked,
		now:      time.Now,
	})
}

func withMirrorPlacementResolver(ctx context.Context, r *mirrorPlacementResolver) context.Context {
	return context.WithValue(ctx, mirrorPlacementResolverKey{}, r)
}

// coreMirrorPlacements is the production mirrorPlacementLookup. It asks the
// core fronting clusterHost — the same core the remote helper authenticates
// against for that cluster — through the pull-gated placements endpoint that
// `entire repo clone` uses, so the list holds exactly the mirrors the caller
// could fetch from. With ENTIRE_TOKEN set, coreapi.NewForCluster asks the
// token's own core instead, as for every control-plane call.
//
// The login it acts as is resolved without the "Using context" line: the
// lookup runs from `entire status` and git hooks unasked, and the git
// operation it steers names its login itself.
func coreMirrorPlacements(ctx context.Context, clusterHost, owner, repo string) ([]string, error) {
	ctx = clusterdiscovery.WithoutLoginNotice(ctx)
	client, err := coreapi.NewForCluster(ctx, clusterHost)
	if err != nil {
		return nil, fmt.Errorf("core client: %w", err)
	}
	return placementHosts(ctx, client, owner, repo)
}

// placementsClient is the part of the core client coreMirrorPlacements uses.
type placementsClient interface {
	ResolveMirrorPlacements(ctx context.Context, params coreapi.ResolveMirrorPlacementsParams) (*coreapi.ResolvePlacementsOutputBody, error)
}

// placementHosts asks client for the clusters mirroring the GitHub repository
// owner/repo and returns their hosts.
func placementHosts(ctx context.Context, client placementsClient, owner, repo string) ([]string, error) {
	out, err := client.ResolveMirrorPlacements(ctx, coreapi.ResolveMirrorPlacementsParams{
		Provider: coreapi.ResolveMirrorPlacementsProviderGithub,
		Owner:    owner,
		Repo:     repo,
	})
	if err != nil {
		// Core answers 404 for a repository it mirrors nowhere the caller can
		// pull, which is an answer rather than a failure. A core without this
		// endpoint would answer 404 too and read as "mirrored nowhere"; every
		// production core serves it, and that answer is asked again after
		// discovery.MirrorPlacementsRetryTTL.
		if coreapi.APIErrorStatus(err) == http.StatusNotFound {
			return []string{}, nil
		}
		return nil, fmt.Errorf("resolve mirror placements: %w", err)
	}
	hosts := make([]string, 0, len(out.Placements))
	for _, p := range out.Placements {
		if host := strings.TrimSpace(p.ClusterHost); host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts, nil
}

// errNoCheckpointMirror reports that no cluster mirrors the checkpoint
// repository. Callers treat it like any other derivation failure and route to
// the provider's own host.
var errNoCheckpointMirror = errors.New("checkpoint repository is not mirrored on any Entire cluster")

// deriveCheckpointURL is deriveCheckpointURLFromInfo plus, for an entire://
// remote, the check that the cluster it names mirrors the checkpoint
// repository; see the comment at the top of this file.
func deriveCheckpointURL(ctx context.Context, info *Info, config *settings.CheckpointRemoteConfig) (string, error) {
	derived, err := deriveCheckpointURLFromInfo(info, config)
	if err != nil || info.Protocol != ProtocolEntire {
		return derived, err
	}
	r, ok := ctx.Value(mirrorPlacementResolverKey{}).(*mirrorPlacementResolver)
	if !ok {
		return derived, nil
	}
	owner, repo, ok := strings.Cut(config.Repo, "/")
	if !ok {
		return derived, nil
	}
	// The remote's own repository is mirrored where the remote says it is.
	if strings.EqualFold(owner, info.Owner) && strings.EqualFold(repo, info.Repo) {
		return derived, nil
	}

	// The port is part of the cluster's address: git-remote-entire discovers
	// the cluster's core at host:port, and another port may front another
	// deployment.
	clusterHost := info.HostPort()
	listed, answered := r.placements(ctx, clusterHost, owner, repo)
	if !answered {
		return derived, nil
	}
	hosts := usableMirrorHosts(ctx, listed)
	if len(listed) > 0 && len(hosts) == 0 {
		// Core named mirrors, none of them usable: that says nothing about
		// whether the remote's cluster has one.
		return derived, nil
	}
	host, mirrored := pickMirrorHost(info, hosts)
	if !mirrored {
		return "", fmt.Errorf("%w (asked the core for %s)", errNoCheckpointMirror, clusterHost)
	}
	if strings.EqualFold(host, clusterHost) {
		return derived, nil
	}
	logging.Info(ctx, "checkpoint-remote: checkpoint repository is not mirrored on the remote's cluster; using another cluster that mirrors it",
		slog.String("checkpoint_repo", config.Repo),
		slog.String("remote_cluster", clusterHost),
		slog.String("checkpoint_cluster", host),
	)
	// Another cluster's address: the remote's port belongs to its own cluster.
	return fmt.Sprintf("entire://%s/%s/%s", host, info.Forge, config.Repo), nil
}

// usableMirrorHosts drops hosts that are not a bare host[:port]. A host goes
// into the entire:// URL git pushes checkpoints to with the user's credentials,
// so one carrying URL syntax (`in.entire.io@elsewhere.example`) could send them
// to another server. Applied to the cached list as well as a fresh one.
func usableMirrorHosts(ctx context.Context, hosts []string) []string {
	usable := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if err := gitremote.ValidateClusterHost(h); err != nil {
			logging.Warn(ctx, "checkpoint-remote: ignoring an invalid cluster host in core's mirror placements",
				slog.String("error", err.Error()),
			)
			continue
		}
		usable = append(usable, h)
	}
	return usable
}

// pickMirrorHost chooses the cluster to reach the checkpoint mirror through:
// the remote's own cluster when it mirrors the repository, otherwise the first
// mirroring cluster in sorted order, so every process picks the same one.
// mirrored is false when there is none. The remote's own cluster is returned
// as its host[:port], keeping the remote's own address as before this check.
func pickMirrorHost(remote *Info, hosts []string) (host string, mirrored bool) {
	if len(hosts) == 0 {
		return "", false
	}
	for _, h := range hosts {
		if isRemoteCluster(remote, h) {
			return remote.HostPort(), true
		}
	}
	sorted := slices.Clone(hosts)
	slices.SortFunc(sorted, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return sorted[0], true
}

// isRemoteCluster reports whether a host core listed names the remote's own
// cluster. A listed host without a port matches the remote on any port, since
// a cluster may be registered by name alone; one with a port must name the
// remote's port, 443 standing in for none.
func isRemoteCluster(remote *Info, listed string) bool {
	host, port := listed, ""
	if h, p, err := net.SplitHostPort(listed); err == nil {
		host, port = h, p
	}
	if !strings.EqualFold(host, remote.Host) {
		return false
	}
	return port == "" || httpsPort(port) == httpsPort(remote.Port)
}

func httpsPort(port string) string {
	if port == "" {
		return "443"
	}
	return port
}

// placements returns the cluster hosts mirroring owner/repo as seen from
// clusterHost's core, from the cache when it holds a fresh answer. answered is
// false when no answer is available, fresh or from a lookup.
func (r *mirrorPlacementResolver) placements(ctx context.Context, clusterHost, owner, repo string) (hosts []string, answered bool) {
	key := discovery.MirrorPlacementsKey{ClusterHost: clusterHost, Repo: owner + "/" + repo}
	if r.identity != nil {
		id, err := r.identity()
		if err != nil {
			// The lookup would act as this same unreadable login.
			logging.Debug(ctx, "checkpoint-remote: no login identity for the mirror placement lookup; keeping the remote's cluster",
				slog.String("error", err.Error()),
			)
			return nil, false
		}
		key.Identity = id
	}
	memKey := key.String()

	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if e, ok := r.mem[memKey]; ok && e.Fresh(now) {
		return e.Hosts, !e.Failed
	}
	if e, ok := r.readCached(ctx, key); ok && e.Fresh(now) {
		r.remember(memKey, e)
		return e.Hosts, !e.Failed
	}

	// r.mu stays held across the lookup on purpose: resolutions in one process
	// (status asks for both push and fetch URLs) wait for the first answer
	// instead of each dialing core. Lookups are rare, so serializing them
	// across repositories costs nothing that matters.
	lookupCtx, cancel := context.WithTimeout(ctx, mirrorPlacementTimeout)
	found, err := r.lookup(lookupCtx, clusterHost, owner, repo)
	cancel()
	entry := discovery.MirrorPlacementsEntry{Hosts: found, CheckedAt: r.now()}
	if err != nil && ctx.Err() != nil {
		// The caller gave up (an interrupted hook): that says nothing about
		// core, so nothing is remembered for other processes.
		return nil, false
	}
	if err != nil {
		logging.Debug(ctx, "checkpoint-remote: mirror placement lookup failed; keeping the remote's cluster",
			slog.String("cluster", clusterHost),
			slog.String("checkpoint_repo", key.Repo),
			slog.String("error", err.Error()),
		)
		entry = discovery.MirrorPlacementsEntry{Failed: true, CheckedAt: entry.CheckedAt}
	}
	if entry.Hosts == nil {
		entry.Hosts = []string{}
	}
	r.remember(memKey, entry)
	r.writeCached(ctx, key, entry)
	return entry.Hosts, !entry.Failed
}

func (r *mirrorPlacementResolver) remember(key string, e discovery.MirrorPlacementsEntry) {
	if r.mem == nil {
		r.mem = make(map[string]discovery.MirrorPlacementsEntry)
	}
	r.mem[key] = e
}

// readCached returns the shared cache's entry. An unreadable cache is an empty
// one: it only ever saves a lookup.
func (r *mirrorPlacementResolver) readCached(ctx context.Context, key discovery.MirrorPlacementsKey) (discovery.MirrorPlacementsEntry, bool) {
	if r.cacheDir == nil {
		return discovery.MirrorPlacementsEntry{}, false
	}
	dir, err := r.cacheDir()
	if err != nil {
		logging.Debug(ctx, "checkpoint-remote: mirror placement cache unavailable", slog.String("error", err.Error()))
		return discovery.MirrorPlacementsEntry{}, false
	}
	cache, err := discovery.LoadMirrorPlacements(dir)
	if err != nil {
		logging.Debug(ctx, "checkpoint-remote: could not read mirror placement cache", slog.String("error", err.Error()))
		return discovery.MirrorPlacementsEntry{}, false
	}
	return cache.Get(key)
}

// writeCached stores one entry in the shared cache, under its lock.
func (r *mirrorPlacementResolver) writeCached(ctx context.Context, key discovery.MirrorPlacementsKey, e discovery.MirrorPlacementsEntry) {
	if r.cacheDir == nil {
		return
	}
	dir, err := r.cacheDir()
	if err != nil {
		return
	}
	if err := discovery.ModifyMirrorPlacements(dir, func(c discovery.MirrorPlacementsCache) error {
		c.Set(key, e)
		return nil
	}); err != nil {
		logging.Debug(ctx, "checkpoint-remote: could not write mirror placement cache", slog.String("error", err.Error()))
	}
}
