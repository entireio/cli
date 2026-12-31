package coreapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/ogen-go/ogen/ogenerrors"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
)

// apiBasePath is appended to the control-plane origin to reach the v1
// surface. The generated spec's single server entry is "/api/v1", so the
// origin we dial is <core-host> and the client base is <core-host>/api/v1.
const apiBasePath = "/api/v1"

// New returns a *Client wired to talk to the Entire control plane (Core
// API) as the currently logged-in user.
//
// The host and bearer come from auth.ResolveControlPlaneTarget. Control-plane
// commands target a login server directly — unlike `git clone` or the data
// API, there's no resource host to match a context against — so the active
// contexts.json login is used as-is, and `entire auth switch <ctx>` retargets the
// control plane onto that login server; with no active context this errors
// with the `entire login` hint. The Core API is served at <host>/api/v1. The
// bearer is resolved lazily per request, re-minting silently from the stored
// refresh token.
//
// For a resource whose home jurisdiction is another region, the client's
// transport follows the home core's 421 redirect and exchanges the login
// token for one that core accepts (see newCrossJurisHTTPClient).
func New() (*Client, error) {
	if client, ok, err := clientFromEnvToken(); ok {
		return client, err
	}
	target, err := auth.ResolveControlPlaneTarget()
	if err != nil {
		return nil, fmt.Errorf("resolve control-plane target: %w", err)
	}
	return clientForTarget(target)
}

// NewForCluster returns a *Client for a resource-provider control-plane command
// whose subject is a mirror on clusterHost (mirror add/remove, `repo grant
// list` of a mirror ref).
//
// Unlike New — which dials the active context — the core is discovered from the
// cluster's /.well-known/entire-cluster.json and the matching local context
// supplies the bearer (see auth.ResolveControlPlaneTargetForCluster). This is
// what lets a command act on a cluster fronted by a federation other than the
// active login, e.g. running `repo mirror add /gh/… --cluster aws-us-east-2.entire.io`
// while the active context is a partial.to login: without it the active
// context's core 400s with "unknown cluster_host" because it doesn't front the
// cluster. ENTIRE_TOKEN is honoured identically to New.
func NewForCluster(ctx context.Context, clusterHost string) (*Client, error) {
	if client, ok, err := clientFromEnvToken(); ok {
		return client, err
	}
	target, err := auth.ResolveControlPlaneTargetForCluster(ctx, clusterHost)
	if err != nil {
		return nil, fmt.Errorf("resolve control-plane target for cluster %q: %w", clusterHost, err)
	}
	return clientForTarget(target)
}

// clientFromEnvToken handles the ENTIRE_TOKEN bypass shared by New and
// NewForCluster. ok=true commits the caller to this mode (the var is present);
// ok=false means no env token, so fall through to context resolution.
//
// CI / workload-identity runners inject a short-lived login or sa-session JWT
// and want control-plane commands to use it verbatim, with no contexts.json
// (the runner never ran `entire login`) and no keyring (the runner has none).
// Presence of the var (LookupEnv, including blank) commits the CLI to this mode.
//
// Fail-closed: a blank or malformed value is fatal rather than a silent
// fallback to contexts.json, which would mask a misconfigured runner. The
// token's own aud claim becomes the control-plane origin we dial —
// CoreURLFromEnvToken validates aud is a https bare-origin URL, and makes that
// the resource the static bearer is sent to.
//
// NO TRUST GATE — and deliberately so, in contrast to the env-token path
// in cmd/git-remote-entire/main.go:resolveEnvTokenCreds. That path derives
// coreURL from the same unverified aud claim, then gates it through
// clusterdiscovery.ResolveClusterCores + coreTrusted, anchored to the host
// the user typed in the clone URL — exactly the verification
// CoreURLFromEnvToken's doc mandates of callers. We cannot reuse that gate:
// control-plane commands have no user-supplied resource host to anchor
// against, so coreURL would only ever be the token's own (unverified) aud,
// gating it against itself. We skip it because aud-redirection carries no
// escalation here: git-remote uses the env token as an STS subject_token
// (exchanged via repocreds for a repo-scoped credential), whereas coreapi
// sends the token verbatim as the control-plane bearer — the token IS the
// credential, so re-pointing aud at an attacker host requires already
// holding a valid token and yields nothing the holder didn't already have.
//
// (NewForCluster doesn't tighten this even though it has a cluster host to
// anchor against: the same no-escalation argument holds — the env token is the
// credential, sent verbatim, not exchanged.)
//
// A service account secret is the exception to "verbatim": it is exchanged,
// and the exchanged token is renewed per request (auth.EnvTokenSource).
func clientFromEnvToken() (*Client, bool, error) {
	raw, ok := os.LookupEnv(auth.EnvTokenVar)
	if !ok {
		return nil, false, nil
	}
	if source := auth.EnvTokenSource(raw); source != nil {
		// A service account secret's exchanged token lives minutes: renew it
		// per request, and drop it from the cache when the core refuses it.
		// The secret names its core, so building the client exchanges
		// nothing: the first request does, bounded by that request's context
		// rather than a fixed exchange timeout here.
		coreURL, err := auth.EnvTokenCoreURL(raw)
		if err != nil {
			return nil, true, err //nolint:wrapcheck // the auth package names EnvTokenVar in its errors
		}
		client, err := newWithTokenSource(coreURL, source)
		return client, true, err
	}
	coreURL, envToken, err := auth.ParseEnvToken(raw)
	if err != nil {
		return nil, true, err //nolint:wrapcheck // auth.ParseEnvToken already prefixes with EnvTokenVar
	}
	client, err := NewWithBearer(coreURL, envToken)
	return client, true, err
}

