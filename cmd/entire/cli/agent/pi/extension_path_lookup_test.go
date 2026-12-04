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

	newWorkdir := func(t *testing.T) (dir, empty, both, exeOnly, comOnly string) {
		t.Helper()
		dir = t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "index.ts"), []byte(renderExtension()), 0o600); err != nil {
			t.Fatal(err)
		}
		// sh.com and sh.exe in the working directory and in a relative entry:
		// what a repository could carry.
		testutil.WriteEmptyFiles(t, dir, "sh.com", "sh.exe")
		testutil.WriteEmptyFiles(t, filepath.Join(dir, "rel"), "sh.exe")
		empty, both, exeOnly, comOnly = t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		testutil.WriteEmptyFiles(t, both, "sh.exe", "sh.com")
		testutil.WriteEmptyFiles(t, exeOnly, "sh.exe")
		testutil.WriteEmptyFiles(t, comOnly, "sh.com")
		return dir, empty, both, exeOnly, comOnly
	}
	run := func(t *testing.T, dir string, cfg testutil.SpawnLookupConfig) []testutil.SpawnCall {
		t.Helper()
		return testutil.RunNodeRecordingSpawns(t, dir, pathLookupDriver, cfg,
			[]string{piNestedEnvVar + "="}, filepath.Join(dir, "index.ts"))
	}

	t.Run("windows skips empty and relative entries", func(t *testing.T) {
		t.Parallel()
		dir, empty, both, exeOnly, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{"", ".", "rel", empty, both, exeOnly}})
		// Node tries .com before .exe within a directory.
		testutil.AssertSpawns(t, calls, 2, filepath.Join(both, "sh.com"), "1")
	})

	t.Run("windows looks sh up once per process", func(t *testing.T) {
		t.Parallel()
		dir, _, both, exeOnly, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{exeOnly}, PathAfterFirst: []string{both}})
		testutil.AssertSpawns(t, calls, 2, filepath.Join(exeOnly, "sh.exe"), "1")
	})

	t.Run("windows without sh on PATH starts nothing", func(t *testing.T) {
		t.Parallel()
		dir, empty, _, _, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{"", ".", "rel", empty}})
		testutil.AssertSpawns(t, calls, 0, "", "")
	})

	t.Run("windows under node tries .com in each directory", func(t *testing.T) {
		t.Parallel()
		dir, _, _, exeOnly, comOnly := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{comOnly, exeOnly}})
		testutil.AssertSpawns(t, calls, 2, filepath.Join(comOnly, "sh.com"), "1")
	})

	t.Run("windows under bun tries .exe before .com", func(t *testing.T) {
		t.Parallel()
		dir, _, both, _, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Bun: true, Path: []string{both}})
		testutil.AssertSpawns(t, calls, 2, filepath.Join(both, "sh.exe"), "1")
	})

	t.Run("windows under bun tries .com only after all of PATH", func(t *testing.T) {
		t.Parallel()
		dir, _, _, exeOnly, comOnly := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Bun: true, Path: []string{comOnly, exeOnly}})
		testutil.AssertSpawns(t, calls, 2, filepath.Join(exeOnly, "sh.exe"), "1")
	})

	t.Run("windows under bun falls back to .com", func(t *testing.T) {
		t.Parallel()
		dir, _, _, _, comOnly := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Bun: true, Path: []string{"", ".", "rel", comOnly}})
		testutil.AssertSpawns(t, calls, 2, filepath.Join(comOnly, "sh.com"), "1")
	})

	t.Run("other platforms start sh by name", func(t *testing.T) {
		t.Parallel()
		dir, _, both, _, _ := newWorkdir(t)
		calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "linux", Path: []string{both}})
		testutil.AssertSpawns(t, calls, 2, "sh", "")
	})
}
