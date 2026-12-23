package testutil

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// SpawnCall is one program start recorded by SpawnRecorderPreamble.
type SpawnCall struct {
	// File is the program as the code under test named it.
	File string `json:"file"`
	// PathOnly is NoDefaultCurrentDirectoryInExePath in the environment the
	// program was given ("" when unset).
	PathOnly string `json:"pathOnly"`
}

// SpawnLookupConfig is the platform and PATH a recorded driver runs with.
type SpawnLookupConfig struct {
	// Platform replaces process.platform before the module under test loads.
	Platform string `json:"platform"`
	// Bun sets process.versions.bun, so code that picks Bun's behaviour by
	// that property takes it although Node runs the driver.
	Bun bool `json:"bun,omitempty"`
	// Path replaces PATH, joined with the host's list separator.
	Path []string `json:"path"`
	// PathAfterFirst, when non-nil, replaces PATH again after the first
	// recorded start, to check a lookup is not repeated.
	PathAfterFirst []string `json:"pathAfterFirst,omitempty"`
}

// spawnRecorderPreamble runs before a driver body. It replaces execFile, spawn
// and spawnSync in node:child_process with recorders that start nothing and
// report success with empty output, applies the SpawnLookupConfig from
// ENTIRE_TEST_SPAWN_CFG, and prints the recorded starts after "SPAWNS:" when
// Node exits. syncBuiltinESMExports carries the replacements into ESM named
// imports, so the body must load the module under test with a dynamic
// import().
const spawnRecorderPreamble = `
import { createRequire, syncBuiltinESMExports } from "node:module"
import { EventEmitter } from "node:events"
import * as nodePath from "node:path"

const spawnCfg = JSON.parse(process.env.ENTIRE_TEST_SPAWN_CFG)
const spawnCalls = []
function recordSpawn(file, opts) {
  const env = opts?.env ?? process.env
  spawnCalls.push({ file, pathOnly: env.NoDefaultCurrentDirectoryInExePath ?? "" })
  if (spawnCalls.length === 1 && spawnCfg.pathAfterFirst) {
    process.env.PATH = spawnCfg.pathAfterFirst.join(nodePath.delimiter)
  }
}
function fakeChild() {
  const child = new EventEmitter()
  child.stdin = { on() {}, end() {} }
  child.stdout = new EventEmitter()
  child.stdout.setEncoding = () => {}
  child.pid = undefined
  child.kill = () => {}
  child.unref = () => {}
  setImmediate(() => child.emit("close", 0))
  return child
}
const cp = createRequire(import.meta.url)("node:child_process")
cp.execFile = (file, _args, opts, cb) => {
  recordSpawn(file, opts)
  setImmediate(() => cb(null, "", ""))
  return fakeChild()
}
cp.spawn = (file, _args, opts) => { recordSpawn(file, opts); return fakeChild() }
cp.spawnSync = (file, _args, opts) => { recordSpawn(file, opts); return { status: 0, stdout: "", stderr: "" } }
syncBuiltinESMExports()
Object.defineProperty(process, "platform", { value: spawnCfg.platform })
if (spawnCfg.bun) Object.defineProperty(process.versions, "bun", { value: "1.0.0", configurable: true })
process.env.PATH = spawnCfg.path.join(nodePath.delimiter)
process.on("exit", () => { process.stdout.write("\nSPAWNS:" + JSON.stringify(spawnCalls) + "\n") })
`

