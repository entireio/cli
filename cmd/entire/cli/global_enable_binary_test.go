package cli

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
)

// writeFakeEntire writes an executable `entire` script into dir (created)
// that reports version as `entire --version` does, and returns its path.
func writeFakeEntire(t *testing.T, dir, version string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, entireBinaryName)
	script := "#!/bin/sh\necho 'Entire CLI " + version + "'\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

// pinTestHookBinary makes `entire enable --global` in this test pin a fake
// `entire`, rather than refuse the test binary as a temporary build, and makes
// status and doctor judge it as this binary's version without the
// temp-directory rule. Returns the fake's path. Process-global: callers do
// not run in parallel.
func pinTestHookBinary(t *testing.T) string {
	t.Helper()
	binary := writeFakeEntire(t, filepath.Join(t.TempDir(), "Entire Bin"), versioninfo.Version)
	oldSelect, oldPlaces, oldProbe := selectGlobalHookBinary, hookBinaryPlacesNow, probeHookBinaryVersion
	selectGlobalHookBinary = func(context.Context) (string, error) { return binary, nil }
	hookBinaryPlacesNow = func() hookBinaryPlaces { return hookBinaryPlaces{} }
	probeHookBinaryVersion = func(context.Context, string) (string, error) { return versioninfo.Version, nil }
	t.Cleanup(func() {
		selectGlobalHookBinary, hookBinaryPlacesNow, probeHookBinaryVersion = oldSelect, oldPlaces, oldProbe
	})
	return binary
}

// pinUserHooksForTest records a fake binary (see pinTestHookBinary) as the
// one user-level hooks run, as `entire enable --global` would.
func pinUserHooksForTest(t *testing.T) string {
	t.Helper()
	binary := pinTestHookBinary(t)
	require.NoError(t, agent.SetUserHookBinary(context.Background(), binary))
	return binary
}

// installLayout builds a directory standing in for an install, with the real
// binary at realRel and symlinks to it at each of links (relative to the
// root), and returns the root.
func installLayout(t *testing.T, realRel string, links ...string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	binary := filepath.Join(root, realRel)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755))
	for _, link := range links {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(link)), 0o755))
		require.NoError(t, os.Symlink(filepath.Join(root, realRel), filepath.Join(root, link)))
	}
	return root
}

