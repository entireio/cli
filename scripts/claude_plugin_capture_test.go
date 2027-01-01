//go:build !windows

package scripts_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
)

const (
	pluginCaptureScope = "--scope=" + claudecode.PluginScopePrefix + "v1"
	pluginProbeArgs    = "hooks claude-code plugin-capabilities"
)

// pluginFixtureCLI is a fake entire for the plugin's capture scripts. Every
// call appends its arguments to <dir>/calls. The capability probe answers
// per probe; any other call saves its stdin to <dir>/stdin and the
// ENTIRE_PLUGIN_* variables to <dir>/env, then runs onCapture.
type pluginFixtureCLI struct {
	dir string
}

// Probe answers.
const (
	// pluginProbeCapable lists session-start and stop only.
	pluginProbeCapable = `printf '%s\n' "` + claudecode.PluginCapabilityToken + ` session-start stop"`
	// pluginProbeOld is what a CLI from before the plugin scope does: help
	// for the hooks group, exit 0.
	pluginProbeOld = `printf '%s\n' "Usage:" "  entire hooks claude-code [command]"`
	// pluginProbeFails is a CLI that cannot run here.
	pluginProbeFails = `echo "boom" >&2; exit 1`
)

func newPluginFixtureCLI(t *testing.T) *pluginFixtureCLI {
	t.Helper()
	return &pluginFixtureCLI{dir: t.TempDir()}
}

// script returns the fixture's source. Run with no arguments it prints
// fixture-entire, as the installer tests' fixture does.
func (f *pluginFixtureCLI) script(probe, onCapture string) string {
	return `#!/bin/sh
printf '%s\n' "$*" >>"` + f.dir + `/calls"
if [ "$#" = 0 ]; then
	echo fixture-entire
	exit 0
fi
if [ "$*" = "` + pluginProbeArgs + `" ]; then
	pwd >>"` + f.dir + `/probe-dirs"
	` + probe + `
	exit 0
fi
# One line, as the CLI reads one JSON value: reading to EOF would hang on a
# caller that keeps stdin open.
line=""
IFS= read -r line || :
printf '%s' "$line" >"` + f.dir + `/stdin"
printf 'fresh=%s context=%s\n' "${ENTIRE_PLUGIN_FRESH_INSTALL:-}" "${ENTIRE_PLUGIN_SESSION_CONTEXT_FILE:+set}" >"` + f.dir + `/env"
` + onCapture + `
`
}

func (f *pluginFixtureCLI) write(t *testing.T, path, probe, onCapture string) {
	t.Helper()
	// Through a rename, so a rewrite never execs a file that is open for
	// writing.
	tmp := path + ".tmp"
	writeExecutable(t, tmp, f.script(probe, onCapture))
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("install fixture: %v", err)
	}
}

func (f *pluginFixtureCLI) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read fixture calls: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (f *pluginFixtureCLI) count(t *testing.T, call string) int {
	t.Helper()
	n := 0
	for _, c := range f.calls(t) {
		if c == call {
			n++
		}
	}
	return n
}

func (f *pluginFixtureCLI) file(t *testing.T, name string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, name))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data), true
}

// captureHook runs plugins/claude-code/scripts/capture.sh with a PATH of only
// the tools it needs and its own plugin data folder.
type captureHook struct {
	t          *testing.T
	binDir     string
	pluginData string
	env        map[string]string
	// dir is the directory the hook runs in ("" for the test's own).
	dir string
	// script is the capture.sh to run ("" for the plugin's own).
	script string
	// shell runs it ("" for /bin/sh).
	shell string
}

func newCaptureHook(t *testing.T) *captureHook {
	t.Helper()
	h := &captureHook{t: t, binDir: t.TempDir(), pluginData: t.TempDir()}
	for _, tool := range []string{"cat", "cksum", "cut", "ls", "mkdir", "mv", "rm", "stat", "tr"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("capture.sh needs %s, which is not on PATH", tool)
		}
		if err := os.Symlink(path, filepath.Join(h.binDir, tool)); err != nil {
			t.Fatalf("link %s: %v", tool, err)
		}
	}
	h.env = map[string]string{
		"HOME":               t.TempDir(),
		"PATH":               h.binDir,
		"TMPDIR":             t.TempDir(),
		"CLAUDE_PLUGIN_DATA": h.pluginData,
		// Never the real /usr/local/bin/entire.
		"ENTIRE_PLUGIN_INSTALL_DIR": filepath.Join(t.TempDir(), "install"),
	}
	return h
}

