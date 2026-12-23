package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/internal/entireclient/tokenstore"
)

// testRefreshToken is the refresh-token fixture shared by the tests that
// seed a refreshable login.
const testRefreshToken = "entr_refresh"

// makeJWT builds a three-segment JWT-shaped string with a non-"none" alg
// (so ParseClaims accepts it) and the given payload. The signature segment
// is arbitrary — claims are parsed unverified.
func makeJWT(t *testing.T, payloadJSON string) string {
	t.Helper()
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := enc.EncodeToString([]byte(payloadJSON))
	return header + "." + payload + "." + enc.EncodeToString([]byte("sig"))
}

func TestLocalIdentityCacheKey_ActiveContext(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	t.Setenv(EnvTokenVar, "")

	ctx := &contexts.Context{
		Name:            "alice@core",
		CoreURL:         "https://core.example.com/",
		Sub:             "acct-alice",
		KeychainService: "entire-core:https://core.example.com",
	}
	if err := contexts.Save(cfgDir, &contexts.File{CurrentContext: ctx.Name, Contexts: []*contexts.Context{ctx}}); err != nil {
		t.Fatalf("save contexts: %v", err)
	}

	got, err := LocalIdentityCacheKey()
	if err != nil {
		t.Fatalf("LocalIdentityCacheKey: %v", err)
	}
	want := "context|https://core.example.com|alice@core|acct-alice|entire-core:https://core.example.com"
	if got != want {
		t.Fatalf("cache key = %q, want %q", got, want)
	}
}

func TestLocalIdentityCacheKey_EnvToken(t *testing.T) {
	token := makeJWT(t, `{"iss":"https://core.example.com/","sub":"svc-1","handle":"robot","aud":"https://api.example.com"}`)
	t.Setenv(EnvTokenVar, token)

	got, err := LocalIdentityCacheKey()
	if err != nil {
		t.Fatalf("LocalIdentityCacheKey: %v", err)
	}
	want := "env|https://core.example.com|svc-1|robot|https://api.example.com"
	if got != want {
		t.Fatalf("cache key = %q, want %q", got, want)
	}
	if strings.Contains(got, token) {
		t.Fatalf("cache key appears to contain raw JWT material: %q", got)
	}
}

// A cluster-addressed request may act as a saved login other than the
// selected one, so replacing that login must change the key even though the
// selected login stays the same.
func TestLoginSetCacheKey_CoversEverySavedLogin(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	t.Setenv(EnvTokenVar, "")
	save := func(otherSub string) {
		t.Helper()
		if err := contexts.Save(cfgDir, &contexts.File{CurrentContext: "A", Contexts: []*contexts.Context{
			{Name: "A", CoreURL: "https://core1.partial.to", Sub: "alice", KeychainService: "kc:A"},
			{Name: "B", CoreURL: "https://us.auth.entire.io", Sub: otherSub, KeychainService: "kc:B"},
		}}); err != nil {
			t.Fatalf("save contexts: %v", err)
		}
	}
	key := func() string {
		t.Helper()
		k, err := LoginSetCacheKey()
		if err != nil {
			t.Fatalf("LoginSetCacheKey: %v", err)
		}
		return k
	}

	save("bob")
	bob := key()
	if again := key(); again != bob {
		t.Fatalf("key changed without a login change: %q then %q", bob, again)
	}
	active, err := LocalIdentityCacheKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(bob, active+"|") {
		t.Fatalf("key %q does not start with the selected login's key %q", bob, active)
	}
	save("carol")
	if carol := key(); carol == bob {
		t.Fatalf("key %q unchanged after another saved login was replaced", carol)
	}
}

func TestLoginSetCacheKey_EnvTokenDecidesAlone(t *testing.T) {
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	t.Setenv(EnvTokenVar, makeJWT(t, `{"iss":"https://core.example.com/","sub":"svc-1","handle":"robot","aud":"https://api.example.com"}`))

	got, err := LoginSetCacheKey()
	if err != nil {
		t.Fatalf("LoginSetCacheKey: %v", err)
	}
	if want := "env|https://core.example.com|svc-1|robot|https://api.example.com"; got != want {
		t.Fatalf("cache key = %q, want %q", got, want)
	}
}

