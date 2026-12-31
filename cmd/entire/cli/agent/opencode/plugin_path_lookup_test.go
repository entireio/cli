package opencode

import (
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
// start as `sh`, under both plugin APIs (see testutil.RunShPathLookupCases).
// The platform is faked and the starts are recorded, so this runs on every
// host; the Windows CI job also runs it with Windows path rules.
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
		testutil.RunShPathLookupCases(t, api.name+"/", api.starts, renderPlugin(), "entire.ts",
			func(t *testing.T, dir string, cfg testutil.SpawnLookupConfig) []testutil.SpawnCall {
				t.Helper()
				return testutil.RunNodeRecordingSpawns(t, dir, pathLookupDriver, cfg,
					[]string{api.env}, filepath.Join(dir, "entire.ts"))
			})
	}
}
