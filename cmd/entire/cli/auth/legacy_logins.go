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
	legacyLoginMigration.Do(func() { migrateLegacyLogins(context.Background()) })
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
		Retire:   retireLegacyLogin,
	})
	for _, c := range removed {
		fmt.Fprintf(legacyLoginNoticeW, "Removed saved login %q: its credentials are gone. Run 'entire login' to log in again.\n", c.Name)
	}
	if err != nil {
		logging.Warn(ctx, "login migration incomplete", slog.String("error", err.Error()))
	}
}

// copyLegacyLogin copies c's tokens from its handle to the account named by
// the stored access token's sub claim, byte for byte, refresh slot first.
// It must not touch contexts.json or a tokenmanager: MigrateLegacyHandles
// holds both locks while it runs.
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

// retireLegacyLogin deletes the slots c had under legacyHandle, unless the
// handle was its sub all along and the slots are the migrated ones.
func retireLegacyLogin(c *contexts.Context, legacyHandle string) error {
	if legacyHandle == c.Sub {
		return nil
	}
	return deleteKeychainSlots(c, legacyHandle)
}
