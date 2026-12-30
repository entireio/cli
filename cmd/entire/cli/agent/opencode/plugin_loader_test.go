package opencode

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// OpenCode 2 may be launched from an OpenCode 1 terminal, or from a shell
// tool that sets OPENCODE=1. A dependency on disk isn't a host module.
func TestPlugin_InheritedOpenCodeEnvironment(t *testing.T) {
	t.Parallel()
	const driver = `
import assert from "node:assert/strict"
import { pathToFileURL } from "node:url"
import mod, { syncBuiltinESMExports } from "node:module"
const url = pathToFileURL(process.argv[2])
const checkV2 = (entry) => {
  assert.equal(typeof entry, "object")
  assert.equal(entry.id, "entire")
  assert.equal(typeof entry.setup, "function")
  assert.equal(typeof entry.server, "function")
}
process.execArgv.push("--user-agent=opencode/1.18.30")
const legacy = await import(url)
assert.deepEqual(Object.keys(legacy), ["default"])
assert.equal(typeof legacy.default, "function")
checkV2((await import(url + "?__opencode_reload=3")).default)
process.execArgv.pop()
process.execArgv.push("--user-agent=opencode/latest/2.0.0/cli")
checkV2((await import(url + "?compiled")).default)
process.execArgv.pop()
const original = mod.createRequire
let target = "/project/node_modules/@opencode/plugin/index.js"
mod.createRequire = (path) => {
  const require = original(path)
  const resolve = require.resolve
  require.resolve = name => name === "@opencode/plugin" ? target : resolve(name)
  return require
}
syncBuiltinESMExports()
assert.equal(typeof (await import(url + "?local")).default, "function")
target = "@opencode/plugin"
checkV2((await import(url + "?builtin")).default)
`
	dir := t.TempDir()
	plugin := filepath.Join(dir, "entire.ts")
	entry := filepath.Join(dir, "driver.mjs")
	require.NoError(t, os.WriteFile(plugin, []byte(renderPlugin()), 0o600))
	require.NoError(t, os.WriteFile(entry, []byte(driver), 0o600))
	cmd := exec.CommandContext(t.Context(), testutil.NodeExecutable(t), "--experimental-strip-types", entry, plugin)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "OPENCODE=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
