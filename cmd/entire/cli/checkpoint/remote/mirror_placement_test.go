package remote

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/discovery"
)

// fakePlacements is a mirrorPlacementLookup serving a fixed answer and
// recording every call.
type fakePlacements struct {
	mu    sync.Mutex
	hosts []string
	err   error
	calls []string
}

func (f *fakePlacements) lookup(_ context.Context, clusterHost, owner, repo string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, clusterHost+" "+owner+"/"+repo)
	return f.hosts, f.err
}

func (f *fakePlacements) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// testCacheDir is a cacheDir naming a fresh temp directory, so no test reads
// or writes the developer's cache.
func testCacheDir(t *testing.T) func() (string, error) {
	t.Helper()
	dir := t.TempDir()
	return func() (string, error) { return dir, nil }
}

// testClock is a settable clock.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestResolver(f *fakePlacements, cacheDir func() (string, error), clock *testClock) *mirrorPlacementResolver {
	return &mirrorPlacementResolver{lookup: f.lookup, cacheDir: cacheDir, now: clock.Now}
}

var checkpointsConfig = &settings.CheckpointRemoteConfig{Provider: ProviderGitHub, Repo: "acme/checkpoints"}

func TestDeriveCheckpointURL_MirrorPlacement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		remoteURL string
		hosts     []string
		lookupErr error
		// noResolver leaves the context without WithMirrorPlacementLookup.
		noResolver bool
		wantURL    string
		wantNoMir  bool
		wantCalls  int
	}{
		{
			name:      "remote's cluster mirrors the checkpoint repo",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     []string{"us.entire.io", "in.entire.io"},
			wantURL:   "entire://in.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "cluster host compared case-insensitively",
			remoteURL: "entire://IN.entire.io/gh/acme/app",
			hosts:     []string{"in.entire.io"},
			wantURL:   "entire://IN.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "another cluster serves when the remote's has no mirror",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     []string{"us.entire.io", "eu.entire.io"},
			wantURL:   "entire://eu.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "the remote cluster's port is not carried to another cluster",
			remoteURL: "entire://in.entire.io:8443/gh/acme/app",
			hosts:     []string{"us.entire.io"},
			wantURL:   "entire://us.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "the remote cluster's port is kept when it mirrors the repo",
			remoteURL: "entire://in.entire.io:8443/gh/acme/app",
			hosts:     []string{"us.entire.io", "in.entire.io:8443"},
			wantURL:   "entire://in.entire.io:8443/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "a listed host without the port is the remote's cluster",
			remoteURL: "entire://in.entire.io:8443/gh/acme/app",
			hosts:     []string{"us.entire.io", "in.entire.io"},
			wantURL:   "entire://in.entire.io:8443/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "a listed :443 is the remote's cluster without a port",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     []string{"aws-us.entire.io", "in.entire.io:443"},
			wantURL:   "entire://in.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "a listed port other than the remote's is another cluster",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     []string{"in.entire.io:8443"},
			wantURL:   "entire://in.entire.io:8443/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "a host carrying URL syntax is never used",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     []string{"a.entire.io@evil.example", "us.entire.io", "b.entire.io/x"},
			wantURL:   "entire://us.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "only unusable hosts keeps the remote's cluster",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     []string{"a.entire.io@evil.example"},
			wantURL:   "entire://in.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:      "mirrored nowhere fails derivation",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			hosts:     nil,
			wantNoMir: true,
			wantCalls: 1,
		},
		{
			name:      "failed lookup keeps the remote's cluster",
			remoteURL: "entire://in.entire.io/gh/acme/app",
			lookupErr: errors.New("core unreachable"),
			wantURL:   "entire://in.entire.io/gh/acme/checkpoints",
			wantCalls: 1,
		},
		{
			name:       "no lookup on a context without the resolver",
			remoteURL:  "entire://in.entire.io/gh/acme/app",
			hosts:      []string{"us.entire.io"},
			noResolver: true,
			wantURL:    "entire://in.entire.io/gh/acme/checkpoints",
		},
		{
			name:      "checkpoint repo that is the remote's own repo is not looked up",
			remoteURL: "entire://in.entire.io/gh/acme/checkpoints",
			hosts:     []string{"us.entire.io"},
			wantURL:   "entire://in.entire.io/gh/acme/checkpoints",
		},
		{
			name:      "direct transports are not looked up",
			remoteURL: "git@github.com:acme/app.git",
			hosts:     []string{"us.entire.io"},
			wantURL:   "git@github.com:acme/checkpoints.git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakePlacements{hosts: tt.hosts, err: tt.lookupErr}
			ctx := context.Background()
			if !tt.noResolver {
				clock := &testClock{now: time.Now()}
				ctx = withMirrorPlacementResolver(ctx, newTestResolver(f, testCacheDir(t), clock))
			}
			info, err := ParseURL(tt.remoteURL)
			if err != nil {
				t.Fatalf("ParseURL(%q): %v", tt.remoteURL, err)
			}

			got, err := deriveCheckpointURL(ctx, info, checkpointsConfig)
			if tt.wantNoMir {
				if !errors.Is(err, errNoCheckpointMirror) {
					t.Fatalf("deriveCheckpointURL() = %q, %v; want errNoCheckpointMirror", got, err)
				}
			} else {
				if err != nil {
					t.Fatalf("deriveCheckpointURL() error = %v", err)
				}
				if got != tt.wantURL {
					t.Errorf("deriveCheckpointURL() = %q, want %q", got, tt.wantURL)
				}
			}
			if n := f.callCount(); n != tt.wantCalls {
				t.Errorf("lookup calls = %d (%v), want %d", n, f.calls, tt.wantCalls)
			}
			if tt.wantCalls > 0 && !slices.Contains(f.calls, info.HostPort()+" acme/checkpoints") {
				t.Errorf("lookup calls = %v, want one asking %s for acme/checkpoints", f.calls, info.HostPort())
			}
		})
	}
}

