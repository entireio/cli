package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/auth-go/tokens"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const legacyLoginMigrationTimeout = 10 * time.Second

var (
	legacyLoginMigration sync.Once
	legacyLoginNoticeW   io.Writer = os.Stderr
)

// keychainAccountFor returns the keychain account c's tokens are read from.
// A login saved by an earlier release is keyed by its handle; the first time
// this process reads one, every such login is moved to its account ID (sub)
// and c's migrated account is returned.
func keychainAccountFor(c *contexts.Context) string {
	if c.Sub != "" || c.LegacyHandle == "" {
		return c.KeychainAccount()
	}
	migrateLegacyLoginsOnce()
	f, err := contexts.Load(userdirs.Config())
	if err != nil {
		logging.Warn(context.Background(), "reload contexts after login migration failed",
			slog.String("error", err.Error()))
		return c.KeychainAccount()
	}
	if migrated := f.Find(c.Name); migrated != nil && migrated.Sub != "" {
		return migrated.Sub
	}
	return c.KeychainAccount()
}

// migrateLegacyLoginsOnce moves every login saved by an earlier release to its
// account ID, once per process. It takes each login server's refresh lock, so
// callers must not hold one.
func migrateLegacyLoginsOnce() {
	legacyLoginMigration.Do(func() { migrateLegacyLogins(context.Background()) })
}

func migrateLegacyLogins(ctx context.Context) {
	lockDir, err := tokenManagerLockDir()
	if err != nil {
		logging.Warn(ctx, "login migration skipped", slog.String("error", err.Error()))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, legacyLoginMigrationTimeout)
	defer cancel()
	removed, err := contexts.MigrateLegacyHandles(ctx, userdirs.Config(), contexts.HandleMigration{
		ClientID: oauthClientID,
		LockDir:  lockDir,
		Copy:     copyLegacyLogin,
		Retire:   deleteKeychainSlots,
	})
	for _, c := range removed {
		fmt.Fprintf(legacyLoginNoticeW, "Removed saved login %q: its credentials are gone. Run 'entire login' to log in again.\n", c.Name)
	}
	if err != nil {
		logging.Warn(ctx, "login migration incomplete", slog.String("error", err.Error()))
	}
}

// copyLegacyLogin copies c's tokens from its handle to the account named by
// the stored access token's sub claim, byte for byte, refresh slot first,
// unless a token issued no earlier is already stored there. It must not use a tokenmanager for c's login server: MigrateLegacyHandles
// holds that refresh lock while it runs.
func copyLegacyLogin(c *contexts.Context) (string, error) {
	access, err := tokenstore.Get(c.KeychainService, c.LegacyHandle)
	if errors.Is(err, tokenstore.ErrNotFound) || (err == nil && access == "") {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read access token: %w", err)
	}
	raw, _ := tokenstore.DecodeTokenWithExpiration(access)
	claims, err := tokens.ParseClaims(raw)
	if err != nil {
		return "", fmt.Errorf("parse access token claims: %w", err)
	}
	sub := claims.Subject
	if sub == "" {
		return "", errors.New("access token has no sub claim")
	}
	if sub == c.LegacyHandle {
		return sub, nil
	}
	newer, err := newerThanStored(c.KeychainService, sub, claims)
	if err != nil || !newer {
		return sub, err
	}

	refreshSlot := tokenstore.RefreshService(c.KeychainService)
	refresh, err := tokenstore.Get(refreshSlot, c.LegacyHandle)
	switch {
	case errors.Is(err, tokenstore.ErrNotFound):
	case err != nil:
		return "", fmt.Errorf("read refresh token: %w", err)
	case refresh != "":
		if err := tokenstore.Set(refreshSlot, sub, refresh); err != nil {
			return "", fmt.Errorf("copy refresh token: %w", err)
		}
	}
	if err := tokenstore.Set(c.KeychainService, sub, access); err != nil {
		return "", fmt.Errorf("copy access token: %w", err)
	}
	return sub, nil
}

// newerThanStored reports whether a token with claims was issued after the
// access token already stored under account. A login since the upgrade may
// have stored one there, and so may an older entire-core under the handle,
// so neither side can be assumed to be the current one.
func newerThanStored(service, account string, claims *tokens.UnverifiedClaims) (bool, error) {
	stored, err := tokenstore.Get(service, account)
	if errors.Is(err, tokenstore.ErrNotFound) || (err == nil && stored == "") {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read access token under account: %w", err)
	}
	raw, _ := tokenstore.DecodeTokenWithExpiration(stored)
	storedClaims, err := tokens.ParseClaims(raw)
	if err != nil {
		return true, nil //nolint:nilerr // an unreadable stored token loses to a readable one
	}
	return tokenTime(claims).After(tokenTime(storedClaims)), nil
}

func tokenTime(c *tokens.UnverifiedClaims) time.Time {
	if !c.IssuedAt.IsZero() {
		return c.IssuedAt
	}
	return c.ExpiresAt
}