// run executes capture.sh for verb with stdin and returns its stdout. The
// script must always exit 0.
func (h *captureHook) run(verb, stdin string) string {
	h.t.Helper()
	script := h.script
	if script == "" {
		script = pluginScriptPath(h.t, "capture.sh")
	}
	shell := h.shell
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.CommandContext(h.t.Context(), shell, script, verb)
	cmd.Dir = h.dir
	cmd.Env = make([]string, 0, len(h.env))
	for key, value := range h.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		h.t.Fatalf("capture.sh %s failed: %v\nstdout:\n%s\nstderr:\n%s", verb, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func (h *captureHook) gateEntries() []os.DirEntry {
	h.t.Helper()
	entries, err := os.ReadDir(filepath.Join(h.pluginData, "gate"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatalf("read gate dir: %v", err)
	}
	return entries
}

func pluginScriptPath(t *testing.T, name string) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate plugin capture test file")
	}
	return filepath.Join(filepath.Dir(filename), "..", "plugins", "claude-code", "scripts", name)
}

func TestClaudePluginCapture_CapableCLIRunsListedVerb(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	cli := newPluginFixtureCLI(t)
	cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo captured`)
	const input = `{"session_id":"s","hook_event_name":"Stop"}`

	if out := h.run("stop", input); out != "captured\n" {
		t.Fatalf("stdout = %q, want the CLI's own output only", out)
	}
	if got, _ := cli.file(t, "stdin"); got != input {
		t.Errorf("CLI stdin = %q, want the hook input %q", got, input)
	}
	if n := cli.count(t, "hooks claude-code "+pluginCaptureScope+" stop"); n != 1 {
		t.Errorf("capture calls = %d, want 1: %v", n, cli.calls(t))
	}

	// The answer is cached per binary: the next event does not probe again.
	h.run("stop", input)
	if n := cli.count(t, pluginProbeArgs); n != 1 {
		t.Errorf("probes = %d, want 1 (cached): %v", n, cli.calls(t))
	}
	entries := h.gateEntries()
	if len(entries) != 1 {
		t.Fatalf("gate holds %d entries, want 1", len(entries))
	}
	if name := entries[0].Name(); !strings.HasPrefix(name, "v1-") {
		t.Errorf("gate entry %q does not carry the capability version", name)
	}
	if dirs, _ := cli.file(t, "probe-dirs"); dirs != "/\n" {
		t.Errorf("probe ran in %q, want / so the cached answer does not depend on the directory", dirs)
	}
}

func TestClaudePluginCapture_UnlistedVerbDoesNothing(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	cli := newPluginFixtureCLI(t)
	cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo captured`)

	if out := h.run(claudecode.HookNameUserPromptSubmit, "{}"); out != "" {
		t.Fatalf("stdout = %q, want nothing", out)
	}
	if calls := cli.calls(t); len(calls) != 1 || calls[0] != pluginProbeArgs {
		t.Fatalf("calls = %v, want only the probe", calls)
	}
}

func TestClaudePluginCapture_OldCLIIsCachedAsUnsupported(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	cli := newPluginFixtureCLI(t)
	cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeOld, `echo captured`)

	for range 2 {
		if out := h.run("stop", "{}"); out != "" {
			t.Fatalf("stdout = %q, want nothing: the help text must not leak", out)
		}
	}
	if calls := cli.calls(t); len(calls) != 1 || calls[0] != pluginProbeArgs {
		t.Fatalf("calls = %v, want one probe and no capture", calls)
	}
	if n := len(h.gateEntries()); n != 1 {
		t.Errorf("gate holds %d entries, want the negative answer cached", n)
	}
}

func TestClaudePluginCapture_FailingProbeIsNotCached(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	cli := newPluginFixtureCLI(t)
	entire := filepath.Join(h.binDir, "entire")
	cli.write(t, entire, pluginProbeFails, `echo captured`)

	for range 2 {
		if out := h.run("stop", "{}"); out != "" {
			t.Fatalf("stdout = %q, want nothing", out)
		}
	}
	if n := cli.count(t, pluginProbeArgs); n != 2 {
		t.Fatalf("probes = %d, want 2 (a failure is never cached): %v", n, cli.calls(t))
	}
	if n := len(h.gateEntries()); n != 0 {
		t.Fatalf("gate holds %d entries after failed probes, want none", n)
	}
}

func TestClaudePluginCapture_ChangedBinaryIsProbedAgain(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	cli := newPluginFixtureCLI(t)
	entire := filepath.Join(h.binDir, "entire")
	cli.write(t, entire, pluginProbeOld, `echo captured`)
	h.run("stop", "{}")

	// An upgrade changes the binary's size, so the old answer no longer
	// applies.
	cli.write(t, entire, pluginProbeCapable, `echo captured-after-upgrade`)
	if out := h.run("stop", "{}"); out != "captured-after-upgrade\n" {
		t.Fatalf("stdout = %q, want the upgraded CLI to capture", out)
	}
	if n := cli.count(t, pluginProbeArgs); n != 2 {
		t.Errorf("probes = %d, want 2: %v", n, cli.calls(t))
	}
}

