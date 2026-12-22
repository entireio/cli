package discovery

import (
	"maps"
	"strings"
	"time"
)

const (
	mirrorPlacementsFileName = "mirror_placements.json"

	// MirrorPlacementsTTL is how long core's answer naming the clusters that
	// mirror a repository is reused. A mirror added to or removed from a cluster
	// is noticed within this window.
	MirrorPlacementsTTL = time.Hour

	// MirrorPlacementsRetryTTL is how long a lookup that got no answer, or an
	// answer that no cluster mirrors the repository, is remembered. Either can
	// change soon (core comes back, a new mirror finishes onboarding), and
	// either sends checkpoints somewhere other than a mirror, so it is retried
	// sooner; remembering it at all keeps a run of hooks from waiting on the
	// lookup every time.
	MirrorPlacementsRetryTTL = 5 * time.Minute
)

// MirrorPlacementsCache maps a MirrorPlacementsKey to the clusters core says
// serve a mirror of that repository. It stores the list core returned, never a
// choice made from it, so a change in how a cluster is picked needs no cache
// migration.
//
// Cache file: mirror_placements.json in the cache dir (alongside nodes.json).
// Safe to delete by hand to force a fresh lookup.
type MirrorPlacementsCache map[string]*MirrorPlacementsEntry

// MirrorPlacementsEntry is one cached answer. Freshness is computed at read
// time from CheckedAt, so a TTL change re-interprets existing entries.
type MirrorPlacementsEntry struct {
	// Hosts are the cluster hosts mirroring the repository, as core listed
	// them. Empty with Failed false means mirrored nowhere the caller can pull.
	Hosts []string `json:"hosts"`
	// Failed records a lookup that got no answer. Hosts is empty then.
	Failed    bool      `json:"failed,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Fresh reports whether the entry may still be used at now. An entry dated
// after now (a clock moved backwards) is not fresh.
func (e *MirrorPlacementsEntry) Fresh(now time.Time) bool {
	age := now.Sub(e.CheckedAt)
	return age >= 0 && age < e.ttl()
}

func (e *MirrorPlacementsEntry) expired(now time.Time) bool {
	return now.Sub(e.CheckedAt) >= e.ttl()
}

func (e *MirrorPlacementsEntry) ttl() time.Duration {
	if e.Failed || len(e.Hosts) == 0 {
		return MirrorPlacementsRetryTTL
	}
	return MirrorPlacementsTTL
}

// LoadMirrorPlacements reads the mirror placements cache. A missing or corrupt
// file yields an empty cache. Unlocked read; use ModifyMirrorPlacements for a
// read-modify-write sequence.
func LoadMirrorPlacements(cacheDir string) (MirrorPlacementsCache, error) {
	return readMirrorPlacementsNoLock(cacheFile{dir: cacheDir, name: mirrorPlacementsFileName})
}

// ModifyMirrorPlacements atomically applies fn to the mirror placements cache
// under a single exclusive flock.
func ModifyMirrorPlacements(cacheDir string, fn func(MirrorPlacementsCache) error) error {
	return modifyCacheFile(cacheDir, mirrorPlacementsFileName, readMirrorPlacementsNoLock, writeMirrorPlacementsNoLock, fn)
}

func readMirrorPlacementsNoLock(f cacheFile) (MirrorPlacementsCache, error) {
	cache := make(MirrorPlacementsCache)
	err := loadCacheFile(f, &cache, func() MirrorPlacementsCache { return make(MirrorPlacementsCache) })
	return cache, err
}

// writeMirrorPlacementsNoLock drops expired entries before writing, for the
// reason writeCacheNoLock gives.
func writeMirrorPlacementsNoLock(f cacheFile, cache MirrorPlacementsCache) error {
	now := time.Now()
	maps.DeleteFunc(cache, func(_ string, e *MirrorPlacementsEntry) bool {
		return e == nil || e.expired(now)
	})
	return writeCacheFile(f, cache)
}

// MirrorPlacementsKey names one cached answer: who asked, the cluster whose
// fronting core answered, and the GitHub repository ("owner/name") asked about.
// Core lists only the mirrors the caller may pull, so an answer for one login
// says nothing about another's.
type MirrorPlacementsKey struct {
	// Identity is the caller's local auth identity key, as
	// auth.LocalIdentityCacheKey gives it. Matched exactly.
	Identity string
	// ClusterHost and Repo are matched case-insensitively.
	ClusterHost string
	Repo        string
}

func (k MirrorPlacementsKey) String() string {
	return k.Identity + " " + strings.ToLower(k.ClusterHost) + " " + strings.ToLower(k.Repo)
}

// Get returns the entry for k, and whether there is one. The caller checks
// Fresh.
func (c MirrorPlacementsCache) Get(k MirrorPlacementsKey) (MirrorPlacementsEntry, bool) {
	e := c[k.String()]
	if e == nil {
		return MirrorPlacementsEntry{}, false
	}
	return *e, true
}

// Set records the entry for k. The host list is copied so later mutation by
// the caller can't corrupt the cache.
func (c MirrorPlacementsCache) Set(k MirrorPlacementsKey, entry MirrorPlacementsEntry) {
	entry.Hosts = append([]string{}, entry.Hosts...)
	c[k.String()] = &entry
}
