package clusterdiscovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/internal/entireclient/discovery"
)

// schemeRewriteTransport rewrites the scheme to http (DiscoverAPI hard-codes
// https://) while leaving the host untouched, so a cross-origin redirect
// reaches its real target rather than being pinned back to the first server.
type schemeRewriteTransport struct{ base http.RoundTripper }

func (s schemeRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = "http"
	return s.base.RoundTrip(req)
}

// apiDiscoveryBody carries issuer/audience/jwks_uris alongside trusted_issuers
// to prove the CLI reads only trusted_issuers and ignores the rest (audience is
// derived from the data host origin; jwks is server-side).
const apiDiscoveryBody = `{
  "issuer": "https://us.auth.partial.to",
  "trusted_issuers": ["https://us.auth.partial.to", "https://eu.auth.partial.to"],
  "audience": "https://partial.to",
  "jwks_uris": {"https://us.auth.partial.to": "https://us.auth.partial.to/.well-known/jwks.json"}
}`

func TestDiscoverAPI(t *testing.T) {
	t.Parallel()

	t.Run("parses the document on 200", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, APIPath, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(apiDiscoveryBody)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		doc, err := DiscoverAPI(t.Context(), "partial.to", hostPinningClient(t, srv), t.Logf)
		require.NoError(t, err)
		assert.Equal(t, []string{"https://us.auth.partial.to", "https://eu.auth.partial.to"}, doc.TrustedIssuers)
	})

	t.Run("retries one 504", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if hits.Add(1) == 1 {
				http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(apiDiscoveryBody)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		doc, err := DiscoverAPI(t.Context(), "partial.to", hostPinningClient(t, srv), t.Logf)
		require.NoError(t, err)
		assert.Equal(t, []string{"https://us.auth.partial.to", "https://eu.auth.partial.to"}, doc.TrustedIssuers)
		assert.EqualValues(t, 2, hits.Load())
	})

	// 404 (deployment predating the well-known), 503 (unconfigured), transport
	// failure, malformed body, and an incomplete document all fold into
	// ErrDiscoveryUnavailable so the caller has a single fallback signal.
	t.Run("404 → ErrDiscoveryUnavailable", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		}))
		defer srv.Close()

		_, err := DiscoverAPI(t.Context(), "partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})

	t.Run("503 → ErrDiscoveryUnavailable", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not configured", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		_, err := DiscoverAPI(t.Context(), "partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})

	t.Run("transport error → ErrDiscoveryUnavailable", func(t *testing.T) {
		t.Parallel()
		client := deadPinningClient(t)

		_, err := DiscoverAPI(t.Context(), "partial.to", client, t.Logf)
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})

	t.Run("malformed JSON → ErrDiscoveryUnavailable", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{not json`)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		_, err := DiscoverAPI(t.Context(), "partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})

	// A trust-root fetch must not follow a 3xx to another origin. The redirect
	// target serves a perfectly valid document, so this test only passes if the
	// redirect is genuinely refused (not merely erroring on a loop): following
	// it would succeed and return the target's doc.
	t.Run("refuses cross-origin redirect → ErrDiscoveryUnavailable", func(t *testing.T) {
		t.Parallel()
		target := httptest.NewServer(apiHandler(t, "https://us.auth.partial.to"))
		defer target.Close()
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+APIPath, http.StatusFound)
		}))
		defer redirector.Close()

		// schemeRewriteClient rewrites the hard-coded https:// to http:// but
		// leaves the host alone, so the redirect actually reaches `target`
		// rather than being pinned back to `redirector`.
		client := &http.Client{Transport: schemeRewriteTransport{base: newTestTransport(t)}}
		host := strings.TrimPrefix(redirector.URL, "http://")

		doc, err := DiscoverAPI(t.Context(), host, client, t.Logf)
		assert.Nil(t, doc, "must not return the redirect target's document")
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})

	t.Run("missing trusted_issuers → ErrDiscoveryUnavailable", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Only audience, no trusted_issuers — the one field the CLI needs.
			_, _ = w.Write([]byte(`{"audience":"https://partial.to"}`)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		_, err := DiscoverAPI(t.Context(), "partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})
}

func apiHandler(t *testing.T, trustedIssuers ...string) http.HandlerFunc {
	t.Helper()
	doc := APIResponse{TrustedIssuers: trustedIssuers}
	body, err := json.Marshal(doc)
	require.NoError(t, err)
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, APIPath, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body) //nolint:errcheck // test handler
	}
}

func TestResolveContextForAPI(t *testing.T) {
	t.Parallel()

	t.Run("active context wins when eligible, returns the doc", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(apiHandler(t, "https://us.auth.partial.to", "https://eu.auth.partial.to"))
		defer srv.Close()

		configDir := t.TempDir()
		require.NoError(t, contexts.Save(configDir, &contexts.File{
			CurrentContext: "me@us-partial",
			Contexts: []*contexts.Context{
				{Name: "me@prod", CoreURL: "https://us.auth.entire.io", Sub: "me", KeychainService: "kc:prod"},
				{Name: "me@us-partial", CoreURL: "https://us.auth.partial.to", Sub: "me", KeychainService: "kc:partial"},
			},
		}))

		c, err := ResolveContextForAPI(t.Context(), configDir, t.TempDir(), "partial.to", hostPinningClient(t, srv), t.Logf)
		require.NoError(t, err)
		assert.Equal(t, "me@us-partial", c.Name)
	})

	// The `ENTIRE_API_BASE_URL=https://partial.to entire activity` case: the
	// active login is on a core this host doesn't trust. The one saved login
	// that would work is named, never used unasked — the data API never
	// auto-selects.
	t.Run("unrelated active context names the eligible login instead of using it", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(apiHandler(t, "https://us.auth.partial.to", "https://eu.auth.partial.to"))
		defer srv.Close()

		configDir := t.TempDir()
		require.NoError(t, contexts.Save(configDir, &contexts.File{
			CurrentContext: "me@prod",
			Contexts: []*contexts.Context{
				{Name: "me@prod", CoreURL: "https://us.auth.entire.io", Sub: "me", KeychainService: "kc:prod"},
				{Name: "me@staging", CoreURL: "https://eu.auth.partial.to", Sub: "me", KeychainService: "kc:staging"},
			},
		}))

		_, err := ResolveContextForAPI(t.Context(), configDir, t.TempDir(), "partial.to", hostPinningClient(t, srv), t.Logf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `API host partial.to does not accept your active login "me@prod"`)
		assert.Contains(t, err.Error(), "These saved logins can authenticate it: me@staging")
		assert.Contains(t, err.Error(), "entire auth switch")
	})

	t.Run("no eligible context → login hint naming the API host's servers", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(apiHandler(t, "https://us.auth.partial.to"))
		defer srv.Close()

		configDir := t.TempDir()
		require.NoError(t, contexts.Save(configDir, &contexts.File{
			CurrentContext: "me@prod",
			Contexts:       []*contexts.Context{{Name: "me@prod", CoreURL: "https://us.auth.entire.io", Sub: "me", KeychainService: "kc:prod"}},
		}))

		_, err := ResolveContextForAPI(t.Context(), configDir, t.TempDir(), "partial.to", hostPinningClient(t, srv), t.Logf)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrDiscoveryUnavailable, "a reachable-but-unmatched API is a real login error, not a fallback case")
		assert.Contains(t, err.Error(), "API host partial.to does not accept your active login")
		assert.Contains(t, err.Error(), "no other saved login does either")
		assert.Contains(t, err.Error(), "https://us.auth.partial.to", "name the server that would work")
		assert.Contains(t, err.Error(), "entire login --server")
	})

	// Two eligible contexts leave nothing to auto-select: the resolver refuses to
	// guess which account acts, and names both, sorted.
	t.Run("several eligible contexts are ambiguous", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(apiHandler(t, "https://us.auth.partial.to"))
		defer srv.Close()

		configDir := t.TempDir()
		require.NoError(t, contexts.Save(configDir, &contexts.File{
			CurrentContext: "me@prod",
			Contexts: []*contexts.Context{
				{Name: "me@prod", CoreURL: "https://us.auth.entire.io", Sub: "me", KeychainService: "kc:prod"},
				{Name: "bob@partial", CoreURL: "https://us.auth.partial.to", Sub: "bob", KeychainService: "kc:b"},
				{Name: "alice@partial", CoreURL: "https://us.auth.partial.to", Sub: "alice", KeychainService: "kc:a"},
			},
		}))

		_, err := ResolveContextForAPI(t.Context(), configDir, t.TempDir(), "partial.to", hostPinningClient(t, srv), t.Logf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "multiple login contexts can authenticate against API host partial.to")
		assert.Contains(t, err.Error(), "alice@partial, bob@partial", "sorted, not in stored order")
	})

	t.Run("unadvertised → ErrDiscoveryUnavailable for fallback", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		}))
		defer srv.Close()

		_, err := ResolveContextForAPI(t.Context(), t.TempDir(), t.TempDir(), "partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrDiscoveryUnavailable)
	})
}

