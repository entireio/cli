package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"

	"github.com/spf13/cobra"
)

// personalStoreWithSession isolates the data directory, writes one session
// ref there from outside any repository, and returns the data directory.
func personalStoreWithSession(t *testing.T) string {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	t.Setenv(userdirs.EnvDataDir, data)
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	sessions := t.TempDir()
	t.Setenv("ENTIRE_TEST_CLAUDE_PROJECT_DIR", sessions)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	transcript := filepath.Join(sessions, "s1.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrote, err := strategy.WriteSessionRefFor(context.Background(), strategy.SessionRefRequest{
		SessionID: "s1", Agent: agent.AgentNameClaudeCode, TranscriptPath: transcript,
		StartDir: t.TempDir(), StartedAt: time.Now(),
	})
	if err != nil || !wrote {
		t.Fatalf("write: wrote=%v err=%v", wrote, err)
	}
	return data
}

// Doctor reports the personal store's sessions, size and path, and nothing
// when there is none.
func TestDoctor_ReportsPersonalStore(t *testing.T) {
	t.Setenv(userdirs.EnvDataDir, filepath.Join(t.TempDir(), "none"))
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	reportPersonalStore(cmd)
	if out.Len() != 0 {
		t.Fatalf("reported a store when there is none: %q", out.String())
	}

	data := personalStoreWithSession(t)
	reportPersonalStore(cmd)
	got := out.String()
	wantPath := filepath.Join(data, "personal", "sessions.git")
	if !strings.Contains(got, "1 session started outside a repository") || !strings.Contains(got, wantPath) ||
		!strings.Contains(got, "entire personal-repo reset") {
		t.Fatalf("doctor output = %q", got)
	}
}

// Outside a repository, doctor still reports the personal store: the
// sessions it keeps are the ones started outside any repository.
func TestDoctor_ReportsPersonalStoreOutsideRepository(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	data := personalStoreWithSession(t)
	isolateAgentUserHomes(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	strategy.ResetRedactionConfiguredForTest()
	t.Cleanup(strategy.ResetRedactionConfiguredForTest)

	cmd := newDoctorCmd()
	cmd.SilenceErrors = true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(context.Background())
	if err := cmd.Execute(); err == nil || err.Error() != "not a git repository" {
		t.Fatalf("err = %v, want \"not a git repository\"", err)
	}
	got := out.String()
	if !strings.Contains(got, "1 session started outside a repository") ||
		!strings.Contains(got, filepath.Join(data, "personal", "sessions.git")) {
		t.Fatalf("doctor output missing the personal store:\n%s", got)
	}
}

// The bare group only prints help, without the root's hooks (config check,
// telemetry, version check), like the other help-only groups.
func TestPersonalRepoGroup_IsHelpOnly(t *testing.T) {
	t.Parallel()
	if !isBareHelpOnlyGroup(newPersonalRepoGroupCmd()) {
		t.Fatal("personal-repo is not built with requireSubcommand")
	}
}

// Without a terminal, reset refuses unless --force is passed, and removes
// nothing.
func TestPersonalRepoReset_RequiresForceWithoutTerminal(t *testing.T) {
	data := personalStoreWithSession(t)
	cmd := newPersonalRepoResetCmd()
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("err = %v, want a refusal naming --force", err)
	}
	if _, err := os.Stat(filepath.Join(data, "personal", "sessions.git")); err != nil {
		t.Fatalf("store removed without confirmation: %v", err)
	}
}

// With --force, reset says what it removes and removes it.
func TestPersonalRepoReset_Force(t *testing.T) {
	data := personalStoreWithSession(t)
	cmd := newPersonalRepoResetCmd()
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(data, "personal")
	if !strings.Contains(out.String(), dir) || !strings.Contains(out.String(), "1 session") {
		t.Fatalf("output = %q, want the directory and what it held", out.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("store still there: %v", err)
	}

	out.Reset()
	cmd = newPersonalRepoResetCmd()
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No personal store") {
		t.Fatalf("second reset output = %q", out.String())
	}
}

// With safe.bareRepository=explicit in the user's global Git config, the
// store, a bare repository Entire names by path, still takes writes and is
// still reported by doctor and removed by reset.
func TestPersonalStore_SafeBareRepositoryExplicit(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	data := personalStoreWithSession(t)

	var out bytes.Buffer
	doctor := &cobra.Command{}
	doctor.SetContext(context.Background())
	doctor.SetOut(&out)
	reportPersonalStore(doctor)
	if !strings.Contains(out.String(), "1 session started outside a repository") {
		t.Fatalf("doctor output = %q", out.String())
	}

	out.Reset()
	reset := newPersonalRepoResetCmd()
	reset.SetContext(context.Background())
	reset.SetOut(&out)
	reset.SetArgs([]string{"--force"})
	if err := reset.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1 session") {
		t.Fatalf("reset output = %q, want what the store held", out.String())
	}
	if _, err := os.Stat(filepath.Join(data, "personal")); !os.IsNotExist(err) {
		t.Fatalf("store still there: %v", err)
	}
}

// clean --all is repository-scoped and leaves the per-user personal store
// alone.
func TestCleanCmd_All_KeepsPersonalStore(t *testing.T) {
	data := personalStoreWithSession(t)
	setupCleanTestRepo(t)
	cmd := newCleanCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--all", "--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("clean --all --force: %v", err)
	}
	if _, sessions, _, err := strategy.PersonalStoreUsage(context.Background()); err != nil || sessions != 1 {
		t.Fatalf("after clean --all: sessions=%d err=%v", sessions, err)
	}
	if _, err := os.Stat(filepath.Join(data, "personal", "sessions.git")); err != nil {
		t.Fatalf("store removed by clean --all: %v", err)
	}
}