// The binary pinned is the stable entry point the user installed: the PATH
// entry that resolves to the running binary (a Homebrew or Nix profile
// symlink, not the versioned file behind it), else the running binary as the
// OS reports it. Temporary builds and version-manager installs are refused,
// and so is a binary a hook command cannot carry.
func TestSelectHookBinary(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks and shell-script binaries")
	}
	type layout struct {
		self   string
		onPath []string
		places hookBinaryPlaces
	}
	for _, tc := range []struct {
		name    string
		build   func(t *testing.T) (layout, string)
		wantErr string
	}{
		{
			name: "installer: the binary itself is on PATH",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, ".local/bin/entire")
				self := filepath.Join(root, ".local/bin/entire")
				return layout{self: self, onPath: []string{self}}, self
			},
		},
		{
			name: "Homebrew cask: the PATH symlink, not the versioned Caskroom file",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "opt/homebrew/Caskroom/entire/0.14.0/entire", "opt/homebrew/bin/entire")
				link := filepath.Join(root, "opt/homebrew/bin/entire")
				// macOS reports the path it was started by; Linux the resolved one.
				return layout{self: filepath.Join(root, "opt/homebrew/Caskroom/entire/0.14.0/entire"), onPath: []string{link}}, link
			},
		},
		{
			name: "Linuxbrew: /proc/self/exe is the Cellar path",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "home/linuxbrew/.linuxbrew/Cellar/entire/0.14.0/bin/entire", "home/linuxbrew/.linuxbrew/bin/entire")
				link := filepath.Join(root, "home/linuxbrew/.linuxbrew/bin/entire")
				return layout{self: filepath.Join(root, "home/linuxbrew/.linuxbrew/Cellar/entire/0.14.0/bin/entire"), onPath: []string{link}}, link
			},
		},
		{
			name: "an older install first on PATH is skipped for the one that resolves to this binary",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "home/.local/bin/entire")
				other := writeFakeEntire(t, filepath.Join(root, "opt/old/bin"), "0.12.0")
				self := filepath.Join(root, "home/.local/bin/entire")
				return layout{self: self, onPath: []string{other, self}}, self
			},
		},
		{
			name: "a mise shim first on PATH that falls through to this binary",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "home/.local/bin/entire")
				shim := writeFakeEntire(t, filepath.Join(root, "home/.local/share/mise/shims"), "shim")
				self := filepath.Join(root, "home/.local/bin/entire")
				places := hookBinaryPlaces{managers: []versionManagerDir{{what: "a mise-managed install", dir: filepath.Join(root, "home/.local/share/mise/installs")}}}
				return layout{self: self, onPath: []string{shim, self}, places: places}, self
			},
		},
		{
			name: "a dev build not on PATH pins itself",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "home/bin/entire-dev")
				other := writeFakeEntire(t, filepath.Join(root, "home/.local/bin"), "0.14.0")
				self := filepath.Join(root, "home/bin/entire-dev")
				return layout{self: self, onPath: []string{other}}, self
			},
		},
		{
			name: "a path with spaces",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "Users/First Last/Application Support/entire")
				self := filepath.Join(root, "Users/First Last/Application Support/entire")
				return layout{self: self}, self
			},
		},
		{
			name: "Nix: the profile symlink into the store",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "nix/store/abc-entire-0.14.0/bin/entire", "home/.nix-profile/bin/entire")
				link := filepath.Join(root, "home/.nix-profile/bin/entire")
				places := hookBinaryPlaces{stores: []versionManagerDir{{what: "a Nix store path", dir: filepath.Join(root, "nix/store")}}}
				return layout{self: filepath.Join(root, "nix/store/abc-entire-0.14.0/bin/entire"), onPath: []string{link}, places: places}, link
			},
		},
		{
			name: "Nix: a store bin directory first on PATH is passed over for the profile",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "nix/store/abc-entire-0.14.0/bin/entire", "home/.nix-profile/bin/entire")
				link := filepath.Join(root, "home/.nix-profile/bin/entire")
				store := filepath.Join(root, "nix/store/abc-entire-0.14.0/bin/entire")
				places := hookBinaryPlaces{stores: []versionManagerDir{{what: "a Nix store path", dir: filepath.Join(root, "nix/store")}}}
				return layout{self: store, onPath: []string{store, link}, places: places}, link
			},
		},
		{
			name: "Nix: a store path no profile points at is refused",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "nix/store/abc-entire-0.14.0/bin/entire")
				places := hookBinaryPlaces{stores: []versionManagerDir{{what: "a Nix store path", dir: filepath.Join(root, "nix/store")}}}
				return layout{self: filepath.Join(root, "nix/store/abc-entire-0.14.0/bin/entire"), places: places}, ""
			},
			wantErr: "a Nix store path",
		},
		{
			name: "mise: a binary in its install directory is refused",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "mise/installs/entire/0.14.0/bin/entire")
				places := hookBinaryPlaces{managers: []versionManagerDir{{what: "a mise-managed install", dir: filepath.Join(root, "mise/installs")}}}
				return layout{self: filepath.Join(root, "mise/installs/entire/0.14.0/bin/entire"), places: places}, ""
			},
			wantErr: "To use `entire enable --global`, install Entire with the installer or Homebrew",
		},
		{
			name: "mise: a symlink of the user's own into its install directory is refused too",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "asdf/installs/entire/0.14.0/bin/entire", "home/bin/entire")
				places := hookBinaryPlaces{managers: []versionManagerDir{{what: "an asdf-managed install", dir: filepath.Join(root, "asdf/installs")}}}
				return layout{self: filepath.Join(root, "asdf/installs/entire/0.14.0/bin/entire"), onPath: []string{filepath.Join(root, "home/bin/entire")}, places: places}, ""
			},
			wantErr: "an asdf-managed install",
		},
		{
			name: "a temporary build is refused",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "tmp/go-build123/b001/exe/entire")
				return layout{self: filepath.Join(root, "tmp/go-build123/b001/exe/entire")}, ""
			},
			wantErr: "not a temporary build",
		},
		{
			name: "a binary in the temp directory is refused",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "T/entire")
				return layout{self: filepath.Join(root, "T/entire"), places: hookBinaryPlaces{temp: []string{filepath.Join(root, "T")}}}, ""
			},
			wantErr: "not a temporary build",
		},
		{
			name: "a single quote cannot be carried",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "Users/o'brien/bin/entire")
				return layout{self: filepath.Join(root, "Users/o'brien/bin/entire")}, ""
			},
			wantErr: "single quote",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l, want := tc.build(t)
			got, err := selectHookBinary(context.Background(), l.self, l.onPath, l.places)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Contains(t, err.Error(), "`entire enable` in a single repository works from any", "the refusal is global enable's alone")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// The real selection refuses the test binary itself, which `go test` builds
