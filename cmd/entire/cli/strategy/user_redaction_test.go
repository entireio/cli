package strategy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"
)

// These tests chdir, set the user config directory, and reconfigure the
// process-wide redact package, so none of them call t.Parallel.

// setupUserRedaction makes a repository with repoSettings as its committed
// settings (none when empty), writes userFile as the user settings file, and
// moves into the repository.
func setupUserRedaction(t *testing.T, repoSettings, userFile string) {
	t.Helper()
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	if repoSettings != "" {
		writeSettingsJSON(t, repo, repoSettings)
	}
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(userFile), 0o600); err != nil {
		t.Fatalf("write user settings: %v", err)
	}
	t.Chdir(repo)
	paths.ClearWorktreeRootCache()
	settings.ClearOriginKeyCache()
	resetRedactionConfiguredForTest()
	t.Cleanup(func() {
		paths.ClearWorktreeRootCache()
		settings.ClearOriginKeyCache()
		resetRedactionConfiguredForTest()
		redact.ConfigurePII(redact.PIIConfig{})
		redact.ConfigureCustomRules(redact.CustomRulesConfig{})
		if err := redact.ConfigureScanners(redact.ScannersConfig{Betterleaks: true}); err != nil {
			t.Errorf("restore default scanners: %v", err)
		}
	})
}

func requireRedacted(t *testing.T, input string, secrets ...string) {
	t.Helper()
	got := redact.String(input)
	for _, s := range secrets {
		if strings.Contains(got, s) {
			t.Errorf("%q survived redaction: %q", s, got)
		}
	}
}

func requireKept(t *testing.T, input string, kept ...string) {
	t.Helper()
	got := redact.String(input)
	for _, s := range kept {
		if !strings.Contains(got, s) {
			t.Errorf("%q was redacted but no rule set names it: %q", s, got)
		}
	}
}

func TestUserRedaction_UnionWithRepo(t *testing.T) {
	setupUserRedaction(t,
		`{"enabled":true,"redaction":{"custom_redactions":{"REPO":"repotok_[0-9]{6}"}}}`,
		`{"user_redaction":{"all":{"custom_redactions":{"MINE":"minetok_[0-9]{6}"}}}}`)

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		t.Fatalf("RedactionRulesUnloaded() = %v, want nil", err)
	}
	requireRedacted(t, "a repotok_123456 b minetok_654321", "repotok_123456", "minetok_654321")
}

// A repository's settings, even one that sets every PII toggle off, cannot
// switch off PII detection the developer turned on for themselves.
func TestUserRedaction_RepoCannotDisablePII(t *testing.T) {
	setupUserRedaction(t,
		`{"enabled":true,"redaction":{"pii":{"enabled":true,"email":false,"phone":false,"ip":false}}}`,
		`{"user_redaction":{"all":{"pii":{"enabled":true,"email":true}}}}`)

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireRedacted(t, "write to dev@example.com now", "dev@example.com")
}

// Each set keeps its own pattern under a label both define; names are not
// rewritten, and neither set overwrites the other.
func TestUserRedaction_SameNameInBothSetsKeepsBoth(t *testing.T) {
	setupUserRedaction(t,
		`{"enabled":true,"redaction":{"custom_redactions":{"TOKEN":"repotok_[0-9]{6}"},"pii":{"enabled":true,"email":false,"phone":false,"ip":false,"custom_patterns":{"emp":"REPO-[0-9]{4}"}}}}`,
		`{"user_redaction":{"all":{"custom_redactions":{"TOKEN":"minetok_[0-9]{6}"},"pii":{"enabled":true,"email":false,"phone":false,"ip":false,"custom_patterns":{"emp":"MINE-[0-9]{4}"}}}}}`)

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := redact.ActiveCustomRules(); got != 2 {
		t.Fatalf("ActiveCustomRules() = %d, want 2 (one per set)", got)
	}
	requireRedacted(t, "repotok_123456 minetok_654321", "repotok_123456", "minetok_654321")
	got := redact.String("REPO-1234 MINE-5678")
	if strings.Count(got, "[REDACTED_EMP]") != 2 {
		t.Fatalf("both emp patterns must redact under their unchanged label, got %q", got)
	}
}

// A user rule that cannot be applied fails closed, like a repository rule
// that cannot be loaded, and leaves the rest of redaction in place.
func TestUserRedaction_BadEntryFailsClosed(t *testing.T) {
	setupUserRedaction(t,
		`{"enabled":true,"redaction":{"custom_redactions":{"REPO":"repotok_[0-9]{6}"}}}`,
		`{"user_redaction":{"all":{"custom_redaction":{"MINE":"minetok_[0-9]{6}"}}}}`)

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := RedactionRulesUnloaded()
	if err == nil || !strings.Contains(err.Error(), "user_redaction") {
		t.Fatalf("RedactionRulesUnloaded() = %v, want a user_redaction failure", err)
	}
	requireRedacted(t, "repotok_123456", "repotok_123456")
}

