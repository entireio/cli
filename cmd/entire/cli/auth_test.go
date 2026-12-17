package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/internal/coreapi"
)

// --- status -----------------------------------------------------------------

const testCoreURL = "https://eu.auth.entire.io"

// okProfile is a profileFetcher returning a fully-populated profile, for the
// happy-path status tests.
func okProfile(context.Context, string, string) (*authProfile, error) {
	return &authProfile{
		Handle:         "alice",
		DisplayName:    "Alice Smith",
		Email:          "alice@example.com",
		Provider:       "github",
		ProviderUserID: "alice",
	}, nil
}

// unusedProfile is a profileFetcher that fails the test if called — for the
// not-logged-in path, where the empty-token check short-circuits before /me.
func unusedProfile(t *testing.T) profileFetcher {
	return func(context.Context, string, string) (*authProfile, error) {
		t.Helper()
		t.Fatal("/me should not be called when there is no token")
		return nil, errors.New("unreachable")
	}
}

// rejecting returns a profileFetcher that always fails with err.
func rejecting(err error) profileFetcher {
	return func(context.Context, string, string) (*authProfile, error) { return nil, err }
}

// unusedSessions is an authSessionLister that fails the test if called — for
// paths that must return before any listing.
func unusedSessions(t *testing.T) authSessionLister {
	return func(context.Context, string, string) ([]api.AuthSession, error) {
		t.Helper()
		t.Fatal("listSessions must not be called on this path")
		return nil, nil
	}
}

// noSessions is a authSessionLister returning an empty list (no table rendered).
func noSessions(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }

func TestRunAuthStatus_NotLoggedIn(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	target := statusTarget{coreURL: testCoreURL} // empty token
	if err := runAuthStatus(context.Background(), &out, unusedProfile(t), noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The bare host, spelled the way every other row spells the login server.
	if !strings.Contains(out.String(), "Not logged in to eu.auth.entire.io") {
		t.Fatalf("output = %q, want 'Not logged in' naming the login server's host", out.String())
	}
	if strings.Contains(out.String(), testCoreURL) {
		t.Fatalf("output = %q, want the host rather than the full URL", out.String())
	}
}

func TestRunAuthStatus_LoggedIn(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "eu.auth.entire.io", totalContexts: 2}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "Logged in") {
		t.Fatalf("output = %q, want a logged-in verdict line", got)
	}
	// The handle is provider-qualified, which for a provider that issues real
	// usernames is also what `entire grant` takes.
	if !hasMetadataRow(got, "user", "github:alice") {
		t.Fatalf("output = %q, want a provider-qualified user row", got)
	}
	// A display name the server supplied is named; the account's email is not.
	// The email is contact detail rather than identity, and nothing else in the
	// CLI addresses an account by it.
	if !hasMetadataRow(got, "name", "Alice Smith") {
		t.Fatalf("output = %q, want the display name named", got)
	}
	for _, unwanted := range []string{"alice@example.com", "github/alice"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("output = %q, must not contain %q", got, unwanted)
		}
	}
	if !hasMetadataRow(got, "context", "eu.auth.entire.io") {
		t.Fatalf("output = %q, want the active-context row", got)
	}
	// noSessions returns an empty list, so no table is rendered.
	if strings.Contains(got, "Active Sessions") {
		t.Fatalf("output = %q, empty session list should render no table", got)
	}
}

// TestWriteProfileLines_Jurisdiction verifies the home jurisdiction slug is
// rendered (so `api --jurisdiction` is discoverable) and omitted when the
// server didn't populate it.
func TestWriteProfileLines_Jurisdiction(t *testing.T) {
	t.Parallel()

	withJ := authProfileRows(&authProfile{Handle: "alice", Provider: "github", Jurisdiction: "us"})
	if !hasRow(withJ, "jurisdiction", "us") {
		t.Fatalf("rows = %+v, want a jurisdiction row", withJ)
	}

	withoutJ := authProfileRows(&authProfile{Handle: "alice", Provider: "github"})
	if hasLabel(withoutJ, "jurisdiction") {
		t.Fatalf("rows = %+v, want no jurisdiction row when the slug is empty", withoutJ)
	}
}

// decodeAuthStatusJSON runs status in --json mode and unmarshals the envelope,
// so assertions are made against fields rather than against formatted text.
func decodeAuthStatusJSON(t *testing.T, fetch profileFetcher, list authSessionLister, target statusTarget, opts authStatusOptions) authStatusJSON {
	t.Helper()
	opts.JSON = true
	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, fetch, list, target, opts); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var got authStatusJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	return got
}

func twoSessions(context.Context, string, string) ([]api.AuthSession, error) {
	lastUsed := "2026-05-01T00:00:00Z"
	return []api.AuthSession{
		{ID: "fam-1", Name: "other login", Scope: "cli", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: "2026-12-01T00:00:00Z", LastUsedAt: &lastUsed},
		{ID: "fam-2", Name: "this login", Scope: "cli", CreatedAt: "2026-02-01T00:00:00Z", ExpiresAt: "2026-12-15T00:00:00Z"},
	}, nil
}

// --json collapses the same way the text view does: a count always, the array
// only when --sessions was asked for. Timestamps stay RFC3339 — the relative
// form is a reading aid for humans, not something to parse.
func TestRunAuthStatusJSON_CountsByDefaultAndListsOnRequest(t *testing.T) {
	t.Parallel()

	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-2"}`)
	target := statusTarget{coreURL: testCoreURL, token: token, activeContext: "eu.auth.entire.io", totalContexts: 1}

	brief := decodeAuthStatusJSON(t, okProfile, twoSessions, target, authStatusOptions{})
	if !brief.LoggedIn {
		t.Error("logged_in = false, want true")
	}
	if brief.User != "github:alice" {
		t.Errorf("user = %q, want %q", brief.User, "github:alice")
	}
	if brief.ActiveSessions == nil || *brief.ActiveSessions != 2 {
		t.Errorf("active_sessions = %v, want 2", brief.ActiveSessions)
	}
	if brief.Sessions != nil {
		t.Errorf("sessions = %+v, want the key absent without --sessions", *brief.Sessions)
	}
	if brief.CurrentSessionID != "fam-2" {
		t.Errorf("current_session_id = %q, want fam-2", brief.CurrentSessionID)
	}
	if brief.ExpiresAt != "2026-12-15T00:00:00Z" {
		t.Errorf("expires_at = %q, want the caller's own session expiry in RFC3339", brief.ExpiresAt)
	}

	full := decodeAuthStatusJSON(t, okProfile, twoSessions, target, authStatusOptions{Sessions: true})
	if full.Sessions == nil || len(*full.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want both rows", full.Sessions)
	}
	var current []authSessionJSON
	for _, sess := range *full.Sessions {
		if sess.Current {
			current = append(current, sess)
		}
	}
	if len(current) != 1 || current[0].ID != "fam-2" {
		t.Fatalf("current rows = %+v, want exactly fam-2", current)
	}
	if current[0].Scope != "cli" {
		t.Errorf("scope = %q, want it surfaced", current[0].Scope)
	}
}

// A listing failure leaves active_sessions absent rather than reporting zero:
// "we could not ask" and "you have none" are different answers.
func TestRunAuthStatusJSON_ListingFailureIsNotZeroSessions(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "eu.auth.entire.io"}
	failing := func(context.Context, string, string) ([]api.AuthSession, error) {
		return nil, errors.New("sessions endpoint unreachable")
	}

	got := decodeAuthStatusJSON(t, okProfile, failing, target, authStatusOptions{})
	if !got.LoggedIn {
		t.Error("logged_in = false, want true — /me already validated the token")
	}
	if got.ActiveSessions != nil {
		t.Errorf("active_sessions = %v, want absent when the listing failed", *got.ActiveSessions)
	}
	if got.SessionsError == "" {
		t.Error("sessions_error = empty, want the listing failure named")
	}
	if got.ExpiresAt != "" {
		t.Errorf("expires_at = %q, want none without a listing to read it from", got.ExpiresAt)
	}
}

// Asking for the list and getting none must emit an explicit [], or a caller
// cannot tell a satisfied --sessions request from the collapsed default, where
// the key is absent.
func TestRunAuthStatusJSON_EmptyListingStillEmitsTheArray(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "a", totalContexts: 1}

	full := decodeAuthStatusJSON(t, okProfile, noSessions, target, authStatusOptions{Sessions: true})
	if full.Sessions == nil {
		t.Fatal("sessions = absent, want an explicit empty array when --sessions was asked for")
	}
	if len(*full.Sessions) != 0 {
		t.Fatalf("sessions = %+v, want empty", *full.Sessions)
	}
	if full.ActiveSessions == nil || *full.ActiveSessions != 0 {
		t.Errorf("active_sessions = %v, want 0", full.ActiveSessions)
	}
}

