//go:build !windows

package scripts_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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

// pinnedBinHook is a session with no entire on PATH and a capable binary
// pinned by global enable, so session-start.sh links it into pinned-bin.
func pinnedBinHook(t *testing.T) (h *pluginHook, pinnedDir, linkDir string) {
	t.Helper()
	h = newPluginHook(t)
	cli := newPluginFixtureCLI(t)
	pinnedDir = t.TempDir()
	cli.write(t, filepath.Join(pinnedDir, "entire"), pluginProbeCapable, pluginCaptureJSON)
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

		if res := h.runResult(); res.systemMessage != "captured" {
			t.Fatalf("want the pinned CLI's result, got %+v", res)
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
			if res := h.runResult(); res.systemMessage != "captured" || !strings.Contains(res.context, pathNote) {
				t.Fatalf("want the pinned CLI's result naming its path, got %+v", res)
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

// pluginTestShells are the shells capture.sh is tested under: /bin/sh, and
// dash and bash where they are other shells than /bin/sh. A failing `.`
// exits dash with status 2, which Claude Code treats as a blocking error.
func pluginTestShells(t *testing.T) []string {
	t.Helper()
	var shells []string
	seen := map[string]bool{}
	for _, sh := range []string{"/bin/sh", "/bin/dash", "/bin/bash"} {
		resolved, err := filepath.EvalSymlinks(sh)
		if err != nil || seen[resolved] {
			continue
		}
		seen[resolved] = true
		shells = append(shells, sh)
	}
	return shells
}

// When lib.sh is missing or fails to load, capture.sh does nothing and exits
// 0, as for any other reason not to hand the event over: it never blocks or
// breaks the session.
func TestClaudePluginCapture_BrokenLibDoesNothing(t *testing.T) {
	t.Parallel()

	for _, shell := range pluginTestShells(t) {
		for _, lib := range brokenLibs {
			t.Run(filepath.Base(shell)+"/"+lib.name, func(t *testing.T) {
				t.Parallel()
				h := newCaptureHook(t)
				h.shell = shell
				dir := copyPluginScripts(t, "capture.sh")
				lib.setup(t, dir)
				h.script = filepath.Join(dir, "capture.sh")
				cli := newPluginFixtureCLI(t)
				cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo captured`)

				if out := h.run("stop", `{"session_id":"s"}`); out != "" {
					t.Errorf("stdout = %q, want nothing", out)
				}
				if calls := cli.calls(t); len(calls) != 0 {
					t.Errorf("the CLI was called without a usable lib.sh: %v", calls)
				}
			})
		}
	}
}

// When lib.sh is missing or fails to load, session-start.sh still exits 0
// with exactly one hook result, the fallback that points Claude at `entire
// agent-help`, and hands nothing to the CLI.
func TestClaudePluginSessionStart_BrokenLibFailsSafe(t *testing.T) {
	t.Parallel()

	for _, lib := range brokenLibs {
		t.Run(lib.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			dir := copyPluginScripts(t, "session-start.sh", "capture.sh")
			lib.setup(t, dir)
			h.script = filepath.Join(dir, "session-start.sh")
			cli := newPluginFixtureCLI(t)
			cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, pluginCaptureJSON)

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
			if calls := cli.calls(t); len(calls) != 0 {
				t.Errorf("the CLI was called without a usable lib.sh: %v", calls)
			}
		})
	}
}

// Both scripts find lib.sh beside themselves, not in the directory the hook
// runs in: a session directory holding a lib.sh of its own changes nothing.
func TestClaudePluginCapture_LibComesFromScriptDir(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	h.dir = t.TempDir()
	writeExecutable(t, filepath.Join(h.dir, "lib.sh"), "#!/bin/sh\necho hostile-lib\nexit 0\n")
	cli := newPluginFixtureCLI(t)
	cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo captured`)

	if out := h.run("stop", `{"session_id":"s"}`); out != "captured\n" {
		t.Errorf("stdout = %q, want the CLI's", out)
	}
}
