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
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
)

// The fake uname reports linux/amd64, so every fixture origin serves this.
const pluginTestAsset = "entire_linux_amd64.tar.gz"

const (
	// pluginFixtureEntire answers the capability probe as a CLI with the
	// plugin scope does and prints fixture-entire otherwise.
	pluginFixtureEntire = "#!/bin/sh\n" +
		`if [ "$*" = "` + pluginProbeArgs + `" ]; then printf '%s\n' "` + claudecode.PluginCapabilityToken + ` session-start stop"; exit 0; fi` + "\n" +
		"echo fixture-entire\n"
	// pluginFixtureOldEntire predates the plugin scope: it never prints the
	// capability token.
	pluginFixtureOldEntire = "#!/bin/sh\necho old-entire\n"
	pluginFixtureRemote    = "#!/bin/sh\necho fixture-remote\n"
	pluginContextInstalled = "installed for this session"
	pluginContextUpdated   = "updated for this session"
	pluginContextMissing   = "is not installed"
	pluginContextAvailable = "is available"
	pluginContextTooOld    = "too old for this plugin's session capture"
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
	// dir is the directory the hook runs in ("" for the test's own).
	dir string
	// script is the session-start.sh to run ("" for the plugin's own).
	script string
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
		// The fixture origins are file://, which production refuses.
		"ENTIRE_PLUGIN_TEST_ORIGINS": "1",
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
	return h.runResult().context
}

// pluginHookResult is the hook result session-start.sh printed: the user
// message (set only when the CLI's own result was used) and the model
// context.
type pluginHookResult struct {
	systemMessage string
	context       string
}

// runResult is run returning the whole hook result.
func (h *pluginHook) runResult() pluginHookResult {
	h.t.Helper()
	res, _ := h.runWithStderr()
	return res
}

// pluginSessionStartInput is the hook input the tests send.
const pluginSessionStartInput = `{"session_id":"s","hook_event_name":"SessionStart","source":"startup"}`

// command builds the hook's command with the test's environment.
func (h *pluginHook) command() *exec.Cmd {
	h.t.Helper()
	script := h.script
	if script == "" {
		script = pluginHookPath(h.t)
	}
	cmd := exec.CommandContext(h.t.Context(), "/bin/bash", script)
	cmd.Dir = h.dir
	cmd.Env = make([]string, 0, len(h.env))
	for key, value := range h.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	return cmd
}

// runWithStderr is runResult also returning what the hook wrote to stderr.
func (h *pluginHook) runWithStderr() (pluginHookResult, string) {
	h.t.Helper()

	cmd := h.command()
	cmd.Stdin = strings.NewReader(pluginSessionStartInput)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		h.t.Fatalf("hook failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	return decodePluginHookOutput(h.t, stdout.Bytes(), stderr.String()), stderr.String()
}

func decodePluginHookOutput(t *testing.T, stdout []byte, stderr string) pluginHookResult {
	t.Helper()

	var result struct {
		SystemMessage      string `json:"systemMessage"`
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
	return pluginHookResult{systemMessage: result.SystemMessage, context: ctx}
}

// addEntireOnPath puts a CLI with the plugin scope on PATH that captures
// nothing.
func (h *pluginHook) addEntireOnPath() {
	h.t.Helper()
	writeExecutable(h.t, filepath.Join(h.binDir, "entire"), pluginFixtureEntire)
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
	if len(entries) != 3 {
		h.t.Fatalf("install dir holds %d entries, want only the two binaries and the marker: %v", len(entries), entries)
	}
	h.requireMarker(h.installDir)
}

// requireMarker checks the marker install_cli writes next to a copy it
// installed along with git-remote-entire: the release, the capability token
// and both binaries' sha256.
func (h *pluginHook) requireMarker(dir string) {
	h.t.Helper()
	h.requireMarkerWithHelper(dir, fileSHA256(h.t, filepath.Join(dir, "git-remote-entire")))
}

// requireMarkerWithHelper is requireMarker with the helper_sha256 the marker
// must record: "" for a git-remote-entire the plugin kept.
func (h *pluginHook) requireMarkerWithHelper(dir, helperSHA string) {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, pluginManagedMarker))
	if err != nil {
		h.t.Fatalf("read marker: %v", err)
	}
	marker := string(data)
	for _, want := range []string{
		"requested=",
		"resolved=",
		"capability=" + claudecode.PluginCapabilityToken + "\n",
		"\nsha256=" + fileSHA256(h.t, filepath.Join(dir, "entire")) + "\n",
		"\nhelper_sha256=" + helperSHA + "\n",
	} {
		if !strings.Contains(marker, want) {
			h.t.Errorf("marker missing %q:\n%s", want, marker)
		}
	}
}

// pluginManagedMarker is the file session-start.sh writes next to a copy it
// installed.
const pluginManagedMarker = ".entire-plugin-install"

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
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
	writeExecutable(t, filepath.Join(dataBin, "entire"), pluginFixtureEntire)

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

// A relative ENTIRE_PLUGIN_INSTALL_DIR would depend on the session's
// directory, and the module ignores it: the copy goes to the plugin data
// folder, never to the relative directory, which is not looked in either.
func TestClaudePluginSessionStart_RelativeInstallDirUsesDataFolder(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	h.dir = t.TempDir()
	h.env["ENTIRE_PLUGIN_INSTALL_DIR"] = "bin"
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
	h.installDir = filepath.Join(h.pluginData, "bin")

	ctx := h.run()

	h.requireInstalled()
	if !strings.Contains(ctx, h.installDir+"/entire") {
		t.Fatalf("context does not name the data folder copy:\n%s", ctx)
	}
	if _, err := os.Lstat(filepath.Join(h.dir, "bin")); !os.IsNotExist(err) {
		t.Errorf("installed into the relative directory (err=%v)", err)
	}
	if strings.Contains(h.envFileContent(), ":bin\"") || strings.Contains(h.envFileContent(), ":bin\n") {
		t.Errorf("exported the relative directory onto PATH:\n%s", h.envFileContent())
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
	// sh, cksum, ls and stat serve capture.sh, which session-start.sh runs.
	for _, tool := range []string{"awk", "cat", "chmod", "cksum", "cp", "curl", "cut", "date", "grep", "id", "ln", "ls", "mkdir", "mktemp", "mv", "rm", "sh", "stat", "tar", "tr"} {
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

// Production downloads only from https:// origins: a file:// (or http://)
// origin in ENTIRE_PLUGIN_RELEASE_BASES is ignored without the tests'
// switch, even when it serves a self-consistent release, and the defaults do
// not stand in for it.
func TestClaudePluginSessionStart_NonHTTPSOriginIgnored(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	delete(h.env, "ENTIRE_PLUGIN_TEST_ORIGINS")
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")

	res, stderr := h.runWithStderr()

	h.requireNotInstalled()
	if !strings.Contains(res.context, "automatic install failed") {
		t.Errorf("context does not report the failed install:\n%s", res.context)
	}
	if n := strings.Count(stderr, "not https://"); n != 1 {
		t.Errorf("stderr reports the ignored origin %d times, want once:\n%s", n, stderr)
	}
}

// runHeldOpen runs the hook with the input on a pipe whose writer stays
// open, as a caller that never closes stdin would, and requires it to finish
// on its own.
func (h *pluginHook) runHeldOpen() pluginHookResult {
	h.t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = w.Close() })
	if _, err := w.WriteString(pluginSessionStartInput + "\n"); err != nil {
		h.t.Fatal(err)
	}
	cmd := h.command()
	cmd.Stdin = r
	// A process left reading stdin keeps the output pipes open after the
	// hook is killed; stop waiting for them.
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	_ = r.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			h.t.Fatalf("hook failed: %v\nstderr:\n%s", err, stderr.String())
		}
	case <-time.After(20 * time.Second):
		if err := cmd.Process.Kill(); err != nil {
			h.t.Logf("kill hook: %v", err)
		}
		waitErr := <-done
		h.t.Fatalf("hook still running with stdin held open (%v)\nstderr:\n%s", waitErr, stderr.String())
	}
	return decodePluginHookOutput(h.t, stdout.Bytes(), stderr.String())
}

