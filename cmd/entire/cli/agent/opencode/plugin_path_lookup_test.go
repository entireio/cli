package opencode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// pathLookupDriver loads the plugin and fires hooks through every way it
// starts one. Under OPENCODE=1 the default export is the OpenCode 1 plugin:
// session.created starts session-start with spawn, an idle status starts
// turn-end with spawnSync. Otherwise it is the OpenCode 2 plugin: a prompt
// starts session-start and turn-start with runHook, and cleanup starts
// turn-end and session-end with runDetached.
const pathLookupDriver = `
import { pathToFileURL } from "node:url"
const { default: plugin } = await import(pathToFileURL(process.argv[2]).href)
if (typeof plugin === "function") {
  const h = await plugin({ directory: process.cwd() })
  await h.event({ event: { type: "session.created", properties: { info: { id: "s1" } } } })
  await h.event({ event: { type: "session.status", properties: { status: { type: "idle" }, sessionID: "s1" } } })
} else {
  const hooks = {}
  const cleanup = await plugin.setup({
    location: { directory: process.cwd() },
    session: { hook: async (name, fn) => { hooks[name] = fn }, get: async ({ sessionID }) => ({ id: sessionID }) },
    tool: { hook: async () => {} },
    event: { subscribe: () => ({ [Symbol.asyncIterator]() { return { next: () => new Promise(() => {}) } } }) },
  })
  await hooks.prompt({ sessionID: "s1", prompt: { text: "hi" } })
  await cleanup()
}
`

// TestPlugin_WindowsStartsShFromPath pins which program the plugin's hooks
// start as `sh`, under both plugin APIs. On Windows it is the first sh on PATH
// by full path, never one in the working directory or a relative PATH entry,
// looked up once per process, with NoDefaultCurrentDirectoryInExePath=1 in its
// environment; with no sh on PATH no hook starts anything. Other platforms
// keep the bare name. The platform is faked and the starts are recorded, so
// this runs on every host; the Windows CI job also runs it with Windows path
// rules.
func TestPlugin_WindowsStartsShFromPath(t *testing.T) {
	t.Parallel()

	for _, api := range []struct {
		name   string
		env    string
		starts int
	}{
		{"opencode1", "OPENCODE=1", 2},
		{"opencode2", "OPENCODE=", 4},
	} {
		newWorkdir := func(t *testing.T) (dir, empty, both, exeOnly, comOnly string) {
			t.Helper()
			dir = t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "entire.ts"), []byte(renderPlugin()), 0o600); err != nil {
				t.Fatal(err)
			}
			// sh.com and sh.exe in the working directory and in a relative
			// entry: what a repository could carry.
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
				[]string{api.env}, filepath.Join(dir, "entire.ts"))
		}

		t.Run(api.name+"/windows skips empty and relative entries", func(t *testing.T) {
			t.Parallel()
			dir, empty, both, exeOnly, _ := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{"", ".", "rel", empty, both, exeOnly}})
			// The driver runs Node, which tries .com before .exe within a
			// directory.
			testutil.AssertSpawns(t, calls, api.starts, filepath.Join(both, "sh.com"), "1")
		})

		t.Run(api.name+"/windows looks sh up once per process", func(t *testing.T) {
			t.Parallel()
			dir, _, both, exeOnly, _ := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{exeOnly}, PathAfterFirst: []string{both}})
			testutil.AssertSpawns(t, calls, api.starts, filepath.Join(exeOnly, "sh.exe"), "1")
		})

		t.Run(api.name+"/windows without sh on PATH starts nothing", func(t *testing.T) {
			t.Parallel()
			dir, empty, _, _, _ := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{"", ".", "rel", empty}})
			testutil.AssertSpawns(t, calls, 0, "", "")
		})

		t.Run(api.name+"/windows under node tries .com in each directory", func(t *testing.T) {
			t.Parallel()
			dir, _, _, exeOnly, comOnly := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Path: []string{comOnly, exeOnly}})
			testutil.AssertSpawns(t, calls, api.starts, filepath.Join(comOnly, "sh.com"), "1")
		})

		t.Run(api.name+"/windows under bun tries .exe before .com", func(t *testing.T) {
			t.Parallel()
			dir, _, both, _, _ := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Bun: true, Path: []string{both}})
			testutil.AssertSpawns(t, calls, api.starts, filepath.Join(both, "sh.exe"), "1")
		})

		t.Run(api.name+"/windows under bun tries .com only after all of PATH", func(t *testing.T) {
			t.Parallel()
			dir, _, _, exeOnly, comOnly := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Bun: true, Path: []string{comOnly, exeOnly}})
			testutil.AssertSpawns(t, calls, api.starts, filepath.Join(exeOnly, "sh.exe"), "1")
		})

		t.Run(api.name+"/windows under bun falls back to .com", func(t *testing.T) {
			t.Parallel()
			dir, _, _, _, comOnly := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "win32", Bun: true, Path: []string{"", ".", "rel", comOnly}})
			testutil.AssertSpawns(t, calls, api.starts, filepath.Join(comOnly, "sh.com"), "1")
		})

		t.Run(api.name+"/other platforms start sh by name", func(t *testing.T) {
			t.Parallel()
			dir, _, both, _, _ := newWorkdir(t)
			calls := run(t, dir, testutil.SpawnLookupConfig{Platform: "linux", Path: []string{both}})
			testutil.AssertSpawns(t, calls, api.starts, "sh", "")
		})
	}
}