// A symlinked user settings file is skipped, as for every other user setting:
// its user_redaction is not applied, but doctor bundle and session intent are
// not blocked and the repository's rules still redact.
func TestUserRedaction_SymlinkedUserFileDoesNotFailClosed(t *testing.T) {
	setupUserRedaction(t,
		`{"enabled":true,"redaction":{"custom_redactions":{"REPO":"repotok_[0-9]{6}"}}}`,
		`{}`)
	link := filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)
	target := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(target, []byte(`{"user_redaction":{"all":{"custom_redactions":{"MINE":"minetok_[0-9]{6}"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		t.Fatalf("RedactionRulesUnloaded() = %v, want nil for a symlinked user settings file", err)
	}
	requireRedacted(t, "repotok_123456", "repotok_123456")
	requireKept(t, "minetok_123456", "minetok_123456")
}

// An invalid pattern fails closed without taking its entry's valid patterns
// with it: those still redact checkpoint content.
func TestUserRedaction_InvalidPatternKeepsRestOfEntry(t *testing.T) {
	setupUserRedaction(t, `{"enabled":true}`,
		`{"user_redaction":{"all":{"custom_redactions":{"BAD":"a*","MINE":"minetok_[0-9]{6}"}}}}`)

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := RedactionRulesUnloaded()
	if err == nil || !strings.Contains(err.Error(), `custom_redactions["BAD"]`) {
		t.Fatalf("RedactionRulesUnloaded() = %v, want the invalid pattern reported", err)
	}
	requireRedacted(t, "minetok_654321", "minetok_654321")
}

func TestUserRedaction_ScannerDisableIgnored(t *testing.T) {
	setupUserRedaction(t, `{"enabled":true}`,
		`{"user_redaction":{"all":{"betterleaks":{"enabled":false}}}}`)

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := RedactionRulesUnloaded(); err != nil {
		t.Fatalf("a refused scanner-disable loses no rule; RedactionRulesUnloaded() = %v", err)
	}
	// Built from parts so the literal never sits in source as a secret.
	key := "ghp_" + strings.Repeat("aB3dE5fG7h", 3) + "J9kL0m"
	requireRedacted(t, "token="+key, key)
}

// A user entry that turns betterleaks back on restores the coverage the
// repository narrowed, so no narrowed-coverage notice is written.
func TestUserRedaction_BetterleaksBackOnSkipsNarrowedNotice(t *testing.T) {
	setupUserRedaction(t,
		`{"enabled":true,"redaction":{"betterleaks":{"enabled":false},"goredact":{"enabled":true}}}`,
		`{"user_redaction":{"all":{"betterleaks":{"enabled":true}}}}`)
	t.Cleanup(func() {
		if err := redact.ConfigureScanners(redact.ScannersConfig{Betterleaks: true}); err != nil {
			t.Errorf("restore default scanners: %v", err)
		}
	})

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	root, err := paths.WorktreeRoot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".entire", "tmp", "scanner-notice")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("narrowed-coverage marker stat = %v, want not exist", err)
	}
}

// Outside a repository the rule set is the built-ins plus user_redaction.all;
// a repos entry names no repository there.
func TestUserRedaction_NoRepoUsesAll(t *testing.T) {
	setupUserRedaction(t, "",
		`{"user_redaction":{"all":{"custom_redactions":{"MINE":"minetok_[0-9]{6}"}},"repos":{"/":{"custom_redactions":{"FOLDER":"foldertok_[0-9]{6}"}}}}}`)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()

	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireRedacted(t, "minetok_654321", "minetok_654321")
	requireKept(t, "foldertok_123456", "foldertok_123456")
}

// The redaction prefix cache keys on redact.ConfigFingerprint, so user rules
// must move it; otherwise output redacted without them would be reused.
func TestUserRedaction_ChangesConfigFingerprint(t *testing.T) {
	setupUserRedaction(t, `{"enabled":true}`, `{"user_redaction":{"all":{"pii":{"enabled":true}}}}`)
	if err := EnsureRedactionConfigured(t.Context()); err != nil {
		t.Fatal(err)
	}
	without := redact.ConfigFingerprint()

	for name, userFile := range map[string]string{
		"custom": `{"user_redaction":{"all":{"pii":{"enabled":true},"custom_redactions":{"MINE":"minetok_[0-9]{6}"}}}}`,
		"pii":    `{"user_redaction":{"all":{"pii":{"enabled":true,"custom_patterns":{"EMP":"E[0-9]{6}"}}}}}`,
	} {
		if err := os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName), []byte(userFile), 0o600); err != nil {
			t.Fatal(err)
		}
		resetRedactionConfiguredForTest()
		if err := EnsureRedactionConfigured(t.Context()); err != nil {
			t.Fatal(err)
		}
		if redact.ConfigFingerprint() == without {
			t.Errorf("%s: user rules did not change the redaction fingerprint", name)
		}
	}
}