func TestMirrorPlacementResolver_CachesAcrossProcesses(t *testing.T) {
	t.Parallel()

	cacheDir := testCacheDir(t)
	clock := &testClock{now: time.Now()}
	f := &fakePlacements{hosts: []string{"us.entire.io"}}
	info, err := ParseURL("entire://in.entire.io/gh/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	derive := func() string {
		t.Helper()
		// A fresh resolver per call stands in for a fresh process: only the
		// file carries the answer across.
		ctx := withMirrorPlacementResolver(context.Background(), newTestResolver(f, cacheDir, clock))
		got, err := deriveCheckpointURL(ctx, info, checkpointsConfig)
		if err != nil {
			t.Fatalf("deriveCheckpointURL() error = %v", err)
		}
		return got
	}

	const want = "entire://us.entire.io/gh/acme/checkpoints"
	if got := derive(); got != want {
		t.Fatalf("first derive = %q, want %q", got, want)
	}
	clock.advance(discovery.MirrorPlacementsTTL - time.Minute)
	if got := derive(); got != want {
		t.Fatalf("cached derive = %q, want %q", got, want)
	}
	if n := f.callCount(); n != 1 {
		t.Fatalf("lookup calls within the TTL = %d, want 1", n)
	}

	// Once the answer expires, core is asked again and a mirror added to the
	// remote's own cluster is picked up.
	f.mu.Lock()
	f.hosts = []string{"us.entire.io", "in.entire.io"}
	f.mu.Unlock()
	clock.advance(2 * time.Minute)
	if got := derive(); got != "entire://in.entire.io/gh/acme/checkpoints" {
		t.Fatalf("derive after expiry = %q, want the remote's own cluster", got)
	}
	if n := f.callCount(); n != 2 {
		t.Fatalf("lookup calls after expiry = %d, want 2", n)
	}
}

func TestMirrorPlacementResolver_FailureRememberedBriefly(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Now()}
	f := &fakePlacements{err: errors.New("core unreachable")}
	r := newTestResolver(f, testCacheDir(t), clock)
	ctx := withMirrorPlacementResolver(context.Background(), r)

	for range 3 {
		if _, answered := r.placements(ctx, "in.entire.io", "acme", "checkpoints"); answered {
			t.Fatal("placements() answered = true for a failed lookup")
		}
	}
	if n := f.callCount(); n != 1 {
		t.Fatalf("lookup calls while the failure is remembered = %d, want 1", n)
	}

	clock.advance(discovery.MirrorPlacementsRetryTTL)
	f.mu.Lock()
	f.err = nil
	f.hosts = []string{"in.entire.io"}
	f.mu.Unlock()
	hosts, answered := r.placements(ctx, "in.entire.io", "acme", "checkpoints")
	if !answered || !slices.Equal(hosts, []string{"in.entire.io"}) {
		t.Fatalf("placements() after the failure expired = %v, %v; want [in.entire.io], true", hosts, answered)
	}
	if n := f.callCount(); n != 2 {
		t.Fatalf("lookup calls after the failure expired = %d, want 2", n)
	}
}