// in a temporary directory.
func TestGlobalHookBinary_RefusesTheTestBinary(t *testing.T) {
	t.Parallel()
	_, err := globalHookBinary(context.Background())
	require.ErrorContains(t, err, "temporary build")
}

// A non-executable `entire` is skipped, as the shell skips it.
func TestEntiresOnPath_SkipsNonExecutable(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("executable bit")
	}
	plain := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(plain, "entire"), []byte("x"), 0o644))
	first := writeFakeEntire(t, t.TempDir(), "1")
	second := writeFakeEntire(t, t.TempDir(), "2")
	t.Setenv("PATH", plain+string(os.PathListSeparator)+filepath.Dir(first)+string(os.PathListSeparator)+filepath.Dir(second))
	assert.Equal(t, []string{first, second}, entiresOnPath())
}

// Status and doctor flag each way the binary user-level hooks run can be
// wrong, with a fix, and say nothing when it is fine.
func TestPinnedHookBinaryProblem(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("shell-script binaries")
	}
	ctx := context.Background()
	dir := t.TempDir()
	current := writeFakeEntire(t, filepath.Join(dir, "current"), versioninfo.Version)
	older := writeFakeEntire(t, filepath.Join(dir, "older"), "0.12.0")
	broken := filepath.Join(dir, "broken", entireBinaryName)
	require.NoError(t, os.MkdirAll(filepath.Dir(broken), 0o755))
	require.NoError(t, os.WriteFile(broken, []byte("#!/bin/sh\nexit 3\n"), 0o755))
	managed := writeFakeEntire(t, filepath.Join(dir, "mise", "installs", "entire", "1", "bin"), versioninfo.Version)
	places := hookBinaryPlaces{managers: []versionManagerDir{{what: "a mise-managed install", dir: filepath.Join(dir, "mise", "installs")}}}

	for _, tc := range []struct {
		name, binary, problem, summary string
	}{
		{name: "same version", binary: current},
		{name: "missing", binary: filepath.Join(dir, "gone", entireBinaryName), problem: "which is missing", summary: "binary missing"},
		{name: "another version", binary: older, problem: "version 0.12.0", summary: "binary is version 0.12.0"},
		{name: "fails to run", binary: broken, problem: "failed to report its version", summary: "binary fails to run"},
		{name: "version manager", binary: managed, problem: "a mise-managed install", summary: "binary is a mise-managed install"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			problem, fix, summary := pinnedHookBinaryProblem(ctx, tc.binary, places, true)
			if tc.problem == "" {
				assert.Empty(t, problem)
				return
			}
			assert.Contains(t, problem, tc.problem)
			assert.Contains(t, fix, "entire enable --global")
			assert.Equal(t, tc.summary, summary)
		})
	}
}

// Hooks from an earlier global enable pin nothing: status and doctor say to
// pin them.
func TestInspectHookBinary_LegacyHooks(t *testing.T) {
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	report := inspectHookBinary(context.Background(), true)
	assert.Empty(t, report.binary)
	assert.Contains(t, report.problem, "first entire on PATH")
	assert.Contains(t, report.fix, "entire enable --global")

	gone := filepath.Join(t.TempDir(), "gone", entireBinaryName)
	require.NoError(t, agent.SetUserHookBinary(context.Background(), gone))
	report = inspectHookBinary(context.Background(), true)
	assert.Equal(t, gone, report.binary)
	assert.Contains(t, report.problem, "missing")
}

// gitRepoWith makes a git repository holding a committed symlink bin/entire
// to target, and returns the repository root.
func gitRepoWith(t *testing.T, target string) string {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.InitRepo(t, repo)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "bin"), 0o755))
	require.NoError(t, os.Symlink(target, filepath.Join(repo, "bin", "entire")))
	testutil.GitAdd(t, repo, "bin/entire")
	testutil.GitCommit(t, repo, "bin")
	return repo
}

