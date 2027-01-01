//go:build !windows

package scripts_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The marker session-start.sh keeps beside its link to the pinned binary;
// cmd/entire/cli's claudePluginLinkMarker and claudePluginLinkMarkerToken
// (unexported there) must match.
const (
	pluginPinnedBinMarker      = ".entire-plugin-pinned-bin"
	pluginPinnedBinMarkerToken = "entire-claude-plugin-pinned-bin v1"
)

// requirePinnedBinMarker checks that dir holds the marker as a regular file
// (not a link) holding the token on one line.
func requirePinnedBinMarker(t *testing.T, dir string) {
	t.Helper()
	marker := filepath.Join(dir, pluginPinnedBinMarker)
	info, err := os.Lstat(marker)
	if err != nil {
		t.Fatalf("marker: %v", err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("marker %s is %v, want a regular file", marker, info.Mode())
	}
	requireDataFile(t, marker, pluginPinnedBinMarkerToken+"\n")
}

// requireDataFile checks that path holds want.
func requireDataFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("%s holds %q, want %q", path, data, want)
	}
}

// pinnedBinHook is a session with no entire on PATH and a binary pinned by
// global enable, so session-start.sh links it into pinned-bin.
func pinnedBinHook(t *testing.T) (h *pluginHook, pinnedDir, linkDir string) {
	t.Helper()
	h = newPluginHook(t)
	pinnedDir = t.TempDir()
	writeExecutable(t, filepath.Join(pinnedDir, "entire"), pluginFixtureEntire)
	writeExecutable(t, filepath.Join(pinnedDir, "git-remote-entire"), pluginFixtureRemote)
	configDir := t.TempDir()
	h.env["ENTIRE_CONFIG_DIR"] = configDir
	writePinRecord(t, configDir, `{"path":"`+filepath.Join(pinnedDir, "entire")+`"}`)
	return h, pinnedDir, filepath.Join(h.pluginData, "pinned-bin")
}

