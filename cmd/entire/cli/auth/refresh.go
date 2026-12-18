package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/auth-go/tokenmanager"
	"github.com/entireio/auth-go/tokens"
	authtokenstore "github.com/entireio/auth-go/tokenstore"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/internal/entireclient/netcause"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// defaultSavedTokenTTL is the encoded keychain expiry used when a refreshed
// token carries no usable ExpiresAt. The server is the real authority; this
// only governs when local readers consider the cached token stale.
const defaultSavedTokenTTL = time.Hour

// contextTokenStore adapts one login context's keyring slots to auth-go's
// tokenstore.Store, so tokenmanager can load, refresh, and persist that
// context's credentials. It is bound to a specific (service, account) at
// construction and ignores the profile argument: the cluster resolver has
// already chosen exactly one context, so there is no per-issuer account
// ambiguity to resolve here.
//
// Access token lives at `service`/`account` (with the "|<expiry>" encoding
// the rest of the CLI reads); the refresh token lives raw at
// `service:refresh`/`account`.
type contextTokenStore struct {
	service string
	account string
}

func (s contextTokenStore) LoadTokens(string) (tokens.TokenSet, error) {
	enc, err := tokenstore.Get(s.service, s.account)
	// Map "no credential stored" to auth-go's sentinel so tokenmanager
	// reports "not logged in" rather than a hard store failure.
	if errors.Is(err, tokenstore.ErrNotFound) || (err == nil && enc == "") {
		return tokens.TokenSet{}, authtokenstore.ErrNotFound
	}
	if err != nil {
		return tokens.TokenSet{}, fmt.Errorf("read access token: %w", err)
	}
	access, expiresAt := tokenstore.DecodeTokenWithExpiration(enc)
	// A missing refresh slot is fine (login predating offline_access) — treat
	// it as no-refresh. Any other store error must surface, not be swallowed:
	// dropping it would silently discard a valid refresh token and force a
	// re-login on what was really a transient keyring/file-store failure.
	refresh, err := tokenstore.Get(tokenstore.RefreshService(s.service), s.account)
	if err != nil && !errors.Is(err, tokenstore.ErrNotFound) {
		return tokens.TokenSet{}, fmt.Errorf("read refresh token: %w", err)
	}
	return tokens.TokenSet{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    expiresAt,
	}, nil
}

func (s contextTokenStore) SaveTokens(_ string, t tokens.TokenSet) error {
	if t.AccessToken == "" {
		return errors.New("save tokens: empty access token")
	}
	expiresIn := int64(defaultSavedTokenTTL.Seconds())
	if !t.ExpiresAt.IsZero() {
		if secs := int64(time.Until(t.ExpiresAt).Seconds()); secs > 0 {
			expiresIn = secs
		}
	}
	// Persist the rotated refresh token BEFORE the access token. The server
	// single-use-rotates refresh tokens, so a partial write must never leave
	// a fresh access token paired with a stale refresh token: that pairing
	// looks healthy until the access token expires, then the dead refresh
	// token trips invalid_grant/family revocation and forces a re-login.
	// Refresh-first inverts the failure modes: a failed refresh write aborts
	// before touching the access slot (old pair preserved), and a failed
	// access write after a good refresh write self-heals on the next load
	// (the new refresh token re-mints an access token).
	//
	// persistRefreshed carries a still-valid refresh token forward when the
	// server doesn't rotate, so an empty value here means "leave as-is",
	// never "clear".
	if t.RefreshToken != "" {
		if err := tokenstore.Set(tokenstore.RefreshService(s.service), s.account, t.RefreshToken); err != nil {
			return fmt.Errorf("store refresh token: %w", err)
		}
	}
	if err := tokenstore.Set(s.service, s.account, tokenstore.EncodeTokenWithExpiration(t.AccessToken, expiresIn)); err != nil {
		return fmt.Errorf("store access token: %w", err)
	}
	return nil
}

