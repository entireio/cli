package pi

import (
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
// hooks start as `sh` (see testutil.RunShPathLookupCases). The platform is
// faked and the starts are recorded, so this runs on every host; the Windows
// CI job also runs it with Windows path rules.
func TestExtension_WindowsStartsShFromPath(t *testing.T) {
	t.Parallel()
	testutil.RunShPathLookupCases(t, "", 2, renderExtension(), "index.ts",
		func(t *testing.T, dir string, cfg testutil.SpawnLookupConfig) []testutil.SpawnCall {
			t.Helper()
			return testutil.RunNodeRecordingSpawns(t, dir, pathLookupDriver, cfg,
				[]string{piNestedEnvVar + "="}, filepath.Join(dir, "index.ts"))
		})
}