// countingAPIHandler serves a fixed trust-root document and counts how many
// times /.well-known/entire-api.json is hit, so tests can assert cache hits vs
// live fetches.
func countingAPIHandler(t *testing.T, calls *int32, trustedIssuers ...string) http.HandlerFunc {
	t.Helper()
	doc := APIResponse{TrustedIssuers: trustedIssuers}
	body, err := json.Marshal(doc)
	require.NoError(t, err)
	return func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		assert.Equal(t, APIPath, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body) //nolint:errcheck // test handler
	}
}

func partialContexts(t *testing.T, configDir string) {
	t.Helper()
	require.NoError(t, contexts.Save(configDir, &contexts.File{
		CurrentContext: "me@us-partial",
		Contexts: []*contexts.Context{
			{Name: "me@us-partial", CoreURL: "https://us.auth.partial.to", Sub: "me", KeychainService: "kc:partial"},
		},
	}))
}

// TestResolveContextForAPI_CachedAcrossCalls: the first call fetches
// /.well-known/entire-api.json and caches it; the second is served from
// api_discovery.json with no network hit — symmetric with the cluster cache.
func TestResolveContextForAPI_CachedAcrossCalls(t *testing.T) {
	t.Parallel()
	var calls int32
	srv := httptest.NewServer(countingAPIHandler(t, &calls, "https://us.auth.partial.to"))
	defer srv.Close()

	configDir := t.TempDir()
	cacheDir := t.TempDir()
	partialContexts(t, configDir)

	c, err := ResolveContextForAPI(t.Context(), configDir, cacheDir, "partial.to", hostPinningClient(t, srv), t.Logf)
	require.NoError(t, err)
	assert.Equal(t, "me@us-partial", c.Name)
	require.Equal(t, int32(1), atomic.LoadInt32(&calls), "first call fetches /.well-known")

	c2, err := ResolveContextForAPI(t.Context(), configDir, cacheDir, "partial.to", hostPinningClient(t, srv), t.Logf)
	require.NoError(t, err)
	assert.Equal(t, "me@us-partial", c2.Name)
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls), "second call is served from the api-discovery cache")

	// The trusted issuers are persisted (in the cores cache, separate file).
	cache, err := discovery.LoadAPICores(cacheDir)
	require.NoError(t, err)
	entry, fresh, ok := cache.GetEntry("partial.to")
	require.True(t, ok)
	assert.True(t, fresh)
	assert.Equal(t, []string{"https://us.auth.partial.to"}, entry.CoreURLs)
}