func (s contextTokenStore) DeleteTokens(string) error {
	_ = tokenstore.Delete(tokenstore.RefreshService(s.service), s.account) //nolint:errcheck // best-effort; the access-token delete below is what matters
	if err := tokenstore.Delete(s.service, s.account); err != nil {
		return fmt.Errorf("delete access token: %w", err)
	}
	return nil
}

// newContextTokenManager builds the per-context auth-go tokenmanager that
// NewRefreshingLoginProvider sits on. Keying Issuer on c.CoreURL is the whole
// point: store reads and the refresh grant target that context's core, so a
// multi-core user's credentials never travel to (or get keyed under) a host
// the context doesn't belong to. It only refreshes: data-plane bearers are
// the login JWT itself (ResolveDataAPIToken).
//
// transport carries the caller's TLS configuration; allowInsecureHTTP permits
// an http:// core/resource for loopback/dev.
func newContextTokenManager(c *contexts.Context, transport http.RoundTripper, allowInsecureHTTP bool) (*tokenmanager.Manager, error) {
	if c == nil {
		return nil, errors.New("nil context")
	}
	account := keychainAccountFor(c)
	if c.KeychainService == "" || account == "" {
		return nil, fmt.Errorf("context %q has no keychain slot", c.Name)
	}
	lockDir, err := tokenManagerLockDir()
	if err != nil {
		return nil, fmt.Errorf("resolve auth lock directory for context %q: %w", c.Name, err)
	}
	mgr, err := tokenmanager.New(tokenmanager.Config{
		Issuer:            strings.TrimRight(c.CoreURL, "/"),
		ClientID:          oauthClientID,
		RefreshPath:       oauthTokenPath,
		Store:             contextTokenStore{service: c.KeychainService, account: account},
		Transport:         transport,
		AllowInsecureHTTP: allowInsecureHTTP,
		UserAgent:         oauthClientID,
		LockDir:           lockDir,
	})
	if err != nil {
		return nil, fmt.Errorf("init token manager for context %q: %w", c.Name, err)
	}
	return mgr, nil
}

