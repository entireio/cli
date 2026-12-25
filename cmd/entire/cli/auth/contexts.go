package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/auth-go/tokens"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// defaultContextTokenTTL is the encoded keychain expiry used when a login
// JWT carries no usable exp claim. The server is the real authority on
// validity; this only governs when local readers consider the token stale,
// so a conservative non-zero value is enough to keep the entry usable.
const defaultContextTokenTTL = time.Hour

// ErrCredentialStoreWrite marks a failure writing tokens to the configured
// credential backend (OS keyring or file store), as opposed to claim
// validation or contexts.json failures. Login UX branches on it via
// errors.Is to decide whether pointing the user at the file token store
// would actually help.
var ErrCredentialStoreWrite = errors.New("credential store write failed")

// credStoreWriteError tags an underlying store error with
// ErrCredentialStoreWrite without changing its message.
type credStoreWriteError struct{ inner error }

func (e *credStoreWriteError) Error() string   { return e.inner.Error() }
func (e *credStoreWriteError) Unwrap() []error { return []error{e.inner, ErrCredentialStoreWrite} }

// RecordLoginContext records a freshly obtained login token in the
// shared contexts.json credential model: it derives the issuer (core
// URL), account (sub), and expiry from the token's own claims, stores the token
// in the OS keyring under the entire-core:<issuer> service scheme entiredb
// uses, and writes (or updates) the matching context.
//
// Contexts are keyed by account (core URL + sub): logging in again as the
// same account updates its context in place whichever provider it signed in
// through, while a second account on the same core gets its own context,
// named <label>@<host> by contexts.File.NameFor. label is the caller's
// friendlier name for the account, or "" to name it from the token's claims.
//
// activate controls current_context: true makes the just-completed login
// active (kubectl use-context style); false records it without switching
// the user's active account, though it still sets current_context when
// none exists yet.
//
// This is the CLI's only credential write: a login recorded here is what
// every consumer resolves against — the control plane, the data API, the
// in-CLI git remote helper, and entiredb's CLIs, which share this file and
// keychain layout.
//
// It holds the login server's refresh lock while it writes, so a refresh in
// another process can't overwrite the new tokens with the previous login's.
//
// Returns the context name on success.
func RecordLoginContext(rawToken, refreshToken, label string, activate bool) (string, error) {
	claims, err := tokens.ParseClaims(rawToken)
	if err != nil {
		return "", fmt.Errorf("parse login token claims: %w", err)
	}
	coreURL := claims.Issuer
	if coreURL == "" {
		return "", errors.New("login token has no iss claim; cannot derive core URL for a context")
	}
	sub := claims.Subject
	if sub == "" {
		return "", errors.New("login token has no sub claim; cannot key the keychain slot")
	}

	keychainService := tokenstore.CoreKeyringService(coreURL)

	// Migrated first, a login saved by an earlier release matches this one by
	// account rather than by handle, so signing in through another provider
	// or after a rename keeps its name instead of adding a second login.
	migrateLegacyLoginsOnce()

	release, err := lockLoginServer(context.Background(), coreURL)
	if err != nil {
		return "", err
	}
	defer release()

	expiresIn := int64(defaultContextTokenTTL.Seconds())
	if !claims.ExpiresAt.IsZero() {
		if secs := int64(time.Until(claims.ExpiresAt).Seconds()); secs > 0 {
			expiresIn = secs
		}
	}

	// The refresh token lives in the paired "<service>:refresh" slot (raw,
	// no expiry suffix). Clear any prior one when this login carries none,
	// so a stale token from an earlier session can't later be replayed
	// against the server's single-use rotation and revoke the family.
	//
	// Write the refresh slot BEFORE the access token, matching
	// contextTokenStore.SaveTokens: a partial write must never leave a fresh
	// access token paired with a stale refresh token left over from an
	// earlier login. Refresh-first means a failed refresh write aborts before
	// the access token is touched (old pair preserved), rather than committing
	// a new access JWT against a dead refresh token.
	refreshSlot := tokenstore.RefreshService(keychainService)
	if refreshToken != "" {
		if err := tokenstore.Set(refreshSlot, sub, refreshToken); err != nil {
			return "", fmt.Errorf("store refresh token in credential store: %w", &credStoreWriteError{err})
		}
	} else {
		_ = tokenstore.Delete(refreshSlot, sub) //nolint:errcheck // best-effort cleanup of a stale refresh token
	}

	encoded := tokenstore.EncodeTokenWithExpiration(rawToken, expiresIn)
	if err := tokenstore.Set(keychainService, sub, encoded); err != nil {
		return "", fmt.Errorf("store login token in credential store: %w", &credStoreWriteError{err})
	}

	var name string
	var replacedLegacy *contexts.Context
	if modErr := contexts.Modify(userdirs.Config(), func(f *contexts.File) (bool, error) {
		var existing *contexts.Context
		name, existing = f.NameFor(claims, label)
		next := &contexts.Context{
			Name:            name,
			CoreURL:         coreURL,
			Sub:             sub,
			KeychainService: keychainService,
		}
		if existing != nil {
			// Upsert replaces the whole entry, so carry the audiences over:
			// logout still has to find those leftover jurisdiction tokens.
			next.JurisdictionAudiences = existing.JurisdictionAudiences
			if existing.Sub == "" {
				replacedLegacy = existing
			}
		}
		f.Upsert(next)
		if activate || f.CurrentContext == "" {
			f.CurrentContext = name
		}
		return true, nil
	}); modErr != nil {
		return "", fmt.Errorf("write context: %w", modErr)
	}

	if replacedLegacy != nil && replacedLegacy.LegacyHandle != sub {
		if err := deleteKeychainSlots(replacedLegacy, replacedLegacy.LegacyHandle); err != nil {
			fmt.Fprintf(legacyLoginNoticeW, "Warning: couldn't delete the previous credentials of login %q (keychain service %q, account %q): %v\n",
				name, replacedLegacy.KeychainService, replacedLegacy.LegacyHandle, err)
		}
	}

	return name, nil
}

