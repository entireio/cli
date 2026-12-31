package clusterdiscovery

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostPinningClient returns an http.Client that rewrites every request
// to hit srv. Lets the discovery helper assemble its
// "https://<clusterHost>/..." URL while we still serve responses from
// an httptest server on localhost.
func hostPinningClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return &http.Client{
		Transport: rewritingTransport{base: newTestTransport(t), scheme: srvURL.Scheme, host: srvURL.Host},
	}
}

// deadPinningClient returns a client pinned to a 127.0.0.1 address that
// accepts connections and immediately closes them, so every request
// through it fails. fetchWellKnownJSON wraps any transport error as
// ErrUnreachable, so callers asserting on that keep working.
//
// Do not build this by starting an httptest.Server and closing it to free
// the port. Tests here run with t.Parallel(), so another test's
// httptest.NewServer can be handed the released port and answer a request
// this client expects to fail — and that foreign request also trips the
// other test's in-handler path assertion. CI hit exactly that: one event
// failed both TestResolve_PreAudienceEntryNotUsedAsDiscoveryFallback
// (its "unreachable" cluster answered) and TestResolveContextForAPI
// (apiHandler saw /.well-known/entire-cluster.json). Holding the listener
// for the test's lifetime keeps the port ours.
func deadPinningClient(t *testing.T) *http.Client {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		// If Accept ever fails for a reason other than our own Close, drop the
		// listener with it. A bound port with nobody accepting completes the
		// handshake from the kernel backlog, so requests would hang instead of
		// failing.
		defer func() { _ = l.Close() }()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return &http.Client{
		Transport: rewritingTransport{base: newTestTransport(t), scheme: "http", host: l.Addr().String()},
	}
}

// newTestTransport gives each test its own connection pool. Sharing
// http.DefaultTransport is unsafe here: httptest.Server.Close calls
// http.DefaultTransport.CloseIdleConnections as a courtesy to its users
// (net/http/httptest/server.go), so one parallel test's teardown can close
// a pooled connection another test is about to reuse — and net/http does
// not retry that error.
func newTestTransport(t *testing.T) *http.Transport {
	t.Helper()
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	tr := base.Clone()
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

type rewritingTransport struct {
	base   http.RoundTripper
	scheme string
	host   string
}

func (r rewritingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = r.scheme
	req.URL.Host = r.host

	return r.base.RoundTrip(req)
}

func TestDiscover(t *testing.T) {
	t.Run("returns parsed core_urls on 200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, Path, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"core_urls":["https://eu.auth.partial.to","https://us.auth.partial.to"]}`)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		body, err := Discover(t.Context(), "royalcanin.partial.to", hostPinningClient(t, srv), t.Logf)
		require.NoError(t, err)
		assert.Equal(t, []string{"https://eu.auth.partial.to", "https://us.auth.partial.to"}, body.CoreURLs)
	})

	t.Run("HTTP 503 → ErrNoIssuers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "cluster discovery not configured", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrNoIssuers)
	})

	t.Run("empty core_urls → ErrNoCoreURLs", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"core_urls":[]}`)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		assert.ErrorIs(t, err, ErrNoCoreURLs)
	})

	t.Run("non-200 non-503 surfaces as generic error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer srv.Close()

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrUnreachable)
		require.NotErrorIs(t, err, ErrNoIssuers)
		require.NotErrorIs(t, err, ErrNoCoreURLs)
	})

	t.Run("transport error → ErrUnreachable", func(t *testing.T) {
		// A host that never answers. From the caller's POV this is
		// indistinguishable from a typo'd host like "foo.invalid";
		// both deserve the same actionable nudge.
		client := deadPinningClient(t)

		_, err := Discover(t.Context(), "rc.partial.to", client, t.Logf)
		assert.ErrorIs(t, err, ErrUnreachable)
	})

	t.Run("malformed JSON surfaces as decode error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{not json`)) //nolint:errcheck // test handler
		}))
		defer srv.Close()

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		require.Error(t, err)
		// Not a sentinel — caller falls through to the generic
		// "cluster discovery for <host>" wrapper.
		assert.False(t, errors.Is(err, ErrUnreachable) || errors.Is(err, ErrNoIssuers) || errors.Is(err, ErrNoCoreURLs),
			"decode error should not match any sentinel: %v", err)
	})

	t.Run("nil debugf is allowed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer srv.Close()

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), nil)
		assert.Error(t, err)
	})
}

// TestTrustedLoginServers normalises the advertised cores for display: whitespace
// and trailing slashes trimmed, blanks dropped, duplicates collapsed, advertised
// order kept (the resource lists its preferred core first).
func TestTrustedLoginServers(t *testing.T) {
	t.Parallel()
	got := trustedLoginServers([]string{"https://us.entire.io/", " ", " https://eu.entire.io ", "https://us.entire.io", ""})
	assert.Equal(t, []string{"https://us.entire.io", "https://eu.entire.io"}, got)
}

func TestMain(m *testing.M) {
	retryPause = 0
	os.Exit(m.Run())
}