func TestClaudePluginCapture_DoesNothingOutsideThePlugin(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		env  func(h *captureHook)
	}{
		{name: "no_plugin_data", env: func(h *captureHook) { delete(h.env, "CLAUDE_PLUGIN_DATA") }},
		{name: "review_session", env: func(h *captureHook) { h.env[claudecode.ReviewHooksOwnSessionEnvVar] = "1" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newCaptureHook(t)
			cli := newPluginFixtureCLI(t)
			cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo captured`)
			tt.env(h)

			if out := h.run("stop", "{}"); out != "" {
				t.Fatalf("stdout = %q, want nothing", out)
			}
			if calls := cli.calls(t); len(calls) != 0 {
				t.Fatalf("CLI was run: %v", calls)
			}
		})
	}
}

func TestClaudePluginCapture_BinaryResolution(t *testing.T) {
	t.Parallel()

	t.Run("option_wins_over_path", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		onPath, configured := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
		onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
		other := filepath.Join(t.TempDir(), "entire-custom")
		configured.write(t, other, pluginProbeCapable, `echo from-option`)
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = " " + other + " "

		if out := h.run("stop", "{}"); out != "from-option\n" {
			t.Fatalf("stdout = %q, want the configured binary", out)
		}
		if calls := onPath.calls(t); len(calls) != 0 {
			t.Errorf("PATH binary was run: %v", calls)
		}
	})

	t.Run("unusable_option_falls_back_to_path", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		cli := newPluginFixtureCLI(t)
		cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = filepath.Join(t.TempDir(), "missing")

		if out := h.run("stop", "{}"); out != "from-path\n" {
			t.Fatalf("stdout = %q, want the PATH binary", out)
		}
	})

	t.Run("plugin_data_copy_when_path_has_none", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		cli := newPluginFixtureCLI(t)
		dataBin := filepath.Join(h.pluginData, "bin")
		if err := os.MkdirAll(dataBin, 0o755); err != nil {
			t.Fatal(err)
		}
		cli.write(t, filepath.Join(dataBin, "entire"), pluginProbeCapable, `echo from-data`)

		if out := h.run("stop", "{}"); out != "from-data\n" {
			t.Fatalf("stdout = %q, want the plugin data copy", out)
		}
	})

	t.Run("no_binary", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		if out := h.run("stop", "{}"); out != "" {
			t.Fatalf("stdout = %q, want nothing", out)
		}
		if n := len(h.gateEntries()); n != 0 {
			t.Errorf("gate holds %d entries without a binary", n)
		}
	})
}

// pluginCaptureJSON is a fixture capture step that prints a SessionStart
// result carrying the plugin script's context file, as the CLI does. It
// escapes quotes (one note names a PATH="..." prefix) and newlines; the
// notes these tests produce hold no backslash.
const pluginCaptureJSON = `ctx=$(awk '{ gsub(/"/, "\\\""); printf "%s\\n", $0 }' "$ENTIRE_PLUGIN_SESSION_CONTEXT_FILE")
printf '{"systemMessage":"captured","hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"%s"}}\n' "$ctx"`

func TestClaudePluginSessionStart_HandsOffToCapableCLI(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		onCapture   string
		wantMessage string
	}{
		{name: "cli_result_with_plugin_context", onCapture: pluginCaptureJSON, wantMessage: "captured"},
		{name: "cli_message_only_gets_plugin_context", onCapture: `printf '%s\n' '{"systemMessage":"captured"}'`, wantMessage: "captured"},
		{name: "cli_prints_nothing", onCapture: `:`},
		{name: "cli_prints_garbage", onCapture: `echo not json`},
		{name: "cli_prints_two_lines", onCapture: `printf '%s\n' '{"systemMessage":"a"}' '{"systemMessage":"b"}'`},
		{name: "cli_fails", onCapture: `exit 1`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			cli := newPluginFixtureCLI(t)
			cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, tt.onCapture)

			res := h.runResult()

			if res.systemMessage != tt.wantMessage {
				t.Errorf("systemMessage = %q, want %q", res.systemMessage, tt.wantMessage)
			}
			if !strings.Contains(res.context, pluginContextAvailable) {
				t.Errorf("context lost the plugin's own note:\n%s", res.context)
			}
			stdin, ok := cli.file(t, "stdin")
			if !ok || !strings.Contains(stdin, `"hook_event_name":"SessionStart"`) {
				t.Errorf("CLI did not get the hook input: %q", stdin)
			}
			if env, _ := cli.file(t, "env"); env != "fresh=0 context=set\n" {
				t.Errorf("CLI environment = %q, want fresh=0 and a context file", env)
			}
			if n := cli.count(t, "hooks claude-code "+pluginCaptureScope+" session-start"); n != 1 {
				t.Errorf("session-start capture calls = %d, want 1: %v", n, cli.calls(t))
			}
		})
	}
}

// A CLI that predates the plugin scope is never handed the event, and the
// note says it is too old rather than calling the CLI available.
func TestClaudePluginSessionStart_OldCLIIsNotHandedTheEvent(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	cli := newPluginFixtureCLI(t)
	entire := filepath.Join(h.binDir, "entire")
	cli.write(t, entire, pluginProbeOld, pluginCaptureJSON)

	res := h.runResult()

	if res.systemMessage != "" {
		t.Fatalf("want the plugin's own result, got %+v", res)
	}
	if strings.Contains(res.context, pluginContextAvailable) || !strings.Contains(res.context, pluginContextTooOld) ||
		!strings.Contains(res.context, entire) || !strings.Contains(res.context, "brew upgrade") {
		t.Errorf("context does not say the CLI at %s is too old and how to upgrade it:\n%s", entire, res.context)
	}
	calls := cli.calls(t)
	if len(calls) == 0 {
		t.Fatal("the CLI was never probed")
	}
	for _, c := range calls {
		if c != pluginProbeArgs {
			t.Fatalf("calls = %v, want only probes", calls)
		}
	}
}

func TestClaudePluginSessionStart_FreshInstallIsReported(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	cli := newPluginFixtureCLI(t)
	// The install dir is on PATH, as /usr/local/bin is in the cloud, so the
	// capture step finds the copy this run installed.
	h.env["PATH"] = h.installDir + ":" + h.binDir
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOriginWith(t, "latest", "", func(archivePath string) {
		writeInstallerArchive(t, archivePath, map[string]string{
			"entire":            cli.script(pluginProbeCapable, pluginCaptureJSON),
			"git-remote-entire": pluginFixtureRemote,
		})
	})

	res := h.runResult()

	if res.systemMessage != "captured" || !strings.Contains(res.context, pluginContextInstalled) {
		t.Fatalf("want the CLI's result carrying the install note, got %+v", res)
	}
	if env, _ := cli.file(t, "env"); env != "fresh=1 context=set\n" {
		t.Errorf("CLI environment = %q, want fresh=1", env)
	}
}

// writePinRecord writes the record `entire enable --global` keeps of the
// binary its user-level hooks run, in the form the CLI writes.
func writePinRecord(t *testing.T, configDir, content string) {
	t.Helper()
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "user-hooks-binary.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Without entire on PATH (the desktop app), the binary global enable pinned
// for its user-level hooks still runs the plugin's capture, so moving
// capture to the plugin loses nothing those hooks recorded.
func TestClaudePluginCapture_PinnedBinary(t *testing.T) {
	t.Parallel()

	t.Run("from_entire_config_dir", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		cli := newPluginFixtureCLI(t)
		pinned := filepath.Join(t.TempDir(), "my bin", "entire")
		if err := os.MkdirAll(filepath.Dir(pinned), 0o755); err != nil {
			t.Fatal(err)
		}
		cli.write(t, pinned, pluginProbeCapable, `echo from-pin`)
		configDir := t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary", out)
		}
	})

	t.Run("from_home", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("as root the home comes from passwd")
		}
		h := newCaptureHook(t)
		cli := newPluginFixtureCLI(t)
		pinned := filepath.Join(t.TempDir(), "entire")
		cli.write(t, pinned, pluginProbeCapable, `echo from-pin`)
		writePinRecord(t, filepath.Join(h.env["HOME"], ".config", "entire"), `{"path":"`+pinned+`"}`)

		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary", out)
		}
	})

	t.Run("old_cli_on_path_falls_through_to_the_pin", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		old, current := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
		old.write(t, filepath.Join(h.binDir, "entire"), pluginProbeOld, `echo from-old`)
		pinned := filepath.Join(t.TempDir(), "entire")
		current.write(t, pinned, pluginProbeCapable, `echo from-pin`)
		configDir := t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary past the old one", out)
		}
		if n := old.count(t, "hooks claude-code "+pluginCaptureScope+" stop"); n != 0 {
			t.Errorf("old CLI was handed the event")
		}
	})

	// A capable pin is used without running whatever `entire` the session's
	// PATH puts first, not even for the capability probe: a repository's
	// tooling may put a committed bin/entire there.
	t.Run("pin_wins_over_path", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		onPath, pin := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
		onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
		pinned := filepath.Join(t.TempDir(), "entire")
		pin.write(t, pinned, pluginProbeCapable, `echo from-pin`)
		configDir := t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary", out)
		}
		if calls := onPath.calls(t); len(calls) != 0 {
			t.Errorf("PATH binary was run: %v", calls)
		}
	})

	t.Run("stale_pin_falls_through_to_path", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		onPath, pin := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
		onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
		pinned := filepath.Join(t.TempDir(), "entire")
		pin.write(t, pinned, pluginProbeOld, `echo from-pin`)
		configDir := t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

		if out := h.run("stop", "{}"); out != "from-path\n" {
			t.Fatalf("stdout = %q, want the PATH binary past the old pin", out)
		}
		if n := pin.count(t, "hooks claude-code "+pluginCaptureScope+" stop"); n != 0 {
			t.Errorf("old pinned CLI was handed the event")
		}
	})

	t.Run("option_wins_over_the_pin", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		configured, pin := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
		option := filepath.Join(t.TempDir(), "entire")
		configured.write(t, option, pluginProbeCapable, `echo from-option`)
		pinned := filepath.Join(t.TempDir(), "entire")
		pin.write(t, pinned, pluginProbeCapable, `echo from-pin`)
		configDir := t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = option
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

		if out := h.run("stop", "{}"); out != "from-option\n" {
			t.Fatalf("stdout = %q, want the configured binary", out)
		}
		if calls := pin.calls(t); len(calls) != 0 {
			t.Errorf("pinned binary was run: %v", calls)
		}
	})

	for name, record := range map[string]string{
		"escaped":  `{"path":"/x/a\\"b/entire"}`,
		"relative": `{"path":"bin/entire"}`,
		"other":    `{"path":"/x/entire","extra":1}`,
	} {
		t.Run("ignores_"+name+"_record", func(t *testing.T) {
			t.Parallel()
			h := newCaptureHook(t)
			configDir := t.TempDir()
			h.env["ENTIRE_CONFIG_DIR"] = configDir
			writePinRecord(t, configDir, record)
			if out := h.run("stop", "{}"); out != "" {
				t.Fatalf("stdout = %q, want nothing", out)
			}
		})
	}
}

// A copy session-start.sh installed this session off PATH (a custom install
// directory) is used for that SessionStart.
func TestClaudePluginCapture_InstalledBinary(t *testing.T) {
	t.Parallel()
	h := newCaptureHook(t)
	cli := newPluginFixtureCLI(t)
	installed := filepath.Join(t.TempDir(), "entire")
	cli.write(t, installed, pluginProbeCapable, `echo from-install`)
	h.env["ENTIRE_PLUGIN_INSTALLED_BINARY"] = installed

	if out := h.run("stop", "{}"); out != "from-install\n" {
		t.Fatalf("stdout = %q, want the installed binary", out)
	}
}

// A version manager's shim runs whatever version the directory selects, and
// an upgrade leaves the shim unchanged: it is probed on every event, from
// the hook's directory, and never cached. A link to a binary named entire
// (a Homebrew-style install) is cached as usual.
func TestClaudePluginCapture_Shims(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		layout func(t *testing.T, cli *pluginFixtureCLI) string
		cached bool
	}{
		"shims_directory": {layout: func(t *testing.T, cli *pluginFixtureCLI) string {
			t.Helper()
			shims := filepath.Join(t.TempDir(), "shims")
			if err := os.MkdirAll(shims, 0o755); err != nil {
				t.Fatal(err)
			}
			cli.write(t, filepath.Join(shims, "entire"), pluginProbeCapable, `echo captured`)
			return shims
		}},
		"link_to_another_program": {layout: func(t *testing.T, cli *pluginFixtureCLI) string {
			t.Helper()
			dir := t.TempDir()
			manager := filepath.Join(t.TempDir(), "mise")
			cli.write(t, manager, pluginProbeCapable, `echo captured`)
			if err := os.Symlink(manager, filepath.Join(dir, "entire")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		"link_to_an_entire_binary": {cached: true, layout: func(t *testing.T, cli *pluginFixtureCLI) string {
			t.Helper()
			dir := t.TempDir()
			installed := filepath.Join(t.TempDir(), "Cellar", "entire", "1.0", "entire")
			if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
				t.Fatal(err)
			}
			cli.write(t, installed, pluginProbeCapable, `echo captured`)
			if err := os.Symlink(installed, filepath.Join(dir, "entire")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newCaptureHook(t)
			cli := newPluginFixtureCLI(t)
			h.env["PATH"] = tc.layout(t, cli) + ":" + h.binDir
			h.dir = t.TempDir()

			for range 2 {
				if out := h.run("stop", "{}"); out != "captured\n" {
					t.Fatalf("stdout = %q, want the CLI to capture", out)
				}
			}
			wantProbes, wantEntries, wantDirs := 2, 0, h.dir+"\n"+h.dir+"\n"
			if tc.cached {
				wantProbes, wantEntries, wantDirs = 1, 1, "/\n"
			}
			if n := cli.count(t, pluginProbeArgs); n != wantProbes {
				t.Errorf("probes = %d, want %d: %v", n, wantProbes, cli.calls(t))
			}
			if n := len(h.gateEntries()); n != wantEntries {
				t.Errorf("gate holds %d entries, want %d", n, wantEntries)
			}
			resolved, err := filepath.EvalSymlinks(h.dir)
			if err != nil {
				t.Fatal(err)
			}
			if dirs, _ := cli.file(t, "probe-dirs"); dirs != wantDirs && dirs != strings.ReplaceAll(wantDirs, h.dir, resolved) {
				t.Errorf("probes ran in %q, want %q", dirs, wantDirs)
			}
		})
	}
}

// A copy this run installed into a directory off PATH still gets the
// SessionStart: session-start.sh names it to capture.sh.
func TestClaudePluginSessionStart_FreshInstallOffPath(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	cli := newPluginFixtureCLI(t)
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOriginWith(t, "latest", "", func(archivePath string) {
		writeInstallerArchive(t, archivePath, map[string]string{
			"entire":            cli.script(pluginProbeCapable, pluginCaptureJSON),
			"git-remote-entire": pluginFixtureRemote,
		})
	})

	res := h.runResult()

	if res.systemMessage != "captured" || !strings.Contains(res.context, pluginContextInstalled) {
		t.Fatalf("want the CLI's result carrying the install note, got %+v", res)
	}
	if env, _ := cli.file(t, "env"); env != "fresh=1 context=set\n" {
		t.Errorf("CLI environment = %q, want fresh=1", env)
	}
}

// Without entire on PATH, the binary global enable pinned gets the
// SessionStart, and Claude's own shell commands get it on PATH through a
// plugin-owned directory that holds only Entire's binaries: prepending the
// pinned binary's own directory (often /opt/homebrew/bin) would put every
// other tool there ahead of the user's version managers.
func TestClaudePluginSessionStart_PinnedBinary(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	cli := newPluginFixtureCLI(t)
	pinnedDir := t.TempDir()
	pinned := filepath.Join(pinnedDir, "entire")
	cli.write(t, pinned, pluginProbeCapable, pluginCaptureJSON)
	writeExecutable(t, filepath.Join(pinnedDir, "git-remote-entire"), pluginFixtureRemote)
	writeExecutable(t, filepath.Join(pinnedDir, "python3"), "#!/bin/sh\necho pinned-dir-python\n")
	configDir := t.TempDir()
	h.env["ENTIRE_CONFIG_DIR"] = configDir
	writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

	res := h.runResult()

	if res.systemMessage != "captured" || !strings.Contains(res.context, pluginContextAvailable) {
		t.Fatalf("want the pinned CLI's result, got %+v", res)
	}
	env := h.envFileContent()
	if strings.Contains(env, pinnedDir) {
		t.Errorf("env file puts the pinned binary's own directory on PATH:\n%s", env)
	}
	linkDir := filepath.Join(h.pluginData, "pinned-bin")
	entries, err := os.ReadDir(linkDir)
	if err != nil {
		t.Fatalf("read %s: %v", linkDir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != pluginPinnedBinMarker+",entire,git-remote-entire" {
		t.Errorf("%s holds %v, want only the plugin's marker, entire and git-remote-entire", linkDir, names)
	}
	requirePinnedBinMarker(t, linkDir)

	// A shell whose PATH already has another python3 ahead of the pinned
	// directory, as a version manager's shims are, keeps it after sourcing
	// the env file, and finds the pinned entire.
	shims := t.TempDir()
	writeExecutable(t, filepath.Join(shims, "python3"), "#!/bin/sh\necho shim-python\n")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `. "$1" && python3 && command -v entire && command -v git-remote-entire`, "sh", h.envFile)
	cmd.Env = []string{"PATH=" + shims + ":" + pinnedDir + ":/usr/bin:/bin", "HOME=" + h.home}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("source env file: %v\n%s", err, out)
	}
	want := "shim-python\n" + filepath.Join(linkDir, "entire") + "\n" + filepath.Join(linkDir, "git-remote-entire") + "\n"
	if string(out) != want {
		t.Errorf("after sourcing the env file got:\n%s\nwant:\n%s", out, want)
	}
}

// writePinPath writes user-hooks-binary.path, the shell-friendly record of
// the binary global enable pinned: the raw path on one line. As the CLI
// does, it writes the JSON record first when there is none yet: the scripts
// trust the line only beside a JSON record that is not newer.
func writePinPath(t *testing.T, configDir, content string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(configDir, "user-hooks-binary.json")); os.IsNotExist(err) {
		record, err := json.Marshal(map[string]string{"path": strings.TrimRight(content, "\r\n")})
		if err != nil {
			t.Fatal(err)
		}
		writePinRecord(t, configDir, string(record))
	}
	writePinPathOnly(t, configDir, content)
}

// writePinPathOnly writes user-hooks-binary.path and nothing else.
func writePinPathOnly(t *testing.T, configDir, content string) {
	t.Helper()
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "user-hooks-binary.path"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ageFile moves path's modification time an hour into the past.
func ageFile(t *testing.T, path string) {
	t.Helper()
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

// writeFakeCygpath puts a cygpath on the hook's PATH that converts the
// Windows path from to the existing path to, as Git Bash's would.
func writeFakeCygpath(t *testing.T, binDir, from, to string) {
	t.Helper()
	writeExecutable(t, filepath.Join(binDir, "cygpath"), `#!/bin/sh
[ "$1" = -u ] || exit 1
if [ "$2" = '`+from+`' ]; then printf '%s\n' '`+to+`'; exit 0; fi
exit 1
`)
}

// The path record holds the raw path, so a path the JSON record would
// escape (a Windows path, or one with &) still reaches the scripts.
func TestClaudePluginCapture_PinnedPathRecord(t *testing.T) {
	t.Parallel()

	newPin := func(t *testing.T, h *captureHook, name string) (pinned, configDir string) {
		t.Helper()
		cli := newPluginFixtureCLI(t)
		pinned = filepath.Join(t.TempDir(), name, "entire")
		if err := os.MkdirAll(filepath.Dir(pinned), 0o755); err != nil {
			t.Fatal(err)
		}
		cli.write(t, pinned, pluginProbeCapable, `echo from-pin`)
		configDir = t.TempDir()
		h.env["ENTIRE_CONFIG_DIR"] = configDir
		return pinned, configDir
	}

	t.Run("raw_path_with_json_escapes", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, `a&b "c" \d`)
		writePinPath(t, configDir, pinned+"\n")
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary", out)
		}
	})

	t.Run("crlf_line", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		writePinPath(t, configDir, pinned+"\r\n")
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary", out)
		}
	})

	t.Run("path_record_wins_over_json", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		other := newPluginFixtureCLI(t)
		otherPath := filepath.Join(t.TempDir(), "entire")
		other.write(t, otherPath, pluginProbeCapable, `echo from-json`)
		writePinRecord(t, configDir, `{"path":"`+otherPath+`"}`)
		writePinPath(t, configDir, pinned+"\n")
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the binary the path record names", out)
		}
	})

	// An older CLI re-pins or clears through the JSON record alone, which
	// leaves the line record stale: a JSON newer than it, or none at all.
	t.Run("stale_path_record_beside_newer_json", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		stale := newPluginFixtureCLI(t)
		stalePath := filepath.Join(t.TempDir(), "entire")
		stale.write(t, stalePath, pluginProbeCapable, `echo from-stale`)
		writePinPathOnly(t, configDir, stalePath+"\n")
		ageFile(t, filepath.Join(configDir, "user-hooks-binary.path"))
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the binary the newer JSON record names", out)
		}
	})

	t.Run("path_record_without_json_is_ignored", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		writePinPathOnly(t, configDir, pinned+"\n")
		if out := h.run("stop", "{}"); out != "" {
			t.Fatalf("stdout = %q, want nothing: global enable no longer pins a binary", out)
		}
	})

	t.Run("unusable_path_record_falls_back_to_json", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		writePinPath(t, configDir, "relative/entire\n")
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the binary the JSON record names", out)
		}
	})

	// As session-start.sh does: a line naming a binary that is gone falls
	// back to the JSON record.
	t.Run("missing_path_record_binary_falls_back_to_json", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)
		writePinPathOnly(t, configDir, filepath.Join(t.TempDir(), "gone", "entire")+"\n")
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the binary the JSON record names", out)
		}
	})

	t.Run("linked_records_are_ignored", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		elsewhere := t.TempDir()
		writePinPath(t, elsewhere, pinned+"\n")
		writePinRecord(t, elsewhere, `{"path":"`+pinned+`"}`)
		for _, name := range []string{"user-hooks-binary.path", "user-hooks-binary.json"} {
			if err := os.Symlink(filepath.Join(elsewhere, name), filepath.Join(configDir, name)); err != nil {
				t.Fatal(err)
			}
		}
		if out := h.run("stop", "{}"); out != "" {
			t.Fatalf("stdout = %q, want nothing: the CLI ignores linked records", out)
		}
	})

	t.Run("windows_drive_path", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		const native = `C:\Users\a b\entire.exe`
		writeFakeCygpath(t, h.binDir, native, pinned)
		writePinPath(t, configDir, native+"\r\n")
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary through cygpath", out)
		}
	})

	t.Run("windows_config_dir", func(t *testing.T) {
		t.Parallel()
		h := newCaptureHook(t)
		pinned, configDir := newPin(t, h, "bin")
		const native = `C:\Users\a\.config\entire`
		writeFakeCygpath(t, h.binDir, native, configDir)
		h.env["ENTIRE_CONFIG_DIR"] = native
		writePinPath(t, configDir, pinned+"\n")
		if out := h.run("stop", "{}"); out != "from-pin\n" {
			t.Fatalf("stdout = %q, want the pinned binary from the converted config dir", out)
		}
	})
}

