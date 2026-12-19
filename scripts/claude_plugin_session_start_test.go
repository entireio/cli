//go:build !windows

package scripts_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The fake uname reports linux/amd64, so every fixture origin serves this.
const pluginTestAsset = "entire_linux_amd64.tar.gz"

const (
	pluginFixtureEntire    = "#!/bin/sh\necho fixture-entire\n"
	pluginFixtureRemote    = "#!/bin/sh\necho fixture-remote\n"
	pluginContextInstalled = "installed for this session"
	pluginContextMissing   = "is not installed"
	pluginContextAvailable = "is available"
	pluginContextNetwork   = "cannot reach Entire"
)

// pluginHook runs plugins/claude-code/scripts/session-start.sh in a sandbox:
// its own HOME, plugin data, env file, install dir and TMPDIR, and a PATH that
// holds only the tools the script needs, so a real entire on the developer's
// machine is never found.
type pluginHook struct {
	t          *testing.T
	home       string
	binDir     string
	pluginData string
	envFile    string
	installDir string
	env        map[string]string
}

func newPluginHook(t *testing.T) *pluginHook {
	t.Helper()

	h := &pluginHook{
		t:          t,
		home:       t.TempDir(),
		binDir:     t.TempDir(),
		pluginData: t.TempDir(),
		installDir: filepath.Join(t.TempDir(), "bin"),
	}
	h.envFile = filepath.Join(t.TempDir(), "claude-env")
	linkPluginHookTools(t, h.binDir)
	writeExecutable(t, filepath.Join(h.binDir, "uname"), `#!/bin/sh
case "$1" in
    -s) printf '%s\n' Linux ;;
    -m) printf '%s\n' x86_64 ;;
esac
`)
	h.env = map[string]string{
		"HOME":                       h.home,
		"PATH":                       h.binDir,
		"TMPDIR":                     t.TempDir(),
		"CLAUDE_PLUGIN_DATA":         h.pluginData,
		"CLAUDE_ENV_FILE":            h.envFile,
		"ENTIRE_PLUGIN_INSTALL_DIR":  h.installDir,
		"ENTIRE_PLUGIN_NETCHECK_URL": "",
		// Unreachable unless a test supplies an origin, so a stray download
		// can never reach the internet.
		"ENTIRE_PLUGIN_RELEASE_BASES": "file://" + filepath.Join(t.TempDir(), "no-origin"),
	}
	if os.Geteuid() == 0 {
		// Like the CLI, the hook takes root's home from passwd, not HOME, so
		// as root only an explicit config dir keeps it off the real one.
		h.env["ENTIRE_CONFIG_DIR"] = filepath.Dir(h.homeConfigPath())
	}
	return h
}

func (h *pluginHook) cloud() *pluginHook {
	h.env["CLAUDE_CODE_REMOTE"] = "true"
	return h
}