// The hook never waits for stdin to close: the CLI reads the one JSON value
// it needs from the inherited stdin, and without a CLI nothing reads it.
func TestClaudePluginSessionStart_StdinHeldOpen(t *testing.T) {
	t.Parallel()

	t.Run("cli_reads_the_input", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		cli := newPluginFixtureCLI(t)
		cli.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, pluginCaptureJSON)

		res := h.runHeldOpen()

		if res.systemMessage != "captured" {
			t.Errorf("want the CLI's result, got %+v", res)
		}
		if got, _ := cli.file(t, "stdin"); got != pluginSessionStartInput {
			t.Errorf("CLI stdin = %q, want the hook input", got)
		}
	})

	t.Run("no_cli", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		if ctx := h.runHeldOpen().context; !strings.Contains(ctx, pluginContextMissing) {
			t.Errorf("context does not report the missing CLI:\n%s", ctx)
		}
	})
}

// seedManagedCopy puts content at dir/entire as a copy session-start.sh
// installed for requested, marker included.
func seedManagedCopy(t *testing.T, dir, content, requested string) string {
	t.Helper()
	return seedManagedPair(t, dir, content, pluginFixtureRemote, requested)
}

// seedManagedPair is seedManagedCopy with helper as the git-remote-entire
// the plugin installed beside it.
func seedManagedPair(t *testing.T, dir, content, helper, requested string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "entire")
	writeExecutable(t, path, content)
	helperPath := filepath.Join(dir, "git-remote-entire")
	writeExecutable(t, helperPath, helper)
	marker := fmt.Sprintf("requested=%s\nresolved=%s\ncapability=%s\nsha256=%s\nhelper_sha256=%s\n",
		requested, requested, claudecode.PluginCapabilityToken, fileSHA256(t, path), fileSHA256(t, helperPath))
	if err := os.WriteFile(filepath.Join(dir, pluginManagedMarker), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeRefreshStamp records the plugin's last install attempt age ago.
func (h *pluginHook) writeRefreshStamp(age time.Duration) {
	h.t.Helper()
	stamp := fmt.Sprintf("%d\n", time.Now().Add(-age).Unix())
	if err := os.WriteFile(filepath.Join(h.pluginData, "cli-refresh-at"), []byte(stamp), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func requireFileContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("%s changed to %q, want %q", path, data, want)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s is no longer executable (err=%v)", path, err)
	}
}

// requireUpdated checks that path now holds the release fixture's entire,
// marked as the plugin's.
func (h *pluginHook) requireUpdated(path, ctx string) {
	h.t.Helper()
	requireFileContent(h.t, path, pluginFixtureEntire)
	h.requireMarker(filepath.Dir(path))
	if !strings.Contains(ctx, pluginContextUpdated) || strings.Contains(ctx, pluginContextTooOld) {
		h.t.Errorf("context does not report the update:\n%s", ctx)
	}
}

// A copy the plugin installed is kept current: reinstalled when it is too
// old for session capture, when ENTIRE_PLUGIN_CLI_VERSION moves away from
// the release it was installed for, and for the latest release once a week.
func TestClaudePluginSessionStart_ManagedCopyIsUpdated(t *testing.T) {
	t.Parallel()

	t.Run("legacy_plugin_data_copy_too_old", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		h.env["ENTIRE_PLUGIN_AUTO_INSTALL"] = "1"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
		dataBin := filepath.Join(h.pluginData, "bin")
		if err := os.MkdirAll(dataBin, 0o755); err != nil {
			t.Fatal(err)
		}
		// A copy from before the marker existed: the plugin data folder
		// is the plugin's own, so it still counts as managed.
		writeExecutable(t, filepath.Join(dataBin, "entire"), pluginFixtureOldEntire)

		h.requireUpdated(filepath.Join(dataBin, "entire"), h.run())
	})

	t.Run("marked_copy_too_old", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
		path := seedManagedCopy(t, h.installDir, pluginFixtureOldEntire, "latest")

		h.requireUpdated(path, h.run())
	})

	t.Run("changed_version_pin", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
		h.writeRefreshStamp(0)
		// Capable, but installed for another release.
		path := seedManagedCopy(t, h.installDir, pluginFixtureEntire+"# v1.0.0\n", "v1.0.0")

		ctx := h.run()

		h.requireUpdated(path, ctx)
		marker, err := os.ReadFile(filepath.Join(h.installDir, pluginManagedMarker))
		if err != nil || !strings.Contains(string(marker), "requested=v1.2.3\n") {
			t.Errorf("marker does not record the new release (err=%v):\n%s", err, marker)
		}
	})

	t.Run("weekly_check_of_latest", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
		h.writeRefreshStamp(8 * 24 * time.Hour)
		path := seedManagedCopy(t, h.installDir, pluginFixtureEntire+"# older\n", "latest")

		h.requireUpdated(path, h.run())
	})
}

