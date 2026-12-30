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
// on PATH or the shell bundled with Git for Windows. With neither available,
// no hook runs. The decoys must stay untouched in all cases.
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
			testutil.PlantDecoys(t, dir, decoy, "sh.com", "sh.exe", "git.exe", "entire.exe", "powershell.exe")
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

		t.Run(api.name+"/Git cmd only", func(t *testing.T) {
			t.Parallel()
			// Git for Windows installs sh.exe in bin and usr/bin. Give
			// the plugin only the cmd directory from that installation.
			root := filepath.Dir(filepath.Dir(sh))
			if strings.EqualFold(filepath.Base(root), "usr") {
				root = filepath.Dir(root)
			}
			cmd := filepath.Join(root, "cmd")
			if _, err := os.Stat(filepath.Join(cmd, "git.exe")); err != nil {
				t.Skipf("sh at %s is outside a Git for Windows installation", sh)
			}
			dir, log := run(t, []string{cmd, system32})
			testutil.AssertNoDecoyRan(t, dir)
			for _, hook := range []string{"session-start", "turn-start", "turn-end"} {
				if strings.Count(log, hook+" pathonly=1") != 1 {
					t.Fatalf("expected one %s via the bundled shell, got %q", hook, log)
				}
			}
		})

		t.Run(api.name+"/no sh or Git on PATH", func(t *testing.T) {
			t.Parallel()
			dir, log := run(t, []string{system32})
			testutil.AssertNoDecoyRan(t, dir)
			if log != "" {
				t.Fatalf("a hook ran without an sh on PATH; log: %q", log)
			}
		})
	}
}
