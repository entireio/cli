package pi

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// TestWindowsExtension_IgnoresWorkingDirectorySh runs the extension under Node
// from a directory holding decoy sh.com, sh.exe and entire.exe, and checks
// that a hook reaches the `entire` on PATH through the sh on PATH and that no
// decoy runs. Without an sh on PATH no hook runs, nothing fails, and the
// decoys stay untouched.
func TestWindowsExtension_IgnoresWorkingDirectorySh(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on PATH")
	}
	decoy := testutil.BuildDecoyExe(t)
	system32 := filepath.Join(os.Getenv("SystemRoot"), "System32")

	run := func(t *testing.T, pathDirs []string) (string, string) {
		t.Helper()
		dir := t.TempDir()
		for name, content := range map[string]string{"index.ts": renderExtension(), "driver.mjs": extensionDriver} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		testutil.PlantDecoys(t, dir, decoy, "sh.com", "sh.exe", "entire.exe")
		log := testutil.RunNodeWithHookLog(t, dir, filepath.Join(dir, "driver.mjs"), pathDirs,
			[]string{piNestedEnvVar + "="}, filepath.Join(dir, "index.ts"), `{"instances":1,"fire":[{"event":"session_start"}]}`)
		return dir, log
	}

	t.Run("sh on PATH", func(t *testing.T) {
		t.Parallel()
		dir, log := run(t, []string{filepath.Dir(sh), system32})
		testutil.AssertNoDecoyRan(t, dir)
		if !strings.Contains(log, "session_start pathonly=1") {
			t.Fatalf("hook did not reach entire through sh with the PATH-only variable; log: %q", log)
		}
	})

	t.Run("no sh on PATH", func(t *testing.T) {
		t.Parallel()
		dir, log := run(t, []string{system32})
		testutil.AssertNoDecoyRan(t, dir)
		if log != "" {
			t.Fatalf("a hook ran without an sh on PATH; log: %q", log)
		}
	})
}