// Zero saved contexts is a real answer and must be emitted; only ENTIRE_TOKEN
// mode, which never reads contexts.json, may omit the field.
func TestRunAuthStatusJSON_ContextCountDistinguishesZeroFromUncounted(t *testing.T) {
	t.Parallel()

	zero := statusTarget{coreURL: testCoreURL, token: "tok", totalContexts: 0}
	got := decodeAuthStatusJSON(t, okProfile, noSessions, zero, authStatusOptions{})
	if got.AvailableContexts == nil {
		t.Fatal("available_contexts = absent, want an explicit 0")
	}
	if *got.AvailableContexts != 0 {
		t.Errorf("available_contexts = %d, want 0", *got.AvailableContexts)
	}

	env := statusTarget{coreURL: testCoreURL, token: "tok", envToken: true}
	envGot := decodeAuthStatusJSON(t, okProfile, unusedSessions(t), env, authStatusOptions{})
	if envGot.AvailableContexts != nil {
		t.Errorf("available_contexts = %d, want absent — env-token mode never counted them", *envGot.AvailableContexts)
	}
}

func TestRunAuthStatusJSON_NotLoggedIn(t *testing.T) {
	t.Parallel()

	got := decodeAuthStatusJSON(t, unusedProfile(t), noSessions, statusTarget{coreURL: testCoreURL}, authStatusOptions{})
	if got.LoggedIn {
		t.Error("logged_in = true, want false with no token")
	}
	if got.Server != "eu.auth.entire.io" {
		t.Errorf("server = %q, want the core we are not logged in to", got.Server)
	}
}

// An env bearer has no revocable session family, so the machine-readable answer
// must say so rather than leave a reader to infer it from missing fields.
func TestRunAuthStatusJSON_EnvTokenHasNoSessions(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", envToken: true}
	list := func(context.Context, string, string) ([]api.AuthSession, error) {
		t.Helper()
		t.Fatal("listSessions must not be called in ENTIRE_TOKEN mode")
		return nil, nil
	}

	got := decodeAuthStatusJSON(t, okProfile, list, target, authStatusOptions{})
	if !got.EnvToken {
		t.Error("env_token = false, want true")
	}
	if got.ActiveSessions != nil || got.CurrentSessionID != "" || got.ExpiresAt != "" {
		t.Errorf("got %+v, want no session fields for an env bearer", got)
	}
}

// credential_source tells an exchanged service account secret from a raw
// ENTIRE_TOKEN bearer and from a stored login; env_token keeps its meaning,
// "ENTIRE_TOKEN supplied it", for both env credentials.
func TestRunAuthStatusJSON_CredentialSource(t *testing.T) {
	t.Parallel()
	none := func(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }
	for _, tc := range []struct {
		name     string
		target   statusTarget
		want     string
		envToken bool
	}{
		{"stored login", statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "work", totalContexts: 1}, "context", false},
		{"raw env bearer", statusTarget{coreURL: testCoreURL, token: "tok", envToken: true, credential: auth.CredentialFromEnvToken}, "env_token", true},
		{"service account secret", statusTarget{coreURL: testCoreURL, token: "tok", envToken: true, credential: auth.CredentialFromServiceAccountSecret}, "sa_secret", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := decodeAuthStatusJSON(t, okProfile, none, tc.target, authStatusOptions{})
			if got.CredentialSource != tc.want || got.EnvToken != tc.envToken {
				t.Errorf("credential_source=%q env_token=%v, want %q/%v", got.CredentialSource, got.EnvToken, tc.want, tc.envToken)
			}
		})
	}
}

// account_type and account_id are /me's kind and accountId for every
// credential. The bearer's own sub decides nothing. A kind this build does
// not know passes through, and a login server that sends none yields no
// account_type.
func TestRunAuthStatusJSON_Account(t *testing.T) {
	t.Parallel()
	const saID = "svc_01M8520QR8AN1NAZE0K7YSFR6Y"
	const userID = "01KYNMWZ7DDDM2H42SM8TBTQP9"
	none := func(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }
	env := func(token string) statusTarget {
		return statusTarget{coreURL: testCoreURL, token: token, envToken: true, credential: auth.CredentialFromEnvToken}
	}
	stored := statusTarget{coreURL: testCoreURL, token: "opaque", activeContext: "work", totalContexts: 1}
	user := authProfile{AccountID: userID, Kind: "user", Handle: "alice", Provider: "github"}
	saSubJWT := makeTestJWT(t, `{"sub":"`+saID+`","aud":"https://us.auth.entire.io"}`)
	for _, tc := range []struct {
		name     string
		target   statusTarget
		profile  authProfile
		wantType string
	}{
		{"service account", env("opaque"), authProfile{AccountID: saID, Kind: "service_account", ServiceAccountName: "builders"}, "service_account"},
		{"user bearer", env("opaque"), user, "user"},
		{"stored login", stored, user, "user"},
		{"svc_ sub that the server calls a user", env(saSubJWT), user, "user"},
		{"unknown kind", env("opaque"), authProfile{AccountID: userID, Kind: "automation"}, "automation"},
		{"no kind", env("opaque"), authProfile{AccountID: userID, Handle: "alice", Provider: "github"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			profile := func(context.Context, string, string) (*authProfile, error) {
				p := tc.profile
				return &p, nil
			}
			got := decodeAuthStatusJSON(t, profile, none, tc.target, authStatusOptions{})
			if got.AccountType != tc.wantType || got.AccountID != tc.profile.AccountID {
				t.Errorf("account_type=%q account_id=%q, want %q/%q", got.AccountType, got.AccountID, tc.wantType, tc.profile.AccountID)
			}
		})
	}
}

// A bearer that /me refuses names no account, whatever its claims say.
func TestRunAuthStatusJSON_RejectedBearerNamesNoAccount(t *testing.T) {
	t.Parallel()
	forged := makeTestJWT(t, `{"sub":"svc_01M8520QR8AN1NAZE0K7YSFR6Y","aud":"https://us.auth.entire.io"}`)
	reject := func(context.Context, string, string) (*authProfile, error) {
		return nil, &api.HTTPError{StatusCode: http.StatusUnauthorized}
	}
	none := func(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }
	target := statusTarget{coreURL: testCoreURL, token: forged, envToken: true, credential: auth.CredentialFromEnvToken}
	got := decodeAuthStatusJSON(t, reject, none, target, authStatusOptions{})
	if got.LoggedIn || got.AccountType != "" || got.AccountID != "" {
		t.Errorf("logged_in=%v account_type=%q account_id=%q, want no account for a refused bearer", got.LoggedIn, got.AccountType, got.AccountID)
	}
}

// The service account row names the account by /me's name and ID.
func TestRunAuthStatusText_ServiceAccountRow(t *testing.T) {
	t.Parallel()
	const saID = "svc_01M8520QR8AN1NAZE0K7YSFR6Y"
	target := statusTarget{coreURL: testCoreURL, token: "opaque", envToken: true, credential: auth.CredentialFromServiceAccountSecret}
	none := func(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }
	profile := func(context.Context, string, string) (*authProfile, error) {
		return &authProfile{AccountID: saID, Kind: "service_account", ServiceAccountName: "builders", Jurisdiction: "us"}, nil
	}
	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, profile, none, target, authStatusOptions{}); err != nil {
		t.Fatalf("runAuthStatus: %v", err)
	}
	if !strings.Contains(out.String(), "service account") || !strings.Contains(out.String(), "builders ("+saID+")") {
		t.Errorf("output = %q, want a service account row naming builders (%s)", out.String(), saID)
	}
}

// A person's login gets no service account row, and a service account with
// no name is named by its ID alone.
func TestAuthProfileRows_ServiceAccount(t *testing.T) {
	t.Parallel()
	if hasLabel(authProfileRows(&authProfile{AccountID: "01KYNMWZ7DDDM2H42SM8TBTQP9", Kind: "user", Handle: "alice", Provider: "github"}), "service account") {
		t.Error("a user profile rendered a service account row")
	}
	const saID = "svc_01M8520QR8AN1NAZE0K7YSFR6Y"
	if !hasRow(authProfileRows(&authProfile{AccountID: saID, Kind: "service_account"}), "service account", saID) {
		t.Errorf("a nameless service account is not named by %s", saID)
	}
}

func TestEnvTokenCredential(t *testing.T) {
	t.Parallel()
	if got := auth.EnvTokenCredential("  ent_svc_us_x \n"); got != auth.CredentialFromServiceAccountSecret {
		t.Errorf("secret = %q, want sa_secret", got)
	}
	if got := auth.EnvTokenCredential("a.jwt.token"); got != auth.CredentialFromEnvToken {
		t.Errorf("bearer = %q, want env_token", got)
	}
}