// A managed copy that is not due, or whose update fails, stays exactly as
// it was, and binaries the plugin did not install are never replaced.
func TestClaudePluginSessionStart_CopyIsKept(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		// setup seeds the binary and returns its path and the context
		// the run must report.
		setup func(t *testing.T, h *pluginHook) (path, wantContext string)
	}{
		{name: "latest_checked_recently", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			h.writeRefreshStamp(time.Hour)
			return seedManagedCopy(t, h.installDir, pluginFixtureEntire+"# current\n", "latest"), pluginContextAvailable
		}},
		{name: "too_old_retried_within_a_day", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			h.writeRefreshStamp(time.Hour)
			return seedManagedCopy(t, h.installDir, pluginFixtureOldEntire, "latest"), pluginContextTooOld
		}},
		{name: "pinned_release_is_too_old", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			// Reinstalling the same pinned release would fetch the same
			// binary.
			h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "v1.0.0"
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.0.0", "")
			return seedManagedCopy(t, h.installDir, pluginFixtureOldEntire, "v1.0.0"), pluginContextTooOld
		}},
		{name: "update_download_fails", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			return seedManagedCopy(t, h.installDir, pluginFixtureOldEntire, "latest"), pluginContextTooOld
		}},
		{name: "update_checksum_mismatch", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", strings.Repeat("ab", 32))
			return seedManagedCopy(t, h.installDir, pluginFixtureOldEntire, "latest"), pluginContextTooOld
		}},
		{name: "unmarked_binary", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			if err := os.MkdirAll(h.installDir, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(h.installDir, "entire")
			writeExecutable(t, path, pluginFixtureOldEntire)
			return path, pluginContextTooOld
		}},
		{name: "marker_for_another_binary", setup: func(t *testing.T, h *pluginHook) (string, string) {
			t.Helper()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			path := seedManagedCopy(t, h.installDir, pluginFixtureEntire, "latest")
			// Something else replaced the plugin's copy since.
			writeExecutable(t, path, pluginFixtureOldEntire)
			return path, pluginContextTooOld
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.env["PATH"] = h.installDir + ":" + h.binDir
			path, wantContext := tt.setup(t, h)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			ctx := h.run()

			requireFileContent(t, path, string(before))
			if !strings.Contains(ctx, wantContext) || strings.Contains(ctx, pluginContextUpdated) {
				t.Errorf("context = %q, want %q and no update", ctx, wantContext)
			}
		})
	}
}

// session-start.sh resolves the binary in capture.sh's order: a capable pin
// gets the SessionStart, and the PATH entire is never run.
func TestClaudePluginSessionStart_PinWinsOverPath(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	onPath, pin := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
	onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, `echo '{"systemMessage":"from-path"}'`)
	pinned := filepath.Join(t.TempDir(), "entire")
	pin.write(t, pinned, pluginProbeCapable, pluginCaptureJSON)
	configDir := t.TempDir()
	h.env["ENTIRE_CONFIG_DIR"] = configDir
	writePinRecord(t, configDir, `{"path":"`+pinned+`"}`)

	res := h.runResult()

	if res.systemMessage != "captured" {
		t.Fatalf("want the pinned CLI's result, got %+v", res)
	}
	if calls := onPath.calls(t); len(calls) != 0 {
		t.Errorf("PATH binary was run: %v", calls)
	}
}

// session-start.sh ignores a relative entireBinary option as capture.sh
// does, even one in a shims directory, which is probed where it is found.
func TestClaudePluginSessionStart_RelativeOptionIgnored(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	h.dir = t.TempDir()
	relative, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
	if err := os.MkdirAll(filepath.Join(h.dir, "shims"), 0o755); err != nil {
		t.Fatal(err)
	}
	relative.write(t, filepath.Join(h.dir, "shims", "entire"), pluginProbeCapable, pluginCaptureJSON)
	onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, pluginCaptureJSON)
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = "./shims/entire"

	if res := h.runResult(); res.systemMessage != "captured" {
		t.Fatalf("want the PATH CLI's result, got %+v", res)
	}
	if calls := relative.calls(t); len(calls) != 0 {
		t.Errorf("relative option was run: %v", calls)
	}
}

// session-start.sh takes a Windows drive path in the entireBinary option as
// absolute, as capture.sh does: Git Bash opens it through cygpath as /c/x. A
// stub cygpath maps it onto a binary here.
func TestClaudePluginSessionStart_WindowsDriveOption(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	configured, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
	option := filepath.Join(t.TempDir(), "entire")
	configured.write(t, option, pluginProbeCapable, pluginCaptureJSON)
	onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, pluginCaptureJSON)
	writeExecutable(t, filepath.Join(h.binDir, "cygpath"), "#!/bin/sh\nprintf '%s\\n' '"+option+"'\n")
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = `C:\Tools\entire.exe`

	if res := h.runResult(); res.systemMessage != "captured" {
		t.Fatalf("want the configured CLI's result, got %+v", res)
	}
	if calls := onPath.calls(t); len(calls) != 0 {
		t.Errorf("PATH binary was run: %v", calls)
	}
}

// session-start.sh ignores a relative entireBinary option written with
// backslashes, as capture.sh does, even where a file by that name is on PATH.
func TestClaudePluginSessionStart_BackslashRelativeOptionIgnored(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	relative, onPath := newPluginFixtureCLI(t), newPluginFixtureCLI(t)
	relative.write(t, filepath.Join(h.binDir, `sub\entire`), pluginProbeCapable, pluginCaptureJSON)
	onPath.write(t, filepath.Join(h.binDir, "entire"), pluginProbeCapable, pluginCaptureJSON)
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = `sub\entire`

	if res := h.runResult(); res.systemMessage != "captured" {
		t.Fatalf("want the PATH CLI's result, got %+v", res)
	}
	if calls := relative.calls(t); len(calls) != 0 {
		t.Errorf("relative option was run: %v", calls)
	}
}

// A copy installed into a directory the hook's PATH lacks
// (ENTIRE_PLUGIN_INSTALL_DIR here, /usr/local/bin under the desktop app) is
// found again by later sessions: they report it available, not freshly
// installed, and keep it current.
func TestClaudePluginSessionStart_OffPathCopyIsFoundAgain(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	cli := newPluginFixtureCLI(t)
	origin := func(ref string) string {
		return writePluginReleaseOriginWith(t, ref, "", func(archivePath string) {
			writeInstallerArchive(t, archivePath, map[string]string{
				"entire":            cli.script(pluginProbeCapable, pluginCaptureJSON),
				"git-remote-entire": pluginFixtureRemote,
			})
		})
	}
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = origin("latest")
	if res := h.runResult(); !strings.Contains(res.context, pluginContextInstalled) {
		t.Fatalf("first session did not install: %+v", res)
	}

	// No origin now: a second session must not need one.
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = "file://" + filepath.Join(t.TempDir(), "no-origin")
	res := h.runResult()
	if res.systemMessage != "captured" || !strings.Contains(res.context, pluginContextAvailable) {
		t.Fatalf("second session did not find the installed copy: %+v", res)
	}
	if env, _ := cli.file(t, "env"); env != "fresh=0 context=set\n" {
		t.Errorf("CLI environment = %q, want no fresh install", env)
	}

	h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "v9.9.9"
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = origin("v9.9.9")
	if res := h.runResult(); !strings.Contains(res.context, pluginContextUpdated) {
		t.Fatalf("a changed ENTIRE_PLUGIN_CLI_VERSION did not update the copy: %+v", res)
	}
	marker, err := os.ReadFile(filepath.Join(h.installDir, pluginManagedMarker))
	if err != nil || !strings.Contains(string(marker), "requested=v9.9.9\n") {
		t.Errorf("marker does not record the new release (err=%v):\n%s", err, marker)
	}
}

