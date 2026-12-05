package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/execx"
)

// entireBinaryName is the executable user-level hook commands invoke.
const entireBinaryName = "entire"

// pathEntireProbeTimeout bounds the `hooks --scope` probe of another binary.
const pathEntireProbeTimeout = 5 * time.Second

// warnIfPathEntireRejectsScope warns when the `entire` that user-level hook
// commands will run (the first one on PATH) is not this binary and does not
// accept the hidden `hooks --scope` flag those commands carry. An older binary
// rejects the flag, so every user-level hook would fail until it is updated.
func warnIfPathEntireRejectsScope(ctx context.Context, errW io.Writer) {
	pathBin := firstEntireOnPath()
	if pathBin == "" || sameExecutable(pathBin) {
		return
	}
	if !pathEntireRejectsScope(ctx, pathBin) {
		return
	}
	fmt.Fprintf(errW, "Warning: the entire first on your PATH (%s) is older than this one and rejects the --scope flag user-level hooks pass; update or remove it, or agent hooks will fail.\n", pathBin)
}

// firstEntireOnPath returns the first executable `entire` in the absolute
// PATH entries, as the shell would pick it, or "" when there is none.
func firstEntireOnPath() string {
	name := entireBinaryName
	if runtime.GOOS == windowsGOOS {
		name += ".exe"
	}
	for _, dir := range execx.PathScanDirs() {
		// LookPath on a path with a separator checks just that file,
		// including the executable bit.
		if found, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return found
		}
	}
	return ""
}

// sameExecutable reports whether path resolves to the running binary. When
// either side cannot be resolved it answers true, so no warning is printed on
// a guess.
func sameExecutable(path string) bool {
	self, err := os.Executable()
	if err != nil {
		return true
	}
	selfResolved, err := filepath.EvalSymlinks(self)
	if err != nil {
		return true
	}
	other, err := filepath.EvalSymlinks(path)
	if err != nil {
		return true
	}
	return selfResolved == other
}

// pathEntireRejectsScope runs `<bin> hooks --scope=user/v1 --help`, which
// exits 0 on a binary that knows the flag and fails with "unknown flag" on an
// older one. Any other failure (timeout, not Entire) is not reported as a
// rejection. Help never runs a hook.
func pathEntireRejectsScope(ctx context.Context, bin string) bool {
	ctx, cancel := context.WithTimeout(ctx, pathEntireProbeTimeout)
	defer cancel()
	cmd := execx.NonInteractive(ctx, bin, "hooks", "--"+hooksScopeFlag+"="+codex.UserScopePrefix+"1", "--help")
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	return cmd.Run() != nil && strings.Contains(stderr.String(), "unknown flag")
}