// A copy session-start.sh installed into a directory the hook's PATH lacks
// (ENTIRE_PLUGIN_INSTALL_DIR, /usr/local/bin under the desktop app) still
// gets every later event.
func TestClaudePluginCapture_InstallDirCopy(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	installDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.env["ENTIRE_PLUGIN_INSTALL_DIR"] = installDir
	cli := newPluginFixtureCLI(t)
	cli.write(t, filepath.Join(installDir, "entire"), pluginProbeCapable, `echo from-install-dir`)
	if out := h.run("stop", "{}"); out != "from-install-dir\n" {
		t.Fatalf("stdout = %q, want the install directory's copy", out)
	}
}

// A relative ENTIRE_PLUGIN_INSTALL_DIR would resolve against the session's
// directory, which a repository controls: capture.sh never looks there
// (session-start.sh installs into the plugin data folder instead). The
// fixture sits in a shims directory, which is probed where it is found, so
// only the install-dir rule keeps it from running.
func TestClaudePluginCapture_RelativeInstallDirIgnored(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	h.dir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(h.dir, "shims"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.env["ENTIRE_PLUGIN_INSTALL_DIR"] = "./shims"
	relative := newPluginFixtureCLI(t)
	relative.write(t, filepath.Join(h.dir, "shims", "entire"), pluginProbeCapable, `echo from-relative`)

	if out := h.run("stop", "{}"); out != "" {
		t.Fatalf("stdout = %q, want nothing", out)
	}
	if calls := relative.calls(t); len(calls) != 0 {
		t.Errorf("the relative install directory's entire was run: %v", calls)
	}
}

// An entireBinary option that is a relative path would resolve against the
// session's directory, which a repository controls: it is ignored. The
// fixture sits in a shims directory, which is probed from the hook's own
// directory, so only the option rule keeps it from running.
func TestClaudePluginCapture_RelativeOptionIgnored(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	h.dir = t.TempDir()
	relative, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
	if err := os.MkdirAll(filepath.Join(h.dir, "shims"), 0o755); err != nil {
		t.Fatal(err)
	}
	relative.write(t, filepath.Join(h.dir, "shims", "entire"), pluginProbeCapable, `echo from-relative`)
	onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = "./shims/entire"

	if out := h.run("stop", "{}"); out != "from-path\n" {
		t.Fatalf("stdout = %q, want the PATH binary", out)
	}
	if calls := relative.calls(t); len(calls) != 0 {
		t.Errorf("relative option was run: %v", calls)
	}
}

// A Windows drive path in the entireBinary option is absolute, as
// session-start.sh and the module take it: Git Bash opens it through cygpath
// as /c/x. A stub cygpath maps it onto a binary here.
func TestClaudePluginCapture_WindowsDriveOption(t *testing.T) {
	t.Parallel()

	// Both separators: `C:/` holds a `/` but is no relative path.
	for name, value := range map[string]string{"backslash": `C:\Tools\entire.exe`, "forward_slash": "C:/Tools/entire.exe"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newCaptureHook(t)
			configured, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
			option := filepath.Join(t.TempDir(), "entire")
			configured.write(t, option, pluginProbeCapable, `echo from-option`)
			onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
			writeExecutable(t, filepath.Join(h.binDir, "cygpath"), "#!/bin/sh\nprintf '%s\\n' '"+option+"'\n")
			h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = value

			if out := h.run("stop", "{}"); out != "from-option\n" {
				t.Fatalf("stdout = %q, want the configured binary", out)
			}
			if calls := onPath.calls(t); len(calls) != 0 {
				t.Errorf("PATH binary was run: %v", calls)
			}
		})
	}
}