// run executes the hook, requires exit 0 and exactly one JSON hook result on
// stdout, and returns its additionalContext.
func (h *pluginHook) run() string {
	h.t.Helper()

	cmd := exec.CommandContext(h.t.Context(), "/bin/bash", pluginHookPath(h.t))
	cmd.Env = make([]string, 0, len(h.env))
	for key, value := range h.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdin = strings.NewReader(`{"session_id":"s","hook_event_name":"SessionStart","source":"startup"}`)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		h.t.Fatalf("hook failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	return decodePluginHookOutput(h.t, stdout.Bytes(), stderr.String())
}

func decodePluginHookOutput(t *testing.T, stdout []byte, stderr string) string {
	t.Helper()

	var result struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		t.Fatalf("stdout is not a hook result: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	rest, err := io.ReadAll(dec.Buffered())
	if err != nil {
		t.Fatalf("read rest of stdout: %v", err)
	}
	if strings.TrimSpace(string(rest)) != "" || bytes.Count(stdout, []byte("\n")) != 1 {
		t.Fatalf("stdout must be exactly one JSON object on one line:\n%s", stdout)
	}
	if result.HookSpecificOutput.HookEventName != "SessionStart" {
		t.Fatalf("hookEventName = %q, want SessionStart", result.HookSpecificOutput.HookEventName)
	}
	ctx := result.HookSpecificOutput.AdditionalContext
	for _, want := range []string{"entire agent-help", "entire repo create", "/entire login"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("context missing %q:\n%s", want, ctx)
		}
	}
	return ctx
}

func (h *pluginHook) addEntireOnPath() {
	h.t.Helper()
	writeExecutable(h.t, filepath.Join(h.binDir, "entire"), "#!/bin/sh\nexit 0\n")
}

func (h *pluginHook) requireNotInstalled() {
	h.t.Helper()
	for _, name := range []string{"entire", "git-remote-entire"} {
		if _, err := os.Lstat(filepath.Join(h.installDir, name)); !os.IsNotExist(err) {
			h.t.Fatalf("%s was installed (err=%v)", name, err)
		}
	}
}

func (h *pluginHook) requireInstalled() {
	h.t.Helper()
	for name, want := range map[string]string{
		"entire":            "fixture-entire\n",
		"git-remote-entire": "fixture-remote\n",
	} {
		path := filepath.Join(h.installDir, name)
		info, err := os.Stat(path)
		if err != nil {
			h.t.Fatalf("installed %s: %v", name, err)
		}
		if info.Mode().Perm() != 0o755 {
			h.t.Fatalf("%s mode = %v, want 0755", name, info.Mode().Perm())
		}
		out, err := exec.CommandContext(h.t.Context(), path).Output()
		if err != nil || string(out) != want {
			h.t.Fatalf("run installed %s: %q, %v", name, out, err)
		}
	}
	entries, err := os.ReadDir(h.installDir)
	if err != nil {
		h.t.Fatalf("read install dir: %v", err)
	}
	if len(entries) != 2 {
		h.t.Fatalf("install dir holds %d entries, want only the two binaries: %v", len(entries), entries)
	}
}

func (h *pluginHook) envFileContent() string {
	h.t.Helper()
	data, err := os.ReadFile(h.envFile)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		h.t.Fatalf("read env file: %v", err)
	}
	return string(data)
}

func (h *pluginHook) homeConfigPath() string {
	return filepath.Join(h.home, ".config", "entire", "config.json")
}

// writePluginReleaseOrigin lays out a file:// release origin serving the
// fixture archive and checksums.txt under <base>/<ref>/ and returns base.
// A non-empty checksum replaces the archive's real one.
func writePluginReleaseOrigin(t *testing.T, ref, checksum string) string {
	t.Helper()

	return writePluginReleaseOriginWith(t, ref, checksum, func(archivePath string) {
		writeInstallerArchive(t, archivePath, map[string]string{
			"entire":            pluginFixtureEntire,
			"git-remote-entire": pluginFixtureRemote,
			"README.md":         "not installed\n",
		})
	})
}

// writePluginReleaseOriginWith is writePluginReleaseOrigin with the archive
// written by writeArchive.
func writePluginReleaseOriginWith(t *testing.T, ref, checksum string, writeArchive func(archivePath string)) string {
	t.Helper()

	base := t.TempDir()
	dir := filepath.Join(base, ref)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create origin: %v", err)
	}
	archivePath := filepath.Join(dir, pluginTestAsset)
	writeArchive(archivePath)
	if checksum == "" {
		data, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		checksum = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	checksums := fmt.Sprintf("%064x  entire_darwin_arm64.tar.gz\n%s  %s\n", 0, checksum, pluginTestAsset)
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(checksums), 0o644); err != nil {
		t.Fatalf("write checksums: %v", err)
	}
	return "file://" + base
}

func TestClaudePluginSessionStart_LocalMissingGivesInstallGuidance(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	// A working origin proves the local hook declines to install, rather
	// than failing to.
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")

	ctx := h.run()

	h.requireNotInstalled()
	for _, want := range []string{pluginContextMissing, "https://entire.com/install.sh", "brew install --cask entireio/tap/entire", "https://docs.entire.io/cli/installation"} {
		if !strings.Contains(ctx, want) {
			t.Errorf("context missing %q:\n%s", want, ctx)
		}
	}
	if _, err := os.Stat(h.homeConfigPath()); !os.IsNotExist(err) {
		t.Errorf("local session touched config.json (err=%v)", err)
	}
	if got := h.envFileContent(); got != "" {
		t.Errorf("local session wrote the env file:\n%s", got)
	}
}