// RunNodeRecordingSpawns runs driverBody under Node, from dir, after a
// preamble that fakes the platform and PATH from cfg and records every program
// the body starts through node:child_process instead of starting it. args
// follow the driver path on Node's command line and env is appended to the
// test's environment, minus NoDefaultCurrentDirectoryInExePath. It skips the
// test when node is not installed and fails it when the driver exits non-zero.
func RunNodeRecordingSpawns(t *testing.T, dir, driverBody string, cfg SpawnLookupConfig, env []string, args ...string) []SpawnCall {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(dir, "spawn-driver.mjs")
	if err := os.WriteFile(driver, []byte(spawnRecorderPreamble+driverBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", append([]string{"--experimental-strip-types", driver}, args...)...)
	cmd.Dir = dir
	// Only the code under test may set the PATH-only variable.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "NODEFAULTCURRENTDIRECTORYINEXEPATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, "ENTIRE_TEST_SPAWN_CFG="+string(cfgJSON)), env...)
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		t.Fatalf("node driver failed: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}
	idx := strings.LastIndex(string(out), "SPAWNS:")
	if idx < 0 {
		t.Fatalf("driver printed no recorded starts:\n%s", out)
	}
	var calls []SpawnCall
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out)[idx+len("SPAWNS:"):])), &calls); err != nil {
		t.Fatalf("bad recorded starts in %q: %v", out, err)
	}
	return calls
}

// WriteEmptyFiles creates dir and an empty, executable file in it under each
// of names, for lookup tests that only need the names to exist.
func WriteEmptyFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o700); err != nil { //nolint:gosec // stands in for an executable
			t.Fatal(err)
		}
	}
}

// AssertSpawns fails the test unless calls holds exactly n starts, each of
// file with NoDefaultCurrentDirectoryInExePath set to pathOnly.
func AssertSpawns(t *testing.T, calls []SpawnCall, n int, file, pathOnly string) {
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

// RunShPathLookupCases runs the subtests that pin which program a hook script
// starts as `sh`. On Windows it is the first sh on PATH by full path, never
// one in the working directory or a relative PATH entry, looked up once per
// process, with NoDefaultCurrentDirectoryInExePath=1 in its environment, and
// in the order of the runtime (Node: .com then .exe in each directory; Bun:
// .exe in each directory, then .com in each); with no sh on PATH nothing
// starts. Other platforms keep the bare name.
//
// Each subtest writes script to scriptName in a fresh working directory that
// also holds sh.com and sh.exe, as does its relative entry "rel", and calls
// run from there. A run that finds sh records starts starts. Subtest names
// begin with prefix.
func RunShPathLookupCases(t *testing.T, prefix string, starts int, script, scriptName string, run func(t *testing.T, dir string, cfg SpawnLookupConfig) []SpawnCall) {
	t.Helper()
	const (
		rel   = "rel" // a relative PATH entry
		win32 = "win32"
		shExe = "sh.exe"
		shCom = "sh.com"
	)
	type dirs struct{ work, empty, both, exeOnly, comOnly string }
	setup := func(t *testing.T) dirs {
		t.Helper()
		d := dirs{t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()}
		if err := os.WriteFile(filepath.Join(d.work, scriptName), []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		// What a repository could carry.
		WriteEmptyFiles(t, d.work, shCom, shExe)
		WriteEmptyFiles(t, filepath.Join(d.work, rel), shExe)
		WriteEmptyFiles(t, d.both, shExe, shCom)
		WriteEmptyFiles(t, d.exeOnly, shExe)
		WriteEmptyFiles(t, d.comOnly, shCom)
		return d
	}
	for _, c := range []struct {
		name string
		cfg  func(d dirs) SpawnLookupConfig
		want func(d dirs) string // "" when nothing starts
	}{
		{
			"windows skips empty and relative entries",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Path: []string{"", ".", rel, d.empty, d.both, d.exeOnly}}
			},
			func(d dirs) string { return filepath.Join(d.both, shCom) },
		},
		{
			"windows looks sh up once per process",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Path: []string{d.exeOnly}, PathAfterFirst: []string{d.both}}
			},
			func(d dirs) string { return filepath.Join(d.exeOnly, shExe) },
		},
		{
			"windows without sh on PATH starts nothing",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Path: []string{"", ".", rel, d.empty}}
			},
			func(dirs) string { return "" },
		},
		{
			"windows under node tries .com in each directory",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Path: []string{d.comOnly, d.exeOnly}}
			},
			func(d dirs) string { return filepath.Join(d.comOnly, shCom) },
		},
		{
			"windows under bun tries .exe before .com",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Bun: true, Path: []string{d.both}}
			},
			func(d dirs) string { return filepath.Join(d.both, shExe) },
		},
		{
			"windows under bun tries .com only after all of PATH",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Bun: true, Path: []string{d.comOnly, d.exeOnly}}
			},
			func(d dirs) string { return filepath.Join(d.exeOnly, shExe) },
		},
		{
			"windows under bun falls back to .com",
			func(d dirs) SpawnLookupConfig {
				return SpawnLookupConfig{Platform: win32, Bun: true, Path: []string{"", ".", rel, d.comOnly}}
			},
			func(d dirs) string { return filepath.Join(d.comOnly, shCom) },
		},
		{
			"other platforms start sh by name",
			func(d dirs) SpawnLookupConfig { return SpawnLookupConfig{Platform: "linux", Path: []string{d.both}} },
			func(dirs) string { return "sh" },
		},
	} {
		t.Run(prefix+c.name, func(t *testing.T) {
			t.Parallel()
			d := setup(t)
			cfg := c.cfg(d)
			calls := run(t, d.work, cfg)
			switch want := c.want(d); {
			case want == "":
				AssertSpawns(t, calls, 0, "", "")
			case cfg.Platform == win32:
				AssertSpawns(t, calls, starts, want, "1")
			default:
				AssertSpawns(t, calls, starts, want, "")
			}
		})
	}
}

