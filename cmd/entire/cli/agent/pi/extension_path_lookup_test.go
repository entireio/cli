package pi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// pathLookupDriver loads the extension and fires two lifecycle hooks.
const pathLookupDriver = `
import { pathToFileURL } from "node:url"
const { default: register } = await import(pathToFileURL(process.argv[2]).href)
const handlers = {}
register({ on(event, fn) { (handlers[event] ??= []).push(fn) } })
const ctx = { cwd: process.cwd(), sessionManager: { getSessionFile: () => "session.jsonl" } }
for (const name of ["session_start", "agent_end"]) {
  for (const h of handlers[name] ?? []) await h({ prompt: "x" }, ctx)
}
`

// TestExtension_WindowsStartsShFromPath pins which program the extension's
// hooks start as `sh`. On Windows it is the first sh on PATH by full path,
// never one in the working directory or a relative PATH entry, looked up once
// per process, with NoDefaultCurrentDirectoryInExePath=1 in its environment;
// with no sh on PATH no hook starts anything. Other platforms keep the bare
// name. The platform is faked and the starts are recorded, so this runs on
// every host; the Windows CI job also runs it with Windows path rules.
func TestExtension_WindowsStartsShFromPath(t *testing.T) {
	t.Parallel()

	newWorkdir := func(t *testing.T) (dir, empty, both, exeOnly string) {
		t.Helper()
		dir = t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "index.ts"), []byte(renderExtension()), 0o600); err != nil {
			t.Fatal(err)
		}
		// sh.com and sh.exe in the working directory and in a relative entry:
		// what a repository could carry.
		writeFiles(t, dir, "sh.com", "sh.exe")
		writeFiles(t, filepath.Join(dir, "rel"), "sh.exe")
		empty, both, exeOnly = t.TempDir(), t.TempDir(), t.TempDir()
		writeFiles(t, both, "sh.exe", "sh.com")
		writeFiles(t, exeOnly, "sh.exe")
		return dir, empty, both, exeOnly
	}
	run := func(t *testing.T, dir string, cfg testutil.SpawnLookupConfig) []testutil.SpawnCall {
		t.Helper()
		return testutil.RunNodeRecordingSpawns(t, dir, pathLookupDriver, cfg,
			[]string{piNestedEnvVar + "="}, filepath.Join(dir, "index.ts"))
	}

	t.Run("windows skips empty and relative entries", func(t *testing.T) {
		t.Parallel()
		dir, empty, both, exeOnly := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{"", ".", "rel", empty, both, exeOnly}})
		// Node tries .com before .exe within a directory.
		assertStarts(t, calls, 2, filepath.Join(both, "sh.com"), "1")
	})

	t.Run("windows looks sh up once per process", func(t *testing.T) {
		t.Parallel()
		dir, _, both, exeOnly := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{exeOnly}, PathAfterFirst: []string{both}})
		assertStarts(t, calls, 2, filepath.Join(exeOnly, "sh.exe"), "1")
	})

	t.Run("windows without sh on PATH starts nothing", func(t *testing.T) {
		t.Parallel()
		dir, empty, _, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{"", ".", "rel", empty}})
		assertStarts(t, calls, 0, "", "")
	})

	t.Run("other platforms start sh by name", func(t *testing.T) {
		t.Parallel()
		dir, _, both, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "linux", Path: []string{both}})
		assertStarts(t, calls, 2, "sh", "")
	})
}

func writeFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func assertStarts(t *testing.T, calls []testutil.SpawnCall, n int, file, pathOnly string) {
	t.Helper()
	if len(calls) != n {
		t.Fatalf("recorded %d starts %+v, want %d", len(calls), calls, n)
	}
	for _, c := range calls {
		if c.File != file || c.PathOnly != pathOnly {
			t.Errorf("started %q with NoDefaultCurrentDirectoryInExePath=%q, want %q with %q", c.File, c.PathOnly, file, pathOnly)
		}
	}
}
