package opencode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// pathLookupDriver loads the plugin and fires hooks through every way it
// starts one. Under OPENCODE=1 the default export is the OpenCode 1 plugin:
// session.created starts session-start with spawnSync, and session.compacted
// starts compaction with spawn. Otherwise it is the OpenCode 2 plugin: a model call
// starts session-start and turn-start with runHook, and cleanup starts
// turn-end and session-end with runDetached.
const pathLookupDriver = `
import { pathToFileURL } from "node:url"
const { default: plugin } = await import(pathToFileURL(process.argv[2]).href)
if (typeof plugin === "function") {
  const h = await plugin({ directory: process.cwd() })
  await h.event({ event: { type: "session.created", properties: { info: { id: "s1" } } } })
  await h.event({ event: { type: "message.updated", properties: { info: { id: "m", sessionID: "s1", role: "user" } } } })
  await h.event({ event: { type: "session.status", properties: { status: { type: "busy" }, sessionID: "s1" } } })
  await h["shell.env"]({ sessionID: "s1" }, { env: {} })
  await h.event({ event: { type: "session.compacted", properties: { sessionID: "s1" } } })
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
  await hooks.context({ sessionID: "s1", system: [] })
  await cleanup()
}
`

// TestPlugin_WindowsStartsShFromPath pins which program the plugin's hooks
// start as `sh`, under both plugin APIs (see testutil.RunShPathLookupCases).
// The platform is faked and the starts are recorded, so this runs on every
// host; the Windows CI job also runs it with Windows path rules.
func TestPlugin_WindowsStartsShFromPath(t *testing.T) {
	t.Parallel()
	for _, api := range []struct{ name, env string }{{"opencode1", "OPENCODE=1"}, {"opencode2", "OPENCODE="}} {
		testutil.RunShPathLookupCases(t, api.name+"/", 4, renderPlugin(), "entire.ts",
			func(t *testing.T, dir string, cfg testutil.SpawnLookupConfig) []testutil.SpawnCall {
				t.Helper()
				return testutil.RunNodeRecordingSpawns(t, dir, pathLookupDriver, cfg,
					[]string{api.env}, filepath.Join(dir, "entire.ts"))
			})
	}
}

// The default Git for Windows PATH entry contains git.exe but no shell.
// Check both APIs, including the case where an explicit sh takes precedence.
func TestPlugin_WindowsGitCmdShell(t *testing.T) {
	t.Parallel()
	for _, api := range []struct{ name, env string }{{"opencode1", "OPENCODE=1"}, {"opencode2", "OPENCODE="}} {
		t.Run(api.name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			plugin := filepath.Join(work, "entire.ts")
			if err := os.WriteFile(plugin, []byte(renderPlugin()), 0o600); err != nil {
				t.Fatal(err)
			}
			testutil.WriteEmptyFiles(t, work, "sh.exe", "git.exe")
			testutil.WriteEmptyFiles(t, filepath.Join(work, "cmd"), "git.exe")
			testutil.WriteEmptyFiles(t, filepath.Join(work, "bin"), "sh.exe")
			git := filepath.Join(t.TempDir(), "Git For Windows")
			cmd := filepath.Join(git, "cmd")
			bin := filepath.Join(git, "bin")
			usrBin := filepath.Join(git, "usr", "bin")
			testutil.WriteEmptyFiles(t, cmd, "git.exe")
			testutil.WriteEmptyFiles(t, usrBin, "sh.exe")
			check := func(want string, dirs ...string) {
				t.Helper()
				cfg := testutil.SpawnLookupConfig{Platform: "win32", Path: dirs}
				got := testutil.RunNodeRecordingSpawns(t, work, pathLookupDriver, cfg, []string{api.env}, plugin)
				if want == "" {
					testutil.AssertSpawns(t, got, 0, "", "")
					return
				}
				testutil.AssertSpawns(t, got, 4, filepath.Join(want, "sh.exe"), "1")
			}
			check("", "", ".", "cmd")
			shims := filepath.Join(git, "shims")
			testutil.WriteEmptyFiles(t, shims, "git.exe")
			check("", shims)
			check(usrBin, "cmd", cmd)
			testutil.WriteEmptyFiles(t, bin, "sh.exe")
			check(bin, cmd)
			explicit := t.TempDir()
			testutil.WriteEmptyFiles(t, explicit, "sh.exe")
			check(explicit, cmd, explicit)
		})
	}
}

// Node and Bun give us native Windows process IDs. Git Bash's kill builtin
// accepts MSYS IDs instead. Check the actual detached session-end invocation,
// including the shell's stdin (the hook payload) and the path to PowerShell.
func TestPluginV2_WindowsWaitsForNativePID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	plugin := filepath.Join(dir, "entire.ts")
	if err := os.WriteFile(plugin, []byte(renderPlugin()), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	testutil.WriteEmptyFiles(t, bin, "sh.exe")
	const record = `
import assert from "node:assert/strict"
import childProcess from "node:child_process"
import { syncBuiltinESMExports as update } from "node:module"
import path from "node:path"
process.env.SystemRoot = path.join(process.cwd(), "test Windows")
const detached = []
const spawn = childProcess.spawn
childProcess.spawn = (file, args, options) => {
  const child = spawn(file, args, options)
  if (options.detached) {
    child.pid = 1234 + detached.length
    detached.push(args)
  }
  return child
}
update()
`
	const check = `
// The starts also have their own process groups, but both have finished
// when cleanup begins. Only turn-end (PID 1236) is still running.
assert.deepEqual(detached.map(args => args[1].split(" ").at(-1)), ["session-start", "turn-start", "turn-end", "session-end"])
const [, script, , exe, command] = detached[3]
assert.doesNotMatch(script, /kill -0/)
assert.match(script, /"\$1".*-NoProfile.*-Command "\$2" <\/dev\/null.*session-end/)
assert.equal(path.normalize(exe), path.join(process.env.SystemRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe"))
assert.match(command, /^Wait-Process -Id 1236 -Timeout 120\b/)
`
	testutil.RunNodeRecordingSpawns(t, dir, record+pathLookupDriver+check,
		testutil.SpawnLookupConfig{Platform: "win32", Path: []string{bin}}, []string{"OPENCODE="}, plugin)
}