// A lookup cut short because the caller gave up says nothing about core, so it
// is not remembered for later resolutions or other processes.
func TestMirrorPlacementResolver_CancelledLookupNotRemembered(t *testing.T) {
	t.Parallel()

	cacheDir := testCacheDir(t)
	clock := &testClock{now: time.Now()}
	f := &fakePlacements{hosts: []string{"us.entire.io"}}
	r := newTestResolver(f, cacheDir, clock)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	f.mu.Lock()
	f.err = cancelled.Err()
	f.mu.Unlock()
	if _, answered := r.placements(cancelled, "in.entire.io", "acme", "checkpoints"); answered {
		t.Fatal("placements() answered = true for a cancelled lookup")
	}
	dir, err := cacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if cache, err := discovery.LoadMirrorPlacements(dir); err != nil || len(cache) != 0 {
		t.Fatalf("cache after a cancelled lookup = %v, %v; want empty", cache, err)
	}

	f.mu.Lock()
	f.err = nil
	f.mu.Unlock()
	hosts, answered := r.placements(context.Background(), "in.entire.io", "acme", "checkpoints")
	if !answered || !slices.Equal(hosts, []string{"us.entire.io"}) {
		t.Fatalf("placements() after a cancelled lookup = %v, %v; want [us.entire.io], true", hosts, answered)
	}
	if n := f.callCount(); n != 2 {
		t.Fatalf("lookup calls = %d, want 2", n)
	}
}

// Core lists only the mirrors the caller may pull, so one login's "mirrored
// nowhere" must not be served to another, in this process or the next.
func TestMirrorPlacementResolver_AnswersArePerLogin(t *testing.T) {
	t.Parallel()

	cacheDir := testCacheDir(t)
	clock := &testClock{now: time.Now()}
	f := &fakePlacements{hosts: []string{}}
	info, err := ParseURL("entire://in.entire.io/gh/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	login := "context|https://entire.io|no-access"
	shared := newTestResolver(f, cacheDir, clock)
	shared.identity = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return login, nil
	}
	switchLogin := func(id string, hosts []string) {
		mu.Lock()
		login = id
		mu.Unlock()
		f.mu.Lock()
		f.hosts = hosts
		f.mu.Unlock()
	}
	deriveWith := func(r *mirrorPlacementResolver) (string, error) {
		return deriveCheckpointURL(withMirrorPlacementResolver(context.Background(), r), info, checkpointsConfig)
	}

	if _, err := deriveWith(shared); !errors.Is(err, errNoCheckpointMirror) {
		t.Fatalf("no-access login: error = %v, want errNoCheckpointMirror", err)
	}

	switchLogin("context|https://entire.io|member", []string{"us.entire.io"})
	const want = "entire://us.entire.io/gh/acme/checkpoints"
	if got, err := deriveWith(shared); err != nil || got != want {
		t.Fatalf("same process after switching login = %q, %v; want %q", got, err, want)
	}
	next := newTestResolver(f, cacheDir, clock)
	next.identity = shared.identity
	if got, err := deriveWith(next); err != nil || got != want {
		t.Fatalf("next process = %q, %v; want %q", got, err, want)
	}
	if n := f.callCount(); n != 2 {
		t.Fatalf("lookup calls = %d, want one per login", n)
	}

	// Each login's answer is still cached for that login.
	switchLogin("context|https://entire.io|no-access", []string{"us.entire.io"})
	if _, err := deriveWith(newTestResolver(f, cacheDir, clock)); err != nil {
		// A resolver without an identity is a different (unnamed) login.
		t.Fatalf("unnamed login: error = %v", err)
	}
	if _, err := deriveWith(shared); !errors.Is(err, errNoCheckpointMirror) {
		t.Fatalf("back to the no-access login: error = %v, want its cached errNoCheckpointMirror", err)
	}
	if n := f.callCount(); n != 3 {
		t.Fatalf("lookup calls = %d, want 3 (the unnamed login asked once)", n)
	}
}

func TestMirrorPlacementResolver_UnreadableLoginKeepsDerivedURL(t *testing.T) {
	t.Parallel()

	f := &fakePlacements{hosts: []string{"us.entire.io"}}
	r := newTestResolver(f, testCacheDir(t), &testClock{now: time.Now()})
	r.identity = func() (string, error) { return "", errors.New("parse ENTIRE_TOKEN claims: malformed") }
	info, err := ParseURL("entire://in.entire.io/gh/acme/app")
	if err != nil {
		t.Fatal(err)
	}

	got, err := deriveCheckpointURL(withMirrorPlacementResolver(context.Background(), r), info, checkpointsConfig)
	if err != nil {
		t.Fatalf("deriveCheckpointURL() error = %v", err)
	}
	if want := "entire://in.entire.io/gh/acme/checkpoints"; got != want {
		t.Fatalf("deriveCheckpointURL() = %q, want %q", got, want)
	}
	if n := f.callCount(); n != 0 {
		t.Fatalf("lookup calls = %d, want 0", n)
	}
}

// fakePlacementsClient serves one ResolveMirrorPlacements response.
type fakePlacementsClient struct {
	out    *coreapi.ResolvePlacementsOutputBody
	err    error
	params coreapi.ResolveMirrorPlacementsParams
}

func (c *fakePlacementsClient) ResolveMirrorPlacements(_ context.Context, params coreapi.ResolveMirrorPlacementsParams) (*coreapi.ResolvePlacementsOutputBody, error) {
	c.params = params
	return c.out, c.err
}

