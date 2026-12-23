package discovery

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestMirrorPlacements_RoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checked := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)

	if err := ModifyMirrorPlacements(dir, func(c MirrorPlacementsCache) error {
		c.Set(testKey("in.entire.io", "acme/checkpoints"), MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: checked})
		c.Set(testKey("in.entire.io", "acme/nowhere"), MirrorPlacementsEntry{CheckedAt: checked})
		return nil
	}); err != nil {
		t.Fatalf("ModifyMirrorPlacements: %v", err)
	}

	cache, err := LoadMirrorPlacements(dir)
	if err != nil {
		t.Fatalf("LoadMirrorPlacements: %v", err)
	}
	// Hosts and repositories match case-insensitively.
	e, ok := cache.Get(testKey("IN.entire.io", "Acme/Checkpoints"))
	if !ok {
		t.Fatal("entry missing")
	}
	if !slices.Equal(e.Hosts, []string{"us.entire.io"}) || e.Failed || !e.CheckedAt.Equal(checked) {
		t.Fatalf("entry = %+v", e)
	}
	// "Mirrored nowhere" is an answer and survives the round trip as one.
	e, ok = cache.Get(testKey("in.entire.io", "acme/nowhere"))
	if !ok || e.Hosts == nil || len(e.Hosts) != 0 || e.Failed {
		t.Fatalf("nowhere entry = %+v, %v; want empty non-nil hosts, not failed", e, ok)
	}
	if _, ok := cache.Get(testKey("us.entire.io", "acme/checkpoints")); ok {
		t.Fatal("an entry is per asking cluster")
	}
	other := testKey("in.entire.io", "acme/nowhere")
	other.Identity = "context|https://entire.io|other"
	if _, ok := cache.Get(other); ok {
		t.Fatal("an entry is per caller identity")
	}
}

func testKey(clusterHost, repo string) MirrorPlacementsKey {
	return MirrorPlacementsKey{Identity: "context|https://entire.io|work", ClusterHost: clusterHost, Repo: repo}
}

func TestMirrorPlacements_Fresh(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)

	tests := []struct {
		name  string
		entry MirrorPlacementsEntry
		want  bool
	}{
		{"answer within its TTL", MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: now.Add(-MirrorPlacementsTTL + time.Second)}, true},
		{"answer at its TTL", MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: now.Add(-MirrorPlacementsTTL)}, false},
		{"failure within its TTL", MirrorPlacementsEntry{Failed: true, CheckedAt: now.Add(-MirrorPlacementsRetryTTL + time.Second)}, true},
		{"failure past its shorter TTL", MirrorPlacementsEntry{Failed: true, CheckedAt: now.Add(-MirrorPlacementsRetryTTL)}, false},
		{"no mirrors within the retry TTL", MirrorPlacementsEntry{Hosts: []string{}, CheckedAt: now.Add(-MirrorPlacementsRetryTTL + time.Second)}, true},
		{"no mirrors past the retry TTL", MirrorPlacementsEntry{Hosts: []string{}, CheckedAt: now.Add(-MirrorPlacementsRetryTTL)}, false},
		{"dated in the future", MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: now.Add(time.Minute)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.entry.Fresh(now); got != tt.want {
				t.Errorf("Fresh() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Processes resolving different checkpoint repositories at once must not drop
// each other's answers: each write happens under the file's lock.
func TestMirrorPlacements_ConcurrentWritersKeepEveryEntry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const writers = 8

	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Go(func() {
			errs <- ModifyMirrorPlacements(dir, func(c MirrorPlacementsCache) error {
				c.Set(testKey("in.entire.io", fmt.Sprintf("acme/repo-%d", i)), MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: time.Now()})
				return nil
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("ModifyMirrorPlacements: %v", err)
		}
	}

	cache, err := LoadMirrorPlacements(dir)
	if err != nil {
		t.Fatalf("LoadMirrorPlacements: %v", err)
	}
	for i := range writers {
		if _, ok := cache.Get(testKey("in.entire.io", fmt.Sprintf("acme/repo-%d", i))); !ok {
			t.Errorf("entry for acme/repo-%d lost", i)
		}
	}
}

func TestMirrorPlacements_WritePrunesExpired(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()

	if err := ModifyMirrorPlacements(dir, func(c MirrorPlacementsCache) error {
		c.Set(testKey("in.entire.io", "acme/old"), MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: now.Add(-2 * MirrorPlacementsTTL)})
		c.Set(testKey("in.entire.io", "acme/old-failure"), MirrorPlacementsEntry{Failed: true, CheckedAt: now.Add(-2 * MirrorPlacementsRetryTTL)})
		c.Set(testKey("in.entire.io", "acme/current"), MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: now})
		return nil
	}); err != nil {
		t.Fatalf("ModifyMirrorPlacements: %v", err)
	}

	cache, err := LoadMirrorPlacements(dir)
	if err != nil {
		t.Fatalf("LoadMirrorPlacements: %v", err)
	}
	for _, repo := range []string{"acme/old", "acme/old-failure"} {
		if _, ok := cache.Get(testKey("in.entire.io", repo)); ok {
			t.Errorf("expired entry %s was written", repo)
		}
	}
	if _, ok := cache.Get(testKey("in.entire.io", "acme/current")); !ok {
		t.Error("current entry was pruned")
	}
}

func TestMirrorPlacements_CorruptFileReadsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, mirrorPlacementsFileName), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	cache, err := LoadMirrorPlacements(dir)
	if err != nil {
		t.Fatalf("LoadMirrorPlacements: %v", err)
	}
	if len(cache) != 0 {
		t.Fatalf("cache = %v, want empty", cache)
	}
}

// A file holding JSON null decodes into a nil map; writing to it must not
// panic, since it runs inside git hooks.
func TestMirrorPlacements_NullFileReadsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, mirrorPlacementsFileName), []byte("null\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cache, err := LoadMirrorPlacements(dir)
	if err != nil || cache == nil {
		t.Fatalf("LoadMirrorPlacements = %v, %v; want an empty, writable cache", cache, err)
	}
	if err := ModifyMirrorPlacements(dir, func(c MirrorPlacementsCache) error {
		c.Set(testKey("in.entire.io", "acme/checkpoints"), MirrorPlacementsEntry{Hosts: []string{"us.entire.io"}, CheckedAt: time.Now()})
		return nil
	}); err != nil {
		t.Fatalf("ModifyMirrorPlacements: %v", err)
	}
}

func TestMirrorPlacements_SetCopiesHosts(t *testing.T) {
	t.Parallel()
	hosts := []string{"us.entire.io"}
	cache := make(MirrorPlacementsCache)
	cache.Set(testKey("in.entire.io", "acme/checkpoints"), MirrorPlacementsEntry{Hosts: hosts})
	hosts[0] = "mutated"

	e, _ := cache.Get(testKey("in.entire.io", "acme/checkpoints"))
	if e.Hosts[0] != "us.entire.io" {
		t.Fatalf("cached hosts = %v, want the value at Set time", e.Hosts)
	}
}