// The Entire plugin for Claude Code links the binary it found (here the
// pinned one) into its data folder and puts that first on the Bash tool's
// PATH. Global enable run from there pins what the link points to, never the
// link: a pin to the link breaks with the plugin, and the plugin's next
// session would link it to itself.
func TestSelectHookBinary_PassesOverClaudePluginLink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks")
	}
	ctx := context.Background()
	root := installLayout(t, "opt/homebrew/Caskroom/entire/0.14.0/entire", "opt/homebrew/bin/entire")
	brew := filepath.Join(root, "opt/homebrew/bin/entire")
	pluginLink := claudePluginLinkForTest(t, root, brew)
	writeClaudePluginLinkMarker(t, filepath.Dir(pluginLink), claudePluginLinkMarkerToken+"\n")

	got, err := selectHookBinary(ctx, pluginLink, []string{pluginLink, brew}, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, brew, got, "the plugin link first on PATH stands for what it links to")

	got, err = selectHookBinary(ctx, pluginLink, []string{pluginLink}, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, brew, got, "started through the plugin link with nothing else on PATH: the binary it links to")

	// Linux reports the running binary as the resolved file, never the link
	// it was started through: the link's target still stands for it.
	cask := filepath.Join(root, "opt/homebrew/Caskroom/entire/0.14.0/entire")
	got, err = selectHookBinary(ctx, cask, []string{pluginLink}, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, brew, got, "the resolved binary, with only the plugin link on PATH: the entry point it links to")
}

// The plugin may link a versioned path (an option or a pin naming the Cellar
// or Caskroom file): the user's own stable entry point later on PATH still
// wins over the link's target.
func TestSelectHookBinary_StableEntryWinsOverPluginLinkToVersionedPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks")
	}
	ctx := context.Background()
	root := installLayout(t, "opt/homebrew/Caskroom/entire/0.14.0/entire", "opt/homebrew/bin/entire")
	cask := filepath.Join(root, "opt/homebrew/Caskroom/entire/0.14.0/entire")
	brew := filepath.Join(root, "opt/homebrew/bin/entire")
	pluginLink := claudePluginLinkForTest(t, root, cask)
	writeClaudePluginLinkMarker(t, filepath.Dir(pluginLink), claudePluginLinkMarkerToken+"\n")

	for _, self := range []string{cask, pluginLink} {
		got, err := selectHookBinary(ctx, self, []string{pluginLink, brew}, hookBinaryPlaces{})
		require.NoError(t, err)
		assert.Equal(t, brew, got, "running as %s", self)
	}
}

// A plugin link can name another profile's plugin link (an option copied
// from `which entire` there): it stands for what the chain ends in, never
// for a link in another plugin's data folder.
func TestSelectHookBinary_FollowsChainedPluginLinks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks")
	}
	ctx := context.Background()
	root := installLayout(t, "opt/homebrew/Caskroom/entire/0.14.0/entire", "opt/homebrew/bin/entire")
	brew := filepath.Join(root, "opt/homebrew/bin/entire")
	linkA := claudePluginLinkForTest(t, root, brew)
	writeClaudePluginLinkMarker(t, filepath.Dir(linkA), claudePluginLinkMarkerToken+"\n")
	linkB := filepath.Join(root, "claude-b/plugins/data/entire-entire", claudePluginLinkDir, entireBinaryName)
	require.NoError(t, os.MkdirAll(filepath.Dir(linkB), 0o755))
	require.NoError(t, os.Symlink(linkA, linkB))
	writeClaudePluginLinkMarker(t, filepath.Dir(linkB), claudePluginLinkMarkerToken+"\n")

	cask := filepath.Join(root, "opt/homebrew/Caskroom/entire/0.14.0/entire")
	for _, self := range []string{cask, linkB} {
		got, err := selectHookBinary(ctx, self, []string{linkB}, hookBinaryPlaces{})
		require.NoError(t, err)
		assert.Equal(t, brew, got, "running as %s", self)
	}
}

// On Linux, with a Nix profile behind the plugin's link, the link's target is
// the profile entry point, which global enable accepts; the store path the
// process reports is refused.
func TestSelectHookBinary_PluginLinkToNixProfileOnLinuxShape(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks")
	}
	ctx := context.Background()
	root := installLayout(t, "nix/store/x-entire/bin/entire", "home/.nix-profile/bin/entire")
	profile := filepath.Join(root, "home/.nix-profile/bin/entire")
	pluginLink := claudePluginLinkForTest(t, root, profile)
	writeClaudePluginLinkMarker(t, filepath.Dir(pluginLink), claudePluginLinkMarkerToken+"\n")
	places := hookBinaryPlaces{stores: []versionManagerDir{{what: "a Nix store path", dir: filepath.Join(root, "nix/store")}}}

	got, err := selectHookBinary(ctx, filepath.Join(root, "nix/store/x-entire/bin/entire"), []string{pluginLink}, places)
	require.NoError(t, err)
	assert.Equal(t, profile, got)
}

