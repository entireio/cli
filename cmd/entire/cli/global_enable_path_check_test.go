package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFakeEntire(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "entire"), []byte("#!/bin/sh\n"+script+"\n"), 0o755))
	return dir
}

func TestWarnIfPathEntireRejectsScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake binaries are shell scripts")
	}
	tests := []struct {
		name     string
		script   string
		wantWarn bool
	}{
		{name: "older binary rejects --scope", script: `case "$*" in *--scope*) echo "unknown flag: --scope" >&2; exit 1;; esac; exit 0`, wantWarn: true},
		{name: "current binary accepts --scope", script: "exit 0", wantWarn: false},
		{name: "other failure is not a rejection", script: "echo boom >&2; exit 1", wantWarn: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeFakeEntire(t, tt.script)
			t.Setenv("PATH", dir)
			var errW bytes.Buffer
			warnIfPathEntireRejectsScope(context.Background(), &errW)
			if tt.wantWarn {
				require.Contains(t, errW.String(), filepath.Join(dir, "entire"))
				require.Contains(t, errW.String(), "--scope")
			} else {
				require.Empty(t, errW.String())
			}
		})
	}
}

func TestWarnIfPathEntireRejectsScope_NoEntireOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var errW bytes.Buffer
	warnIfPathEntireRejectsScope(context.Background(), &errW)
	require.Empty(t, errW.String())
}

// A non-executable `entire` is skipped, as the shell skips it.
func TestFirstEntireOnPath_SkipsNonExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bit")
	}
	plain := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(plain, "entire"), []byte("x"), 0o644))
	exe := writeFakeEntire(t, "exit 0")
	t.Setenv("PATH", plain+string(os.PathListSeparator)+exe)
	require.Equal(t, filepath.Join(exe, "entire"), firstEntireOnPath())
}