// A copy installed into a directory that holds other tools goes last on the
// Bash tool's PATH, so none of those tools moves ahead of the user's own.
func TestClaudePluginSessionStart_SharedInstallDirIsAppended(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t).cloud()
	h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
	if err := os.MkdirAll(h.installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(h.installDir, "python3"), "#!/bin/sh\necho install-dir-python\n")

	if ctx := h.run(); !strings.Contains(ctx, pluginContextInstalled) {
		t.Fatalf("did not install:\n%s", ctx)
	}
	env := h.envFileContent()
	if want := `export PATH="$PATH":` + h.installDir + "\n"; !strings.Contains(env, want) {
		t.Errorf("env file missing %q:\n%s", want, env)
	}
	if strings.Contains(env, "export PATH="+h.installDir) {
		t.Errorf("env file puts the shared install directory first:\n%s", env)
	}
}

// requireShellRunsManagedCopy checks that `entire` in Claude's shell runs
// bin, a managed copy, through the plugin's link directory: another entire
// earlier on PATH must not win.
func (h *pluginHook) requireShellRunsManagedCopy(bin, wantOutput string) {
	h.t.Helper()
	linkDir := filepath.Join(h.pluginData, "pinned-bin")
	resolved, output := h.shellEntire()
	if resolved != filepath.Join(linkDir, "entire") || output != wantOutput {
		h.t.Errorf("shell commands resolve entire to %q printing %q, want %s printing %q", resolved, output, filepath.Join(linkDir, "entire"), wantOutput)
	}
	if target, err := os.Readlink(filepath.Join(linkDir, "entire")); err != nil || target != bin {
		h.t.Errorf("%s/entire links to %q (err=%v), want %s", linkDir, target, err, bin)
	}
}

// A managed copy the entireBinary option selects, in a directory PATH lists
// after another entire, reaches Claude's shell commands through the link
// directory, whether the session finds it as it is or updates it.
func TestClaudePluginSessionStart_ManagedCopyBehindAnotherEntire(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*pluginHook, string) {
		t.Helper()
		h := newPluginHook(t)
		// A shared directory (another tool beside the copy) that PATH lists
		// after the one holding the other entire.
		managed := seedManagedCopy(t, h.installDir, pluginFixtureEntire, "v1.0.0")
		writeExecutable(t, filepath.Join(h.installDir, "python3"), "#!/bin/sh\necho install-dir-python\n")
		writeExecutable(t, filepath.Join(h.binDir, "entire"), "#!/bin/sh\necho other-entire\n")
		h.env["PATH"] = h.binDir + ":" + h.installDir
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = managed
		return h, managed
	}

	t.Run("found", func(t *testing.T) {
		t.Parallel()
		h, managed := setup(t)

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the CLI:\n%s", ctx)
		}
		h.requireShellRunsManagedCopy(managed, "fixture-entire\n")
	})

	t.Run("updated", func(t *testing.T) {
		t.Parallel()
		h, managed := setup(t)
		h.cloud()
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "v9.9.9"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v9.9.9", "")

		if res := h.runResult(); !strings.Contains(res.context, pluginContextUpdated) {
			t.Fatalf("did not update the copy: %+v", res)
		}
		h.requireShellRunsManagedCopy(managed, "fixture-entire\n")
	})
}

// An update to a release that keeps failing is not retried on every session
// start: each attempt can spend most of the download budget.
func TestClaudePluginSessionStart_FailedUpdateIsNotRetriedEverySession(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	h.env["ENTIRE_PLUGIN_AUTO_INSTALL"] = "1"
	dataBin := filepath.Join(h.pluginData, "bin")
	if err := os.MkdirAll(dataBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Capable, but from before the marker: installed for an unrecorded
	// release, so an update for latest is due. No origin serves one.
	writeExecutable(t, filepath.Join(dataBin, "entire"), pluginFixtureEntire)
	const attempt = "updating the Entire CLI"

	if _, stderr := h.runWithStderr(); !strings.Contains(stderr, attempt) {
		t.Fatalf("first session made no update attempt:\n%s", stderr)
	}
	if _, stderr := h.runWithStderr(); strings.Contains(stderr, attempt) {
		t.Fatalf("second session retried the failed update:\n%s", stderr)
	}
	h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "v1.2.3"
	if _, stderr := h.runWithStderr(); !strings.Contains(stderr, attempt) {
		t.Fatalf("a newly requested release was not tried:\n%s", stderr)
	}
}

// A pin recorded through the plugin's own link directory (global enable run
// from a Bash tool command, which finds that link first on PATH) must not
// make the next session link the binary to itself.
func TestClaudePluginSessionStart_PinThroughPluginLinkIsNotRelinked(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	cli := newPluginFixtureCLI(t)
	pinnedDir := t.TempDir()
	pinnedBin := filepath.Join(pinnedDir, "entire")
	cli.write(t, pinnedBin, pluginProbeCapable, pluginCaptureJSON)
	writeExecutable(t, filepath.Join(pinnedDir, "git-remote-entire"), pluginFixtureRemote)
	linkDir := filepath.Join(h.pluginData, "pinned-bin")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"entire", "git-remote-entire"} {
		if err := os.Symlink(filepath.Join(pinnedDir, name), filepath.Join(linkDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	configDir := t.TempDir()
	h.env["ENTIRE_CONFIG_DIR"] = configDir
	writePinRecord(t, configDir, `{"path":"`+filepath.Join(linkDir, "entire")+`"}`)

	for range 2 {
		if res := h.runResult(); res.systemMessage != "captured" {
			t.Fatalf("want the pinned CLI's result, got %+v", res)
		}
	}
	for _, name := range []string{"entire", "git-remote-entire"} {
		target, err := os.Readlink(filepath.Join(linkDir, name))
		if err != nil || target != filepath.Join(pinnedDir, name) {
			t.Errorf("%s now links to %q (err=%v), want %s", name, target, err, filepath.Join(pinnedDir, name))
		}
	}
	if env := h.envFileContent(); !strings.Contains(env, "export PATH="+linkDir+`:"$PATH"`) {
		t.Errorf("env file does not put the link directory on PATH:\n%s", env)
	}
}

// A git-remote-entire the plugin did not install is never replaced: not one
// it finds beside a first install (a standalone helper from a CI recipe),
// and not one put in place of the plugin's own since. entire is installed
// or updated alone, and the marker records no helper, so later updates keep
// it too. A helper the plugin installed is still updated with entire.
func TestClaudePluginSessionStart_ForeignHelperIsKept(t *testing.T) {
	t.Parallel()

	const foreignHelper = "#!/bin/sh\necho standalone-helper\n"
	const keptLog = "keeping "

	t.Run("first_install_beside_standalone_helper", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
		if err := os.MkdirAll(h.installDir, 0o755); err != nil {
			t.Fatal(err)
		}
		helper := filepath.Join(h.installDir, "git-remote-entire")
		writeExecutable(t, helper, foreignHelper)

		res, stderr := h.runWithStderr()

		if !strings.Contains(res.context, pluginContextInstalled) {
			t.Fatalf("did not install entire:\n%s", res.context)
		}
		requireFileContent(t, filepath.Join(h.installDir, "entire"), pluginFixtureEntire)
		requireFileContent(t, helper, foreignHelper)
		h.requireMarkerWithHelper(h.installDir, "")
		if !strings.Contains(stderr, keptLog+helper) {
			t.Errorf("stderr does not report the kept helper:\n%s", stderr)
		}

		// A later update of the plugin's entire still keeps it.
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "v1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOriginWith(t, "v1.2.3", "", func(archivePath string) {
			writeInstallerArchive(t, archivePath, map[string]string{
				"entire":            pluginFixtureEntire + "# v1.2.3\n",
				"git-remote-entire": pluginFixtureRemote,
			})
		})
		if ctx := h.run(); !strings.Contains(ctx, pluginContextUpdated) {
			t.Fatalf("did not update entire:\n%s", ctx)
		}
		requireFileContent(t, filepath.Join(h.installDir, "entire"), pluginFixtureEntire+"# v1.2.3\n")
		requireFileContent(t, helper, foreignHelper)
		h.requireMarkerWithHelper(h.installDir, "")
	})

	t.Run("replaced_since_install", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
		path := seedManagedPair(t, h.installDir, pluginFixtureEntire+"# v1.0.0\n", pluginFixtureRemote+"# v1.0.0\n", "v1.0.0")
		helper := filepath.Join(h.installDir, "git-remote-entire")
		writeExecutable(t, helper, foreignHelper)

		res, stderr := h.runWithStderr()

		requireFileContent(t, path, pluginFixtureEntire)
		requireFileContent(t, helper, foreignHelper)
		h.requireMarkerWithHelper(h.installDir, "")
		if !strings.Contains(res.context, pluginContextUpdated) {
			t.Errorf("context does not report the update:\n%s", res.context)
		}
		if !strings.Contains(stderr, keptLog+helper) {
			t.Errorf("stderr does not report the kept helper:\n%s", stderr)
		}
	})

	t.Run("own_helper_is_updated", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
		path := seedManagedPair(t, h.installDir, pluginFixtureEntire+"# v1.0.0\n", pluginFixtureRemote+"# v1.0.0\n", "v1.0.0")

		h.requireUpdated(path, h.run())
		requireFileContent(t, filepath.Join(h.installDir, "git-remote-entire"), pluginFixtureRemote)
	})
}