// session-start.sh writes the marker that tells `entire enable --global` the
// entire in pinned-bin is the plugin's link: into a directory an earlier
// plugin build left without one, and in place of a link or a stale file at
// its name. When it cannot write the marker it makes no link, since global
// enable would pin an unmarked link, and the note names the pinned binary's
// path instead.
func TestClaudePluginSessionStart_PinnedBinMarker(t *testing.T) {
	t.Parallel()

	prependsLinkDir := func(t *testing.T, h *pluginHook, linkDir string) {
		t.Helper()
		if env := h.envFileContent(); !strings.Contains(env, "export PATH="+linkDir+`:"$PATH"`) {
			t.Errorf("env file does not put the link directory first on PATH:\n%s", env)
		}
	}

	t.Run("dir_without_marker", func(t *testing.T) {
		t.Parallel()
		h, pinnedDir, linkDir := pinnedBinHook(t)
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(pinnedDir, "entire"), filepath.Join(linkDir, "entire")); err != nil {
			t.Fatal(err)
		}

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the pinned CLI:\n%s", ctx)
		}
		requirePinnedBinMarker(t, linkDir)
		if target, err := os.Readlink(filepath.Join(linkDir, "entire")); err != nil || target != filepath.Join(pinnedDir, "entire") {
			t.Errorf("entire links to %q (err=%v), want %s", target, err, filepath.Join(pinnedDir, "entire"))
		}
		prependsLinkDir(t, h, linkDir)
	})

	t.Run("marker_is_symlink", func(t *testing.T) {
		t.Parallel()
		h, _, linkDir := pinnedBinHook(t)
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		elsewhere := filepath.Join(t.TempDir(), "marker")
		if err := os.WriteFile(elsewhere, []byte(pluginPinnedBinMarkerToken+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, filepath.Join(linkDir, pluginPinnedBinMarker)); err != nil {
			t.Fatal(err)
		}

		h.runResult()

		requirePinnedBinMarker(t, linkDir)
		requireDataFile(t, elsewhere, pluginPinnedBinMarkerToken+"\n")
		prependsLinkDir(t, h, linkDir)
	})

	t.Run("marker_is_symlink_to_directory", func(t *testing.T) {
		t.Parallel()
		h, _, linkDir := pinnedBinHook(t)
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		elsewhere := t.TempDir()
		if err := os.Symlink(elsewhere, filepath.Join(linkDir, pluginPinnedBinMarker)); err != nil {
			t.Fatal(err)
		}

		h.runResult()

		requirePinnedBinMarker(t, linkDir)
		if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
			t.Errorf("wrote into the directory the old marker linked to: %v (err=%v)", entries, err)
		}
		prependsLinkDir(t, h, linkDir)
	})

	t.Run("stale_marker", func(t *testing.T) {
		t.Parallel()
		h, _, linkDir := pinnedBinHook(t)
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(linkDir, pluginPinnedBinMarker), []byte("entire-claude-plugin-pinned-bin v0\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		h.runResult()

		requirePinnedBinMarker(t, linkDir)
		prependsLinkDir(t, h, linkDir)
	})

	// The CLI accepts the token on one line and nothing after it; a marker
	// whose first line alone is the token would be one the CLI refuses,
	// so the script must rewrite it rather than link beside it.
	for name, content := range map[string]string{
		"marker_with_trailing_content": pluginPinnedBinMarkerToken + "\nx\n",
		"marker_with_trailing_line":    pluginPinnedBinMarkerToken + "\nx",
		"marker_with_blank_line":       pluginPinnedBinMarkerToken + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, _, linkDir := pinnedBinHook(t)
			if err := os.MkdirAll(linkDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(linkDir, pluginPinnedBinMarker), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}

			h.runResult()

			requirePinnedBinMarker(t, linkDir)
			prependsLinkDir(t, h, linkDir)
		})
	}

	t.Run("marker_cannot_be_written", func(t *testing.T) {
		t.Parallel()
		h, pinnedDir, linkDir := pinnedBinHook(t)
		// A non-empty directory at the marker's name: rm -f cannot remove
		// it, and mv would move the new marker into it.
		markerDir := filepath.Join(linkDir, pluginPinnedBinMarker)
		if err := os.MkdirAll(filepath.Join(markerDir, "x"), 0o755); err != nil {
			t.Fatal(err)
		}

		pathNote := "It is `" + filepath.Join(pinnedDir, "entire") + "`, which your shell commands do not find as `entire`"
		for range 2 {
			if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) || !strings.Contains(ctx, pathNote) {
				t.Fatalf("context does not report the pinned CLI by its path:\n%s", ctx)
			}
		}
		if entries, err := os.ReadDir(markerDir); err != nil || len(entries) != 1 || entries[0].Name() != "x" {
			t.Errorf("sessions left files in the directory at the marker's name: %v (err=%v)", entries, err)
		}
		if entries, err := os.ReadDir(linkDir); err != nil || len(entries) != 1 {
			t.Errorf("sessions left files in %s: %v (err=%v)", linkDir, entries, err)
		}
		if _, err := os.Lstat(filepath.Join(linkDir, "entire")); !os.IsNotExist(err) {
			t.Errorf("linked entire into an unmarked %s (err=%v)", linkDir, err)
		}
		if env := h.envFileContent(); strings.Contains(env, "PATH") {
			t.Errorf("env file changes PATH without a marked link:\n%s", env)
		}
	})
}

// writePinnedEntire writes a usable entire into dir, creating dir, and
// returns its path.
func writePinnedEntire(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "entire")
	writeExecutable(t, bin, pluginFixtureEntire)
	return bin
}

// requireNoPinnedBin checks that session-start.sh made no pinned-bin
// directory, so it exposed no pinned binary.
func requireNoPinnedBin(t *testing.T, h *pluginHook) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(h.pluginData, "pinned-bin")); !os.IsNotExist(err) {
		t.Errorf("pinned-bin exists (err=%v)", err)
	}
}