// LocalIdentityCacheKey returns a non-secret local auth identity key.
func LocalIdentityCacheKey() (string, error) {
	if raw := strings.TrimSpace(os.Getenv(EnvTokenVar)); raw != "" {
		if IsServiceAccountSecret(raw) {
			return serviceAccountSecretCacheKey(raw)
		}
		claims, err := tokens.ParseClaims(raw)
		if err != nil {
			return "", fmt.Errorf("parse %s claims: %w", EnvTokenVar, err)
		}
		if key, ok := exchangedServiceAccountKey(claims); ok {
			return key, nil
		}
		return strings.Join([]string{
			"env",
			strings.TrimRight(claims.Issuer, "/"),
			claims.Subject,
			claims.Handle,
			strings.Join(claims.Audience, ","),
		}, "|"), nil
	}

	c, ok, err := ActiveContext()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return strings.Join([]string{
		"context",
		strings.TrimRight(c.CoreURL, "/"),
		c.Name,
		c.KeychainAccount(),
		c.KeychainService,
	}, "|"), nil
}

// LoginSetCacheKey is LocalIdentityCacheKey for a cache of answers to
// cluster-addressed requests. Such a request can act as a login cluster
// discovery picks for the cluster rather than the selected one (see
// clusterdiscovery.ResolveContextForCluster), so the key also covers every
// saved login: saving, replacing or deleting any of them changes it. A
// non-blank ENTIRE_TOKEN decides the identity alone, as it does for those
// requests.
func LoginSetCacheKey() (string, error) {
	key, err := LocalIdentityCacheKey()
	if err != nil || strings.TrimSpace(os.Getenv(EnvTokenVar)) != "" {
		return key, err
	}
	all, _, err := StoredContexts()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, c := range all {
		fmt.Fprintf(h, "%q %q %q %q %q\n", c.Name, strings.TrimRight(c.CoreURL, "/"), c.Sub, c.KeychainAccount(), c.KeychainService)
	}
	return key + "|logins:" + hex.EncodeToString(h.Sum(nil))[:16], nil
}

// LoginTokenForContext returns the login JWT stored for c, read from the
// OS keyring slot the context points at. The encoded expiry is stripped;
// the server is the authority on validity and this read never refreshes,
// so an expired token surfaces as a 401 the caller can translate into a
// re-login hint.
func LoginTokenForContext(c *contexts.Context) (string, error) {
	if c == nil {
		return "", errors.New("nil context")
	}
	account := keychainAccountFor(c)
	if c.KeychainService == "" || account == "" {
		return "", fmt.Errorf("context %q has no keychain slot", c.Name)
	}
	encoded, err := tokenstore.Get(c.KeychainService, account)
	if err != nil {
		return "", fmt.Errorf("read token for context %q: %w", c.Name, err)
	}
	if encoded == "" {
		return "", fmt.Errorf("no token stored for context %q (run `entire login`)", c.Name)
	}
	token, _ := tokenstore.DecodeTokenWithExpiration(encoded)
	return token, nil
}