// The context row names the login server only when the context name does not
// The host joins the row only when the saved logins are spread across servers,
// and only when the context name does not already spell it. Logins that all sit
// on one server are told apart by their names, so the shared host beside one of
// them says nothing about which login it is.
func TestAuthContextRow_NamesTheServerOnlyWhenItDistinguishes(t *testing.T) {
	t.Parallel()

	sty := newStatusStyles(io.Discard)
	tests := []struct {
		name      string
		ctxName   string
		coreURL   string
		split     bool
		wantValue string
	}{
		{"name is the host", "eu.auth.entire.io", "https://eu.auth.entire.io", true, "eu.auth.entire.io"},
		{"name differs, servers split", "work", "https://eu.auth.entire.io", true, "work · eu.auth.entire.io"},
		{"name differs, one server", "work", "https://eu.auth.entire.io", false, "work"},
		{"case-insensitive match", "EU.AUTH.ENTIRE.IO", "https://eu.auth.entire.io", true, "EU.AUTH.ENTIRE.IO"},
		{"unparseable core URL still names something", "work", "::nonsense", true, "work · ::nonsense"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := authContextRow(sty, tt.ctxName, tt.coreURL, tt.split)
			if got.Label != "context" {
				t.Errorf("label = %q, want %q", got.Label, "context")
			}
			if got.Value != tt.wantValue {
				t.Errorf("value = %q, want %q", got.Value, tt.wantValue)
			}
		})
	}
}

// hasMetadataRow reports whether out contains a metadataRows line for label
// with exactly value. Assertions match the label/value pair rather than literal
// spacing because metadataRows sizes its label column to the widest label
// present, so the gutter changes with which rows a given case renders.
func hasMetadataRow(out, label, value string) bool {
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), label)
		if !ok || !strings.HasPrefix(rest, " ") {
			continue
		}
		if strings.TrimSpace(rest) == value {
			return true
		}
	}
	return false
}

// hasMetadataLabel reports whether out contains a metadataRows line for label,
// whatever its value. Use it to assert a row's presence or absence instead of
// searching the whole block for the label text: a bare substring matches
// anywhere, so a value like a context named "notebook" would answer for a
// "note" row that is not there.
func hasMetadataLabel(out, label string) bool {
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), label)
		if ok && strings.HasPrefix(rest, " ") {
			return true
		}
	}
	return false
}

// hasRow reports whether rows contains label with exactly value.
func hasRow(rows []explainRow, label, value string) bool {
	for _, r := range rows {
		if r.Label == label && r.Value == value {
			return true
		}
	}
	return false
}

// hasLabel reports whether rows contains label at all, whatever its value.
func hasLabel(rows []explainRow, label string) bool {
	for _, r := range rows {
		if r.Label == label {
			return true
		}
	}
	return false
}

// defaultFetchProfile must read the account's own home region from
// global.homeJurisdiction, not the top-level jurisdiction field, which is the
// serving node's. A geo-routed device login makes the two differ: an AU-homed
// account approving in EU is answered by EU, whose /me reports jurisdiction
// "eu", global.homeJurisdiction "au", and a regionalUnavailable block.
func TestDefaultFetchProfile_HomeJurisdictionFromGlobal(t *testing.T) {
	t.Parallel()

	// Trimmed from a real EU-served /me for an AU-homed account.
	body := `{
      "global": {"kind":"user",
        "accountId":"01KYNMWZ7DDDM2H42SM8TBTQP9","handle":"toothbrush",
        "homeJurisdiction":"au","createdAt":"2026-07-29T00:37:55.565548Z","sso_managed":false,
        "handles":[{"provider":"github","handle":"toothbrush","providerUserId":"423357","signs_in":true}]
      },
      "auth":   {"provider":"github","providerUserId":"423357"},
      "regionalUnavailable": {
        "error":"foreign_jurisdiction","jurisdiction":"au",
        "homeCoreUrl":"https://au.example.test/#/profile",
        "message":"Your profile is hosted in the au jurisdiction."
      },
      "mode":"regional","jurisdiction":"eu"
    }`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)

	p, err := defaultFetchProfile(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatalf("defaultFetchProfile: %v", err)
	}
	if p.Jurisdiction != "au" {
		t.Errorf("Jurisdiction = %q, want au (global.homeJurisdiction, not the node's %q)", p.Jurisdiction, "eu")
	}
	if !p.ForeignRegion {
		t.Error("ForeignRegion = false, want true when /me returns regionalUnavailable")
	}
	if p.AccountID != "01KYNMWZ7DDDM2H42SM8TBTQP9" {
		t.Errorf("AccountID = %q, want global.accountId", p.AccountID)
	}
	if p.Kind != "user" || p.ServiceAccountName != "" {
		t.Errorf("Kind = %q, ServiceAccountName = %q, want user and no service account", p.Kind, p.ServiceAccountName)
	}
}

// A service account's /me carries its kind and name. Its home is the region
// of the owning project, so its home login server sends no
// regionalUnavailable block.
func TestDefaultFetchProfile_ServiceAccount(t *testing.T) {
	t.Parallel()
	body := `{
      "global": {
        "accountId":"svc_01M8520QR8AN1NAZE0K7YSFR6Y","kind":"service_account",
        "service_account":{"name":"builders","project_id":"01M8520QR8AN1NAZE0K7YSFR6Z"},
        "homeJurisdiction":"us","createdAt":"2026-12-01T00:00:00Z","handles":[],"sso_managed":false
      },
      "auth":   {"provider":"","providerUserId":""},
      "mode":"regional","jurisdiction":"us"
    }`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)

	p, err := defaultFetchProfile(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatalf("defaultFetchProfile: %v", err)
	}
	want := authProfile{AccountID: "svc_01M8520QR8AN1NAZE0K7YSFR6Y", Kind: "service_account", ServiceAccountName: "builders", Jurisdiction: "us"}
	if *p != want {
		t.Errorf("profile = %+v, want %+v", *p, want)
	}
}

// Foreign-region status is JSON-only (foreign_region).
func TestRunAuthStatus_ForeignRegionIsJSONOnly(t *testing.T) {
	t.Parallel()

	foreign := func(context.Context, string, string) (*authProfile, error) {
		return &authProfile{Handle: "toothbrush", Provider: "github", Jurisdiction: "au", ForeignRegion: true}, nil
	}
	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "eu.auth.entire.io", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, foreign, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !hasMetadataRow(got, "jurisdiction", "au") {
		t.Fatalf("output = %q, want the account's home region", got)
	}
	// The absent row is asserted against the row builder rather than by
	// searching the rendered block for "note": four letters match anywhere, so
	// a context named "notebook" or any future label carrying them would pass
	// or fail this for unrelated reasons.
	if rows := authProfileRows(&authProfile{Handle: "toothbrush", Provider: "github", Jurisdiction: "au", ForeignRegion: true}); hasLabel(rows, "note") {
		t.Fatalf("rows = %+v, want no foreign-region note row", rows)
	}
	// The note's wording is content, not a label, so a substring check is the
	// right shape for it.
	if strings.Contains(got, "outside your home region") {
		t.Fatalf("output = %q, must not carry a foreign-region note", got)
	}
	if strings.Contains(got, "#/profile") {
		t.Fatalf("output = %q, must not surface the homeCoreUrl deep link", got)
	}

	asJSON := decodeAuthStatusJSON(t, foreign, noSessions, target, authStatusOptions{})
	if !asJSON.ForeignRegion {
		t.Error("foreign_region = false, want the condition preserved for machine readers")
	}
}