// session-start.sh reads the record of the binary `entire enable --global`
// pinned as the CLI does (lib.sh's pinned_entire): from ENTIRE_CONFIG_DIR,
// else <home>/.config/entire, and only in the compact form the CLI writes.
// A record in any other form, or one that is a link, is ignored. The
// entireBinary option comes before the pin, and the pin before PATH.
func TestClaudePluginSessionStart_PinRecord(t *testing.T) {
	t.Parallel()

	t.Run("from_home", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("as root the home comes from passwd")
		}
		h := newPluginHook(t)
		pinned := writePinnedEntire(t, t.TempDir())
		writePinRecord(t, filepath.Dir(h.homeConfigPath()), `{"path":"`+pinned+`"}`)

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the pinned CLI:\n%s", ctx)
		}
		link := filepath.Join(h.pluginData, "pinned-bin", "entire")
		if target, err := os.Readlink(link); err != nil || target != pinned {
			t.Errorf("%s links to %q (err=%v), want %s", link, target, err, pinned)
		}
	})

	// Each record names a usable binary, so only its form can make the
	// script pass over it.
	for _, tt := range []struct {
		name   string
		record func(t *testing.T, h *pluginHook) string
	}{
		{name: "escaped", record: func(t *testing.T, _ *pluginHook) string {
			t.Helper()
			// The CLI decodes a\\b to a\b; the script must not take the
			// raw a\\b, which exists here too.
			dir := t.TempDir()
			writePinnedEntire(t, filepath.Join(dir, `a\\b`))
			return `{"path":"` + dir + `/a\\b/entire"}`
		}},
		{name: "relative", record: func(t *testing.T, h *pluginHook) string {
			t.Helper()
			h.dir = t.TempDir()
			writePinnedEntire(t, filepath.Join(h.dir, "bin"))
			return `{"path":"bin/entire"}`
		}},
		{name: "other_keys", record: func(t *testing.T, _ *pluginHook) string {
			t.Helper()
			return `{"path":"` + writePinnedEntire(t, t.TempDir()) + `","extra":1}`
		}},
	} {
		t.Run("ignores_"+tt.name+"_record", func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			configDir := t.TempDir()
			h.env["ENTIRE_CONFIG_DIR"] = configDir
			writePinRecord(t, configDir, tt.record(t, h))

			if ctx := h.run(); !strings.Contains(ctx, pluginContextMissing) {
				t.Fatalf("context does not report the CLI missing:\n%s", ctx)
			}
			requireNoPinnedBin(t, h)
		})
	}

	t.Run("ignores_linked_record", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		elsewhere := t.TempDir()
		writePinRecord(t, elsewhere, `{"path":"`+writePinnedEntire(t, t.TempDir())+`"}`)
		configDir := t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		if err := os.Symlink(filepath.Join(elsewhere, "user-hooks-binary.json"), filepath.Join(configDir, "user-hooks-binary.json")); err != nil {
			t.Fatal(err)
		}

		if ctx := h.run(); !strings.Contains(ctx, pluginContextMissing) {
			t.Fatalf("context does not report the CLI missing:\n%s", ctx)
		}
		requireNoPinnedBin(t, h)
	})

	// The configured binary is used, so it, not the pin, is linked.
	t.Run("option_wins_over_the_pin", func(t *testing.T) {
		t.Parallel()
		h, _, linkDir := pinnedBinHook(t)
		option := writePinnedEntire(t, t.TempDir())
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = option

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the configured CLI:\n%s", ctx)
		}
		if target, err := os.Readlink(filepath.Join(linkDir, "entire")); err != nil || target != option {
			t.Errorf("entire links to %q (err=%v), want the option %s", target, err, option)
		}
	})

	// A Windows drive path in the option is absolute, as the module takes
	// it: Git Bash opens it through cygpath as /c/x. A stub cygpath maps it
	// onto a binary here.
	t.Run("windows_drive_option_is_absolute", func(t *testing.T) {
		t.Parallel()
		h, _, linkDir := pinnedBinHook(t)
		option := writePinnedEntire(t, t.TempDir())
		writeExecutable(t, filepath.Join(h.binDir, "cygpath"), "#!/bin/sh\nprintf '%s\\n' '"+option+"'\n")
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = `C:\Tools\entire.exe`

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the configured CLI:\n%s", ctx)
		}
		if target, err := os.Readlink(filepath.Join(linkDir, "entire")); err != nil || target != option {
			t.Errorf("entire links to %q (err=%v), want the option %s", target, err, option)
		}
	})

	// A relative path with backslashes is ignored like one with slashes,
	// even where a file by that name is on PATH (a legal Unix name, which
	// `command -v` would find): the pin is used instead.
	t.Run("backslash_relative_option_is_ignored", func(t *testing.T) {
		t.Parallel()
		h, pinnedDir, linkDir := pinnedBinHook(t)
		writeExecutable(t, filepath.Join(h.binDir, `sub\entire`), pluginFixtureEntire)
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = `sub\entire`

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the pinned CLI:\n%s", ctx)
		}
		if target, err := os.Readlink(filepath.Join(linkDir, "entire")); err != nil || target != filepath.Join(pinnedDir, "entire") {
			t.Errorf("entire links to %q (err=%v), want the pin", target, err)
		}
	})

	// A managed copy on PATH that is due for an update is updated only
	// when it is the binary found: with a usable pin, the pin is.
	t.Run("pin_wins_over_path", func(t *testing.T) {
		t.Parallel()
		const attempt = "updating the Entire CLI"
		for _, pin := range []bool{false, true} {
			h := newPluginHook(t)
			h.env["ENTIRE_PLUGIN_AUTO_INSTALL"] = "1"
			h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
			h.env["PATH"] = h.installDir + ":" + h.binDir
			seedManagedCopy(t, h.installDir, pluginFixtureEntire+"# v1.0.0\n", "v1.0.0")
			if pin {
				configDir := t.TempDir()
				h.env["ENTIRE_CONFIG_DIR"] = configDir
				writePinRecord(t, configDir, `{"path":"`+writePinnedEntire(t, t.TempDir())+`"}`)
			}

			res, stderr := h.runWithStderr()
			if !strings.Contains(res.context, pluginContextAvailable) {
				t.Fatalf("pin=%v: context does not report the CLI:\n%s", pin, res.context)
			}
			if tried := strings.Contains(stderr, attempt); tried == pin {
				t.Errorf("pin=%v: update attempted=%v:\n%s", pin, tried, stderr)
			}
		}
	})
}

