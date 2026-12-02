package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// offPathCLIInstalls names, per CLI binary, where that CLI's own installers
// put it without putting it on the PATH Entire's hooks see. Hooks run with the
// agent process's environment, and so do the git hooks its agent's commits
// fire, so an agent not started from the user's shell (a desktop app, a
// systemd or launchd service) runs them without whatever the shell's rc file
// adds to PATH.
//
//   - opencode: OpenCode's install script puts the binary in ~/.opencode/bin
//     and adds that directory to PATH only in the shell's rc file. The macOS
//     desktop app bundles its own CLI and never puts it on PATH; it can be
//     newer than an `opencode` that is.
//
// Keyed by binary rather than agent name, so a caller that runs the CLI for
// its own purposes (OpenCode's session export) does not depend on which
// registry lists the agent.
var offPathCLIInstalls = map[string]func(home string) []string{
	openCodeBinary: func(home string) []string {
		var installs []string
		if home != "" {
			// LookPath adds a PATHEXT extension on Windows.
			installs = append(installs, filepath.Join(home, ".opencode", "bin", openCodeBinary))
		}
		if runtime.GOOS == "darwin" {
			const bundled = "OpenCode.app/Contents/Resources/opencode-cli"
			installs = append(installs, filepath.Join("/Applications", bundled))
			if home != "" {
				installs = append(installs, filepath.Join(home, "Applications", bundled))
			}
		}
		return installs
	},
}

var (
	offPathCLIInstallsTestMu sync.Mutex
	offPathCLIInstallsTest   map[string][]string
)

// UseOffPathCLIInstallsForTesting sets the off-PATH install locations of
// binary for one test; under `go test` there are none otherwise. Not for
// parallel tests: the setting is process-wide.
func UseOffPathCLIInstallsForTesting(t testing.TB, binary string, paths ...string) {
	t.Helper()
	offPathCLIInstallsTestMu.Lock()
	prev, had := offPathCLIInstallsTest[binary]
	if offPathCLIInstallsTest == nil {
		offPathCLIInstallsTest = map[string][]string{}
	}
	offPathCLIInstallsTest[binary] = slices.Clone(paths)
	offPathCLIInstallsTestMu.Unlock()
	t.Cleanup(func() {
		offPathCLIInstallsTestMu.Lock()
		defer offPathCLIInstallsTestMu.Unlock()
		if had {
			offPathCLIInstallsTest[binary] = prev
		} else {
			delete(offPathCLIInstallsTest, binary)
		}
	})
}

// offPathCandidates returns binary's off-PATH install locations. Under
// `go test` only the ones a test set: no test in any package may run the
// developer's own installs.
func offPathCandidates(binary string) []string {
	if testing.Testing() {
		offPathCLIInstallsTestMu.Lock()
		defer offPathCLIInstallsTestMu.Unlock()
		return slices.Clone(offPathCLIInstallsTest[binary])
	}
	locate, ok := offPathCLIInstalls[binary]
	if !ok {
		return nil
	}
	// The agent's home: userdirs.Home also covers a service started without
	// $HOME, where the agent itself falls back to the passwd entry. A
	// relative home is not used: inside a hook it would resolve against the
	// repository and run a file committed there.
	home, err := userdirs.Home()
	if err != nil || !filepath.IsAbs(home) {
		home = ""
	}
	return locate(home)
}

// CLIInstalls returns the installs of a CLI binary on this machine as
// absolute paths, each file once: the one on PATH first, then the locations
// its installers use off PATH (offPathCLIInstalls), in order. Each must be an
// executable file (on Windows, carry a PATHEXT extension).
func CLIInstalls(binary string) []string {
	var (
		installs []string
		seen     []os.FileInfo
	)
	add := func(path string) {
		// LookPath refuses a match through a relative PATH entry (ErrDot), and
		// given a path it checks only that file. A relative location would
		// resolve against the CWD, inside a hook the repository, so only an
		// absolute result is kept.
		resolved, err := exec.LookPath(path)
		if err != nil || !filepath.IsAbs(resolved) {
			return
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return
		}
		if slices.ContainsFunc(seen, func(s os.FileInfo) bool { return os.SameFile(s, info) }) {
			return
		}
		installs = append(installs, resolved)
		seen = append(seen, info)
	}
	add(binary)
	for _, path := range offPathCandidates(binary) {
		add(path)
	}
	return installs
}

// CLIPath returns the first of CLIInstalls.
func CLIPath(binary string) (string, bool) {
	installs := CLIInstalls(binary)
	if len(installs) == 0 {
		return "", false
	}
	return installs[0], true
}