// With no home region from /me, the login token's home_jurisdiction claim
// stands in rather than the line disappearing.
func TestRunAuthStatus_JurisdictionFallsBackToTokenClaim(t *testing.T) {
	t.Parallel()

	noJuris := func(context.Context, string, string) (*authProfile, error) {
		return &authProfile{Handle: "alice", Provider: "github"}, nil
	}

	var out bytes.Buffer
	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","home_jurisdiction":"au"}`)
	target := statusTarget{coreURL: testCoreURL, token: token, totalContexts: 1}
	if err := runAuthStatus(context.Background(), &out, noJuris, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !hasMetadataRow(out.String(), "jurisdiction", "au") {
		t.Fatalf("output = %q, want the jurisdiction from the token claim", out.String())
	}
}

// An opaque (non-JWT) token with no /me home region simply omits the line.
func TestRunAuthStatus_NoJurisdictionAnywhere(t *testing.T) {
	t.Parallel()

	noJuris := func(context.Context, string, string) (*authProfile, error) {
		return &authProfile{Handle: "alice", Provider: "github"}, nil
	}

	var out bytes.Buffer
	target := statusTarget{coreURL: testCoreURL, token: "tok", totalContexts: 1}
	if err := runAuthStatus(context.Background(), &out, noJuris, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hasMetadataLabel(out.String(), "jurisdiction") {
		t.Fatalf("output = %q, want no jurisdiction row when nothing supplies it", out.String())
	}
}

// In ENTIRE_TOKEN mode there is no stored context, keychain slot, or revocable
// session: status names the env-token core and bearer source, and renders none
// of the context/keychain/session lines. listSessions must not be called — you
// can't manage an env-token session.
func TestRunAuthStatus_EnvTokenMode(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", envToken: true}
	listSessions := func(context.Context, string, string) ([]api.AuthSession, error) {
		t.Helper()
		t.Fatal("listSessions must not be called in ENTIRE_TOKEN mode")
		return nil, nil
	}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Logged in") {
		t.Fatalf("output = %q, want a logged-in verdict line", got)
	}
	if !hasMetadataRow(got, "user", "github:alice") {
		t.Fatalf("output = %q, want the profile row", got)
	}
	// With no context to name the login server, env-token mode says it outright.
	if !hasMetadataRow(got, "server", "eu.auth.entire.io") {
		t.Fatalf("output = %q, want the login server named", got)
	}
	if !strings.Contains(got, auth.EnvTokenVar+" environment variable") {
		t.Fatalf("output = %q, want the ENTIRE_TOKEN bearer note", got)
	}
	// An env bearer has no session family, so the verdict line carries no expiry.
	if strings.Contains(got, "expires") {
		t.Fatalf("output = %q, must not claim an expiry for an env token", got)
	}
	for _, unwanted := range []string{"context", availableContextsRowLabel} {
		if hasMetadataLabel(got, unwanted) {
			t.Fatalf("output = %q, must not carry a %q row in ENTIRE_TOKEN mode", got, unwanted)
		}
	}
	// Content and headings, not labels — a substring is the right shape here.
	for _, unwanted := range []string{"keychain", "Active Sessions"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("output = %q, must not contain %q in ENTIRE_TOKEN mode", got, unwanted)
		}
	}
}

// resolveEnvTokenStatusTarget reads the core from the token's aud (the same
// origin coreapi.New dials) and uses the token verbatim as the bearer; a blank
// or aud-less token is a fail-closed error, never a fall-back to a context.
func TestResolveEnvTokenStatusTarget(t *testing.T) {
	t.Parallel()

	t.Run("valid token yields aud core + verbatim bearer", func(t *testing.T) {
		t.Parallel()
		tok := makeJWT(t, `{"alg":"HS256","typ":"JWT"}`, `{"aud":"`+testCoreURL+`"}`)
		got, err := resolveEnvTokenStatusTarget("  " + tok + "  ") // surrounding whitespace trimmed
		if err != nil {
			t.Fatalf("resolveEnvTokenStatusTarget: %v", err)
		}
		if got.coreURL != testCoreURL {
			t.Fatalf("coreURL = %q, want the token's aud %q", got.coreURL, testCoreURL)
		}
		if got.token != tok {
			t.Fatalf("token = %q, want the verbatim env token", got.token)
		}
		if !got.envToken {
			t.Fatal("envToken = false, want true")
		}
	})

	t.Run("blank is fail-closed", func(t *testing.T) {
		t.Parallel()
		if _, err := resolveEnvTokenStatusTarget("   "); err == nil {
			t.Fatal("want an error for a blank ENTIRE_TOKEN, got nil")
		}
	})

	t.Run("token without a URL aud is rejected", func(t *testing.T) {
		t.Parallel()
		tok := makeJWT(t, `{"alg":"HS256","typ":"JWT"}`, `{"sub":"ci-runner"}`)
		if _, err := resolveEnvTokenStatusTarget(tok); err == nil {
			t.Fatal("want an error when the token has no URL-shaped aud, got nil")
		}
	})
}

func TestRunAuthStatus_RendersSessionsTable(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "eu.auth.entire.io", totalContexts: 1}
	lastUsed := "2026-05-01T00:00:00Z"
	listSessions := func(_ context.Context, coreURL, token string) ([]api.AuthSession, error) {
		if coreURL != testCoreURL || token != "tok" {
			t.Errorf("listSessions called with (%q, %q), want the active core+token", coreURL, token)
		}
		return []api.AuthSession{
			{ID: "fam-1", Name: "OIDC login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: "2026-12-01T00:00:00Z", LastUsedAt: &lastUsed},
			{ID: "fam-2", Name: "OIDC login", CreatedAt: "2026-02-01T00:00:00Z", ExpiresAt: "2026-12-15T00:00:00Z"},
		}, nil
	}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{Sessions: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Active Sessions") {
		t.Fatalf("output = %q, want the active-sessions section", got)
	}
	if !strings.Contains(got, "2 sessions") {
		t.Fatalf("output = %q, want the section footer count", got)
	}
	for _, want := range []string{"NAME", "CREATED", "LAST USED", "EXPIRES", formatAuthTimestamp("2026-01-01T00:00:00Z"), lastUsedNever} {
		if !strings.Contains(got, want) {
			t.Fatalf("output = %q, want table to contain %q", got, want)
		}
	}
	// The table is on screen here (--sessions), so the bulk action may be
	// offered: its subject is visible. It is named as a flag rather than as a
	// count, because logout sweeps every login server and these rows are one.
	if !strings.Contains(got, "--everywhere") {
		t.Fatalf("output = %q, want logout hint tying the table to logout", got)
	}
	if strings.Contains(got, "end all 2") {
		t.Fatalf("output = %q, must not size an every-server command by one server's rows", got)
	}
	// "tok" is not a JWT, so no session can be identified as the caller's.
	if strings.Contains(got, currentSessionMarker) {
		t.Fatalf("output = %q, must not mark a session the caller was not matched to", got)
	}
}

// The default view answers "am I logged in, as who, for how long" without the
// table — the count row stands in for it. This is the regression the redesign
// exists to prevent: a heavy-login account used to get a screenful of rows.
func TestRunAuthStatus_DefaultViewCountsSessionsInsteadOfListingThem(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "eu.auth.entire.io", totalContexts: 1}
	listSessions := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{
			{ID: "fam-1", Name: "OIDC login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: "2026-12-01T00:00:00Z"},
			{ID: "fam-2", Name: "OIDC login", CreatedAt: "2026-02-01T00:00:00Z", ExpiresAt: "2026-12-15T00:00:00Z"},
		}, nil
	}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !hasMetadataRow(got, "active sessions", "2 · run 'entire auth status --sessions' to list them") {
		t.Fatalf("output = %q, want a sessions count row", got)
	}
	if !strings.Contains(got, "entire auth status --sessions") {
		t.Fatalf("output = %q, want the count row to say how to see the list", got)
	}
	for _, unwanted := range []string{"NAME", "LAST USED", "Active Sessions"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("output = %q, default view must not render the table (%q)", got, unwanted)
		}
	}
	// --everywhere ends every session at once, and here they are a count the
	// reader cannot inspect. It is offered only alongside the table.
	if strings.Contains(got, "--everywhere") {
		t.Fatalf("output = %q, must not offer bulk logout over sessions it does not show", got)
	}
}

// liveSessionExpiry is a session deadline that has not passed whenever the test
// runs, so guards against showing another session's expiry cannot pass merely
// because that session already expired. 10.5 days sits mid-bucket in
// humanizeDuration, away from any rounding edge.
func liveSessionExpiry() string {
	return time.Now().Add(10*24*time.Hour + 12*time.Hour).UTC().Format(time.RFC3339)
}

// The caller's own session is identified by the login token's fid claim — a
// session IS a refresh-token family — and both the verdict line's expiry and
// the table marker hang off that match.
func TestRunAuthStatus_MarksTheCallersOwnSession(t *testing.T) {
	t.Parallel()

	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-2"}`)
	// The caller's own session must still be live whenever the test runs.
	ownExpiry := liveSessionExpiry()
	target := statusTarget{coreURL: testCoreURL, token: token, activeContext: "eu.auth.entire.io", totalContexts: 1}
	listSessions := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{
			{ID: "fam-1", Name: "other login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: "2026-12-01T00:00:00Z"},
			{ID: "fam-2", Name: "this login", CreatedAt: "2026-02-01T00:00:00Z", ExpiresAt: ownExpiry},
		}, nil
	}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{Sessions: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if n := strings.Count(got, currentSessionMarker); n != 1 {
		t.Fatalf("output = %q, want exactly one %s marker, got %d", got, currentSessionMarker, n)
	}
	// The marker must sit on fam-2's row, not merely somewhere in the table.
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, currentSessionMarker) && !strings.Contains(line, "this login") {
			t.Fatalf("marker landed on the wrong row: %q", line)
		}
	}
	if !strings.Contains(got, "expires "+formatAuthTimestamp(ownExpiry)) {
		t.Fatalf("output = %q, want the verdict line to carry the caller's own expiry", got)
	}
}