// shimPluginHookTool replaces tool on the hook's PATH with a script that
// fails when its argument line ("$*") matches the shell case pattern, and
// runs the real tool otherwise.
func (h *pluginHook) shimPluginHookTool(tool, pattern string) {
	h.t.Helper()
	realTool := systemTool(h.t, tool)
	link := filepath.Join(h.binDir, tool)
	if err := os.Remove(link); err != nil {
		h.t.Fatal(err)
	}
	writeExecutable(h.t, link, "#!/bin/sh\n"+
		"case \"$*\" in "+pattern+") echo '"+tool+": simulated failure' >&2; exit 1 ;; esac\n"+
		"exec '"+realTool+"' \"$@\"\n")
}

// systemTool finds tool in /bin or /usr/bin before PATH: a wrapper earlier
// on the developer's PATH that runs "the next tool on PATH" would find the
// shim again and loop.
func systemTool(t *testing.T, tool string) string {
	t.Helper()
	for _, dir := range []string{"/bin", "/usr/bin"} {
		path := filepath.Join(dir, tool)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	path, err := exec.LookPath(tool)
	if err != nil {
		t.Fatalf("find %s: %v", tool, err)
	}
	return path
}

// unshimPluginHookTool puts the real tool back on the hook's PATH.
func (h *pluginHook) unshimPluginHookTool(tool string) {
	h.t.Helper()
	realTool := systemTool(h.t, tool)
	link := filepath.Join(h.binDir, tool)
	if err := os.Remove(link); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Symlink(realTool, link); err != nil {
		h.t.Fatal(err)
	}
}

// moveOntoPattern is a shimPluginHookTool pattern matching an mv onto path.
func moveOntoPattern(path string) string {
	return `*" ` + path + `"`
}

// A failure while placing the new pair leaves the old pair and its marker
// exactly as they were: both binaries are staged before either moves, and
// the helper is put back when entire cannot follow it.
func TestClaudePluginSessionStart_FailedPlacementKeepsPair(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		shim func(h *pluginHook)
	}{
		{name: "copy_of_entire_fails", shim: func(h *pluginHook) {
			// The disk fills up while entire is staged, before the helper is.
			h.shimPluginHookTool("cp", "*/x/entire\" \"*")
		}},
		{name: "copy_of_helper_fails", shim: func(h *pluginHook) {
			// entire is staged already: its staged copy must go too.
			h.shimPluginHookTool("cp", "*/x/git-remote-entire\" \"*")
		}},
		{name: "backup_of_helper_fails", shim: func(h *pluginHook) {
			const backup = `*".git-remote-entire.entire-plugin.old."*`
			h.shimPluginHookTool("ln", backup)
			h.shimPluginHookTool("cp", `"-p "`+backup)
		}},
		{name: "move_of_helper_fails", shim: func(h *pluginHook) {
			h.shimPluginHookTool("mv", moveOntoPattern(filepath.Join(h.installDir, "git-remote-entire")))
		}},
		{name: "move_of_entire_fails", shim: func(h *pluginHook) {
			h.shimPluginHookTool("mv", moveOntoPattern(filepath.Join(h.installDir, "entire")))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.env["PATH"] = h.installDir + ":" + h.binDir
			h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
			const oldEntire, oldHelper = pluginFixtureEntire + "# v1.0.0\n", pluginFixtureRemote + "# v1.0.0\n"
			seedManagedPair(t, h.installDir, oldEntire, oldHelper, "v1.0.0")
			markerPath := filepath.Join(h.installDir, pluginManagedMarker)
			marker, err := os.ReadFile(markerPath)
			if err != nil {
				t.Fatal(err)
			}
			tt.shim(h)

			res, stderr := h.runWithStderr()

			requireFileContent(t, filepath.Join(h.installDir, "entire"), oldEntire)
			requireFileContent(t, filepath.Join(h.installDir, "git-remote-entire"), oldHelper)
			if got, err := os.ReadFile(markerPath); err != nil || string(got) != string(marker) {
				t.Errorf("marker changed to %q (err=%v), want %q", got, err, marker)
			}
			entries, err := os.ReadDir(h.installDir)
			if err != nil || len(entries) != 3 {
				t.Errorf("install dir holds %v (err=%v), want only the pair and the marker", entries, err)
			}
			if strings.Contains(res.context, pluginContextUpdated) {
				t.Errorf("context reports an update:\n%s", res.context)
			}
			if !strings.Contains(stderr, "update failed; keeping the existing copy at "+filepath.Join(h.installDir, "entire")+" and git-remote-entire beside it") ||
				strings.Contains(stderr, "new release's") {
				t.Errorf("stderr does not report the kept pair:\n%s", stderr)
			}
		})
	}
}

