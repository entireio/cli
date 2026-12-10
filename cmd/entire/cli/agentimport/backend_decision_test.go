package agentimport

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	cp "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// An import into a globally enabled repository with no settings file records
// the backend before writing (git-refs, since there is no legacy branch) and
// lands its checkpoints there; a dry run records nothing.
func TestRun_RecordsCheckpointBackendDecision(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "import", true: "dry run"}[dryRun], func(t *testing.T) {
			// Not parallel: t.Chdir and t.Setenv; the decision resolves the
			// repository from CWD as the import command does.
			repo, repoDir := initRepoWithCommit(t)
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			t.Setenv(settings.EnvCheckpointsPrimary, "")
			t.Setenv(settings.EnvCheckpointsMirrors, "")
			if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"global_enable":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(repoDir)
			paths.ClearWorktreeRootCache()
			settings.ClearCheckpointBackendCache()
			t.Cleanup(settings.ClearCheckpointBackendCache)

			claudeDir := t.TempDir()
			writeFixtureSession(t, claudeDir, "sess1.jsonl", repoDir)
			if _, err := Run(context.Background(), repo, claudeImporter{}, Options{
				LinkCommitSHA: repoHeadSHA(t, repo), RepoRoot: repoDir, OverridePath: claudeDir,
				DryRun: dryRun, Now: time.Date(2026, 6, 25, 0, 0, 0, 0, time.UTC),
			}); err != nil {
				t.Fatal(err)
			}

			settings.ClearCheckpointBackendCache()
			got := settings.RecordedCheckpointBackend(context.Background(), repoDir)
			if dryRun {
				if got != "" {
					t.Fatalf("dry run recorded backend %q", got)
				}
				return
			}
			if got != "git-refs" {
				t.Fatalf("recorded backend = %q, want git-refs", got)
			}
			stores, err := cp.Open(context.Background(), repo, cp.OpenOptions{})
			if err != nil {
				t.Fatal(err)
			}
			infos, err := stores.Persistent.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(infos) != 2 {
				t.Fatalf("want 2 checkpoints in the recorded backend, got %d", len(infos))
			}
		})
	}
}