// A fid naming no listed session never marks a row and never borrows another
// session's expiry — the actions reachable from here end a session, and ending
// someone else's is worse than saying nothing. It does name the condition
// itself; see TestRunAuthStatus_RevokedEvidenceByListing.
func TestRunAuthStatus_UnmatchedSessionMarksNothing(t *testing.T) {
	t.Parallel()

	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-gone"}`)
	target := statusTarget{coreURL: testCoreURL, token: token, activeContext: "eu.auth.entire.io", totalContexts: 1}
	listSessions := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{
			{ID: "fam-1", Name: "other login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: liveSessionExpiry()},
		}, nil
	}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{Sessions: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if strings.Contains(got, currentSessionMarker) {
		t.Fatalf("output = %q, must not mark any row when the claim matches none", got)
	}
	// The token carries no exp, so no deadline can be stated either.
	if strings.Contains(got, "expires") {
		t.Fatalf("output = %q, must not show an expiry borrowed from another session", got)
	}
}

func TestRunAuthStatus_SessionListFailureIsSoftNote(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "eu.auth.entire.io", totalContexts: 1}
	listSessions := func(context.Context, string, string) ([]api.AuthSession, error) {
		return nil, errors.New("sessions endpoint unreachable")
	}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err) // liveness already passed via /me
	}
	got := out.String()
	if !strings.Contains(got, "Logged in") {
		t.Fatalf("output = %q, want still-logged-in", got)
	}
	if !strings.Contains(got, "(unavailable: sessions endpoint unreachable)") {
		t.Fatalf("output = %q, want the listing failure reported in the sessions row", got)
	}
	// Without a listing there is no session to read an expiry from.
	if strings.Contains(got, "expires") {
		t.Fatalf("output = %q, must not claim an expiry it could not read", got)
	}
}

// TestRunAuthStatus_QueriesActiveContextCore pins the multi-core fix: /me is
// called against the active context's core with that context's token, not a
// static AuthBaseURL.
func TestRunAuthStatus_QueriesActiveContextCore(t *testing.T) {
	t.Parallel()

	var gotCoreURL, gotToken string
	fetch := func(_ context.Context, coreURL, token string) (*authProfile, error) {
		gotCoreURL, gotToken = coreURL, token
		return &authProfile{Handle: "alice"}, nil
	}
	target := statusTarget{coreURL: testCoreURL, token: "eu-session-tok", activeContext: "eu.auth.entire.io", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, fetch, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotCoreURL != testCoreURL {
		t.Errorf("fetchProfile coreURL = %q, want %q", gotCoreURL, testCoreURL)
	}
	if gotToken != "eu-session-tok" {
		t.Errorf("fetchProfile token = %q, want the active context's token", gotToken)
	}
}

func TestRunAuthStatus_MultipleContextsHint(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "a", totalContexts: 3}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !hasMetadataRow(out.String(), availableContextsRowLabel, "3 · run 'entire auth contexts' to list them") {
		t.Fatalf("output = %q, want a saved-contexts row with the listing hint", out.String())
	}
	// The count says how many there are; the context row says which of them is
	// acting. Neither is worth a line without the other.
	if !hasMetadataLabel(out.String(), "context") {
		t.Fatalf("output = %q, want the active-context row alongside the count", out.String())
	}
}

// A login chosen by the repo's entire.context says so, and the default it
// overrides is named too.
func TestRunAuthStatus_RepoBoundContext(t *testing.T) {
	t.Parallel()

	target := statusTarget{
		coreURL: testCoreURL, token: "tok", activeContext: "work", totalContexts: 2,
		defaultContext: "home", contextSource: contexts.RepoBindingKey, contextOrigin: "file:.git/config",
	}
	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !hasMetadataRow(out.String(), "context", "work · set by entire.context in .git/config") {
		t.Fatalf("output = %q, want the context row naming the binding", out.String())
	}
	if !hasMetadataRow(out.String(), "default context", "home") {
		t.Fatalf("output = %q, want the overridden default named", out.String())
	}

	got := decodeAuthStatusJSON(t, okProfile, noSessions, target, authStatusOptions{})
	if got.Context != "work" || got.ContextSource != "repo" || got.ContextOrigin != "file:.git/config" || got.DefaultContext != "home" {
		t.Fatalf("json = %+v, want context work from repo (file:.git/config), default home", got)
	}

	plain := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "home", totalContexts: 2, defaultContext: "home"}
	got = decodeAuthStatusJSON(t, okProfile, noSessions, plain, authStatusOptions{})
	if got.ContextSource != "default" || got.ContextOrigin != "" {
		t.Fatalf("json = %+v, want context_source default with no origin", got)
	}
}

func TestWithContextChoice(t *testing.T) {
	t.Parallel()

	choice := auth.ContextChoice{
		Default:   "home",
		Selection: contexts.Selection{Source: contexts.RepoBindingKey, Origin: "file:.git/config"},
	}
	got := withContextChoice(statusTarget{activeContext: "work"}, func() (auth.ContextChoice, error) { return choice, nil })
	if got.defaultContext != "home" || got.contextSource != contexts.RepoBindingKey || got.contextOrigin != "file:.git/config" {
		t.Fatalf("target = %+v, want the choice copied in", got)
	}
	failed := withContextChoice(statusTarget{activeContext: "work"}, func() (auth.ContextChoice, error) { return choice, errors.New("boom") })
	if failed.contextSource != "" || failed.defaultContext != "" {
		t.Fatalf("target = %+v, want it untouched on error", failed)
	}
}