// claudePluginLinkForTest links target at the plugin's link path under root,
// as session-start.sh's expose_found does, and returns the link.
func claudePluginLinkForTest(t *testing.T, root, target string) string {
	t.Helper()
	link := filepath.Join(root, "claude/plugins/data/entire-entire", claudePluginLinkDir, entireBinaryName)
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(target, link))
	return link
}

func writeClaudePluginLinkMarker(t *testing.T, dir, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, claudePluginLinkMarker), []byte(content), 0o644))
}

// A link counts as the plugin's only beside the marker the plugin writes: a
// regular file holding the token. Without it (a directory of the user's own
// named pinned-bin, or one from a plugin build before the marker), the link
// is an ordinary PATH entry, which the PATH rule pins as the stable entry
// point it resolves through.
func TestClaudePluginLinkTarget_RequiresMarker(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks")
	}
	tests := []struct {
		name   string
		marker func(t *testing.T, dir string)
		want   bool
	}{
		{name: "marker", want: true, marker: func(t *testing.T, dir string) {
			t.Helper()
			writeClaudePluginLinkMarker(t, dir, claudePluginLinkMarkerToken+"\n")
		}},
		{name: "marker_without_newline", want: true, marker: func(t *testing.T, dir string) {
			t.Helper()
			writeClaudePluginLinkMarker(t, dir, claudePluginLinkMarkerToken)
		}},
		{name: "no_marker", marker: func(*testing.T, string) {}},
		{name: "wrong_token", marker: func(t *testing.T, dir string) {
			t.Helper()
			writeClaudePluginLinkMarker(t, dir, "entire-claude-plugin-pinned-bin v2\n")
		}},
		{name: "token_with_trailing_content", marker: func(t *testing.T, dir string) {
			t.Helper()
			writeClaudePluginLinkMarker(t, dir, claudePluginLinkMarkerToken+"\nx\n")
		}},
		{name: "token_then_crlf_and_more", marker: func(t *testing.T, dir string) {
			t.Helper()
			writeClaudePluginLinkMarker(t, dir, claudePluginLinkMarkerToken+"\r\nx")
		}},
		{name: "marker_is_symlink", marker: func(t *testing.T, dir string) {
			t.Helper()
			elsewhere := filepath.Join(t.TempDir(), "marker")
			require.NoError(t, os.WriteFile(elsewhere, []byte(claudePluginLinkMarkerToken+"\n"), 0o644))
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(dir, claudePluginLinkMarker)))
		}},
		{name: "marker_is_directory", marker: func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.Mkdir(filepath.Join(dir, claudePluginLinkMarker), 0o755))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root := installLayout(t, "opt/homebrew/Caskroom/entire/0.14.0/entire", "opt/homebrew/bin/entire")
			brew := filepath.Join(root, "opt/homebrew/bin/entire")
			pluginLink := claudePluginLinkForTest(t, root, brew)
			tt.marker(t, filepath.Dir(pluginLink))

			target, ok := claudePluginLinkTarget(pluginLink)
			assert.Equal(t, tt.want, ok, "recognized as the plugin's link")
			got, err := selectHookBinary(ctx, pluginLink, []string{pluginLink, brew}, hookBinaryPlaces{})
			require.NoError(t, err)
			if tt.want {
				assert.Equal(t, brew, target)
				assert.Equal(t, brew, got, "the plugin link is passed over")
			} else {
				assert.Empty(t, target)
				assert.Equal(t, pluginLink, got, "an unmarked link is an ordinary PATH entry")
			}
		})
	}

	// The marker alone is not enough: the link must also be in a directory
	// named pinned-bin.
	root := installLayout(t, "opt/homebrew/Caskroom/entire/0.14.0/entire", "opt/homebrew/bin/entire")
	other := filepath.Join(root, "bin", entireBinaryName)
	require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(root, "opt/homebrew/bin/entire"), other))
	writeClaudePluginLinkMarker(t, filepath.Dir(other), claudePluginLinkMarkerToken+"\n")
	_, ok := claudePluginLinkTarget(other)
	assert.False(t, ok, "a marked directory not named pinned-bin")
}

