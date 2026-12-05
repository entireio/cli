package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/execx"
)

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
	if pathEntireAcceptsScope(ctx, pathBin) {
		return
	}
	fmt.Fprintf(errW, "Warning: the entire first on your PATH (%s) is older than this one and rejects the --scope flag user-level hooks pass; update or remove it, or agent hooks will fail.\n", pathBin)
}

// firstEntireOnPath returns the first regular `entire` file in the absolute
// PATH entries, or "" when there is none.
func firstEntireOnPath() string {
	name := mcpServerName
	if runtime.GOOS == windowsGOOS {
		name += ".exe"
	}
	for _, dir := range execx.PathScanDirs() {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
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

// pathEntireAcceptsScope runs `<bin> hooks --scope=user/v1 --help`, which
// exits 0 on a binary that knows the flag and fails with "unknown flag" on an
// older one. Help never runs a hook.
func pathEntireAcceptsScope(ctx context.Context, bin string) bool {
	ctx, cancel := context.WithTimeout(ctx, pathEntireProbeTimeout)
	defer cancel()
	cmd := execx.NonInteractive(ctx, bin, "hooks", "--"+hooksScopeFlag+"="+codex.UserScopePrefix+"1", "--help")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}
