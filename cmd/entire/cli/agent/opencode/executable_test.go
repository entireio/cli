package opencode

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// useOffPathInstalls sets OpenCode's off-PATH install locations for one test;
// under go test there are none otherwise.
func useOffPathInstalls(t *testing.T, paths ...string) {
	t.Helper()
	agent.UseOffPathCLIInstallsForTesting(t, openCodeBinary, paths...)
}

// writeOpenCodeStub writes a shell-script OpenCode at dir/name and returns
// its path.
func writeOpenCodeStub(t *testing.T, dir, name, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub opencode is a shell script")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// Without an opencode on PATH, OpenCode commands run the first off-PATH
// install; without any install, the bare name, which fails as not found.
func TestOpenCodeExecutable_OffPath(t *testing.T) {
	// No t.Parallel: t.Setenv.
	t.Setenv("PATH", t.TempDir())
	if exe := openCodeExecutable(); exe != openCodeBinary {
		t.Fatalf("openCodeExecutable() with nothing installed = %q, want %q", exe, openCodeBinary)
	}
	installed := writeOpenCodeStub(t, t.TempDir(), "opencode", "exit 0\n")
	useOffPathInstalls(t, installed)
	if exe := openCodeExecutable(); exe != installed {
		t.Fatalf("openCodeExecutable() = %q, want %q", exe, installed)
	}
}

// A hook whose PATH lacks OpenCode (an OpenCode not started from the user's
// shell) still exports the session, with the off-PATH install.
func TestRunOpenCodeExportToFile_InstalledOffPath(t *testing.T) {
	// No t.Parallel: t.Setenv.
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	useOffPathInstalls(t, writeOpenCodeStub(t, dir, "opencode",
		`case "$1" in --version) echo 'opencode v2.4.3';; *) printf '{"info":{"id":"%s"},"messages":[]}' "$4";; esac`+"\n"))
	if err := runOpenCodeExportToFile(t.Context(), mustOpenRoot(t, dir), "ses_off_path", "staged"); err != nil {
		t.Fatalf("export with OpenCode installed off PATH: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"info":{"id":"ses_off_path"},"messages":[]}` {
		t.Fatalf("export = %q", got)
	}
}

// Summary generation, its version probe included, runs the same OpenCode
// IsSummaryCLIAvailable found, also when that one is off PATH.
func TestOpenCodeGenerateText_InstalledOffPath(t *testing.T) {
	// No t.Parallel: t.Setenv.
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	useOffPathInstalls(t, writeOpenCodeStub(t, dir, "opencode",
		`if [ "$1" = --version ]; then echo 'opencode v2.4.3'; else echo '{"type":"text","part":{"text":"from the off-PATH opencode"}}'; fi`+"\n"))
	if !agent.IsSummaryCLIAvailable(agent.AgentNameOpenCode) {
		t.Fatal("IsSummaryCLIAvailable(opencode) = false with OpenCode installed off PATH")
	}
	got, err := (&OpenCodeAgent{}).GenerateText(t.Context(), "prompt", "")
	if err != nil || got != "from the off-PATH opencode" {
		t.Fatalf("GenerateText = %q, %v", got, err)
	}
}

// An OpenCode 1 left on PATH cannot read a session database an OpenCode 2
// elsewhere has migrated; the export falls back to the machine's other
// installs, newest first.
func TestRunOpenCodeExportToFile_FallsBackToNewestOtherInstall(t *testing.T) {
	// No t.Parallel: t.Setenv.
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	stubOpenCode(t, `case "$1" in --version) echo 1.19.6;; *) echo "Error: Unexpected error, check log file at /tmp/x.log for more details" >&2; echo "no such column: project_id" >&2; exit 1;; esac`+"\n")
	older := writeOpenCodeStub(t, dir, "older",
		`case "$1" in --version) echo 'opencode v2.0.0';; *) echo "older $*" >> `+calls+`; exit 1;; esac`+"\n")
	newest := writeOpenCodeStub(t, dir, "newest",
		`case "$1" in --version) echo 'opencode v2.4.3';; *) echo "newest $*" >> `+calls+`; printf '{"info":{"id":"%s"},"messages":[]}' "$4";; esac`+"\n")
	useOffPathInstalls(t, older, newest)

	if err := runOpenCodeExportToFile(t.Context(), mustOpenRoot(t, dir), "ses_x", "staged"); err != nil {
		t.Fatalf("export did not fall back to the OpenCode 2 install: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"info":{"id":"ses_x"},"messages":[]}` {
		t.Fatalf("export = %q, want only the newest install's output", got)
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(log)) != "newest session export --standalone ses_x" {
		t.Fatalf("fallback calls = %q, want only the newest install, with OpenCode 2's command", log)
	}
}

// A missing session is not a reason to run another OpenCode: every install
// reads the same database, and running an OpenCode 2 would migrate a
// database an OpenCode 1 user still relies on.
func TestRunOpenCodeExportToFile_SessionNotFoundStaysOnFirstInstall(t *testing.T) {
	// No t.Parallel: t.Setenv.
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	stubOpenCode(t, `case "$1" in --version) echo 1.19.6;; *) echo "Error: Session not found: $2" >&2; exit 1;; esac`+"\n")
	other := writeOpenCodeStub(t, dir, "other", `echo "$*" >> `+calls+"\n")
	useOffPathInstalls(t, other)

	err := runOpenCodeExportToFile(t.Context(), mustOpenRoot(t, dir), "ses_gone", "staged")
	if err == nil || !strings.Contains(err.Error(), `OpenCode session "ses_gone" was not found`) {
		t.Fatalf("err = %v, want session not found", err)
	}
	if _, statErr := os.Stat(calls); statErr == nil {
		log, _ := os.ReadFile(calls) //nolint:errcheck // only for the failure message
		t.Fatalf("another install ran for a missing session: %q", log)
	}
}

// Only a schema error shows the database is already newer than the first
// install. After any other failure, such as a locked database, running an
// OpenCode 2 would migrate a database the first install, an OpenCode 1,
// still reads.
func TestRunOpenCodeExportToFile_TransientFailureStaysOnFirstInstall(t *testing.T) {
	// No t.Parallel: t.Setenv.
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	stubOpenCode(t, `case "$1" in --version) echo 1.19.6;; *) echo "Error: database is locked" >&2; exit 1;; esac`+"\n")
	other := writeOpenCodeStub(t, dir, "other",
		`case "$1" in --version) echo 'opencode v2.4.3';; *) echo "$*" >> `+calls+`; printf '{"info":{"id":"%s"},"messages":[]}' "$4";; esac`+"\n")
	useOffPathInstalls(t, other)

	err := runOpenCodeExportToFile(t.Context(), mustOpenRoot(t, dir), "ses_x", "staged")
	if err == nil || !strings.Contains(err.Error(), "database is locked") {
		t.Fatalf("err = %v, want the first install's error", err)
	}
	if _, statErr := os.Stat(calls); statErr == nil {
		log, _ := os.ReadFile(calls) //nolint:errcheck // only for the failure message
		t.Fatalf("another install ran after a transient failure: %q", log)
	}
}

// When every install fails, the error is the first install's: that is the
// OpenCode the user runs, and its error is the one they can act on.
func TestRunOpenCodeExportToFile_AllInstallsFailReportsFirst(t *testing.T) {
	// No t.Parallel: t.Setenv.
	dir := t.TempDir()
	stubOpenCode(t, `case "$1" in --version) echo 1.19.6;; *) echo "Error: first install failed: no such column: project_id" >&2; exit 1;; esac`+"\n")
	other := writeOpenCodeStub(t, dir, "other",
		`case "$1" in --version) echo 'opencode v2.4.3';; *) echo "Error: other install failed" >&2; exit 1;; esac`+"\n")
	useOffPathInstalls(t, other)

	err := runOpenCodeExportToFile(t.Context(), mustOpenRoot(t, dir), "ses_x", "staged")
	if err == nil || !strings.Contains(err.Error(), "first install failed") {
		t.Fatalf("err = %v, want the first install's error", err)
	}
}