// RecordLoginContext must persist the refresh token before the access token,
// so a failed access write never commits a fresh access JWT against a stale
// refresh token left over from an earlier login.
func TestRecordLoginContext_RefreshFirstOrdering(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)

	const coreURL = "https://core.example.com"
	const sub = "acct-alice"
	svc := tokenstore.CoreKeyringService(coreURL)
	path := filepath.Join(t.TempDir(), "tokens.json")

	// A prior login left a stale refresh token in the slot.
	seedRestore := tokenstore.UseFileBackendForTesting(path)
	if err := tokenstore.Set(tokenstore.RefreshService(svc), sub, "entr_stale"); err != nil {
		t.Fatalf("seed stale refresh: %v", err)
	}
	seedRestore()

	// Fail the access-token write only.
	failAccess := func(service, _ string) bool { return service == svc }
	restore := tokenstore.UseFailingBackendForTesting(path, failAccess)
	t.Cleanup(restore)

	exp := time.Now().Add(2 * time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":%q,"handle":"alice","exp":%d}`, coreURL, sub, exp))
	if _, err := RecordLoginContext(token, "entr_login_new", "", true); err == nil {
		t.Fatal("RecordLoginContext: want error when access write fails")
	}
	// The refresh token must already be the new one (written first), and no
	// access token may sit alongside the stale refresh token.
	if r, _ := tokenstore.Get(tokenstore.RefreshService(svc), sub); r != "entr_login_new" { //nolint:errcheck // read-back
		t.Fatalf("refresh slot = %q, want entr_login_new persisted before the access write", r)
	}
	if v, err := tokenstore.Get(svc, sub); !errors.Is(err, tokenstore.ErrNotFound) {
		t.Fatalf("access slot = %q (err=%v); a fresh access token must not be committed when its write failed", v, err)
	}
}

// RecordLoginContext writes the new tokens under the login server's refresh
// lock, so a refresh in another process can't overwrite them with the
// previous login's.
func TestRecordLoginContext_HoldsTheRefreshLock(t *testing.T) {
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	const coreURL = "https://core.example.com"
	writes := 0
	t.Cleanup(tokenstore.UseObservingBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"), func(op, service, _ string) {
		if op != "set" {
			return
		}
		writes++
		if !refreshLockHeld(t, coreURL) {
			t.Errorf("wrote %s without the refresh lock", service)
		}
	}))

	exp := time.Now().Add(2 * time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-alice","exp":%d}`, coreURL, exp))
	if _, err := RecordLoginContext(token, "entr_refresh", "", true); err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	if writes == 0 {
		t.Fatal("login wrote nothing; the test exercised nothing")
	}
	if refreshLockHeld(t, coreURL) {
		t.Fatal("login kept the refresh lock")
	}
}

func refreshLockHeld(t *testing.T, coreURL string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	release, err := lockLoginServer(ctx, coreURL)
	if err == nil {
		release()
		return false
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("probe refresh lock: %v", err)
	}
	return true
}

func TestLockLoginServer_LocksLoopbackHTTP(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const coreURL = "http://127.0.0.1:18081"
	release, err := lockLoginServer(t.Context(), coreURL)
	if err != nil {
		t.Fatalf("lockLoginServer: %v", err)
	}
	held := refreshLockHeld(t, coreURL)
	release()
	if !held {
		t.Fatal("a loopback http login server got no refresh lock")
	}
}

func TestRecordLoginContext_WritesContextAndToken(t *testing.T) {
	// Sets ENTIRE_CONFIG_DIR and swaps the keyring backend — process-global
	// state, so this test cannot run in parallel.
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	const coreURL = "https://core.example.com"
	const sub = "acct-alice"
	exp := time.Now().Add(2 * time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":%q,"handle":"alice","provider":"github","exp":%d}`, coreURL, sub, exp))

	name, err := RecordLoginContext(token, "", "", true)
	if err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	if name != "github:alice@core.example.com" {
		t.Fatalf("context name = %q, want github:alice@core.example.com", name)
	}

	// Context recorded and made current.
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load contexts: %v", err)
	}
	if f.CurrentContext != name {
		t.Fatalf("current_context = %q, want %q", f.CurrentContext, name)
	}
	c := f.Find(name)
	if c == nil {
		t.Fatalf("context %q not found", name)
	}
	if c.CoreURL != coreURL || c.Sub != sub || c.LegacyHandle != "" {
		t.Fatalf("context = {CoreURL:%q Sub:%q LegacyHandle:%q}, want {%q %q \"\"}", c.CoreURL, c.Sub, c.LegacyHandle, coreURL, sub)
	}
	wantService := tokenstore.CoreKeyringService(coreURL)
	if c.KeychainService != wantService {
		t.Fatalf("KeychainService = %q, want %q", c.KeychainService, wantService)
	}

	// Token stored at the context's keychain slot, decodable with a
	// future expiry.
	encoded, err := tokenstore.Get(wantService, sub)
	if err != nil {
		t.Fatalf("get token: %v", err)
	}
	gotToken, expiresAt := tokenstore.DecodeTokenWithExpiration(encoded)
	if gotToken != token {
		t.Fatalf("stored token mismatch")
	}
	if !expiresAt.After(time.Now()) {
		t.Fatalf("stored expiry %s is not in the future", expiresAt)
	}
}