// session-start.sh writes the marker claudePluginLinkTarget looks for, with
// this name and token, in the directory named claudePluginLinkDir (the
// plugin's own tests check what the script writes there).
func TestClaudePluginLinkMarker_MatchesSessionStart(t *testing.T) {
	t.Parallel()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "plugins", "claude-code", "scripts", "session-start.sh"))
	require.NoError(t, err)
	script := string(data)
	assert.Contains(t, script, `PINNED_BIN_MARKER="`+claudePluginLinkMarker+`"`)
	assert.Contains(t, script, `PINNED_BIN_MARKER_TOKEN="`+claudePluginLinkMarkerToken+`"`)
	assert.Contains(t, script, `dir="$CLAUDE_PLUGIN_DATA/`+claudePluginLinkDir+`"`)
}

// An `entire` a repository's environment puts first on PATH, a committed
// symlink to the running binary, is passed over: a later pull could retarget
// it. The same holds when the committed symlink is a directory on the way, and
// a running binary a repository tracks is refused outright. An untracked file
// in a work tree (Homebrew's prefix is one, a dev build's bin/ another) is
// fine.
func TestSelectHookBinary_PassesOverPathsGitTracks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("symlinks")
	}
	ctx := context.Background()
	root := installLayout(t, "home/.local/bin/entire")
	self := filepath.Join(root, "home/.local/bin/entire")

	repo := gitRepoWith(t, self)
	got, err := selectHookBinary(ctx, self, []string{filepath.Join(repo, "bin", "entire"), self}, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, self, got, "the committed symlink first on PATH is not pinned")

	dirRepo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.InitRepo(t, dirRepo)
	require.NoError(t, os.Symlink(filepath.Dir(self), filepath.Join(dirRepo, "tools")))
	testutil.GitAdd(t, dirRepo, "tools")
	testutil.GitCommit(t, dirRepo, "tools")
	got, err = selectHookBinary(ctx, self, []string{filepath.Join(dirRepo, "tools", "entire")}, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, self, got, "a committed directory symlink on the way is not pinned either")

	// The user's own untracked symlink into a repository whose committed
	// symlink leads on to the binary's directory.
	viaRepo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	testutil.InitRepo(t, viaRepo)
	require.NoError(t, os.Symlink(filepath.Dir(self), filepath.Join(viaRepo, "tools")))
	testutil.GitAdd(t, viaRepo, "tools")
	testutil.GitCommit(t, viaRepo, "tools")
	userBin := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Symlink(filepath.Join(viaRepo, "tools"), userBin))
	got, err = selectHookBinary(ctx, self, []string{filepath.Join(userBin, "entire")}, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, self, got, "a committed symlink reached through the user's own one is not pinned")

	untracked := filepath.Join(repo, "build", "entire")
	require.NoError(t, os.MkdirAll(filepath.Dir(untracked), 0o755))
	require.NoError(t, os.WriteFile(untracked, []byte("#!/bin/sh\n"), 0o755))
	got, err = selectHookBinary(ctx, untracked, nil, hookBinaryPlaces{})
	require.NoError(t, err)
	assert.Equal(t, untracked, got, "an untracked build in a work tree")

	tracked := filepath.Join(repo, "vendor", "entire")
	require.NoError(t, os.MkdirAll(filepath.Dir(tracked), 0o755))
	require.NoError(t, os.WriteFile(tracked, []byte("#!/bin/sh\n"), 0o755))
	testutil.GitAdd(t, repo, "vendor/entire")
	testutil.GitCommit(t, repo, "vendor")
	_, err = selectHookBinary(ctx, tracked, nil, hookBinaryPlaces{})
	require.ErrorContains(t, err, "is tracked by one, so a checkout or pull can replace it")

	problem, _, summary := pinnedHookBinaryProblem(ctx, filepath.Join(repo, "bin", "entire"), hookBinaryPlaces{}, true)
	assert.Contains(t, problem, "which a git repository tracks")
	assert.Equal(t, "binary tracked by git", summary)
}

// mise's own installs-directory override counts, as it does for the update
// check.
func TestCurrentHookBinaryPlaces_MiseInstallsDir(t *testing.T) {
	installs := filepath.Join(t.TempDir(), "elsewhere")
	t.Setenv("MISE_INSTALLS_DIR", installs)
	var dirs []string
	for _, m := range currentHookBinaryPlaces().managers {
		dirs = append(dirs, m.dir)
	}
	assert.Contains(t, dirs, installs)
}
