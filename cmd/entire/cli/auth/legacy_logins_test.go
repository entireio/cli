package auth

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const (
	legacyCoreURL = "https://core.example.com"
	legacySub     = "acct-alice"
)

func isolateLegacyLogins(t *testing.T) (cfgDir, tokensPath string, notices *bytes.Buffer) {
	t.Helper()
	cfgDir = t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, cfgDir)
	t.Setenv(userdirs.EnvCacheHome, t.TempDir())
	tokensPath = filepath.Join(t.TempDir(), "tokens.json")
	t.Cleanup(tokenstore.UseFileBackendForTesting(tokensPath))

	notices = &bytes.Buffer{}
	prevW := legacyLoginNoticeW
	legacyLoginNoticeW = notices
	t.Cleanup(func() { legacyLoginNoticeW = prevW })
	freshLegacyLoginMigration(t)
	return cfgDir, tokensPath, notices
}

// freshLegacyLoginMigration lets the once-per-process login migration run
// again in this test.
func freshLegacyLoginMigration(t *testing.T) {
	t.Helper()
	legacyLoginMigration = sync.Once{}
	t.Cleanup(func() { legacyLoginMigration = sync.Once{} })
}

func legacyContext(name, handle string) *contexts.Context {
	return &contexts.Context{
		Name:            name,
		CoreURL:         legacyCoreURL,
		LegacyHandle:    handle,
		KeychainService: tokenstore.CoreKeyringService(legacyCoreURL),
	}
}

func seedLegacyTokens(t *testing.T, c *contexts.Context, refresh string) string {
	t.Helper()
	jwt := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":%q,"handle":%q,"exp":%d}`, legacyCoreURL, legacySub, c.LegacyHandle, time.Now().Add(time.Hour).Unix()))
	access := tokenstore.EncodeTokenWithExpiration(jwt, 3600)
	if err := tokenstore.Set(c.KeychainService, c.LegacyHandle, access); err != nil {
		t.Fatalf("seed access: %v", err)
	}
	if refresh != "" {
		if err := tokenstore.Set(tokenstore.RefreshService(c.KeychainService), c.LegacyHandle, refresh); err != nil {
			t.Fatalf("seed refresh: %v", err)
		}
	}
	return access
}

func TestCopyLegacyLogin_CopiesSlotsUnderSub(t *testing.T) {
	isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	access := seedLegacyTokens(t, c, "entr_refresh")

	sub, err := copyLegacyLogin(c)
	if err != nil {
		t.Fatalf("copyLegacyLogin: %v", err)
	}
	if sub != "acct-alice" {
		t.Fatalf("sub = %q, want acct-alice", sub)
	}
	if got, _ := tokenstore.Get(c.KeychainService, sub); got != access { //nolint:errcheck // read-back
		t.Fatalf("access under sub = %q, want the stored value byte for byte", got)
	}
	if got, _ := tokenstore.Get(tokenstore.RefreshService(c.KeychainService), sub); got != "entr_refresh" { //nolint:errcheck // read-back
		t.Fatalf("refresh under sub = %q, want entr_refresh", got)
	}
	if got, _ := tokenstore.Get(c.KeychainService, "alice"); got != access { //nolint:errcheck // read-back
		t.Fatalf("legacy access = %q, want it left for Retire", got)
	}
}

func TestCopyLegacyLogin_WithoutRefreshToken(t *testing.T) {
	isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	seedLegacyTokens(t, c, "")

	if _, err := copyLegacyLogin(c); err != nil {
		t.Fatalf("copyLegacyLogin: %v", err)
	}
	if _, err := tokenstore.Get(tokenstore.RefreshService(c.KeychainService), "acct-alice"); !errors.Is(err, tokenstore.ErrNotFound) {
		t.Fatalf("refresh under sub: err = %v, want ErrNotFound", err)
	}
}

func TestCopyLegacyLogin_FailedRefreshCopyIsRetried(t *testing.T) {
	_, tokensPath, _ := isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	seedLegacyTokens(t, c, "entr_refresh")
	refreshSlot := tokenstore.RefreshService(c.KeychainService)

	restore := tokenstore.UseFailingBackendForTesting(tokensPath, func(service, user string) bool {
		return service == refreshSlot && user == legacySub
	})
	_, err := copyLegacyLogin(c)
	restore()
	if err == nil {
		t.Fatal("copyLegacyLogin = nil, want the refresh copy failure")
	}
	if _, err := tokenstore.Get(c.KeychainService, legacySub); !errors.Is(err, tokenstore.ErrNotFound) {
		t.Fatalf("access under sub: err = %v, want ErrNotFound so the next run copies again", err)
	}

	if _, err := copyLegacyLogin(c); err != nil {
		t.Fatalf("retry copyLegacyLogin: %v", err)
	}
	if got, _ := tokenstore.Get(refreshSlot, legacySub); got != "entr_refresh" { //nolint:errcheck // read-back
		t.Fatalf("refresh under sub = %q, want entr_refresh after the retry", got)
	}
}