// RecordingEntireScript is an `entire` stand-in for RunNodeWithHookLog: it
// drains its stdin and appends its third argument (the hook name in
// `entire hooks <agent> <hook>`) and the NoDefaultCurrentDirectoryInExePath
// it was given to $ENTIRE_TEST_HOOK_LOG.
const RecordingEntireScript = "#!/bin/sh\ncat >/dev/null\nprintf '%s pathonly=%s\\n' \"$3\" \"$NoDefaultCurrentDirectoryInExePath\" >> \"$ENTIRE_TEST_HOOK_LOG\"\n"

// NodeExecutable returns the absolute path of the Node binary itself, and
// skips the test when node is not installed. Start Node by this path whenever
// its PATH is replaced: a version manager's shim (mise, asdf) found on the
// test's PATH may need the PATH it is about to lose to find the real binary.
func NodeExecutable(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	execPath, err := exec.CommandContext(t.Context(), "node", "-e", "process.stdout.write(process.execPath)").Output()
	if err != nil {
		t.Fatalf("resolve node executable: %v", err)
	}
	return string(execPath)
}

// RunNodeWithHookLog runs `node --experimental-strip-types driver args...`
// from dir, with PATH set to a directory holding RecordingEntireScript as
// `entire` followed by pathDirs, and nothing else; env is appended. It returns
// what the script logged, "" when it never ran. The test's own
// NoDefaultCurrentDirectoryInExePath is not passed on. It skips the test when
// node is not installed and fails it when Node exits non-zero.
func RunNodeWithHookLog(t *testing.T, dir, driver string, pathDirs, env []string, args ...string) string {
	t.Helper()
	node := NodeExecutable(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "entire"), []byte(RecordingEntireScript), 0o700); err != nil { //nolint:gosec // test helper must be executable
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "hooks.log")
	cmd := exec.CommandContext(t.Context(), node, append([]string{"--experimental-strip-types", driver}, args...)...)
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if !strings.HasPrefix(upper, "PATH=") && !strings.HasPrefix(upper, "NODEFAULTCURRENTDIRECTORYINEXEPATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env,
		"PATH="+strings.Join(append([]string{bin}, pathDirs...), string(os.PathListSeparator)),
		"ENTIRE_TEST_HOOK_LOG="+logPath)
	cmd.Env = append(cmd.Env, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node driver failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(logPath) //nolint:gosec // the log lives in this test's own TempDir
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
