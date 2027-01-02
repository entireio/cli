package cloudsession

import (
	"errors"
	"strings"
	"testing"
)

const (
	testHookSession   = "7f3c2a10-0000-4000-8000-000000000001"
	testRemoteSession = "cse_01ABCdef234567"
)

func cloudEnv(overrides map[string]string) func(string) string {
	env := map[string]string{
		EnvRemote:          "true",
		EnvRemoteSessionID: testRemoteSession,
		EnvSessionID:       testHookSession,
		EnvSessionOwner:    `{"owner":"account","account":true,"bot":false,"org_service":false}`,
		// Present in the cloud env; must never reach the identity.
		"CLAUDE_CODE_USER_EMAIL":        "person@example.com",
		"CLAUDE_CODE_ACCOUNT_UUID":      "11111111-2222-4333-8444-555555555555",
		"CLAUDE_CODE_ORGANIZATION_UUID": "66666666-7777-4888-8999-aaaaaaaaaaaa",
	}
	for k, v := range overrides {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

func TestIdentityFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		overrides map[string]string
		hook      string
		wantErr   error
		wantOwner string
	}{
		{name: "account owner", wantOwner: OwnerAccount},
		{name: "bot owner", overrides: map[string]string{EnvSessionOwner: `{"account":false,"bot":true,"org_service":false}`}, wantOwner: OwnerBot},
		{name: "org service owner", overrides: map[string]string{EnvSessionOwner: `{"org_service":true}`}, wantOwner: OwnerOrgService},
		{name: "owner string is not trusted", overrides: map[string]string{EnvSessionOwner: `{"owner":"account","bot":true}`}, wantOwner: OwnerBot},
		{name: "several kinds true", overrides: map[string]string{EnvSessionOwner: `{"account":true,"bot":true}`}, wantOwner: OwnerUnknown},
		{name: "no kind true", overrides: map[string]string{EnvSessionOwner: `{"owner":"account"}`}, wantOwner: OwnerUnknown},
		{name: "malformed owner json", overrides: map[string]string{EnvSessionOwner: `{"account":`}, wantOwner: OwnerUnknown},
		{name: "non-bool owner value", overrides: map[string]string{EnvSessionOwner: `{"account":"yes"}`}, wantOwner: OwnerUnknown},
		{name: "oversize owner json", overrides: map[string]string{EnvSessionOwner: `{"account":true,"pad":"` + strings.Repeat("x", maxOwnerBytes) + `"}`}, wantOwner: OwnerUnknown},
		{name: "owner unset", overrides: map[string]string{EnvSessionOwner: ""}, wantOwner: ""},
		{name: "not cloud", overrides: map[string]string{EnvRemote: ""}, wantErr: ErrNotCloud},
		{name: "remote flag not true", overrides: map[string]string{EnvRemote: "1"}, wantErr: ErrNotCloud},
		{name: "missing remote session id", overrides: map[string]string{EnvRemoteSessionID: ""}, wantErr: ErrInvalidSessionID},
		{name: "remote session id without prefix", overrides: map[string]string{EnvRemoteSessionID: "session_01ABCdef234567"}, wantErr: ErrInvalidSessionID},
		{name: "remote session id too short", overrides: map[string]string{EnvRemoteSessionID: "cse_abc"}, wantErr: ErrInvalidSessionID},
		{name: "remote session id with escape", overrides: map[string]string{EnvRemoteSessionID: "cse_01ABCdef234567\x1b[31m"}, wantErr: ErrInvalidSessionID},
		{name: "remote session id too long", overrides: map[string]string{EnvRemoteSessionID: "cse_" + strings.Repeat("a", 121)}, wantErr: ErrInvalidSessionID},
		{name: "child of another session", hook: "another-session", wantErr: ErrOtherSession},
		{name: "claude session id unset", overrides: map[string]string{EnvSessionID: ""}, wantErr: ErrOtherSession},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hook := tt.hook
			if hook == "" {
				hook = testHookSession
			}
			got, err := identityFrom(cloudEnv(tt.overrides), hook)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if got != (Identity{}) {
					t.Fatalf("identity = %+v, want zero on error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := Identity{Provider: ProviderClaudeCodeCloud, SessionID: testRemoteSession, OwnerKind: tt.wantOwner}
			if got != want {
				t.Fatalf("identity = %+v, want %+v", got, want)
			}
		})
	}
}

func TestIdentityFrom_EmptyHookSessionNeverMatches(t *testing.T) {
	t.Parallel()
	if _, err := identityFrom(cloudEnv(map[string]string{EnvSessionID: ""}), ""); !errors.Is(err, ErrOtherSession) {
		t.Fatalf("err = %v, want ErrOtherSession", err)
	}
}

func TestValidSessionID(t *testing.T) {
	t.Parallel()
	if !ValidSessionID(testRemoteSession) {
		t.Fatal("valid ID rejected")
	}
	for _, bad := range []string{"", "cse_", "cse_short", "CSE_01ABCdef234567", "cse_01ABC-ef234567", "cse_01ABCdef234567\n"} {
		if ValidSessionID(bad) {
			t.Fatalf("ValidSessionID(%q) = true", bad)
		}
	}
}

// TestClaudeCloudIdentity_ReadsProcessEnv covers the os.Getenv wrapper. It
// sets process env, so it does not run in parallel.
func TestClaudeCloudIdentity_ReadsProcessEnv(t *testing.T) {
	t.Setenv(EnvRemote, "true")
	t.Setenv(EnvRemoteSessionID, testRemoteSession)
	t.Setenv(EnvSessionID, testHookSession)
	t.Setenv(EnvSessionOwner, `{"bot":true}`)
	t.Setenv("CLAUDE_CODE_USER_EMAIL", "person@example.com")

	got, err := ClaudeCloudIdentity(testHookSession)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.SessionID != testRemoteSession || got.OwnerKind != OwnerBot {
		t.Fatalf("identity = %+v", got)
	}

	t.Setenv(EnvRemote, "false")
	if _, err := ClaudeCloudIdentity(testHookSession); !errors.Is(err, ErrNotCloud) {
		t.Fatalf("err = %v, want ErrNotCloud", err)
	}
}

// TestIsClaudeCloud sets process env, so it does not run in parallel.
func TestIsClaudeCloud(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "TRUE", want: false},
		{value: "1", want: false},
		{value: "false", want: false},
		{value: "true", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(EnvRemote, tt.value)
			if got := IsClaudeCloud(); got != tt.want {
				t.Fatalf("IsClaudeCloud() with %s=%q = %v, want %v", EnvRemote, tt.value, got, tt.want)
			}
		})
	}
}