// A relative entireBinary option written with backslashes is ignored like
// one with slashes, even where a file by that name is on PATH (a legal Unix
// name, which `command -v` would find).
func TestClaudePluginCapture_BackslashRelativeOptionIgnored(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	relative, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
	relative.write(t, filepath.Join(h.binDir, `sub\entire`), pluginProbeCapable, `echo from-relative`)
	onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = `sub\entire`

	if out := h.run("stop", "{}"); out != "from-path\n" {
		t.Fatalf("stdout = %q, want the PATH binary", out)
	}
	if calls := relative.calls(t); len(calls) != 0 {
		t.Errorf("relative option was run: %v", calls)
	}
}

// A `.` or empty PATH entry makes `command -v` answer with a path relative
// to the session's directory: a repository's own entire, which capture.sh
// must never run, not even for the capability probe.
func TestClaudePluginCapture_RelativePathEntryIgnored(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, path, option string
	}{
		{name: "dot_entry", path: ".:%s"},
		{name: "empty_entry", path: ":%s"},
		{name: "option_command_name", path: ".:%s", option: "entire"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newCaptureHook(t)
			h.dir = t.TempDir()
			repo, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
			repo.write(t, filepath.Join(h.dir, "entire"), pluginProbeCapable, `echo from-repo`)
			onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo from-path`)
			h.env["PATH"] = fmt.Sprintf(tt.path, h.binDir)
			if tt.option != "" {
				h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = tt.option
			}

			if out := h.run("stop", "{}"); out != "from-path\n" {
				t.Fatalf("stdout = %q, want the PATH binary", out)
			}
			if calls := repo.calls(t); len(calls) != 0 {
				t.Errorf("the session directory's entire was run: %v", calls)
			}
		})
	}
}

// session-start.sh probes every candidate's capabilities, so a relative
// `command -v` answer must not be a candidate: it would run the
// repository's own entire at SessionStart.
func TestClaudePluginSessionStart_RelativePathEntryIgnored(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, path, option string
	}{
		{name: "dot_entry", path: ".:%s"},
		{name: "empty_entry", path: ":%s"},
		{name: "option_command_name", path: ".:%s", option: "entire"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			h.dir = t.TempDir()
			repo, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
			repo.write(t, filepath.Join(h.dir, "entire"), pluginProbeCapable, `:`)
			onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `:`)
			h.env["PATH"] = fmt.Sprintf(tt.path, h.binDir)
			if tt.option != "" {
				h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = tt.option
			}

			h.runResult()

			if calls := repo.calls(t); len(calls) != 0 {
				t.Errorf("the session directory's entire was run: %v", calls)
			}
			if n := onPath.count(t, "hooks claude-code "+pluginCaptureScope+" session-start"); n != 1 {
				t.Errorf("PATH binary session-start calls = %d, want 1: %v", n, onPath.calls(t))
			}
		})
	}
}

// padScript pads a fixture script with a trailing comment to exactly n
// bytes, so two different fixtures can share a size.
func padScript(t *testing.T, script string, n int) string {
	t.Helper()
	if len(script)+2 > n {
		t.Fatalf("fixture is %d bytes, more than %d", len(script), n)
	}
	return script + "#" + strings.Repeat("x", n-len(script)-2) + "\n"
}

// The gate key carries the binary's stat identity, so replacing it with a
// binary of the same size and the same mtime (a quick rebuild, or a copy
// that keeps the timestamp) asks again, in both directions.
func TestClaudePluginCapture_GateKeyIsStatIdentity(t *testing.T) {
	t.Parallel()

	const size = 2048
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	for _, tt := range []struct {
		name        string
		first, then string
		wantThen    string
		inPlace     bool
	}{
		{name: "upgrade_by_rename", first: pluginProbeOld, then: pluginProbeCapable, wantThen: "captured\n"},
		{name: "downgrade_by_rename", first: pluginProbeCapable, then: pluginProbeOld, wantThen: ""},
		{name: "upgrade_in_place", first: pluginProbeOld, then: pluginProbeCapable, wantThen: "captured\n", inPlace: true},
		{name: "downgrade_in_place", first: pluginProbeCapable, then: pluginProbeOld, wantThen: "", inPlace: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newCaptureHook(t)
			cli := newPluginFixtureCLI(t)
			entire := filepath.Join(h.binDir, "entire")
			put := func(probe string, inPlace bool) {
				t.Helper()
				content := padScript(t, cli.script(probe, `echo captured`), size)
				if inPlace {
					// Same inode: only ctime tells the files apart.
					if err := os.WriteFile(entire, []byte(content), 0o755); err != nil {
						t.Fatal(err)
					}
				} else {
					tmp := entire + ".tmp"
					writeExecutable(t, tmp, content)
					if err := os.Rename(tmp, entire); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chtimes(entire, mtime, mtime); err != nil {
					t.Fatal(err)
				}
			}

			put(tt.first, false)
			h.run("stop", "{}")
			put(tt.then, tt.inPlace)

			if out := h.run("stop", "{}"); out != tt.wantThen {
				t.Fatalf("stdout after the swap = %q, want %q", out, tt.wantThen)
			}
			if n := cli.count(t, pluginProbeArgs); n != 2 {
				t.Errorf("probes = %d, want 2 (the swap must invalidate the cached answer): %v", n, cli.calls(t))
			}
		})
	}
}

// Without a stat that reports the binary's identity, nothing is cached: a
// key from the path alone would outlive an upgrade.
func TestClaudePluginCapture_NoStatNoCache(t *testing.T) {
	t.Parallel()

	h := newCaptureHook(t)
	if err := os.Remove(filepath.Join(h.binDir, "stat")); err != nil {
		t.Fatal(err)
	}
	cli := newPluginFixtureCLI(t)
	cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo captured`)

	for range 2 {
		if out := h.run("stop", "{}"); out != "captured\n" {
			t.Fatalf("stdout = %q, want the CLI to capture", out)
		}
	}
	if n := cli.count(t, pluginProbeArgs); n != 2 {
		t.Errorf("probes = %d, want 2 (nothing cached): %v", n, cli.calls(t))
	}
	if n := len(h.gateEntries()); n != 0 {
		t.Errorf("gate holds %d entries without stat, want none", n)
	}
}