func TestLoginTokenForContext(t *testing.T) {
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	c := &contexts.Context{
		Name:            "carol@core.example.com",
		CoreURL:         "https://core.example.com",
		Sub:             "acct-carol",
		KeychainService: tokenstore.CoreKeyringService("https://core.example.com"),
	}
	if err := tokenstore.Set(c.KeychainService, c.Sub, tokenstore.EncodeTokenWithExpiration("the-jwt", 3600)); err != nil {
		t.Fatalf("seed token: %v", err)
	}

	got, err := LoginTokenForContext(c)
	if err != nil {
		t.Fatalf("LoginTokenForContext: %v", err)
	}
	if got != "the-jwt" {
		t.Fatalf("token = %q, want the-jwt", got)
	}

	if _, err := LoginTokenForContext(nil); err == nil {
		t.Fatal("expected error for nil context")
	}
}

func TestRemoveContext(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	exp := time.Now().Add(time.Hour).Unix()
	first, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":"https://a.example.com","sub":"acct-alice","handle":"alice","exp":%d}`, exp)), "entr_a", "", true)
	if err != nil {
		t.Fatalf("record a: %v", err)
	}
	active, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":"https://b.example.com","sub":"acct-alice","handle":"alice","exp":%d}`, exp)), "entr_b", "", true)
	if err != nil {
		t.Fatalf("record b: %v", err)
	}

	// Remove the non-current context by name: it must disappear (both slots)
	// while the active context and current_context pointer are untouched.
	if err := RemoveContext(first); err != nil {
		t.Fatalf("RemoveContext: %v", err)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if f.Find(first) != nil {
		t.Fatalf("context %q should have been removed", first)
	}
	if f.CurrentContext != active {
		t.Fatalf("current_context = %q, want the untouched active context %q", f.CurrentContext, active)
	}
	svcA := tokenstore.CoreKeyringService("https://a.example.com")
	if v, err := tokenstore.Get(svcA, "acct-alice"); !errors.Is(err, tokenstore.ErrNotFound) {
		t.Fatalf("access slot survived RemoveContext: value=%q err=%v", v, err)
	}
	if v, err := tokenstore.Get(tokenstore.RefreshService(svcA), "acct-alice"); !errors.Is(err, tokenstore.ErrNotFound) {
		t.Fatalf("refresh slot survived RemoveContext: value=%q err=%v", v, err)
	}

	// Idempotent: removing a name that no longer exists is a no-op.
	if err := RemoveContext(first); err != nil {
		t.Fatalf("second RemoveContext: %v", err)
	}
}

func TestSetCurrentContext(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	// Two contexts from two cores; the second becomes current on login.
	exp := time.Now().Add(time.Hour).Unix()
	if _, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":"https://a.example.com","sub":"acct-alice","handle":"alice","exp":%d}`, exp)), "", "alice", true); err != nil {
		t.Fatalf("record a: %v", err)
	}
	if _, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":"https://b.example.com","sub":"acct-alice","handle":"alice","exp":%d}`, exp)), "", "alice", true); err != nil {
		t.Fatalf("record b: %v", err)
	}

	all, current, err := Contexts()
	if err != nil {
		t.Fatalf("Contexts: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d contexts, want 2", len(all))
	}
	if current != "alice@b.example.com" {
		t.Fatalf("current = %q, want alice@b.example.com (most recent login)", current)
	}

	// Switch back to the first.
	if err := SetCurrentContext("alice@a.example.com"); err != nil {
		t.Fatalf("SetCurrentContext: %v", err)
	}
	_, current, err = Contexts()
	if err != nil {
		t.Fatalf("Contexts after switch: %v", err)
	}
	if current != "alice@a.example.com" {
		t.Fatalf("after switch, current = %q, want alice@a.example.com", current)
	}

	// Unknown context errors.
	if err := SetCurrentContext("nope"); err == nil {
		t.Fatal("expected error switching to unknown context")
	}
}