func TestCopyLegacyLogin_NoStoredTokenIsAbsent(t *testing.T) {
	isolateLegacyLogins(t)

	sub, err := copyLegacyLogin(legacyContext("core.example.com", "alice"))
	if err != nil || sub != "" {
		t.Fatalf("copyLegacyLogin = (%q, %v), want (\"\", nil) for a login with no token", sub, err)
	}
}

func TestCopyLegacyLogin_KeyringReadFailureIsAnError(t *testing.T) {
	_, tokensPath, _ := isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	seedLegacyTokens(t, c, "entr_refresh")

	for name, failing := range map[string]string{
		"access":  c.KeychainService,
		"refresh": tokenstore.RefreshService(c.KeychainService),
	} {
		t.Run(name, func(t *testing.T) {
			restore := tokenstore.UseFailingGetBackendForTesting(tokensPath, func(service, _ string) bool { return service == failing })
			defer restore()
			if sub, err := copyLegacyLogin(c); err == nil {
				t.Fatalf("copyLegacyLogin = %q, want an error when the %s slot can't be read", sub, name)
			}
		})
	}
}

// A login since the upgrade may already have stored the account's tokens, and
// an older entire-core may have stored a newer login under the handle: the
// most recently issued token wins either way.
func TestCopyLegacyLogin_KeepsTheNewerLogin(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		legacyIssued, accountIssued time.Time
		wantRefresh                 string
	}{
		"account login is newer": {now.Add(-time.Hour), now, "entr_account"},
		"legacy login is newer":  {now, now.Add(-time.Hour), "entr_legacy"},
	} {
		t.Run(name, func(t *testing.T) {
			isolateLegacyLogins(t)
			c := legacyContext("core.example.com", "alice")
			seed := func(account, refresh string, issued time.Time) {
				jwt := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":%q,"handle":"alice","iat":%d,"exp":%d}`,
					legacyCoreURL, legacySub, issued.Unix(), issued.Add(time.Hour).Unix()))
				if err := tokenstore.Set(c.KeychainService, account, tokenstore.EncodeTokenWithExpiration(jwt, 3600)); err != nil {
					t.Fatalf("seed access: %v", err)
				}
				if err := tokenstore.Set(tokenstore.RefreshService(c.KeychainService), account, refresh); err != nil {
					t.Fatalf("seed refresh: %v", err)
				}
			}
			seed("alice", "entr_legacy", tc.legacyIssued)
			seed(legacySub, "entr_account", tc.accountIssued)

			sub, err := copyLegacyLogin(c)
			if err != nil || sub != legacySub {
				t.Fatalf("copyLegacyLogin = (%q, %v), want (%q, nil)", sub, err, legacySub)
			}
			if got, _ := tokenstore.Get(tokenstore.RefreshService(c.KeychainService), legacySub); got != tc.wantRefresh { //nolint:errcheck // read-back
				t.Fatalf("refresh under sub = %q, want %q", got, tc.wantRefresh)
			}
		})
	}
}