// When entire cannot follow the new helper into place, the helper the
// directory had is put back, or the new one removed when it had none; a new
// helper that cannot be taken back out stays recorded as the plugin's, so
// the next update replaces it. The log says which of these happened.
func TestClaudePluginSessionStart_FailedPlacementRestoresHelper(t *testing.T) {
	t.Parallel()

	// A managed copy whose helper is gone: the new helper goes back out when
	// entire cannot follow it, and the log names no helper beside the copy.
	t.Run("move_of_entire_fails_without_helper", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
		const oldEntire = pluginFixtureEntire + "# v1.0.0\n"
		path := seedManagedPair(t, h.installDir, oldEntire, pluginFixtureRemote+"# v1.0.0\n", "v1.0.0")
		helper := filepath.Join(h.installDir, "git-remote-entire")
		if err := os.Remove(helper); err != nil {
			t.Fatal(err)
		}
		h.shimPluginHookTool("mv", moveOntoPattern(path))

		_, stderr := h.runWithStderr()

		requireFileContent(t, path, oldEntire)
		if _, err := os.Lstat(helper); !os.IsNotExist(err) {
			t.Errorf("git-remote-entire was left in place (err=%v)", err)
		}
		if !strings.Contains(stderr, "update failed; keeping the existing copy at "+path+"\n") ||
			strings.Contains(stderr, "beside it") {
			t.Errorf("stderr does not report the kept copy alone:\n%s", stderr)
		}
	})

	// When even putting the old helper back fails, the log says the helper
	// is now the new release's rather than claiming the pair was kept.
	t.Run("restore_of_helper_fails", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
		const oldEntire = pluginFixtureEntire + "# v1.0.0\n"
		seedManagedPair(t, h.installDir, oldEntire, pluginFixtureRemote+"# v1.0.0\n", "v1.0.0")
		h.shimPluginHookTool("mv", moveOntoPattern(filepath.Join(h.installDir, "entire"))+`|*".git-remote-entire.entire-plugin.old."*`)

		_, stderr := h.runWithStderr()

		requireFileContent(t, filepath.Join(h.installDir, "entire"), oldEntire)
		requireFileContent(t, filepath.Join(h.installDir, "git-remote-entire"), pluginFixtureRemote)
		if !strings.Contains(stderr, "cannot restore the previous git-remote-entire") ||
			!strings.Contains(stderr, "git-remote-entire beside it is now the new release's") {
			t.Errorf("stderr does not report the replaced helper:\n%s", stderr)
		}
		// The stranded helper is still the plugin's: the next update, once
		// placing works again, replaces it with entire.
		h.requireMarkerWithHelper(h.installDir, fileSHA256(t, filepath.Join(h.installDir, "git-remote-entire")))
		h.unshimPluginHookTool("mv")
		if err := os.Remove(filepath.Join(h.pluginData, "cli-refresh-failed")); err != nil {
			t.Fatal(err)
		}
		const nextEntire, nextHelper = pluginFixtureEntire + "# v1.2.4\n", pluginFixtureRemote + "# v1.2.4\n"
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.4"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOriginWith(t, "v1.2.4", "", func(archivePath string) {
			writeInstallerArchive(t, archivePath, map[string]string{"entire": nextEntire, "git-remote-entire": nextHelper})
		})
		res, stderr := h.runWithStderr()
		if !strings.Contains(res.context, pluginContextUpdated) {
			t.Fatalf("did not update entire:\n%s\n%s", res.context, stderr)
		}
		requireFileContent(t, filepath.Join(h.installDir, "entire"), nextEntire)
		requireFileContent(t, filepath.Join(h.installDir, "git-remote-entire"), nextHelper)
		h.requireMarker(h.installDir)
	})

	// A new helper that cannot be taken back out (no old one to restore) is
	// recorded as the plugin's too, and the log does not claim a restore.
	t.Run("new_helper_cannot_be_removed", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["PATH"] = h.installDir + ":" + h.binDir
		h.env["ENTIRE_PLUGIN_CLI_VERSION"] = "1.2.3"
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "v1.2.3", "")
		const oldEntire = pluginFixtureEntire + "# v1.0.0\n"
		path := seedManagedPair(t, h.installDir, oldEntire, pluginFixtureRemote+"# v1.0.0\n", "v1.0.0")
		helper := filepath.Join(h.installDir, "git-remote-entire")
		if err := os.Remove(helper); err != nil {
			t.Fatal(err)
		}
		h.shimPluginHookTool("mv", moveOntoPattern(path))
		h.shimPluginHookTool("rm", `"-f `+helper+`"`)

		_, stderr := h.runWithStderr()

		requireFileContent(t, path, oldEntire)
		requireFileContent(t, helper, pluginFixtureRemote)
		if !strings.Contains(stderr, "cannot remove the new git-remote-entire from "+h.installDir) ||
			strings.Contains(stderr, "cannot restore the previous") ||
			!strings.Contains(stderr, "beside it is now the new release's") {
			t.Errorf("stderr does not report the stranded helper:\n%s", stderr)
		}
		marker, err := os.ReadFile(filepath.Join(h.installDir, pluginManagedMarker))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"requested=v1.0.0\n", "\nsha256=" + fileSHA256(t, path) + "\n", "\nhelper_sha256=" + fileSHA256(t, helper) + "\n"} {
			if !strings.Contains(string(marker), want) {
				t.Errorf("marker missing %q:\n%s", want, marker)
			}
		}
	})

	// On a first install there is no old helper to put back: the new one is
	// removed again, so a failed install leaves nothing behind.
	t.Run("first_install_move_of_entire_fails", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t).cloud()
		h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
		h.shimPluginHookTool("mv", moveOntoPattern(filepath.Join(h.installDir, "entire")))

		ctx := h.run()

		h.requireNotInstalled()
		if entries, err := os.ReadDir(h.installDir); err != nil || len(entries) != 0 {
			t.Errorf("install dir holds %v (err=%v), want nothing", entries, err)
		}
		if !strings.Contains(ctx, "automatic install failed") {
			t.Errorf("context does not report the failed install:\n%s", ctx)
		}
	})
}

// shellEntire sources the hook's env file the way Claude Code does before
// each Bash tool command, in a shell whose PATH is the hook's own, and
// returns where `entire` resolves there and what running it prints ("" for
// both when it does not resolve).
func (h *pluginHook) shellEntire() (resolved, output string) {
	h.t.Helper()
	cmd := exec.CommandContext(h.t.Context(), "/bin/sh", "-c",
		`[ ! -f "$1" ] || . "$1" || exit 1; command -v entire || exit 0; entire`, "sh", h.envFile)
	cmd.Env = []string{"PATH=" + h.env["PATH"], "HOME=" + h.home}
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("source env file: %v\n%s", err, out)
	}
	resolved, output, _ = strings.Cut(string(out), "\n")
	return resolved, output
}

// writeFixtureEntireIn writes the fixture entire into dir, creating dir,
// and returns its path.
func writeFixtureEntireIn(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "entire")
	writeExecutable(t, bin, pluginFixtureEntire)
	return bin
}