func TestRecordLoginContext_SameCoreDifferentAccountsCoexist(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	const coreURL = "https://core.example.com"
	exp := time.Now().Add(time.Hour).Unix()

	aliceName, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-alice","handle":"alice","provider":"github","exp":%d}`, coreURL, exp)), "", "", true)
	if err != nil {
		t.Fatalf("record alice: %v", err)
	}
	bobName, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-bob","handle":"google-456","provider":"google","exp":%d}`, coreURL, exp)), "", "google:bob@gmail.com", true)
	if err != nil {
		t.Fatalf("record bob: %v", err)
	}
	if aliceName != "github:alice@core.example.com" {
		t.Fatalf("first login name = %q, want github:alice@core.example.com", aliceName)
	}
	if bobName != "google:bob@gmail.com@core.example.com" {
		t.Fatalf("second login name = %q, want google:bob@gmail.com@core.example.com", bobName)
	}

	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := f.ContextsForIssuer(coreURL); len(got) != 2 {
		t.Fatalf("contexts for issuer = %d, want 2", len(got))
	}
	if a := f.Find(aliceName); a == nil || a.Sub != "acct-alice" {
		t.Fatalf("alice context lost or wrong sub: %+v", a)
	}

	// The same account through another provider, now with a username, keeps
	// alice's context and its name.
	again, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-alice","handle":"google-123","provider":"google","exp":%d}`, coreURL, exp)), "", "alice", true)
	if err != nil {
		t.Fatalf("re-login alice: %v", err)
	}
	if again != aliceName {
		t.Fatalf("re-login produced new name %q, want %q", again, aliceName)
	}
	reloaded, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(reloaded.Contexts) != 2 {
		t.Fatalf("re-login created a duplicate; want 2 contexts")
	}
}