func TestClaudePluginSessionStart_CloudInstallsVerifiedRelease(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")

	ctx := h.run()

	h.requireInstalled()
	if !strings.Contains(ctx, pluginContextInstalled) {
		t.Errorf("context does not report the install:\n%s", ctx)
	}
	env := h.envFileContent()
	for _, want := range []string{
		"export ENTIRE_NO_AUTO_UPDATE=1\n",
		"export PATH=" + h.installDir + `:"$PATH"` + "\n",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("env file missing %q:\n%s", want, env)
		}
	}

	// A second session in the same VM finds the binary and adds nothing twice.
	h.env["PATH"] = h.installDir + ":" + h.binDir
	ctx = h.run()
	if !strings.Contains(ctx, pluginContextAvailable) {
		t.Errorf("second session did not find the installed CLI:\n%s", ctx)
	}
	if got := h.envFileContent(); got != env {
		t.Errorf("second session changed the env file:\n%s\nwant:\n%s", got, env)
	}
}

func TestClaudePluginSessionStart_PinnedVersion(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
	h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "v1.2.3"

	if ctx := h.run(); !strings.Contains(ctx, pluginContextInstalled) {
		t.Fatalf("pinned install failed:\n%s", ctx)
	}
	h.requireInstalled()
}

func TestClaudePluginSessionStart_ChecksumMismatchInstallsNothing(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	bad := writePluginReleaseOrigin(t, "latest", strings.Repeat("ab", 32))
	good := writePluginReleaseOrigin(t, "latest", "")
	// A mismatch stops the chain: the healthy second origin is not tried.
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = bad + " " + good

	ctx := h.run()

	h.requireNotInstalled()
	for _, want := range []string{pluginContextMissing, "checksum"} {
		if !strings.Contains(ctx, want) {
			t.Errorf("context missing %q:\n%s", want, ctx)
		}
	}
	if strings.Contains(h.envFileContent(), "ENTIRE_NO_AUTO_UPDATE") {
		t.Errorf("failed install exported ENTIRE_NO_AUTO_UPDATE")
	}
}

func TestClaudePluginSessionStart_FallsBackToNextOrigin(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	missing := "file://" + filepath.Join(t.TempDir(), "absent")
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = missing + " " + writePluginReleaseOrigin(t, "latest", "")

	if ctx := h.run(); !strings.Contains(ctx, pluginContextInstalled) {
		t.Fatalf("second origin was not used:\n%s", ctx)
	}
	h.requireInstalled()
}

func TestClaudePluginSessionStart_AllOriginsFail(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()

	ctx := h.run()

	h.requireNotInstalled()
	if !strings.Contains(ctx, "automatic install failed") {
		t.Fatalf("context does not report the failed install:\n%s", ctx)
	}
	// The cloud usually blocks entire.com, so its install script is no
	// remedy there; the domains the plugin downloads from are.
	if !strings.Contains(ctx, "github.com") || strings.Contains(ctx, "install.sh") {
		t.Errorf("cloud failure does not point at the download domains:\n%s", ctx)
	}
}

func TestClaudePluginSessionStart_SymlinkMemberInstallsNothing(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	// An absolute target that exists, so only the symlink check refuses it.
	target := filepath.Join(t.TempDir(), "elsewhere")
	writeExecutable(t, target, pluginFixtureEntire)
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOriginWith(t, "latest", "", func(archivePath string) {
		writePluginSymlinkArchive(t, archivePath, target)
	})

	ctx := h.run()

	h.requireNotInstalled()
	if !strings.Contains(ctx, "automatic install failed") {
		t.Fatalf("context does not report the refused install:\n%s", ctx)
	}
}

