package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/spf13/cobra"
)

// Doctor reports the personal checkpoint store's checkpoints, size and path, and
// nothing when it has none.
func TestDoctor_ReportsPersonalStore(t *testing.T) {
	data := t.TempDir()
	t.Setenv(userdirs.EnvDataDir, data)
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	reportPersonalStore(cmd)
	if out.Len() != 0 {
		t.Fatalf("reported a store when there is none: %q", out.String())
	}

	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runPersonalCheckpoint(context.Background(), "sess-1", "Claude Code", transcript, "aaaaaaaaaaaa", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	reportPersonalStore(cmd)
	got := out.String()
	wantPath := filepath.Join(data, "personal", "checkpoints.git")
	if !strings.Contains(got, "1 checkpoint of sessions started outside a repository") || !strings.Contains(got, wantPath) {
		t.Fatalf("doctor output = %q", got)
	}
}

// With the data directory inside a git repository (dotfiles at ~), or a
// hook's GIT_DIR in the environment, the personal checkpoint child writes nothing, and
// doctor says why personal checkpoints are disabled.
func TestPersonalCheckpoint_RefusalWritesNothing(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv(userdirs.EnvDataDir, cfg)
	t.Setenv(userdirs.EnvConfigDir, t.TempDir())
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() error {
		return runPersonalCheckpoint(context.Background(), "sess-1", "Claude Code", transcript, "aaaaaaaaaaaa", func(context.Context) error { return nil })
	}
	assertNoCopies := func() {
		t.Helper()
		if _, err := os.Stat(filepath.Join(cfg, "personal", "checkpoints.git")); !os.IsNotExist(err) {
			t.Fatalf("personal store written despite refusal: %v", err)
		}
	}

	t.Setenv("GIT_DIR", filepath.Join(cfg, ".git"))
	if err := run(); err == nil {
		t.Fatal("not refused with GIT_DIR set")
	}
	assertNoCopies()
	os.Unsetenv("GIT_DIR")

	testutil.InitRepo(t, cfg)
	if err := run(); err == nil || !strings.Contains(err.Error(), "inside a git repository") {
		t.Fatalf("refusal inside a repository = %v", err)
	}
	assertNoCopies()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	reportPersonalStore(cmd)
	if !strings.Contains(out.String(), "Checkpoints of sessions started outside a repository are disabled") || !strings.Contains(out.String(), "inside a git repository") {
		t.Fatalf("doctor output = %q", out.String())
	}
}