// requireShellRunsThroughLink checks that `entire` in Claude's shell
// commands is the plugin's link to bin, in a link directory holding only
// the marker and that link, and that bin's own directory is not on PATH.
func (h *pluginHook) requireShellRunsThroughLink(bin string) {
	h.t.Helper()
	linkDir := filepath.Join(h.pluginData, "pinned-bin")
	resolved, output := h.shellEntire()
	if resolved != filepath.Join(linkDir, "entire") || output != "fixture-entire\n" {
		h.t.Errorf("shell commands resolve entire to %q printing %q, want %s printing fixture-entire", resolved, output, filepath.Join(linkDir, "entire"))
	}
	if target, err := os.Readlink(filepath.Join(linkDir, "entire")); err != nil || target != bin {
		h.t.Errorf("%s/entire links to %q (err=%v), want %s", linkDir, target, err, bin)
	}
	requirePinnedBinMarker(h.t, linkDir)
	if env := h.envFileContent(); strings.Contains(env, filepath.Dir(bin)) {
		h.t.Errorf("env file puts %s's own directory on PATH:\n%s", bin, env)
	}
}

// The binary the plugin finds reaches Claude's shell commands as `entire`
// whenever `entire` on PATH is not already that binary: an absolute
// entireBinary option off PATH, and an entire in the install directory the
// plugin did not install, are linked into the plugin's link directory, never
// exposed through their own directory, whose other tools would then shadow
// the user's. A binary PATH already runs gets no export at all.
func TestClaudePluginSessionStart_FoundBinaryReachesShellCommands(t *testing.T) {
	t.Parallel()

	// offPathOption is an absolute entireBinary option in a directory the
	// hook's PATH lacks, beside a tool that must not reach PATH.
	offPathOption := func(t *testing.T, h *pluginHook) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "my tools")
		option := writeFixtureEntireIn(t, dir)
		writeExecutable(t, filepath.Join(dir, "python3"), "#!/bin/sh\necho option-dir-python\n")
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = option
		return option
	}

	t.Run("absolute_option_off_path", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		option := offPathOption(t, h)

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the configured CLI:\n%s", ctx)
		}
		h.requireShellRunsThroughLink(option)
	})

	t.Run("absolute_option_ahead_of_another_entire_on_path", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		option := offPathOption(t, h)
		writeExecutable(t, filepath.Join(h.binDir, "entire"), "#!/bin/sh\necho path-entire\n")

		h.run()
		h.requireShellRunsThroughLink(option)
	})

	// A git-remote-entire linked for an earlier session's binary goes when
	// the binary found now has none beside it.
	t.Run("earlier_helper_link_goes", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		first := filepath.Join(t.TempDir(), "first")
		writeFixtureEntireIn(t, first)
		writeExecutable(t, filepath.Join(first, "git-remote-entire"), pluginFixtureRemote)
		h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = filepath.Join(first, "entire")
		h.run()
		linkDir := filepath.Join(h.pluginData, "pinned-bin")
		if target, err := os.Readlink(filepath.Join(linkDir, "git-remote-entire")); err != nil || target != filepath.Join(first, "git-remote-entire") {
			t.Fatalf("first session linked git-remote-entire to %q (err=%v)", target, err)
		}

		option := offPathOption(t, h)
		h.run()
		h.requireShellRunsThroughLink(option)
		if _, err := os.Lstat(filepath.Join(linkDir, "git-remote-entire")); !os.IsNotExist(err) {
			t.Errorf("kept the earlier binary's git-remote-entire (err=%v)", err)
		}
	})

	t.Run("unmanaged_copy_in_install_dir", func(t *testing.T) {
		t.Parallel()
		h := newPluginHook(t)
		installed := writeFixtureEntireIn(t, h.installDir)

		if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
			t.Fatalf("context does not report the install directory's CLI:\n%s", ctx)
		}
		h.requireShellRunsThroughLink(installed)
		if strings.Contains(h.envFileContent(), "ENTIRE_NO_AUTO_UPDATE") {
			t.Errorf("a CLI the plugin did not install got ENTIRE_NO_AUTO_UPDATE")
		}
	})

	for name, setup := range map[string]func(t *testing.T, h *pluginHook){
		"on_path": func(t *testing.T, h *pluginHook) {
			t.Helper()
			h.addEntireOnPath()
		},
		"option_naming_the_path_binary": func(t *testing.T, h *pluginHook) {
			t.Helper()
			h.addEntireOnPath()
			h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = filepath.Join(h.binDir, "entire")
		},
		"option_behind_a_path_link": func(t *testing.T, h *pluginHook) {
			t.Helper()
			option := writeFixtureEntireIn(t, t.TempDir())
			if err := os.Symlink(option, filepath.Join(h.binDir, "entire")); err != nil {
				t.Fatal(err)
			}
			h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = option
		},
	} {
		t.Run("already_run_by_path_"+name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t)
			setup(t, h)

			if ctx := h.run(); !strings.Contains(ctx, pluginContextAvailable) {
				t.Fatalf("context does not report the CLI:\n%s", ctx)
			}
			if env := h.envFileContent(); strings.Contains(env, "PATH") {
				t.Errorf("env file changes PATH for a binary PATH already runs:\n%s", env)
			}
			if _, err := os.Lstat(filepath.Join(h.pluginData, "pinned-bin")); !os.IsNotExist(err) {
				t.Errorf("pinned-bin exists (err=%v)", err)
			}
		})
	}

	// Where ln -s makes a copy (MSYS's default) or fails, nothing is linked
	// and nothing goes on PATH: a copy would go stale, and global enable
	// would pin it. The note names the binary's path instead, and the
	// directory of the git-remote-entire beside it when there is one, which
	// `entire://` remotes need.
	for name, ln := range map[string]string{
		"ln_copies": `#!/bin/sh
if [ "$1" = -s ]; then exec cp "$2" "$3"; fi
exec /bin/ln "$@"
`,
		"ln_fails": `#!/bin/sh
if [ "$1" = -s ]; then exit 1; fi
exec /bin/ln "$@"
`,
	} {
		for _, withHelper := range []bool{false, true} {
			subtest := "no_symlinks_" + name
			if withHelper {
				subtest += "_with_helper"
			}
			t.Run(subtest, func(t *testing.T) {
				t.Parallel()
				h := newPluginHook(t)
				option := offPathOption(t, h)
				dir := filepath.Dir(option)
				if withHelper {
					writeExecutable(t, filepath.Join(dir, "git-remote-entire"), pluginFixtureRemote)
				}
				if err := os.Remove(filepath.Join(h.binDir, "ln")); err != nil {
					t.Fatal(err)
				}
				writeExecutable(t, filepath.Join(h.binDir, "ln"), ln)

				ctx := h.run()

				if want := "It is `" + option + "`, which your shell commands do not find as `entire`"; !strings.Contains(ctx, want) {
					t.Errorf("context does not name the binary's path (%q):\n%s", want, ctx)
				}
				helperHint := "The one beside that binary is in `" + dir + "`: start commands that use such remotes (`entire repo clone` included) with `PATH=\"" + dir + ":$PATH\"`."
				if got := strings.Contains(ctx, helperHint); got != withHelper {
					t.Errorf("context names the helper's directory = %v, want %v (%q):\n%s", got, withHelper, helperHint, ctx)
				}
				if env := h.envFileContent(); strings.Contains(env, "PATH") {
					t.Errorf("env file changes PATH:\n%s", env)
				}
				if _, err := os.Lstat(filepath.Join(h.pluginData, "pinned-bin", "entire")); !os.IsNotExist(err) {
					t.Errorf("pinned-bin holds an entire (err=%v)", err)
				}
			})
		}
	}
}