// writePluginSymlinkArchive writes a release archive whose entire is a
// symlink to target rather than a regular file.
func writePluginSymlinkArchive(t *testing.T, path, target string) {
	t.Helper()

	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, header := range []*tar.Header{
		{Name: "git-remote-entire", Mode: 0o755, Size: int64(len(pluginFixtureRemote))},
		{Name: "entire", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: target},
	} {
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatalf("write %s header: %v", header.Name, err)
		}
		if header.Typeflag != tar.TypeSymlink {
			if _, err := tarWriter.Write([]byte(pluginFixtureRemote)); err != nil {
				t.Fatalf("write %s content: %v", header.Name, err)
			}
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("close tar archive: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("close gzip archive: %v", err)
	}
	if err := os.WriteFile(path, archive.Bytes(), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}
}

func TestClaudePluginSessionStart_CloudTokenStore(t *testing.T) {
	t.Parallel()

	t.Run("absent_config_is_created", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.addEntireOnPath()

		h.run()

		requireFileTokenStoreConfig(t, h.homeConfigPath())
		if strings.Contains(h.envFileContent(), "ENTIRE_TOKEN_STORE") {
			t.Errorf("exported ENTIRE_TOKEN_STORE although config.json selects it")
		}
	})

	t.Run("config_dir_override", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.addEntireOnPath()
		configDir := filepath.Join(t.TempDir(), "entire-config")
		h.env["ENTIRE_CONFIG_DIR"] = configDir

		h.run()

		requireFileTokenStoreConfig(t, filepath.Join(configDir, "config.json"))
		if _, err := os.Stat(h.homeConfigPath()); !os.IsNotExist(err) {
			t.Errorf("wrote HOME config despite ENTIRE_CONFIG_DIR (err=%v)", err)
		}
	})

	t.Run("relative_config_dir_exports_env", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.addEntireOnPath()
		h.env["ENTIRE_CONFIG_DIR"] = "relative/config"

		h.run()

		if !strings.Contains(h.envFileContent(), "export ENTIRE_TOKEN_STORE=file\n") {
			t.Errorf("relative ENTIRE_CONFIG_DIR did not export ENTIRE_TOKEN_STORE:\n%s", h.envFileContent())
		}
	})

	for _, tt := range []struct {
		name       string
		content    string
		wantExport bool
	}{
		{name: "existing_config_without_token_store", content: `{"no_auto_update":true}` + "\n", wantExport: true},
		{name: "existing_config_with_token_store", content: `{"token_store":"keyring"}` + "\n", wantExport: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.addEntireOnPath()
			if err := os.MkdirAll(filepath.Dir(h.homeConfigPath()), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(h.homeConfigPath(), []byte(tt.content), 0o644); err != nil {
				t.Fatal(err)
			}

			h.run()

			got, err := os.ReadFile(h.homeConfigPath())
			if err != nil || string(got) != tt.content {
				t.Errorf("config.json changed to %q (err=%v), want %q", got, err, tt.content)
			}
			exported := strings.Contains(h.envFileContent(), "export ENTIRE_TOKEN_STORE=file\n")
			if exported != tt.wantExport {
				t.Errorf("ENTIRE_TOKEN_STORE exported = %v, want %v:\n%s", exported, tt.wantExport, h.envFileContent())
			}
		})
	}
}