// Logging in migrates first, so a login saved by an earlier release keeps its
// name when the same account signs in through another provider.
func TestRecordLoginContext_MigratesLegacyLoginFirst(t *testing.T) {
	cfgDir, _, _ := isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	if err := contexts.Save(cfgDir, &contexts.File{CurrentContext: c.Name, Contexts: []*contexts.Context{c}}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	seedLegacyTokens(t, c, "entr_old")

	exp := time.Now().Add(2 * time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":%q,"handle":"google-123","provider":"google","exp":%d}`, legacyCoreURL, legacySub, exp))
	name, err := RecordLoginContext(token, "entr_new", "google:alice@example.com", true)
	if err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	if name != c.Name {
		t.Fatalf("name = %q, want the legacy login's name %q", name, c.Name)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(f.Contexts) != 1 || f.Contexts[0].Sub != legacySub {
		t.Fatalf("contexts = %+v, want one login with sub %s", f.Contexts, legacySub)
	}
	if got, _ := tokenstore.Get(tokenstore.RefreshService(c.KeychainService), legacySub); got != "entr_new" { //nolint:errcheck // read-back
		t.Fatalf("refresh under sub = %q, want entr_new", got)
	}
	for _, slot := range []string{c.KeychainService, tokenstore.RefreshService(c.KeychainService)} {
		if v, err := tokenstore.Get(slot, "alice"); !errors.Is(err, tokenstore.ErrNotFound) {
			t.Fatalf("legacy slot %s survived: value=%q err=%v", slot, v, err)
		}
	}
}

func TestCopyLegacyLogin_TokenWithoutSubIsAnError(t *testing.T) {
	isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	jwt := makeJWT(t, fmt.Sprintf(`{"iss":%q,"handle":"alice"}`, legacyCoreURL))
	if err := tokenstore.Set(c.KeychainService, "alice", tokenstore.EncodeTokenWithExpiration(jwt, 3600)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if sub, err := copyLegacyLogin(c); err == nil {
		t.Fatalf("copyLegacyLogin = %q, want an error for a token without sub", sub)
	}
}

func TestDeleteKeychainSlots_RetiresLegacySlots(t *testing.T) {
	isolateLegacyLogins(t)
	c := legacyContext("core.example.com", "alice")
	c.JurisdictionAudiences = []string{"https://us.example.com"}
	seedLegacyTokens(t, c, "entr_refresh")
	if err := tokenstore.Set(tokenstore.JurisdictionService("https://us.example.com"), "alice", "juri"); err != nil {
		t.Fatalf("seed jurisdiction: %v", err)
	}
	if _, err := copyLegacyLogin(c); err != nil {
		t.Fatalf("copyLegacyLogin: %v", err)
	}
	c.Sub = "acct-alice"

	if err := deleteKeychainSlots(c, "alice"); err != nil {
		t.Fatalf("deleteKeychainSlots: %v", err)
	}
	for _, slot := range []string{c.KeychainService, tokenstore.RefreshService(c.KeychainService), tokenstore.JurisdictionService("https://us.example.com")} {
		if v, err := tokenstore.Get(slot, "alice"); !errors.Is(err, tokenstore.ErrNotFound) {
			t.Fatalf("legacy slot %s survived: value=%q err=%v", slot, v, err)
		}
	}
	if _, err := tokenstore.Get(c.KeychainService, "acct-alice"); err != nil {
		t.Fatalf("migrated access slot was deleted: %v", err)
	}
	if err := deleteKeychainSlots(c, "alice"); err != nil {
		t.Fatalf("retiring already-deleted slots: %v", err)
	}
}

// Logout deletes credentials under the login server's refresh lock, so no
// refresh, login or migration in another process can rewrite them meanwhile.
func TestRemoveContext_HoldsTheRefreshLock(t *testing.T) {
	cfgDir, tokensPath, _ := isolateLegacyLogins(t)
	alice := legacyContext("core.example.com", "alice")
	if err := contexts.Save(cfgDir, &contexts.File{CurrentContext: alice.Name, Contexts: []*contexts.Context{alice}}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	seedLegacyTokens(t, alice, "entr_refresh")

	deletes := 0
	t.Cleanup(tokenstore.UseObservingBackendForTesting(tokensPath, func(op, service, _ string) {
		if op != "delete" {
			return
		}
		deletes++
		if !refreshLockHeld(t, alice.CoreURL) {
			t.Errorf("deleted %s without the refresh lock", service)
		}
	}))

	if err := RemoveContext(alice.Name); err != nil {
		t.Fatalf("RemoveContext: %v", err)
	}
	if deletes == 0 {
		t.Fatal("logout deleted nothing; the test exercised nothing")
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if f.Find(alice.Name) != nil {
		t.Fatal("entry survived logout")
	}
	if refreshLockHeld(t, alice.CoreURL) {
		t.Fatal("logout kept the refresh lock")
	}
}

// A writer that skips the refresh lock and moves the entry to other keychain
// slots mid-logout gets an error, and the entry stays for a retry to clean up.
func TestRemoveContext_KeepsAnEntryThatMovedMidLogout(t *testing.T) {
	cfgDir, tokensPath, _ := isolateLegacyLogins(t)
	alice := legacyContext("core.example.com", "alice")
	if err := contexts.Save(cfgDir, &contexts.File{CurrentContext: alice.Name, Contexts: []*contexts.Context{alice}}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	seedLegacyTokens(t, alice, "entr_refresh")

	moved := false
	t.Cleanup(tokenstore.UseObservingBackendForTesting(tokensPath, func(op, _, _ string) {
		if op != "delete" || moved {
			return
		}
		moved = true
		if err := contexts.Modify(cfgDir, func(f *contexts.File) (bool, error) {
			f.Find(alice.Name).Sub = legacySub
			return true, nil
		}); err != nil {
			t.Errorf("move mid-logout: %v", err)
		}
	}))

	if err := RemoveContext(alice.Name); err == nil {
		t.Fatal("RemoveContext: want an error when the entry moved mid-logout")
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if f.Find(alice.Name) == nil {
		t.Fatal("entry removed although its credentials moved")
	}
}

// Reading the tokens of a login saved by an earlier release migrates every
// such login first, reports the ones with no credentials left, and reads
// from the migrated slot.
func TestLoginTokenForContext_MigratesLegacyLogins(t *testing.T) {
	cfgDir, _, notices := isolateLegacyLogins(t)
	alice := legacyContext("core.example.com", "alice")
	gone := legacyContext("gone@core.example.com", "gone")
	if err := contexts.Save(cfgDir, &contexts.File{CurrentContext: alice.Name, Contexts: []*contexts.Context{alice, gone}}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	access := seedLegacyTokens(t, alice, "entr_refresh")

	stale, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	token, err := LoginTokenForContext(stale.Find(alice.Name))
	if err != nil {
		t.Fatalf("LoginTokenForContext: %v", err)
	}
	if want, _ := tokenstore.DecodeTokenWithExpiration(access); token != want {
		t.Fatalf("token = %q, want the migrated login's token", token)
	}

	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if c := f.Find(alice.Name); c == nil || c.Sub != "acct-alice" || c.LegacyHandle != "" {
		t.Fatalf("alice = %+v, want migrated to sub acct-alice", c)
	}
	if f.Find(gone.Name) != nil {
		t.Fatalf("login with no stored token should have been removed")
	}
	if _, err := tokenstore.Get(alice.KeychainService, "alice"); !errors.Is(err, tokenstore.ErrNotFound) {
		t.Fatalf("legacy access slot survived migration: %v", err)
	}
	if got := notices.String(); !strings.Contains(got, `Removed saved login "gone@core.example.com"`) || !strings.Contains(got, "entire login") {
		t.Fatalf("notice = %q, want it to name the removed login and the fix", got)
	}
	if strings.Contains(notices.String(), `login "`+alice.Name+`"`) {
		t.Fatalf("notice = %q, must not mention the migrated login", notices.String())
	}
}

// A login that already has a sub never triggers the migration.
func TestKeychainAccountFor_MigratedContextDoesNotMigrate(t *testing.T) {
	cfgDir, _, _ := isolateLegacyLogins(t)
	legacy := legacyContext("core.example.com", "alice")
	if err := contexts.Save(cfgDir, &contexts.File{Contexts: []*contexts.Context{legacy}}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	seedLegacyTokens(t, legacy, "")

	current := &contexts.Context{Name: "bob@core.example.com", CoreURL: legacyCoreURL, Sub: "acct-bob", KeychainService: legacy.KeychainService}
	if got := keychainAccountFor(current); got != "acct-bob" {
		t.Fatalf("account = %q, want acct-bob", got)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c := f.Find(legacy.Name); c == nil || c.Sub != "" || c.LegacyHandle != "alice" {
		t.Fatalf("legacy context = %+v, want it untouched", c)
	}
}

// A failed migration is not fatal: the login keeps working from its handle.
func TestKeychainAccountFor_FailedMigrationFallsBackToHandle(t *testing.T) {
	cfgDir, tokensPath, _ := isolateLegacyLogins(t)
	legacy := legacyContext("core.example.com", "alice")
	if err := contexts.Save(cfgDir, &contexts.File{Contexts: []*contexts.Context{legacy}}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	seedLegacyTokens(t, legacy, "")
	t.Cleanup(tokenstore.UseFailingBackendForTesting(tokensPath, func(string, string) bool { return true }))

	if got := keychainAccountFor(legacy); got != "alice" {
		t.Fatalf("account = %q, want the legacy handle after a failed migration", got)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c := f.Find(legacy.Name); c == nil || c.LegacyHandle != "alice" {
		t.Fatalf("legacy context = %+v, want it kept for the next run", c)
	}
}