// A directory at the install target, or a link to one, is refused before
// anything moves: mv would otherwise put the new binary inside it and
// succeed, reporting a CLI that cannot run. A git-remote-entire already
// there does not make that directory count as another session's finished
// install.
func TestClaudePluginSessionStart_DirectoryAtInstallTargetInstallsNothing(t *testing.T) {
	t.Parallel()

	for name, setup := range map[string]func(t *testing.T, h *pluginHook) string{
		"directory": func(t *testing.T, h *pluginHook) string {
			t.Helper()
			target := filepath.Join(h.installDir, "entire")
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			return target
		},
		"link_to_directory": func(t *testing.T, h *pluginHook) string {
			t.Helper()
			target := t.TempDir()
			if err := os.MkdirAll(h.installDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(h.installDir, "entire")); err != nil {
				t.Fatal(err)
			}
			return target
		},
		"directory_beside_a_helper": func(t *testing.T, h *pluginHook) string {
			t.Helper()
			target := filepath.Join(h.installDir, "entire")
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			writeExecutable(t, filepath.Join(h.installDir, "git-remote-entire"), "#!/bin/sh\necho old-remote\n")
			return target
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			target := setup(t, h)
			helper := filepath.Join(h.installDir, "git-remote-entire")
			helperBefore, helperErr := os.ReadFile(helper)

			ctx := h.run()

			if !strings.Contains(ctx, "automatic install failed") {
				t.Errorf("context does not report the failed install:\n%s", ctx)
			}
			if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
				t.Errorf("%s holds %v (err=%v), want it left empty", target, entries, err)
			}
			helperAfter, err := os.ReadFile(helper)
			if helperErr != nil {
				if !os.IsNotExist(err) {
					t.Errorf("installed git-remote-entire beside the refused entire (err=%v)", err)
				}
			} else if err != nil || string(helperAfter) != string(helperBefore) {
				t.Errorf("git-remote-entire changed to %q (err=%v), want %q", helperAfter, err, helperBefore)
			}
			if _, err := os.Lstat(filepath.Join(h.installDir, pluginManagedMarker)); !os.IsNotExist(err) {
				t.Errorf("wrote the install marker (err=%v)", err)
			}
		})
	}
}

// A directory at the plugin's link name is never replaced by moving the new
// link inside it: the link fails, nothing is exported, and the note names
// the binary's own path.
func TestClaudePluginSessionStart_DirectoryAtLinkNameIsNotExported(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	option := writeFixtureEntireIn(t, filepath.Join(t.TempDir(), "tools"))
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = option
	linkDir := filepath.Join(h.pluginData, "pinned-bin")
	target := filepath.Join(linkDir, "entire")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := h.run()

	if !strings.Contains(ctx, "It is `"+option+"`, which your shell commands do not find as `entire`") {
		t.Errorf("context does not name the binary's path:\n%s", ctx)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Errorf("%s holds %v (err=%v), want it left empty", target, entries, err)
	}
	if env := h.envFileContent(); strings.Contains(env, linkDir) {
		t.Errorf("env file exports the link directory:\n%s", env)
	}
}

// An earlier session's link whose target has since become a directory is
// replaced, not moved into: the link directory holds only the plugin's own
// links, so the state clears itself.
func TestClaudePluginSessionStart_StaleLinkToDirectoryIsReplaced(t *testing.T) {
	t.Parallel()

	h := newPluginHook(t)
	option := writeFixtureEntireIn(t, filepath.Join(t.TempDir(), "tools"))
	h.env["CLAUDE_PLUGIN_OPTION_ENTIREBINARY"] = option
	linkDir := filepath.Join(h.pluginData, "pinned-bin")
	stale := t.TempDir()
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stale, filepath.Join(linkDir, "entire")); err != nil {
		t.Fatal(err)
	}

	h.run()

	h.requireShellRunsThroughLink(option)
	if entries, err := os.ReadDir(stale); err != nil || len(entries) != 0 {
		t.Errorf("%s holds %v (err=%v), want it left empty", stale, entries, err)
	}
}

// A directory (or a link to one) at the install marker is never written
// into: the marker write fails, its temporary file goes, and the log says
// the copy will not be updated. That holds both after an install and when
// recording a helper a failed placement stranded.
func TestClaudePluginSessionStart_DirectoryAtMarkerIsNotWrittenInto(t *testing.T) {
	t.Parallel()

	markerTargets := map[string]func(t *testing.T, h *pluginHook) string{
		"directory": func(t *testing.T, h *pluginHook) string {
			t.Helper()
			target := filepath.Join(h.installDir, pluginManagedMarker)
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			return target
		},
		"link_to_directory": func(t *testing.T, h *pluginHook) string {
			t.Helper()
			target := t.TempDir()
			if err := os.MkdirAll(h.installDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(h.installDir, pluginManagedMarker)); err != nil {
				t.Fatal(err)
			}
			return target
		},
	}
	requireMarkerUntouched := func(t *testing.T, h *pluginHook, target string, want []string) {
		t.Helper()
		if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
			t.Errorf("%s holds %v (err=%v), want it left empty", target, entries, err)
		}
		entries, err := os.ReadDir(h.installDir)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("install dir holds %v, want %v (no temporary marker left behind)", got, want)
		}
	}

	for name, setup := range markerTargets {
		t.Run("install/"+name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			target := setup(t, h)

			_, stderr := h.runWithStderr()

			entire := filepath.Join(h.installDir, "entire")
			requireFileContent(t, entire, pluginFixtureEntire)
			requireFileContent(t, filepath.Join(h.installDir, "git-remote-entire"), pluginFixtureRemote)
			if !strings.Contains(stderr, "cannot mark "+entire+" as installed by the plugin; it will not be updated") {
				t.Errorf("stderr does not report the unmarked copy:\n%s", stderr)
			}
			requireMarkerUntouched(t, h, target, []string{pluginManagedMarker, "entire", "git-remote-entire"})
		})

		t.Run("stranded_helper/"+name, func(t *testing.T) {
			t.Parallel()
			h := newPluginHook(t).cloud()
			h.env["ENTIRE_PLUGIN_RELEASE_BASES"] = writePluginReleaseOrigin(t, "latest", "")
			target := setup(t, h)
			helper := filepath.Join(h.installDir, "git-remote-entire")
			h.shimPluginHookTool("mv", moveOntoPattern(filepath.Join(h.installDir, "entire")))
			h.shimPluginHookTool("rm", `"-f `+helper+`"`)

			_, stderr := h.runWithStderr()

			requireFileContent(t, helper, pluginFixtureRemote)
			if !strings.Contains(stderr, "cannot remove the new git-remote-entire from "+h.installDir) {
				t.Errorf("stderr does not report the stranded helper:\n%s", stderr)
			}
			requireMarkerUntouched(t, h, target, []string{pluginManagedMarker, "git-remote-entire"})
		})
	}
}
