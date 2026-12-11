package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