// lockLoginServer takes the refresh lock that a tokenmanager for coreURL holds
// while it refreshes, so a login or logout rewriting that server's
// credentials can't interleave with a refresh, login or logout in another
// process. Don't use a tokenmanager for coreURL while holding it. A login
// server no tokenmanager accepts has no refresh to race, and no lock.
func lockLoginServer(ctx context.Context, coreURL string) (release func(), err error) {
	if validateIssuer(coreURL, true) != nil {
		return func() {}, nil //nolint:nilerr // nothing to lock against, not a failure
	}
	lockDir, err := tokenManagerLockDir()
	if err != nil {
		return nil, fmt.Errorf("resolve auth lock directory: %w", err)
	}
	release, err = tokenmanager.AcquireRefreshLock(ctx, lockDir, oauthClientID, strings.TrimRight(coreURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("lock login server %s: %w", coreURL, err)
	}
	return release, nil
}

// tokenManagerLockDir puts auth-go's cross-process refresh lock in Entire's
// per-user cache instead of auth-go's default, os.UserCacheDir()/auth-go.
// That default ignores XDG_CACHE_HOME on macOS, so spawned test binaries,
// which the testdirs fallback cannot reach, locked in the developer's real
// ~/Library/Caches. The lock only serializes refreshes of the rotating refresh
// token between processes that resolve the same directory.
func tokenManagerLockDir() (string, error) {
	cache, err := userdirs.CacheDirChecked()
	if err != nil {
		return "", err //nolint:wrapcheck // the caller wraps it with the context name
	}
	return filepath.Join(cache, "auth-locks"), nil
}

// reauthError carries a friendly, context-named re-login message while still
// unwrapping to the underlying tokenmanager sentinel, so callers that branch
// on errors.Is(err, ErrNotLoggedIn) (NewAuthenticatedAPIClient, search,
// dispatch) keep matching. Error() returns only msg so the sentinel's terse
// text ("not logged in") doesn't leak into the rendered message.
type reauthError struct {
	msg      string
	sentinel error
}

func (e *reauthError) Error() string { return e.msg }
func (e *reauthError) Unwrap() error { return e.sentinel }

// contextAuthError maps the per-context auth failures worth rewording into
// messages that name the context and its core (so a multi-core user logs back
// into the right one — matching the "no auth context, run `entire login`" hint
// style used by clusterdiscovery): the two re-auth sentinels a per-context
// manager can return, preserving the sentinel for errors.Is, and a core we
// could not reach. Returns nil for everything else, leaving the caller to wrap
// the residual error in its own terms (refresh vs exchange).
func contextAuthError(c *contexts.Context, err error) error {
	coreURL := strings.TrimRight(c.CoreURL, "/")
	switch {
	case errors.Is(err, tokenstore.ErrKeyringUnavailable):
		// The login exists; it just can't be read from here. Name the login
		// and keep the keyring's explanation, not the store-read chain. First,
		// because a keyring that could not be read makes any "expired" or
		// "not logged in" conclusion in the same chain unreliable.
		return fmt.Errorf("cannot read the saved login for %q (%s): %w", c.Name, coreURL, tokenstore.ErrKeyringUnavailable)
	case errors.Is(err, tokenmanager.ErrReauthRequired):
		return &reauthError{
			msg:      fmt.Sprintf("login session for %q (%s) expired; run `entire login` to re-authenticate", c.Name, coreURL),
			sentinel: tokenmanager.ErrReauthRequired,
		}
	case errors.Is(err, tokenmanager.ErrNotLoggedIn):
		return &reauthError{
			msg:      fmt.Sprintf("no usable login for %q (%s); run `entire login`", c.Name, coreURL),
			sentinel: tokenmanager.ErrNotLoggedIn,
		}
	}
	return contextUnreachableError(c, coreURL, err)
}

// contextUnreachableError maps a transport-level failure talking to a context's
// core (connection refused, DNS miss, TLS failure, timeout) into a message that
// names the context and the host it chose, and offers the two ways out:
// re-login, or switch to another saved login.
//
// This is the stale-context case, and it is the one an unadorned error serves
// worst: a context left pointing at a local dev core that is no longer
// listening surfaces as a bare `dial tcp [::1]:8180: connect: connection
// refused`, naming neither the context that chose that host nor a command that
// fixes it.
//
// Scope: the paths that MINT a token (this refresh, and the STS exchange). A
// command holding a locally-valid access token makes no call here, so the same
// dead core surfaces from the request instead — with the host but no context
// name or hint (see internal/coreapi's transport). Covering that too means
// carrying the context name on auth.ControlPlaneTarget so the coreapi client
// can reword its own transport failures next to CoreOrigin().
//
// Gated on *url.Error, which the http client returns only for transport-level
// failures — a 4xx/5xx from the token endpoint is a credential problem, not a
// reachability one, and keeps its own text. Cancellation and deadline are
// excluded for the same reason (the user hit Ctrl-C, or an enclosing timeout
// fired; neither says anything about the core). DNS misses need no separate
// tier here (cf. isRecapNetworkError in the cli package): reaching the core
// always goes through http.Client, which wraps a *net.DNSError in a *url.Error
// too.
//
// urlErr.Err is wrapped rather than urlErr itself so the message doesn't repeat
// the core URL we already name; errors.Is against the syscall/net cause still
// matches. http.Client always sets it.
//
// When the cause can be named (netcause.Hint) it leads the advice. A connection
// the operating system refused (a sandbox or firewall) never reached the core,
// so the re-login and switch hints are dropped: they cannot fix it.
func contextUnreachableError(c *contexts.Context, coreURL string, err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	const switchHint = "run `entire login` to sign in again, or `entire auth switch <context>` to switch to another login"
	// Denied is decided apart from Hint: Hint is empty when the transport
	// already explained the cause, and a denial must still drop switchHint.
	hint := netcause.Hint(err)
	var advice string
	switch {
	case netcause.Denied(err):
		advice = hint
	case hint != "":
		advice = hint + "; if this login server no longer exists, " + switchHint
	default:
		advice = switchHint
	}
	if advice == "" {
		return fmt.Errorf("cannot reach the login server for %q (%s): %w", c.Name, coreURL, urlErr.Err)
	}
	return fmt.Errorf("cannot reach the login server for %q (%s): %w; %s", c.Name, coreURL, urlErr.Err, advice)
}

// RefreshingLoginCredential resolves a context's login JWT and can force a
// refresh after a server rejects a still-locally-valid token.
type RefreshingLoginCredential struct {
	context *contexts.Context
	manager *tokenmanager.Manager
}

// NewRefreshingLoginCredential returns a refreshable login credential for
// context c.
func NewRefreshingLoginCredential(c *contexts.Context, transport http.RoundTripper, allowInsecureHTTP bool) (*RefreshingLoginCredential, error) {
	mgr, err := newContextTokenManager(c, transport, allowInsecureHTTP)
	if err != nil {
		return nil, err
	}
	return &RefreshingLoginCredential{context: c, manager: mgr}, nil
}

// Token returns a locally fresh login JWT, refreshing it when needed.
func (c *RefreshingLoginCredential) Token(ctx context.Context) (string, error) {
	tok, err := c.manager.Refresh(ctx)
	return c.result(tok, err)
}

// ForceRefresh re-mints the login JWT after staleToken was rejected by the
// server despite still appearing locally valid.
func (c *RefreshingLoginCredential) ForceRefresh(ctx context.Context, staleToken string) (string, error) {
	tok, err := c.manager.ForceRefresh(ctx, staleToken)
	return c.result(tok, err)
}

func (c *RefreshingLoginCredential) result(tok string, err error) (string, error) {
	if mapped := contextAuthError(c.context, err); mapped != nil {
		return "", mapped
	}
	if err != nil {
		return "", fmt.Errorf("refresh login token: %w", err)
	}
	return tok, nil
}

// NewRefreshingLoginProvider returns a login-JWT provider (the shape
// repocreds wants) for context c that transparently re-mints an expired login
// JWT from the stored refresh token. Call NewRefreshingLoginCredential when a
// reactive 401 path also needs to force-refresh a rejected token.
//
// It is backed by auth-go's tokenmanager, which is what makes this safe
// against the server's single-use refresh-token rotation: refreshes are
// serialised across processes (an advisory file lock) and goroutines, the
// store is re-read after locking so a late waiter reuses a peer's freshly
// minted token, and the rotated refresh token is persisted. Without that,
// two concurrent git-remote-entire processes (e.g. a recursive submodule
// fetch) could replay the same single-use token and trip the server's
// reuse detection, revoking the whole family.
//
// A still-valid token is returned with no network call. A context with no
// stored refresh token degrades gracefully: valid token used, expired token
// surfaces a re-login error.
//
// transport carries the caller's TLS configuration; allowInsecureHTTP
// permits an http:// core for loopback/dev.
func NewRefreshingLoginProvider(c *contexts.Context, transport http.RoundTripper, allowInsecureHTTP bool) (func(context.Context) (string, error), error) {
	credential, err := NewRefreshingLoginCredential(c, transport, allowInsecureHTTP)
	if err != nil {
		return nil, err
	}
	return credential.Token, nil
}

// RefreshedLoginToken returns context c's login JWT, transparently re-minting
// an expired one from the stored refresh token. It is the convenience form of
// NewRefreshingLoginProvider for callers that want a single token now (e.g.
// `auth status` / `logout`, which must report a refreshable session as alive
// rather than telling the user to re-login). The insecure-HTTP decision mirrors
// the control-plane resolver: loopback cores and the --insecure-http-auth
// opt-in are permitted, everything else requires https.
//
// Errors preserve the tokenmanager sentinels (ErrReauthRequired when the
// session is genuinely dead, ErrNotLoggedIn when no credential is usable) so
// callers can branch on errors.Is.
func RefreshedLoginToken(ctx context.Context, c *contexts.Context) (string, error) {
	if c == nil {
		return "", errors.New("nil context")
	}
	provider, err := NewRefreshingLoginProvider(c, nil, insecureHTTPEnabled() || isLoopbackHTTP(c.CoreURL))
	if err != nil {
		return "", err
	}
	return provider(ctx)
}