// newWithTokenSource is NewWithBearer with a bearer resolved per request from
// source, which also hears about every 401 the core answers.
func newWithTokenSource(coreBaseURL string, source api.TokenSource) (*Client, error) {
	base := strings.TrimRight(coreBaseURL, "/")
	httpClient, err := newCrossJurisHTTPClientWrapped(base, func(next http.RoundTripper) http.RoundTripper {
		return unauthorizedReporter{next: next, source: source}
	})
	if err != nil {
		return nil, fmt.Errorf("build cross-juris HTTP client: %w", err)
	}
	client, err := NewClient(base+apiBasePath, &providerSource{provide: source.Token}, WithClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("build Entire API client: %w", err)
	}
	return client, nil
}

// unauthorizedReporter tells source about a 401 for the bearer a request
// carried. It sits outside the cross-juris transport, so the token it reports
// is the one source supplied, not a token exchanged for another core.
type unauthorizedReporter struct {
	next   http.RoundTripper
	source api.TokenSource
}

func (u unauthorizedReporter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := u.next.RoundTrip(req)
	if err != nil {
		return nil, err //nolint:wrapcheck // the transport chain already describes the failure
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer "); ok && token != "" {
			u.source.Unauthorized(token)
		}
	}
	return resp, nil
}

// clientForTarget builds the *Client for a resolved control-plane target: the
// per-request bearer source plus the cross-juris transport. Shared by New and
// NewForCluster.
func clientForTarget(target auth.ControlPlaneTarget) (*Client, error) {
	src := &providerSource{provide: target.TokenSource}
	base := strings.TrimRight(target.CoreURL, "/")
	httpClient, err := newCrossJurisHTTPClient(base)
	if err != nil {
		return nil, fmt.Errorf("build cross-juris HTTP client: %w", err)
	}
	client, err := NewClient(base+apiBasePath, src, WithClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("build Entire API client: %w", err)
	}
	return client, nil
}

// CoreOrigin reports the control-plane core origin this client dials —
// scheme://host, the apiBasePath stripped. It is the single source of truth
// for "which core am I talking to": whether the client came from New (active
// context), NewForCluster (the cluster's core), or the ENTIRE_TOKEN bypass
// (the token's aud), the origin is whatever was actually wired in. Use it for
// user-facing "talking to <core>" output so the named core can never diverge
// from where requests go — re-deriving it from ResolveControlPlaneTarget would
// silently miss the ENTIRE_TOKEN and cluster cases.
func (c *Client) CoreOrigin() string {
	return c.serverURL.Scheme + "://" + c.serverURL.Host
}

// NewWithBearer returns a *Client targeting an explicit core origin with a
// fixed bearer token: the token is sent verbatim, not re-resolved or
// re-minted per request. Used when a command must hit a specific login
// server with a token already in hand: e.g. `entire auth status` querying
// /me on the active context's core with that context's session token. A
// cross-jurisdiction call still follows the home core's 421 and exchanges
// this token for that core's audience (see newCrossJurisHTTPClient).
func NewWithBearer(coreBaseURL, token string) (*Client, error) {
	base := strings.TrimRight(coreBaseURL, "/")
	httpClient, err := newCrossJurisHTTPClient(base)
	if err != nil {
		return nil, fmt.Errorf("build cross-juris HTTP client: %w", err)
	}
	client, err := NewClient(base+apiBasePath, staticBearer{token: token}, WithClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("build Entire API client: %w", err)
	}
	return client, nil
}

// staticBearer is a SecuritySource that returns a fixed bearer token. Same
// sessionAuth-skipping rationale as providerSource.
type staticBearer struct{ token string }