func TestPlacementHosts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		out     *coreapi.ResolvePlacementsOutputBody
		err     error
		want    []string
		wantErr bool
	}{
		{
			name: "lists every placement's cluster host, dropping blank ones",
			out: &coreapi.ResolvePlacementsOutputBody{Placements: []coreapi.ResolvedPlacement{
				{ClusterHost: "us.entire.io"},
				{ClusterHost: "  "},
				{ClusterHost: " eu.entire.io "},
			}},
			want: []string{"us.entire.io", "eu.entire.io"},
		},
		{
			name: "404 is an answer: mirrored nowhere",
			err:  &coreapi.ErrorModelStatusCode{StatusCode: http.StatusNotFound},
			want: []string{},
		},
		{
			name:    "any other status is a failure",
			err:     &coreapi.ErrorModelStatusCode{StatusCode: http.StatusInternalServerError},
			wantErr: true,
		},
		{
			name:    "a transport error is a failure",
			err:     errors.New("connection refused"),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := &fakePlacementsClient{out: tt.out, err: tt.err}
			got, err := placementHosts(context.Background(), client, "acme", "checkpoints")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("placementHosts() = %v, nil; want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("placementHosts() error = %v", err)
			}
			if got == nil || !slices.Equal(got, tt.want) {
				t.Errorf("placementHosts() = %#v, want %#v", got, tt.want)
			}
			want := coreapi.ResolveMirrorPlacementsParams{Provider: coreapi.ResolveMirrorPlacementsProviderGithub, Owner: "acme", Repo: "checkpoints"}
			if client.params != want {
				t.Errorf("asked core with %+v, want %+v", client.params, want)
			}
		})
	}
}

func TestMirrorPlacementResolver_UnwritableCacheStillMemoizes(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Now()}
	f := &fakePlacements{hosts: []string{"in.entire.io"}}
	broken := func() (string, error) { return "", errors.New("no cache dir") }
	r := newTestResolver(f, broken, clock)
	ctx := withMirrorPlacementResolver(context.Background(), r)

	for range 3 {
		if _, answered := r.placements(ctx, "in.entire.io", "acme", "checkpoints"); !answered {
			t.Fatal("placements() answered = false")
		}
	}
	if n := f.callCount(); n != 1 {
		t.Fatalf("lookup calls = %d, want 1", n)
	}
}

func TestPickMirrorHost_DeterministicFallback(t *testing.T) {
	t.Parallel()

	for _, hosts := range [][]string{
		{"us.entire.io", "eu.entire.io", "jp.entire.io"},
		{"jp.entire.io", "us.entire.io", "eu.entire.io"},
	} {
		got, ok := pickMirrorHost(&Info{Host: "in.entire.io"}, hosts)
		if !ok || got != "eu.entire.io" {
			t.Errorf("pickMirrorHost(%v) = %q, %v; want eu.entire.io, true", hosts, got, ok)
		}
	}
}

// The resolution functions route through the placement check on both sides:
// a cluster without the checkpoint mirror sends pushes and fetches to a
// cluster that has one, and no mirror anywhere routes to the provider.
func TestCheckpointURLs_FollowMirrorPlacement(t *testing.T) {
	tests := []struct {
		name    string
		hosts   []string
		wantURL string
	}{
		{
			name:    "another cluster's mirror",
			hosts:   []string{"us.entire.io"},
			wantURL: "entire://us.entire.io/gh/acme/checkpoints",
		},
		{
			name:    "no mirror routes to the provider",
			hosts:   nil,
			wantURL: "git@github.com:acme/checkpoints.git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", "entire://in.entire.io/gh/acme/app")
			writeSettings(t, repoDir, `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`)
			t.Chdir(repoDir)

			clock := &testClock{now: time.Now()}
			f := &fakePlacements{hosts: tt.hosts}
			ctx := withMirrorPlacementResolver(context.Background(), newTestResolver(f, testCacheDir(t), clock))

			pushURL, enabled, err := PushURL(ctx, "origin")
			if err != nil {
				t.Fatalf("PushURL() error = %v", err)
			}
			if !enabled || pushURL != tt.wantURL {
				t.Errorf("PushURL() = %q, %v; want %q, true", pushURL, enabled, tt.wantURL)
			}

			fetchURL, err := FetchURL(ctx)
			if err != nil {
				t.Fatalf("FetchURL() error = %v", err)
			}
			if fetchURL != tt.wantURL {
				t.Errorf("FetchURL() = %q, want %q", fetchURL, tt.wantURL)
			}
			if n := f.callCount(); n != 1 {
				t.Errorf("lookup calls = %d, want 1 (the second resolution is answered from memory)", n)
			}
		})
	}
}