// A count of one is dropped on every context and session row. A sole login is
// not a choice, so neither naming it nor counting it tells the reader anything;
// the sole session is already described by the verdict line's expiry. The
// session half requires that session to actually be the caller's — see
// TestRunAuthStatus_UnidentifiedSingleSessionStillCounts.
func TestRunAuthStatus_CountRowsAreDroppedAtOne(t *testing.T) {
	t.Parallel()

	oneSession := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{{ID: "fam-1", Name: "this login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: "2026-12-01T00:00:00Z"}}, nil
	}
	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-1"}`)
	target := statusTarget{coreURL: testCoreURL, token: token, activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, oneSession, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	for _, unwanted := range []string{"context", availableContextsRowLabel, activeSessionsRowLabel} {
		if hasMetadataLabel(got, unwanted) {
			t.Fatalf("output = %q, want no %q row at a count of one", got, unwanted)
		}
	}
	// A single session makes --everywhere meaningless, and "end all 1" reads badly.
	if strings.Contains(got, "--everywhere") {
		t.Fatalf("output = %q, want no --everywhere hint with a single session", got)
	}
	if !strings.Contains(got, "Run 'entire logout' to end every CLI session.") {
		t.Fatalf("output = %q, want the plain logout hint", got)
	}
}

// The drop-at-one rule rests on the verdict line's expiry standing in for the
// sole session, so it must not fire when that session was never identified.
//
// Reproduces the real window: a family is revoked while its access token is
// still inside its own lifetime, so resolveStatusTarget falls back to the stale
// bearer, /me honours it, and fid names a family the listing no longer holds.
// Dropping the row there left the default view with no count, no expiry and no
// route to --sessions — and the one session listed is the login that replaced
// yours, which is exactly the one worth looking at.
func TestRunAuthStatus_UnidentifiedSingleSessionStillCounts(t *testing.T) {
	t.Parallel()

	replaced := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{{
			ID: "fam-new", Name: "the login that replaced yours",
			CreatedAt: "2026-09-17T00:00:00Z", ExpiresAt: "2026-10-17T00:00:00Z",
		}}, nil
	}
	revoked := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-revoked"}`)
	target := statusTarget{coreURL: testCoreURL, token: revoked, activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, replaced, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !hasMetadataLabel(got, activeSessionsRowLabel) {
		t.Fatalf("output = %q, want the session count when the caller's own session was not identified", got)
	}
	if !strings.Contains(got, "entire auth status --sessions") {
		t.Fatalf("output = %q, want a route to the listing", got)
	}
	// Nothing identified the caller, so no expiry may be claimed.
	if strings.Contains(got, "expires") {
		t.Fatalf("output = %q, must not claim an expiry it could not attribute", got)
	}
}

// A login ended elsewhere keeps working until its access token lapses, then
// stops with nothing to renew it. "Logged in" is true and about to become
// false, so status says so and reports the bearer's own deadline rather than a
// session lifetime.
func TestRunAuthStatus_RevokedLoginIsNamed(t *testing.T) {
	t.Parallel()

	replaced := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{{ID: "fam-new", Name: "the login that replaced yours",
			CreatedAt: "2026-09-17T00:00:00Z", ExpiresAt: liveSessionExpiry()}}, nil
	}
	exp := time.Now().Add(47 * time.Minute).Unix()
	revoked := makeTestJWT(t, fmt.Sprintf(`{"iss":"https://eu.auth.entire.io","fid":"fam-revoked","exp":%d}`, exp))
	target := statusTarget{coreURL: testCoreURL, token: revoked, activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, replaced, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "this login was ended elsewhere and cannot be renewed") {
		t.Fatalf("output = %q, want the revoked login named", got)
	}
	if !strings.Contains(got, "run 'entire login'") {
		t.Fatalf("output = %q, want the remedy", got)
	}
	// The bearer's own deadline, which here is when the user is logged out.
	if !strings.Contains(got, "expires in 46m") && !strings.Contains(got, "expires in 47m") {
		t.Fatalf("output = %q, want the access token's remaining life on the verdict line", got)
	}
	// There is no session of the caller's left to end, and the listed one
	// belongs to the login that replaced it, so no logout is worth offering.
	if strings.Contains(got, "entire logout") {
		t.Fatalf("output = %q, must not offer to end a session that is already gone", got)
	}

	asJSON := decodeAuthStatusJSON(t, okProfile, replaced, target, authStatusOptions{})
	if !asJSON.LoginRevoked {
		t.Error("login_revoked = false, want the condition preserved for machine readers")
	}
	if asJSON.TokenExpiresAt == "" {
		t.Error("token_expires_at = empty, want the bearer's deadline")
	}
	// The session-lifetime field must not be borrowed for the token's deadline.
	if asJSON.ExpiresAt != "" {
		t.Errorf("expires_at = %q, want it absent — no session was attributed", asJSON.ExpiresAt)
	}
}

// What settles "my session is gone" differs by listing. Zero sessions settles
// it alone — the endpoint includes the caller's own session, so none listed
// means none exist. With sessions listed, absence is the only evidence, so a
// fid must have actually named something; a core too old to mint one tells us
// nothing and stays quiet.
func TestRunAuthStatus_RevokedEvidenceByListing(t *testing.T) {
	t.Parallel()

	none := func(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }
	others := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{{ID: "fam-new", Name: "other", CreatedAt: "2026-09-17T00:00:00Z", ExpiresAt: "2026-10-17T00:00:00Z"}}, nil
	}
	withFID := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-revoked"}`)
	noFID := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io"}`)

	tests := map[string]struct {
		token string
		list  authSessionLister
		want  bool
	}{
		"empty listing settles it without a fid": {noFID, none, true},
		"empty listing settles it with one":      {withFID, none, true},
		"listed but absent, fid named one":       {withFID, others, true},
		"listed but absent, no fid to name":      {noFID, others, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := statusTarget{coreURL: testCoreURL, token: tt.token, activeContext: "a", totalContexts: 1}
			var out bytes.Buffer
			if err := runAuthStatus(context.Background(), &out, okProfile, tt.list, target, authStatusOptions{}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := strings.Contains(out.String(), "ended elsewhere"); got != tt.want {
				t.Fatalf("revoked notice = %v, want %v\noutput = %q", got, tt.want, out.String())
			}
		})
	}
}

// Zero sessions still reports: logged in with none is a contradiction worth
// seeing, unlike the redundant count of one.
func TestRunAuthStatus_ZeroSessionsStillReports(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, noSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !hasMetadataRow(out.String(), activeSessionsRowLabel, "0") {
		t.Fatalf("output = %q, want a zero-session row", out.String())
	}
}

func TestRunAuthStatus_InvalidTokenShapes(t *testing.T) {
	t.Parallel()

	cases := map[string]error{
		// 401 from GET /me as a typed core error.
		"typed 401": &coreapi.ErrorModelStatusCode{StatusCode: http.StatusUnauthorized},
		// 401 whose body isn't JSON: ogen fails to decode and the status is
		// only in the message string. This is the shape `auth status` hit in
		// the wild against a cross-core mismatch.
		"non-JSON 401": errors.New("decode response: default (code 401): unexpected Content-Type: text/plain"),
		// STS rejection during a split-host exchange (no typed sentinel).
		"sts 4xx": errors.New("token exchange: status 400: invalid_grant: subject_token expired"),
		// Expired core JWT surfaces as a wrapped ErrNotLoggedIn.
		"wrapped not-logged-in": &wrappedTestError{msg: "fetch profile", inner: auth.ErrNotLoggedIn},
	}

	for name, fetchErr := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := statusTarget{coreURL: testCoreURL, token: "tok"}
			var out bytes.Buffer
			if err := runAuthStatus(context.Background(), &out, rejecting(fetchErr), noSessions, target, authStatusOptions{}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(out.String(), "no longer valid") {
				t.Fatalf("output = %q, want invalid-token message", out.String())
			}
			if !strings.Contains(out.String(), "entire login") {
				t.Fatalf("output = %q, want re-auth hint", out.String())
			}
		})
	}
}

// wrappedTestError is a tiny stand-in for fmt.Errorf("...: %w", inner).
type wrappedTestError struct {
	msg   string
	inner error
}

func (e *wrappedTestError) Error() string { return e.msg + ": " + e.inner.Error() }
func (e *wrappedTestError) Unwrap() error { return e.inner }

func TestRunAuthStatus_ServerError(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok"}

	var out bytes.Buffer
	err := runAuthStatus(context.Background(), &out, rejecting(errors.New("connection refused")), noSessions, target, authStatusOptions{})
	if err == nil {
		t.Fatal("expected error for non-401 failure")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error = %v, want underlying message", err)
	}
}

// --- registration -----------------------------------------------------------

func TestAuthCmd_RegistersExpectedSubcommands(t *testing.T) {
	t.Parallel()

	root := NewRootCmd()
	var authCmd *struct{}
	for _, c := range root.Commands() {
		if c.Use == "auth" {
			authCmd = &struct{}{}
			subcommands := map[string]bool{}
			for _, sub := range c.Commands() {
				name := strings.Fields(sub.Use)[0]
				subcommands[name] = true
			}
			for _, want := range []string{"login", "logout", "status", "contexts", "switch"} {
				if !subcommands[want] {
					t.Errorf("auth missing subcommand %q (got: %v)", want, subcommands)
				}
			}
		}
	}
	if authCmd == nil {
		t.Fatal("auth command not registered on root")
	}
}

// --- isKeychainTokenRejected -----------------------------------------------

func TestIsKeychainTokenRejected_AllShapes(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		err  error
		want bool
	}{
		"data API 401":           {&api.HTTPError{StatusCode: http.StatusUnauthorized}, true},
		"data API 500":           {&api.HTTPError{StatusCode: http.StatusInternalServerError}, false},
		"ErrNotLoggedIn":         {auth.ErrNotLoggedIn, true},
		"wrapped ErrNotLoggedIn": {errors.New("resolve API token: " + auth.ErrNotLoggedIn.Error()), false /* string-only, no chain — not detected */},
		"sts 401":                {errors.New("token exchange: status 401: invalid_client"), true},
		"sts 400 invalid_grant":  {errors.New("token exchange: status 400: invalid_grant: token expired"), true},
		"sts 500":                {errors.New("token exchange: status 500: server_error"), false},
		"network error":          {errors.New("dial tcp: i/o timeout"), false},
		// ogen decode failure on a non-JSON 401 body (the /me cross-core case).
		"non-JSON 401 decode": {errors.New("decode response: default (code 401): unexpected Content-Type: text/plain"), true},
		"non-JSON 500 decode": {errors.New("decode response: default (code 500): unexpected Content-Type: text/plain"), false},
	}

	// Confirm wrapped chains do propagate (the "wrapped ErrNotLoggedIn"
	// case above uses string substitution which intentionally doesn't
	// preserve the sentinel; this case uses fmt.Errorf %w which does).
	cases["fmt.Errorf %w ErrNotLoggedIn"] = struct {
		err  error
		want bool
	}{errors.Join(errors.New("resolve API token"), auth.ErrNotLoggedIn), true}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := isKeychainTokenRejected(tc.err); got != tc.want {
				t.Errorf("isKeychainTokenRejected(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestAuthCmd_TopLevelLoginAndLogoutStillRegistered(t *testing.T) {
	t.Parallel()

	root := NewRootCmd()
	want := map[string]bool{"login": false, "logout": false}
	for _, c := range root.Commands() {
		if _, ok := want[c.Use]; ok {
			want[c.Use] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("top-level %q command should remain registered", name)
		}
	}
}

// The Token: provenance line must reflect the configured credential backend:
// with ENTIRE_TOKEN_STORE=file the token lives in a JSON file, not the OS
// keychain, and claiming otherwise misleads exactly the headless users the
// file backend exists for (#1036).
func TestRunAuthStatus_FileTokenStoreProvenance(t *testing.T) {
	// Not parallel: t.Setenv.
	t.Setenv("ENTIRE_TOKEN_STORE", "file")
	t.Setenv("ENTIRE_TOKEN_STORE_PATH", "/ci/secrets/tokens.json")

	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "core"}
	listSessions := func(context.Context, string, string) ([]api.AuthSession, error) { return nil, nil }

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, listSessions, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !hasMetadataRow(got, "token", "file /ci/secrets/tokens.json") {
		t.Fatalf("output = %q, want the file-backend provenance line", got)
	}
	if strings.Contains(got, "keychain") {
		t.Fatalf("output = %q, must not claim the OS keychain when the file backend is configured", got)
	}
}

