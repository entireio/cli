package opencode

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// TestWindowsPlugin_IgnoresWorkingDirectorySh runs the plugin under Node, with
// each plugin API, from a directory holding decoy sh.com, sh.exe and
// entire.exe, and checks that hooks reach the `entire` on PATH through the sh
// on PATH and that no decoy runs. Without an sh on PATH no hook runs, nothing
// fails, and the decoys stay untouched. OpenCode itself runs plugins under Bun,
// which this does not cover.
func TestWindowsPlugin_IgnoresWorkingDirectorySh(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	decoy := testutil.BuildDecoyExe(t)
	system32 := filepath.Join(os.Getenv("SystemRoot"), "System32")

	for _, api := range []struct{ name, env string }{{"opencode1", "OPENCODE=1"}, {"opencode2", "OPENCODE="}} {
		run := func(t *testing.T, pathDirs []string) (string, string) {
			t.Helper()
			dir := t.TempDir()
			for name, content := range map[string]string{"entire.ts": renderPlugin(), "driver.mjs": pathLookupDriver} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			testutil.PlantDecoys(t, dir, decoy, "sh.com", "sh.exe", "entire.exe", "powershell.exe")
			log := testutil.RunNodeWithHookLog(t, dir, filepath.Join(dir, "driver.mjs"), pathDirs,
				[]string{api.env}, filepath.Join(dir, "entire.ts"))
			return dir, log
		}

		t.Run(api.name+"/sh on PATH", func(t *testing.T) {
			t.Parallel()
			dir, log := run(t, []string{filepath.Dir(sh), system32})
			testutil.AssertNoDecoyRan(t, dir)
			if !strings.Contains(log, "session-start pathonly=1") {
				t.Fatalf("hook did not reach entire through sh with the PATH-only variable; log: %q", log)
			}
		})

		t.Run(api.name+"/no sh on PATH", func(t *testing.T) {
			t.Parallel()
			dir, log := run(t, []string{system32})
			testutil.AssertNoDecoyRan(t, dir)
			if log != "" {
				t.Fatalf("a hook ran without an sh on PATH; log: %q", log)
			}
		})
	}
}