func setRetryPause(t *testing.T, d time.Duration) {
	t.Helper()
	prev := retryPause
	retryPause = d
	t.Cleanup(func() { retryPause = prev })
}

// answeringServer answers each request with the next status in turn, repeating
// the last, and serves a valid document on 200. A status of 0 drops the
// connection without answering.
func answeringServer(t *testing.T, statuses ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(hits.Add(1))
		switch status := statuses[min(n, len(statuses))-1]; status {
		case 0:
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter is not a Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		case http.StatusOK:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"core_urls":["https://us.auth.partial.to"]}`)) //nolint:errcheck // test handler
		default:
			http.Error(w, http.StatusText(status), status)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestDiscover_RetriesOneTransientFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		first int
	}{
		{"504", http.StatusGatewayTimeout},
		{"502", http.StatusBadGateway},
		{"dropped connection", 0},
	} {
		t.Run(tc.name+" then 200 succeeds", func(t *testing.T) {
			t.Parallel()
			srv, hits := answeringServer(t, tc.first, http.StatusOK)

			body, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
			require.NoError(t, err)
			assert.Equal(t, []string{"https://us.auth.partial.to"}, body.CoreURLs)
			assert.EqualValues(t, 2, hits.Load())
		})
	}

	t.Run("504 twice returns the second 504", func(t *testing.T) {
		t.Parallel()
		srv, hits := answeringServer(t, http.StatusGatewayTimeout, http.StatusGatewayTimeout)

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		var se *statusError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, http.StatusGatewayTimeout, se.Code)
		assert.EqualValues(t, 2, hits.Load())
	})

	t.Run("503 is not retried", func(t *testing.T) {
		t.Parallel()
		srv, hits := answeringServer(t, http.StatusServiceUnavailable, http.StatusOK)

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		require.ErrorIs(t, err, ErrNoIssuers)
		assert.EqualValues(t, 1, hits.Load())
	})

	t.Run("404 is not retried", func(t *testing.T) {
		t.Parallel()
		srv, hits := answeringServer(t, http.StatusNotFound, http.StatusOK)

		_, err := Discover(t.Context(), "rc.partial.to", hostPinningClient(t, srv), t.Logf)
		var se *statusError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, http.StatusNotFound, se.Code)
		assert.EqualValues(t, 1, hits.Load())
	})

	t.Run("client timeout is not retried", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		client := hostPinningClient(t, srv)
		client.Timeout = 50 * time.Millisecond

		_, err := Discover(t.Context(), "rc.partial.to", client, t.Logf)
		require.ErrorIs(t, err, ErrUnreachable)
		assert.EqualValues(t, 1, hits.Load())
	})

	t.Run("refused redirect is not retried", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Redirect(w, r, "https://elsewhere.example"+Path, http.StatusFound)
		}))
		t.Cleanup(redirector.Close)
		client := &http.Client{Transport: schemeRewriteTransport{base: newTestTransport(t)}}

		_, err := Discover(t.Context(), strings.TrimPrefix(redirector.URL, "http://"), client, t.Logf)
		require.ErrorIs(t, err, errRedirectRefused)
		assert.EqualValues(t, 1, hits.Load())
	})
}

// Sets the package's retry pause, so no t.Parallel.
func TestDiscover_CancelDuringRetryPause(t *testing.T) {
	setRetryPause(t, time.Minute)
	srv, hits := answeringServer(t, http.StatusGatewayTimeout)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	debugf := func(format string, args ...any) {
		t.Logf(format, args...)
		if strings.HasPrefix(format, "discovery: retrying") {
			cancel()
		}
	}

	start := time.Now()
	_, err := Discover(ctx, "rc.partial.to", hostPinningClient(t, srv), debugf)
	assert.Less(t, time.Since(start), 10*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	var se *statusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusGatewayTimeout, se.Code)
	assert.EqualValues(t, 1, hits.Load())
}

func TestIsTransient(t *testing.T) {
	t.Parallel()
	unreachable := func(err error) error {
		return fmt.Errorf("%w: %w", ErrUnreachable, &url.Error{Op: "Get", URL: "https://x", Err: err})
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"502", &statusError{Code: http.StatusBadGateway}, true},
		{"504", &statusError{Code: http.StatusGatewayTimeout}, true},
		{"503", &statusError{Code: http.StatusServiceUnavailable}, false},
		{"404", &statusError{Code: http.StatusNotFound}, false},
		{"dropped connection", unreachable(io.EOF), true},
		{"truncated response", unreachable(io.ErrUnexpectedEOF), true},
		{"connection reset", unreachable(&net.OpError{Op: "read", Err: syscall.ECONNRESET}), true},
		{"connection refused", unreachable(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}), false},
		{"unknown host", unreachable(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}}), false},
		{"bad certificate", unreachable(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), false},
		{"refused redirect", unreachable(errRedirectRefused), false},
		{"decode", errors.New("decode: unexpected token"), false},
		{"empty 200 body", fmt.Errorf("decode https://x: %w", io.EOF), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isTransient(tc.err))
		})
	}
}