// --- findings-driven regressions ---------------------------------------------

// The verdict line says "Logged in", so a deadline printed beside it must not
// contradict it. ExpiresAt is server-supplied and independent of the bearer /me
// has just accepted, so clock skew or a family that lapsed mid-command lands a
// past instant here.
func TestRunAuthStatus_LapsedDeadlineSaysExpired(t *testing.T) {
	t.Parallel()

	lapsed := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{{ID: "fam-1", Name: "this login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: time.Now().Add(-19 * time.Hour).UTC().Format(time.RFC3339)}}, nil
	}
	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-1"}`)
	target := statusTarget{coreURL: testCoreURL, token: token, activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, lapsed, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "expired") {
		t.Fatalf("output = %q, want a lapsed deadline named as expired", got)
	}
	if strings.Contains(got, "ago") {
		t.Fatalf("output = %q, must not render a deadline that has passed as \"expires ... ago\"", got)
	}
}

// The EXPIRES column has the same tense problem as the verdict line and a
// weaker cue against it: the heading supplies the verb, so a cell reading
// "19h ago" says "expired" only by implication. CREATED keeps the plain
// relative form, where the past is the tense being reported.
func TestRenderAuthSessionsTable_LapsedSessionReadsExpired(t *testing.T) {
	t.Parallel()

	past := time.Now().Add(-19 * time.Hour).UTC().Format(time.RFC3339)
	future := time.Now().Add(27 * 24 * time.Hour).UTC().Format(time.RFC3339)
	sessions := []api.AuthSession{
		{ID: "fam-1", Name: "lapsed", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: past},
		{ID: "fam-2", Name: "live", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: future},
	}

	var out bytes.Buffer
	renderAuthSessionsTable(&out, newAuthTableStyles(&out), sessions, -1)
	got := out.String()
	if !strings.Contains(got, "expired") {
		t.Fatalf("output = %q, want the lapsed session's cell to read expired", got)
	}
	if !strings.Contains(got, "in 2") {
		t.Fatalf("output = %q, want the live session to keep its remaining time", got)
	}
	// CREATED is genuinely in the past and must keep saying so.
	if !strings.Contains(got, "ago") {
		t.Fatalf("output = %q, want CREATED to stay relative-past", got)
	}
}

func TestFormatSessionExpiry(t *testing.T) {
	t.Parallel()

	if got := formatSessionExpiry(""); got != placeholderDash {
		t.Errorf("formatSessionExpiry(\"\") = %q, want %q", got, placeholderDash)
	}
	// A value this code cannot read belongs in the cell verbatim — a column of
	// its own is where an unparseable server value should surface.
	const garbage = "not-a-timestamp"
	if got := formatSessionExpiry(garbage); got != garbage {
		t.Errorf("formatSessionExpiry(%q) = %q, want it passed through", garbage, got)
	}
}

// A timestamp this code cannot read is dropped from the verdict line rather
// than echoed into the middle of the sentence, where it reads as corruption of
// the line rather than of the field.
func TestRunAuthStatus_UnreadableDeadlineIsDropped(t *testing.T) {
	t.Parallel()

	const garbage = "not-a-timestamp"
	garbled := func(context.Context, string, string) ([]api.AuthSession, error) {
		return []api.AuthSession{{ID: "fam-1", Name: "this login", CreatedAt: "2026-01-01T00:00:00Z", ExpiresAt: garbage}}, nil
	}
	token := makeTestJWT(t, `{"iss":"https://eu.auth.entire.io","fid":"fam-1"}`)
	target := statusTarget{coreURL: testCoreURL, token: token, activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, okProfile, garbled, target, authStatusOptions{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := out.String()
	if strings.Contains(got, garbage) {
		t.Fatalf("output = %q, must not echo an unreadable timestamp into the verdict line", got)
	}
	// With no deadline on the verdict line, the sole-session row is the only
	// thing left to say a session exists, so the drop must not fire.
	if !hasMetadataLabel(got, activeSessionsRowLabel) {
		t.Fatalf("output = %q, want the session count when the headline carries no expiry", got)
	}
}

// The login server earns a place only where it separates one saved login from
// another. A sole login has nothing to be separated from, so neither the
// context row nor a server row appears.
func TestRunAuthStatus_ServerIsNamedOnlyWhereItSeparatesLogins(t *testing.T) {
	t.Parallel()

	render := func(t *testing.T, target statusTarget) string {
		t.Helper()
		var out bytes.Buffer
		if err := runAuthStatus(context.Background(), &out, okProfile, noSessions, target, authStatusOptions{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return out.String()
	}

	t.Run("sole login names neither", func(t *testing.T) {
		t.Parallel()
		got := render(t, statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "work", totalContexts: 1, distinctServers: 1})
		for _, unwanted := range []string{"context", "server"} {
			if hasMetadataLabel(got, unwanted) {
				t.Fatalf("output = %q, want no %q row for a sole login", got, unwanted)
			}
		}
	})

	t.Run("several logins on one server name the context alone", func(t *testing.T) {
		t.Parallel()
		got := render(t, statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "work", totalContexts: 2, distinctServers: 1})
		if !hasMetadataRow(got, "context", "work") {
			t.Fatalf("output = %q, want the context named without a host they all share", got)
		}
	})

	t.Run("logins split across servers name the host", func(t *testing.T) {
		t.Parallel()
		got := render(t, statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "work", totalContexts: 2, distinctServers: 2})
		if !strings.Contains(got, "eu.auth.entire.io") {
			t.Fatalf("output = %q, want the host that tells this login from the others", got)
		}
	})
}

// Identity is split across providers, so each is named by the half it has.
// The fixtures are the real /me payloads for a GitHub and a Google login.
func TestAuthIdentityLabel_PerProvider(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		profile authProfile
		want    string
	}{
		// A real username qualifies unchanged, and stays grant-able.
		{"github username", authProfile{Handle: "gtrrz-victor", Provider: "github", ProviderUserID: "881031"}, "github:gtrrz-victor"},
		// google-<subject id> would qualify to google:google-… — the provider twice.
		{"google synthetic handle", authProfile{Handle: "google-100164574874856813796", Provider: "google", ProviderUserID: "100164574874856813796"}, "google:100164574874856813796"},
		// Only a provider that mints handles strips a prefix, so a GitHub user
		// genuinely called github-foo is not renamed to foo.
		{"username that looks synthetic", authProfile{Handle: "github-foo", Provider: "github", ProviderUserID: "881031"}, "github:github-foo"},
		// A providerUserId is not a handle: qualifying one yields a string the
		// resolver answers 404 for, so no row beats a wrong one.
		{"no handle at all", authProfile{Provider: "github", ProviderUserID: "881031"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := authIdentityLabel(&tt.profile); got != tt.want {
				t.Errorf("authIdentityLabel = %q, want %q", got, tt.want)
			}
		})
	}
}

// The name row carries the identity a synthetic handle does not, and stays away
// where the handle is already human — GitHub supplies no display name at all.
func TestAuthProfileRows_NameRow(t *testing.T) {
	t.Parallel()

	google := authProfileRows(&authProfile{Handle: "google-100164574874856813796", Provider: "google", ProviderUserID: "100164574874856813796", DisplayName: "Victor Gutierrez"})
	if !hasRow(google, "user", "google:100164574874856813796") {
		t.Errorf("rows = %+v, want the de-duplicated handle", google)
	}
	if !hasRow(google, "name", "Victor Gutierrez") {
		t.Errorf("rows = %+v, want the display name", google)
	}

	github := authProfileRows(&authProfile{Handle: "gtrrz-victor", Provider: "github", ProviderUserID: "881031"})
	if hasLabel(github, "name") {
		t.Errorf("rows = %+v, want no name row where the provider supplies none", github)
	}

	// A display name that only restates the handle earns no line of its own.
	echoed := authProfileRows(&authProfile{Handle: "alice", Provider: "github", ProviderUserID: "1", DisplayName: "alice"})
	if hasLabel(echoed, "name") {
		t.Errorf("rows = %+v, want no name row repeating the handle", echoed)
	}
}

// The display name is display_name in JSON, never name: sessions[].name in the
// same envelope is a session's name, and one document must not spell two
// subjects alike. It is also uncollapsed — emitted even where the text row is
// dropped for restating the handle — since --json applies no text-view collapse.
func TestBuildAuthStatusJSON_DisplayNameSpellingAndCollapse(t *testing.T) {
	t.Parallel()

	profile := &authProfile{Handle: "alice", Provider: "github", ProviderUserID: "1", DisplayName: "alice"}
	fetch := func(context.Context, string, string) (*authProfile, error) { return profile, nil }
	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	if err := runAuthStatus(context.Background(), &out, fetch, noSessions, target, authStatusOptions{JSON: true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if _, ok := raw["name"]; ok {
		t.Errorf("output = %q, want no top-level \"name\" — that key is a session's", out.String())
	}
	if got := raw["display_name"]; got != "alice" {
		t.Errorf("display_name = %v, want it emitted even where the text row is dropped", got)
	}
	// The text row IS dropped here, which is the asymmetry being pinned.
	if hasLabel(authProfileRows(profile), "name") {
		t.Error("text rows carry a name row repeating the handle")
	}
}

// --json user carries the stored handle, the spelling every --json grant
// listing uses, so a script comparing the two matches for a Google account.
// The text row keeps the de-duplicated display form.
func TestBuildAuthStatusJSON_UserIsTheWireHandle(t *testing.T) {
	t.Parallel()

	profile := &authProfile{Handle: "google-1001", Provider: "google", ProviderUserID: "1001"}
	got := buildAuthStatusJSON(authStatusData{loggedIn: true, profile: profile, current: -1}, authStatusOptions{})
	if got.User != "google:google-1001" {
		t.Errorf("user = %q, want the wire handle google:google-1001", got.User)
	}
	if !hasRow(authProfileRows(profile), "user", "google:1001") {
		t.Error("text rows lost the de-duplicated google:1001")
	}
}

// Where the bearer came from is settled before /me is consulted, so a script
// can see that ENTIRE_TOKEN supplied the token even when /me rejected it —
// which is also why "run entire login" cannot help in that state.
func TestBuildAuthStatusJSON_EnvTokenSurvivesAnInvalidBearer(t *testing.T) {
	t.Parallel()

	target := statusTarget{coreURL: testCoreURL, token: "tok", envToken: true}
	got := buildAuthStatusJSON(authStatusData{target: target, invalid: true, current: -1}, authStatusOptions{})
	if !got.EnvToken {
		t.Error("env_token = false, want it reported for a rejected env bearer")
	}
	if got.TokenSource == "" {
		t.Error("token_source = empty, want the env var named")
	}
	if got.Error == "" {
		t.Error("error = empty, want the invalid-login reason")
	}
}

// Reporting where a bearer came from must not become asserting one exists.
// With no token there is no source to name, and naming the keychain would tell
// a script a token is filed there.
func TestBuildAuthStatusJSON_NoBearerNamesNoTokenSource(t *testing.T) {
	t.Parallel()

	got := buildAuthStatusJSON(authStatusData{target: statusTarget{totalContexts: 0}, current: -1}, authStatusOptions{})
	if got.TokenSource != "" {
		t.Errorf("token_source = %q, want it absent when there is no token", got.TokenSource)
	}
	if got.EnvToken {
		t.Error("env_token = true, want false with no bearer at all")
	}
}

// A caller that asked for JSON gets an object naming the failure, not empty
// stdout: `--json | jq .logged_in` must parse.
func TestRunAuthStatus_JSONOnAHardFetchFailure(t *testing.T) {
	t.Parallel()

	boom := func(context.Context, string, string) (*authProfile, error) {
		return nil, errors.New("dial tcp: no route to host")
	}
	target := statusTarget{coreURL: testCoreURL, token: "tok", activeContext: "a", totalContexts: 1}

	var out bytes.Buffer
	err := runAuthStatus(context.Background(), &out, boom, noSessions, target, authStatusOptions{JSON: true})
	if err == nil {
		t.Fatal("err = nil, want the failure to keep its non-zero exit")
	}
	var silent *SilentError
	if !errors.As(err, &silent) {
		t.Errorf("err = %v, want a SilentError — the reason is already on stdout", err)
	}
	var got authStatusJSON
	if jerr := json.Unmarshal(out.Bytes(), &got); jerr != nil {
		t.Fatalf("decode %q: %v", out.String(), jerr)
	}
	if got.LoggedIn {
		t.Error("logged_in = true, want false")
	}
	if got.Error == "" {
		t.Error("error = empty, want the failure named in-band")
	}
}

// TestAuthStatusCmd covers the cobra wiring — flag names and their mapping into
// authStatusOptions — which calling runAuthStatus directly cannot reach.
//
// Not parallel: it manipulates ENTIRE_TOKEN / ENTIRE_CONFIG_DIR.
func TestAuthStatusCmd(t *testing.T) {
	unsetEnv(t, "ENTIRE_TOKEN")
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())

	t.Run("rejects stray positionals", func(t *testing.T) {
		cmd := newAuthStatusCmd()
		cmd.SetArgs([]string{"sessions"})
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		if err := cmd.ExecuteContext(t.Context()); err == nil {
			t.Fatal("err = nil, want `auth status sessions` refused rather than silently ignored")
		}
	})

	// The flags exist under these names; renaming one must fail here rather
	// than leave every runAuthStatus test green.
	t.Run("declares the documented flags", func(t *testing.T) {
		cmd := newAuthStatusCmd()
		for _, name := range []string{"sessions", "json"} {
			if cmd.Flags().Lookup(name) == nil {
				t.Errorf("flag --%s is not registered", name)
			}
		}
	})

	// The --json promise has to survive the failures raised before
	// runAuthStatus is ever reached, or a script cannot rely on it at all.
	//
	// Reading stdout as JSON is stricter here than in the real binary, and
	// deliberately so: this runs the command standalone, so it inherits no
	// SilenceUsage from the root, and SetOut makes cobra's OutOrStderr resolve
	// to the same buffer — which in production is os.Stderr. RunE's own
	// SilenceUsage is what keeps this buffer to the envelope alone, so removing
	// that line fails here even though production would not notice.
	assertJSONFailure := func(t *testing.T, cmd *cobra.Command, args ...string) {
		t.Helper()
		cmd.SetArgs(args)
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)

		err := cmd.ExecuteContext(t.Context())
		if err == nil {
			t.Fatal("err = nil, want the failure to keep its non-zero exit")
		}
		var silent *SilentError
		if !errors.As(err, &silent) {
			t.Errorf("err = %v, want a SilentError — the reason is already on stdout", err)
		}
		var got authStatusJSON
		if jerr := json.Unmarshal(out.Bytes(), &got); jerr != nil {
			t.Fatalf("decode %q: %v", out.String(), jerr)
		}
		if got.LoggedIn {
			t.Error("logged_in = true, want false")
		}
		if got.Error == "" {
			t.Error("error = empty, want the failure named in-band")
		}
	}

	t.Run("unresolvable target still answers in JSON", func(t *testing.T) {
		// A malformed ENTIRE_TOKEN fails in resolveAuthStatusTarget, before
		// any target exists to report against.
		t.Setenv("ENTIRE_TOKEN", "not-a-jwt")
		assertJSONFailure(t, newAuthStatusCmd(), "--json")
	})

	t.Run("insecure login server still answers in JSON", func(t *testing.T) {
		// A stored context on http:// fails the TLS check between target
		// resolution and runAuthStatus. The port is closed on purpose: the
		// refusal must land before anything is sent.
		isolateLogoutState(t)
		seedLogin(t, "http://127.0.0.1:1", "alice")
		assertJSONFailure(t, newAuthStatusCmd(), "--json")
	})

	t.Run("not logged in reports through the command", func(t *testing.T) {
		cmd := newAuthStatusCmd()
		cmd.SetArgs([]string{"--json"})
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, errOut.String())
		}
		var got authStatusJSON
		if jerr := json.Unmarshal(out.Bytes(), &got); jerr != nil {
			t.Fatalf("decode %q: %v", out.String(), jerr)
		}
		if got.LoggedIn {
			t.Errorf("logged_in = true with an empty config dir, want false")
		}
	})
}