func requireFileTokenStoreConfig(t *testing.T, path string) {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("config.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil || cfg["token_store"] != "file" || len(cfg) != 1 {
		t.Fatalf("config.json = %s (err=%v), want only token_store=file", data, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("config.json mode = %v, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("config dir mode = %v, want 0700", dirInfo.Mode().Perm())
	}
}

func TestClaudePluginSessionStart_ExistingCLISkipsDownload(t *testing.T) {
	t.Parallel()

	// The default origins in newPluginHook are unreachable, so any download
	// attempt would turn the context into a failed install.
	h := newPluginHook(t).cloud()
	h.addEntireOnPath()

	ctx := h.run()

	h.requireNotInstalled()
	if !strings.Contains(ctx, pluginContextAvailable) || strings.Contains(ctx, pluginContextMissing) {
		t.Fatalf("context does not report the existing CLI:\n%s", ctx)
	}
	if strings.Contains(h.envFileContent(), "ENTIRE_NO_AUTO_UPDATE") {
		t.Errorf("a CLI the plugin did not install got ENTIRE_NO_AUTO_UPDATE")
	}
}

func TestClaudePluginSessionStart_PluginDataCLIIsUsed(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	dataBin := filepath.Join(h.pluginData, "bin")
	if err := os.MkdirAll(dataBin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(dataBin, "entire"), "#!/bin/sh\nexit 0\n")

	ctx := h.run()

	if !strings.Contains(ctx, pluginContextAvailable) {
		t.Fatalf("context does not report the plugin-data CLI:\n%s", ctx)
	}
	env := h.envFileContent()
	for _, want := range []string{"export PATH=" + dataBin + `:"$PATH"` + "\n", "export ENTIRE_NO_AUTO_UPDATE=1\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("env file missing %q:\n%s", want, env)
		}
	}

	// A later SessionStart (resume, clear, compact) with the same env file
	// appends nothing it already holds.
	h.run()
	if got := h.envFileContent(); got != env {
		t.Errorf("second run changed the env file:\n%s\nwant:\n%s", got, env)
	}
}

func TestClaudePluginSessionStart_LocalNeverTouchesConfig(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	h.addEntireOnPath()
	// Even a probe that would report Entire blocked is not run locally.
	h.env["ENTIRE_PLUGIN_NETCHECK_URL"] = "file://" + filepath.Join(t.TempDir(), "absent")

	ctx := h.run()

	if _, err := os.Stat(filepath.Join(h.home, ".config")); !os.IsNotExist(err) {
		t.Errorf("local session created config (err=%v)", err)
	}
	if got := h.envFileContent(); got != "" {
		t.Errorf("local session wrote the env file:\n%s", got)
	}
	if strings.Contains(ctx, pluginContextNetwork) {
		t.Errorf("local session ran the network check:\n%s", ctx)
	}
}

func TestClaudePluginSessionStart_CloudNetworkCheck(t *testing.T) {
	t.Parallel()

	reachable := filepath.Join(t.TempDir(), "auth")
	if err := os.WriteFile(reachable, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		url         string
		wantBlocked bool
	}{
		{name: "blocked", url: "file://" + filepath.Join(t.TempDir(), "absent"), wantBlocked: true},
		{name: "reachable", url: "file://" + reachable, wantBlocked: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.addEntireOnPath()
			h.env["ENTIRE_PLUGIN_NETCHECK_URL"] = tt.url

			ctx := h.run()

			if got := strings.Contains(ctx, pluginContextNetwork); got != tt.wantBlocked {
				t.Fatalf("network note present = %v, want %v:\n%s", got, tt.wantBlocked, ctx)
			}
			if tt.wantBlocked && !strings.Contains(ctx, "*.entire.io") {
				t.Errorf("network note does not name the domains to allow:\n%s", ctx)
			}
		})
	}
}

func TestClaudePluginSessionStart_JSONEscaping(t *testing.T) {
	t.Parallel()

	// An install dir with a quote, backslash and tab reaches the context
	// through the install path and must still decode as JSON.
	h := newPluginHook(t).cloud()
	h.installDir = filepath.Join(t.TempDir(), "odd \"dir\" \\ \tbin")
	h.env["ENTIRE_PLUGIN_INSTALL_DIR"] = h.installDir
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")

	ctx := h.run()

	h.requireInstalled()
	if !strings.Contains(ctx, h.installDir+"/entire") {
		t.Fatalf("context lost the escaped install path:\n%s", ctx)
	}
}

// linkPluginHookTools symlinks the external commands session-start.sh uses
// into dir, so PATH can be exactly dir.
func linkPluginHookTools(t *testing.T, dir string) {
	t.Helper()

	link := func(tool string) bool {
		path, err := exec.LookPath(tool)
		if err != nil {
			return false
		}
		if err := os.Symlink(path, filepath.Join(dir, tool)); err != nil {
			t.Fatalf("link %s: %v", tool, err)
		}
		return true
	}
	for _, tool := range []string{"awk", "cat", "chmod", "cp", "curl", "cut", "grep", "id", "mkdir", "mktemp", "mv", "rm", "tar", "tr"} {
		if !link(tool) {
			t.Fatalf("session-start.sh needs %s, which is not on PATH", tool)
		}
	}
	// gzip serves GNU tar's -z; flock and getent exist only on Linux.
	for _, tool := range []string{"flock", "getent", "gzip"} {
		link(tool)
	}
	sha256sum, shasum := link("sha256sum"), link("shasum")
	if !sha256sum && !shasum {
		t.Fatal("session-start.sh needs sha256sum or shasum")
	}
}

func pluginHookPath(t *testing.T) string {
	t.Helper()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate plugin hook test file")
	}
	return filepath.Join(filepath.Dir(filename), "..", "plugins", "claude-code", "scripts", "session-start.sh")
}