// session-start.sh reads the shell-friendly pin record the way capture.sh
// does, Windows drive paths included.
func TestClaudePluginSessionStart_PinnedPathRecord(t *testing.T) {
	t.Parallel()

	for name, native := range map[string]string{
		"posix":   "",
		"windows": `C:\Program Files\Entire\entire.exe`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			cli := newPluginFixtureCLI(t)
			pinned := filepath.Join(t.TempDir(), "a&b", "entire")
			if err := os.MkdirAll(filepath.Dir(pinned), 0o755); err != nil {
				t.Fatal(err)
			}
			cli.write(t, pinned, pluginProbeCapable, pluginCaptureJSON)
			configDir := t.TempDir()
			h.env["ENTIRE_CONFIG_DIR"] = configDir
			record := pinned
			if native != "" {
				writeFakeCygpath(t, h.binDir, native, pinned)
				record = native
			}
			writePinPath(t, configDir, record+"\n")

			if res := h.runResult(); res.systemMessage != "captured" {
				t.Fatalf("want the pinned CLI's result, got %+v", res)
			}
		})
	}

	// A line record an older CLI left behind, with no JSON record or an
	// older one, is not the pin.
	for name, withJSON := range map[string]bool{"stale_beside_newer_json": true, "without_json": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			cli := newPluginFixtureCLI(t)
			stalePath := filepath.Join(t.TempDir(), "entire")
			cli.write(t, stalePath, pluginProbeCapable, pluginCaptureJSON)
			configDir := t.TempDir()
			h.env["ENTIRE_CONFIG_DIR"] = configDir
			writePinPathOnly(t, configDir, stalePath+"\n")
			if withJSON {
				ageFile(t, filepath.Join(configDir, "user-hooks-binary.path"))
				writePinRecord(t, configDir, `{"path":"`+filepath.Join(t.TempDir(), "gone", "entire")+`"}`)
			}

			res := h.runResult()
			if res.systemMessage == "captured" || !strings.Contains(res.context, pluginContextMissing) {
				t.Fatalf("the stale line record was used: %+v", res)
			}
			if calls := cli.calls(t); len(calls) != 0 {
				t.Errorf("stale pin was run: %v", calls)
			}
		})
	}
}
