package agent

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/execx"
)

// EntiresOnPath lists every executable `entire` in the absolute PATH entries,
// in PATH order, as the shell would consider them. A bare hook command
// (`command -v entire`) runs the first one; none means it exits without
// running Entire.
func EntiresOnPath() []string {
	name := entireBinaryName
	if runtime.GOOS == hookWrapperOSWindows {
		name += ".exe"
	}
	var found []string
	for _, dir := range execx.PathScanDirs() {
		// LookPath on a path with a separator checks just that file,
		// including the executable bit.
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			found = append(found, path)
		}
	}
	return found
}

// HookBinaryRuns reports whether a hook command's `entire` is there to run:
// the pinned binary it names exists and is executable; a bare command from
// the removed local-dev mode (`go run …/cmd/entire/main.go hooks …`,
// `…/scripts/entire-dev hooks …`) runs from the working tree and needs no
// `entire` on PATH, so it counts as running; any other command needs an
// `entire` on PATH. It checks the file only; it does not run it.
func HookBinaryRuns(command string) bool {
	if binary, pinned := PinnedHookBinary(command); pinned {
		_, err := exec.LookPath(binary)
		return err == nil
	}
	if isBareLegacyHookCommand(command) {
		return true
	}
	return len(EntiresOnPath()) > 0
}

// isBareLegacyHookCommand reports whether command is one of the local-dev
// shapes older versions wrote, unwrapped. Inside a production wrapper it
// would still need `entire` on PATH: the wrapper's guard looks it up first.
func isBareLegacyHookCommand(command string) bool {
	for _, prefix := range legacyHookCommandPrefixes {
		if strings.HasPrefix(command, prefix) {
			return true
		}
	}
	return false
}