// A login matching a context saved by an earlier release that the migration
// couldn't move (its stored token is unreadable) takes over its name, is
// stored under its sub, and deletes the slots under the old handle.
func TestRecordLoginContext_ReplacesLegacyContext(t *testing.T) {
	freshLegacyLoginMigration(t)
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	const coreURL = "https://core.example.com"
	svc := tokenstore.CoreKeyringService(coreURL)
	if err := contexts.Save(cfgDir, &contexts.File{
		CurrentContext: "core.example.com",
		Contexts: []*contexts.Context{{
			Name: "core.example.com", CoreURL: coreURL, LegacyHandle: "alice", KeychainService: svc,
		}},
	}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	if err := tokenstore.Set(svc, "alice", "old-access"); err != nil {
		t.Fatalf("seed access: %v", err)
	}
	if err := tokenstore.Set(tokenstore.RefreshService(svc), "alice", "old-refresh"); err != nil {
		t.Fatalf("seed refresh: %v", err)
	}

	exp := time.Now().Add(time.Hour).Unix()
	name, err := RecordLoginContext(makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-alice","handle":"alice","exp":%d}`, coreURL, exp)), "new-refresh", "", true)
	if err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	if name != "core.example.com" {
		t.Fatalf("name = %q, want the legacy context's name", name)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(f.Contexts) != 1 {
		t.Fatalf("got %d contexts, want 1", len(f.Contexts))
	}
	if c := f.Contexts[0]; c.Sub != "acct-alice" || c.LegacyHandle != "" {
		t.Fatalf("context = %+v, want sub acct-alice and no legacy handle", c)
	}
	if r, _ := tokenstore.Get(tokenstore.RefreshService(svc), "acct-alice"); r != "new-refresh" { //nolint:errcheck // read-back
		t.Fatalf("refresh under sub = %q, want new-refresh", r)
	}
	for _, slot := range []string{svc, tokenstore.RefreshService(svc)} {
		if v, err := tokenstore.Get(slot, "alice"); !errors.Is(err, tokenstore.ErrNotFound) {
			t.Fatalf("legacy slot %s survived: value=%q err=%v", slot, v, err)
		}
	}
}

// A login whose superseded legacy tokens can't be deleted still succeeds, and
// tells the user which keychain entry was left behind.
func TestRecordLoginContext_LegacyDeleteFailureWarns(t *testing.T) {
	freshLegacyLoginMigration(t)
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	path := filepath.Join(t.TempDir(), "tokens.json")
	notices := &bytes.Buffer{}
	prevW := legacyLoginNoticeW
	legacyLoginNoticeW = notices
	t.Cleanup(func() { legacyLoginNoticeW = prevW })

	const coreURL = "https://core.example.com"
	svc := tokenstore.CoreKeyringService(coreURL)
	if err := contexts.Save(cfgDir, &contexts.File{
		CurrentContext: "core.example.com",
		Contexts: []*contexts.Context{{
			Name: "core.example.com", CoreURL: coreURL, LegacyHandle: "alice", KeychainService: svc,
		}},
	}); err != nil {
		t.Fatalf("seed contexts: %v", err)
	}
	failRefreshDelete := func(service, user string) bool {
		return service == tokenstore.RefreshService(svc) && user == "alice"
	}
	t.Cleanup(tokenstore.UseFailingDeleteBackendForTesting(path, failRefreshDelete))
	if err := tokenstore.Set(svc, "alice", "old-access"); err != nil {
		t.Fatalf("seed access: %v", err)
	}
	if err := tokenstore.Set(tokenstore.RefreshService(svc), "alice", "old-refresh"); err != nil {
		t.Fatalf("seed refresh: %v", err)
	}

	exp := time.Now().Add(time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-alice","handle":"alice","exp":%d}`, coreURL, exp))
	if _, err := RecordLoginContext(token, "new-refresh", "", true); err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c := f.Find("core.example.com"); c == nil || c.Sub != "acct-alice" {
		t.Fatalf("context = %+v, want it saved under sub acct-alice", c)
	}
	if got := notices.String(); !strings.Contains(got, `account "alice"`) || !strings.Contains(got, svc) {
		t.Fatalf("notice = %q, want it to name the leftover keychain entry", got)
	}
}

// --insecure-http-auth can log in to a login server the refresh lock refuses.
func TestRecordLoginContext_InsecureHTTPLoginServer(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	t.Cleanup(tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json")))

	const coreURL = "http://devbox.example.com:8080"
	exp := time.Now().Add(time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":%q,"sub":"acct-alice","handle":"alice","exp":%d}`, coreURL, exp))
	name, err := RecordLoginContext(token, testRefreshToken, "", true)
	if err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c := f.Find(name); c == nil || c.CoreURL != coreURL || c.Sub != "acct-alice" {
		t.Fatalf("context = %+v, want the login saved", c)
	}
}

func TestRecordLoginContext_RejectsTokenWithoutSub(t *testing.T) {
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	token := makeJWT(t, `{"iss":"https://core.example.com","handle":"alice"}`)
	if _, err := RecordLoginContext(token, "", "", true); err == nil {
		t.Fatal("expected error for token without sub claim, got nil")
	}
}

func TestRecordLoginContext_RejectsTokenWithoutIssuer(t *testing.T) {
	restore := tokenstore.UseFileBackendForTesting(filepath.Join(t.TempDir(), "tokens.json"))
	t.Cleanup(restore)

	token := makeJWT(t, `{"sub":"alice","handle":"alice"}`)
	if _, err := RecordLoginContext(token, "", "", true); err == nil {
		t.Fatal("expected error for token without iss claim, got nil")
	}
}

// TestRemoveContext_KeychainDeleteFailureAbortsLogout pins the logout
// success contract: when the keyring delete fails, the context entry must
// survive and the error must surface — never "Logged out." over a live
// refresh token.
func TestRemoveContext_KeychainDeleteFailureAbortsLogout(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", cfgDir)
	path := filepath.Join(t.TempDir(), "tokens.json")
	seedRestore := tokenstore.UseFileBackendForTesting(path)

	exp := time.Now().Add(time.Hour).Unix()
	token := makeJWT(t, fmt.Sprintf(`{"iss":"https://core.example.com","sub":"acct-alice","handle":"alice","exp":%d}`, exp))
	name, err := RecordLoginContext(token, testRefreshToken, "", true)
	if err != nil {
		t.Fatalf("RecordLoginContext: %v", err)
	}
	seedRestore()

	svc := tokenstore.CoreKeyringService("https://core.example.com")
	failRefreshDelete := func(service, _ string) bool { return service == tokenstore.RefreshService(svc) }
	t.Cleanup(tokenstore.UseFailingDeleteBackendForTesting(path, failRefreshDelete))

	if err := RemoveContext(name); err == nil {
		t.Fatal("RemoveContext: want error when the refresh-slot delete fails")
	}
	f, err := contexts.Load(cfgDir)
	if err != nil {
		t.Fatalf("reload contexts: %v", err)
	}
	if f.Find(name) == nil {
		t.Fatal("context entry was removed despite the failed credential delete")
	}
	if r, _ := tokenstore.Get(tokenstore.RefreshService(svc), "acct-alice"); r != testRefreshToken { //nolint:errcheck // read-back
		t.Fatalf("refresh slot = %q, want it untouched after the aborted logout", r)
	}
}