// TestResolveContextForAPI_StaleFallbackOnFetchFailure: a present-but-stale
// cache entry is used when the live re-fetch fails, so a brief outage doesn't
// break the command — and crucially does NOT degrade to ErrDiscoveryUnavailable
// (which would drop the caller to static resolution).
func TestResolveContextForAPI_StaleFallbackOnFetchFailure(t *testing.T) {
	t.Parallel()
	// Server always 503s, so every live fetch fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not configured", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	configDir := t.TempDir()
	cacheDir := t.TempDir()
	partialContexts(t, configDir)

	// Seed a stale entry (fetched longer ago than the TTL).
	require.NoError(t, discovery.ModifyAPICores(cacheDir, func(c discovery.ClusterCoresCache) error {
		c["partial.to"] = &discovery.CoresEntry{
			CoreURLs:  []string{"https://us.auth.partial.to"},
			FetchedAt: time.Now().Add(-discovery.ClusterCoresTTL - time.Hour),
		}
		return nil
	}))

	c, err := ResolveContextForAPI(t.Context(), configDir, cacheDir, "partial.to", hostPinningClient(t, srv), t.Logf)
	require.NoError(t, err, "stale cache entry should rescue a failed re-fetch")
	require.NotErrorIs(t, err, ErrDiscoveryUnavailable)
	assert.Equal(t, "me@us-partial", c.Name)
}