func (s staticBearer) BearerAuth(context.Context, OperationName) (BearerAuth, error) {
	return BearerAuth{Token: s.token}, nil
}

func (s staticBearer) SessionAuth(context.Context, OperationName) (SessionAuth, error) {
	return SessionAuth{}, ogenerrors.ErrSkipClientSecurity
}

// providerSource implements the generated SecuritySource, supplying the
// logged-in user's bearer token for every request from a token-provider
// func (auth.ControlPlaneTarget.TokenSource). The control plane only uses
// bearerAuth from the CLI; the sessionAuth (browser cookie) scheme is
// reported as ErrSkipClientSecurity so ogen's middleware satisfies the
// "bearerAuth OR sessionAuth" requirement via the bearer alone — without
// adding a stray `Cookie: entire_session=` header. (Returning an empty
// SessionAuth would not skip the cookie: the generated securitySessionAuth
// unconditionally calls req.AddCookie.)
type providerSource struct {
	provide func(context.Context) (string, error)
}

// CredentialError identifies a failure obtaining the bearer token before a
// request is sent. Its cause may have an independent deadline (e.g. keyring
// lookup), so it must not be mistaken for cancellation of the HTTP request.
type CredentialError struct {
	Err error
}

func (e *CredentialError) Error() string { return e.Err.Error() }
func (e *CredentialError) Unwrap() error { return e.Err }

func (p *providerSource) BearerAuth(ctx context.Context, _ OperationName) (BearerAuth, error) {
	token, err := p.provide(ctx)
	if err != nil {
		// The per-context provider returns a tailored message that already
		// names the context, its login server, and the exact re-login command
		// — surface it verbatim rather than burying it under a generic prefix;
		// other failures (STS rejection, network) are likewise
		// self-descriptive. A bare ErrNotLoggedIn (no tailored text) gets the
		// standard login hint as a backstop.
		if errors.Is(err, auth.ErrNotLoggedIn) {
			return BearerAuth{}, &CredentialError{Err: fmt.Errorf("not logged in — run 'entire login': %w", err)}
		}
		return BearerAuth{}, &CredentialError{Err: err}
	}
	return BearerAuth{Token: token}, nil
}

func (p *providerSource) SessionAuth(context.Context, OperationName) (SessionAuth, error) {
	// The CLI authenticates with a bearer token, never the browser
	// session cookie. ErrSkipClientSecurity tells ogen to drop this
	// scheme entirely for the request (no Cookie header added); the
	// bearerAuth path alone satisfies the OR-requirement.
	return SessionAuth{}, ogenerrors.ErrSkipClientSecurity
}

// APIError reports the title/detail/status of a control-plane RFC 7807
// problem response, or "" if err isn't a control-plane API error. Use it
// to render a clean message instead of ogen's wrapped decode string:
//
//	if _, err := client.CreateOrg(ctx, body); err != nil {
//	    if msg := coreapi.APIError(err); msg != "" {
//	        return cli.NewSilentError(errors.New(msg))
//	    }
//	    return err
//	}
func APIError(err error) string {
	var statusErr *ErrorModelStatusCode
	if !errors.As(err, &statusErr) {
		return ""
	}
	m := statusErr.Response
	switch {
	case m.Detail.Set && m.Detail.Value != "":
		return m.Detail.Value
	case m.Title.Set && m.Title.Value != "":
		return m.Title.Value
	default:
		return fmt.Sprintf("control-plane request failed with status %d", statusErr.StatusCode)
	}
}

// APIErrorDetail returns the first problem detail an API error carries at the
// given location (e.g. "body.owner"), so a caller can read a structured value
// the server attached to a coded failure — the sync-block reason on a 409
// from resyncMirror — without parsing the human message. ok is false when err
// is not an API error or carries no detail there.
func APIErrorDetail(err error, location string) (detail ErrorDetail, ok bool) {
	var statusErr *ErrorModelStatusCode
	if !errors.As(err, &statusErr) {
		return ErrorDetail{}, false
	}
	for _, d := range statusErr.Response.Errors {
		if d.Location.Or("") == location {
			return d, true
		}
	}
	return ErrorDetail{}, false
}

// APIErrorStatus returns the HTTP status of an API error, or 0 when err is
// not one.
func APIErrorStatus(err error) int {
	var statusErr *ErrorModelStatusCode
	if !errors.As(err, &statusErr) {
		return 0
	}
	return statusErr.StatusCode
}

// APIErrorType returns an error's problem type.
func APIErrorType(err error) string {
	var statusErr *ErrorModelStatusCode
	if !errors.As(err, &statusErr) {
		return ""
	}
	t, ok := statusErr.Response.Type.Get()
	if !ok {
		return ""
	}
	return t.String()
}
