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

// Doctor reports the disk used by local transcript copies of sessions
// started outside a repository, and nothing when there are none.
func TestDoctor_ReportsHomelessCopiesSize(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, cfg)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	reportHomelessCopies(cmd)
	if out.Len() != 0 {
		t.Fatalf("reported copies when there are none: %q", out.String())
	}

	dir := filepath.Join(cfg, "homeless-transcripts", "sess-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "1.jsonl"), bytes.Repeat([]byte("x"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	reportHomelessCopies(cmd)
	got := out.String()
	if !strings.Contains(got, "1 session started outside a repository") || !strings.Contains(got, humanizeBytes(2048)) || !strings.Contains(got, "entire clean --all") {
		t.Fatalf("doctor output = %q", got)
	}
}

// With the copies' directory inside a git repository (dotfiles at ~), or a
// hook's GIT_DIR in the environment, the copy child writes nothing, and
// doctor says why copies are disabled.
func TestHomelessCopy_RefusalWritesNothing(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, cfg)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() error {
		return runHomelessCopy(context.Background(), "sess-1", "Claude Code", transcript, "aaaaaaaaaaaa")
	}
	assertNoCopies := func() {
		t.Helper()
		if _, err := os.Stat(filepath.Join(cfg, "homeless-transcripts", "sess-1")); !os.IsNotExist(err) {
			t.Fatalf("copy written despite refusal: %v", err)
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
	reportHomelessCopies(cmd)
	if !strings.Contains(out.String(), "Local copies of sessions started outside a repository are disabled") || !strings.Contains(out.String(), "inside a git repository") {
		t.Fatalf("doctor output = %q", out.String())
	}
}