// session-start.sh sources lib.sh from its own directory, never from the
// directory the session runs in.
func TestClaudePluginSessionStart_LibComesFromScriptDir(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	h.dir = t.TempDir()
	writeExecutable(t, filepath.Join(h.dir, "lib.sh"), "#!/bin/sh\necho hostile-lib\necho hostile-lib >&2\nexit 0\n")
	h.addEntireOnPath()

	res, stderr := h.runWithStderr()
	if !strings.Contains(res.context, pluginContextAvailable) {
		t.Errorf("context does not report the CLI:\n%s", res.context)
	}
	if strings.Contains(stderr, "hostile-lib") {
		t.Errorf("the session directory's lib.sh was sourced:\n%s", stderr)
	}
}

// copyPluginScripts copies the named plugin scripts, and only those, into a
// new directory and returns it.
func copyPluginScripts(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		data, err := os.ReadFile(pluginScriptPath(t, name))
		if err != nil {
			t.Fatal(err)
		}
		writeExecutable(t, filepath.Join(dir, name), string(data))
	}
	return dir
}

// pluginScriptPath is the path of the plugin script name.
func pluginScriptPath(t *testing.T, name string) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate plugin lib test file")
	}
	return filepath.Join(filepath.Dir(filename), "..", "plugins", "claude-code", "scripts", name)
}

// brokenLibs are the ways lib.sh can fail to load beside a script copied by
// copyPluginScripts: each puts (or leaves out) dir/lib.sh.
var brokenLibs = []struct {
	name  string
	setup func(t *testing.T, dir string)
}{
	{name: "missing", setup: func(*testing.T, string) {}},
	{name: "unreadable", setup: func(t *testing.T, dir string) {
		t.Helper()
		if os.Geteuid() == 0 {
			t.Skip("root reads a file without read permission")
		}
		if err := os.WriteFile(filepath.Join(dir, "lib.sh"), []byte("usable_file() { :; }\n"), 0o000); err != nil {
			t.Fatal(err)
		}
	}},
	{name: "syntax_error", setup: func(t *testing.T, dir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "lib.sh"), []byte("usable_file() {\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}},
}

// When lib.sh is missing or fails to load, session-start.sh still exits 0
// with exactly one hook result, the fallback that points Claude at `entire
// agent-help`.
func TestClaudePluginSessionStart_BrokenLibFailsSafe(t *testing.T) {
	t.Parallel()

	for _, lib := range brokenLibs {
		t.Run(lib.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			dir := copyPluginScripts(t, "session-start.sh")
			lib.setup(t, dir)
			h.script = filepath.Join(dir, "session-start.sh")
			h.addEntireOnPath()

			cmd := h.command()
			cmd.Stdin = strings.NewReader(pluginSessionStartInput)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("hook failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			var result struct {
				HookSpecificOutput struct {
					HookEventName     string `json:"hookEventName"`
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || bytes.Count(stdout.Bytes(), []byte("\n")) != 1 {
				t.Fatalf("stdout is not one hook result (err=%v):\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			if ctx := result.HookSpecificOutput.AdditionalContext; result.HookSpecificOutput.HookEventName != "SessionStart" ||
				!strings.Contains(ctx, "stopped early") || !strings.Contains(ctx, "entire agent-help") {
				t.Errorf("want the fallback result, got %+v", result)
			}
			if !strings.Contains(stderr.String(), "lib.sh") {
				t.Errorf("stderr does not name lib.sh:\n%s", stderr.String())
			}
		})
	}
}
