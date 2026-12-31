package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// DecoyMarkerPrefix names the file a decoy program from BuildDecoyExe writes
// next to itself when it runs.
const DecoyMarkerPrefix = "decoy-ran-"

// BuildDecoyExe compiles a program that records that it ran by writing
// DecoyMarkerPrefix+<its own file name> into its own directory, for tests
// that plant copies of it under names a repository could carry (sh.exe,
// entire.exe) and check none of them runs. It needs the go toolchain on PATH,
// so call it before a test narrows PATH.
func BuildDecoyExe(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("find go toolchain: %v", err)
	}
	src := t.TempDir()
	const program = `package main

import (
	"os"
	"path/filepath"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	_ = os.WriteFile(filepath.Join(filepath.Dir(exe), "` + DecoyMarkerPrefix + `"+filepath.Base(exe)), []byte("ran\n"), 0o600)
}
`
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(program), 0o600); err != nil {
		t.Fatalf("write decoy source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module decoy\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatalf("write decoy go.mod: %v", err)
	}
	out := filepath.Join(t.TempDir(), "decoy.exe")
	build := exec.CommandContext(t.Context(), goBin, "build", "-o", out, ".")
	build.Dir = src
	build.Env = append(os.Environ(), "GOFLAGS=", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build decoy: %v\n%s", err, output)
	}
	return out
}

// PlantDecoys copies decoyExe into dir under each of names.
func PlantDecoys(t *testing.T, dir, decoyExe string, names ...string) {
	t.Helper()
	data, err := os.ReadFile(decoyExe) //nolint:gosec // built by BuildDecoyExe in this test's own TempDir
	if err != nil {
		t.Fatalf("read decoy exe: %v", err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o700); err != nil { //nolint:gosec // a decoy must be executable
			t.Fatalf("write decoy %s: %v", name, err)
		}
	}
}

// AssertNoDecoyRan fails the test if a decoy planted in dir has run.
func AssertNoDecoyRan(t *testing.T, dir string) {
	t.Helper()
	ran, err := filepath.Glob(filepath.Join(dir, DecoyMarkerPrefix+"*"))
	if err != nil {
		t.Fatalf("glob decoy markers: %v", err)
	}
	if len(ran) > 0 {
		t.Fatalf("a program from the working directory ran: %q", ran)
	}
}
