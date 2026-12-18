package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// writeCLIStub writes a shell-script binary at dir/name and returns its path.
func writeCLIStub(t *testing.T, dir, name string, perm os.FileMode) string {
	t.Helper()
	if runtime.GOOS == windowsOS {
		t.Skip("stub is a shell script")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCLIInstalls(t *testing.T) {
	// No t.Parallel: t.Setenv.
	pathDir, dir := t.TempDir(), t.TempDir()
	onPath := writeCLIStub(t, pathDir, openCodeBinary, 0o700)
	t.Setenv("PATH", pathDir)
	app := writeCLIStub(t, dir, "opencode-cli", 0o700)
	notExecutable := writeCLIStub(t, dir, "not-executable", 0o600)
	linkToPath := filepath.Join(dir, "linked")
	if err := os.Symlink(onPath, linkToPath); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	writeCLIStub(t, filepath.Join(repo, "relative"), openCodeBinary, 0o700)
	t.Chdir(repo)
	UseOffPathCLIInstallsForTesting(t, openCodeBinary,
		linkToPath,                    // the PATH binary again
		filepath.Join(dir, "missing"), // not installed
		"relative/opencode",           // a repository file: never resolved against CWD
		dir,                           // a directory
		notExecutable,
		app,
	)

	if got, want := CLIInstalls(openCodeBinary), []string{onPath, app}; !slices.Equal(got, want) {
		t.Fatalf("CLIInstalls = %q, want %q", got, want)
	}
	if got, ok := CLIPath(openCodeBinary); !ok || got != onPath {
		t.Fatalf("CLIPath = %q, %v; want the PATH binary %q", got, ok, onPath)
	}
	if got := CLIInstalls("claude"); len(got) != 0 {
		t.Fatalf("CLIInstalls(claude) = %q, want none: its locations were not set", got)
	}
}

// Under go test, no off-PATH location is searched unless the test sets it,
// so no test in any package runs the developer's own install.
func TestCLIInstalls_NoRealInstallsUnderTest(t *testing.T) {
	// No t.Parallel: t.Setenv.
	home := t.TempDir()
	writeCLIStub(t, filepath.Join(home, ".opencode", "bin"), openCodeBinary, 0o700)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("PATH", t.TempDir())
	if got := CLIInstalls(openCodeBinary); len(got) != 0 {
		t.Fatalf("CLIInstalls = %q under go test without a test setting", got)
	}
}

// The locations searched outside tests: OpenCode's install script and, on
// macOS, the desktop app's bundled CLI.
func TestOffPathCLIInstalls_OpenCode(t *testing.T) {
	t.Parallel()
	home := filepath.Join(string(filepath.Separator), "home", "u")
	want := []string{filepath.Join(home, ".opencode", "bin", "opencode")}
	if runtime.GOOS == "darwin" {
		want = append(want,
			"/Applications/OpenCode.app/Contents/Resources/opencode-cli",
			filepath.Join(home, "Applications/OpenCode.app/Contents/Resources/opencode-cli"))
	}
	if got := offPathCLIInstalls[openCodeBinary](home); !slices.Equal(got, want) {
		t.Fatalf("OpenCode locations = %q, want %q", got, want)
	}
	for _, path := range offPathCLIInstalls[openCodeBinary]("") {
		if !filepath.IsAbs(path) {
			t.Fatalf("location %q without a home is not absolute", path)
		}
	}
}

func TestSummaryCLIPath(t *testing.T) {
	// No t.Parallel: t.Setenv.
	t.Setenv("PATH", t.TempDir())
	if _, ok := SummaryCLIPath(AgentNameOpenCode); ok || IsSummaryCLIAvailable(AgentNameOpenCode) {
		t.Fatal("OpenCode reported installed with nothing installed")
	}
	installed := writeCLIStub(t, t.TempDir(), openCodeBinary, 0o700)
	UseOffPathCLIInstallsForTesting(t, openCodeBinary, installed)
	if got, ok := SummaryCLIPath(AgentNameOpenCode); !ok || got != installed {
		t.Fatalf("SummaryCLIPath(opencode) = %q, %v; want the off-PATH install %q", got, ok, installed)
	}
	if !IsSummaryCLIAvailable(AgentNameOpenCode) {
		t.Fatal("IsSummaryCLIAvailable disagrees with SummaryCLIPath")
	}
	if _, ok := SummaryCLIPath(AgentNameFactoryAIDroid); ok {
		t.Fatal("SummaryCLIPath found a CLI for an agent that is not summary-capable")
	}
}

// OpenCode's off-PATH locations name the binary without an extension; on
// Windows, LookPath finds it with a PATHEXT one.
func TestCLIInstalls_WindowsAddsPathExt(t *testing.T) {
	// No t.Parallel: t.Setenv.
	if runtime.GOOS != windowsOS {
		t.Skip("PATHEXT applies only on Windows")
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PATHEXT", ".COM;.EXE;.BAT;.CMD")
	dir := t.TempDir()
	installed := filepath.Join(dir, openCodeBinary+".exe")
	if err := os.WriteFile(installed, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	UseOffPathCLIInstallsForTesting(t, openCodeBinary, filepath.Join(dir, openCodeBinary))
	if got, want := CLIInstalls(openCodeBinary), []string{installed}; !slices.Equal(got, want) {
		t.Fatalf("CLIInstalls = %q, want %q", got, want)
	}
}
