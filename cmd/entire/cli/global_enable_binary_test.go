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

// miseLatestLayout is installLayout for a mise install of version 0.14.0 with
// mise's `latest` link beside it. It returns the root, the binary's versioned
// path and its path through the link, and places naming the installs
// directory as kind's (misePlace or asdfPlace).
func miseLatestLayout(t *testing.T, kind versionManagerDir) (root, versioned, latest string, places hookBinaryPlaces) {
	t.Helper()
	root = installLayout(t, "installs/entire/0.14.0/entire")
	require.NoError(t, os.Symlink("./0.14.0", filepath.Join(root, "installs/entire/latest")))
	kind.dir = filepath.Join(root, "installs")
	return root, filepath.Join(root, "installs/entire/0.14.0/entire"), filepath.Join(root, "installs/entire/latest/entire"),
		hookBinaryPlaces{managers: []versionManagerDir{kind}}
}

var (
	misePlace = versionManagerDir{what: "a mise-managed install", stableLink: "latest"}
	asdfPlace = versionManagerDir{what: "an asdf-managed install"}
)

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
			name: "mise: its latest link on PATH is pinned, not the versioned directory behind it",
			build: func(t *testing.T) (layout, string) {
				// Linux reports the resolved, versioned path.
				_, versioned, latest, places := miseLatestLayout(t, misePlace)
				return layout{self: versioned, onPath: []string{latest}, places: places}, latest
			},
		},
		{
			name: "mise: started through its latest link, off PATH",
			build: func(t *testing.T) (layout, string) {
				// macOS reports the path it was started by.
				_, _, latest, places := miseLatestLayout(t, misePlace)
				return layout{self: latest, places: places}, latest
			},
		},
		{
			name: "mise: the versioned directory first on PATH is passed over for the latest link",
			build: func(t *testing.T) (layout, string) {
				_, versioned, latest, places := miseLatestLayout(t, misePlace)
				return layout{self: versioned, onPath: []string{versioned, latest}, places: places}, latest
			},
		},
		{
			name: "mise: a symlink of the user's own to the latest link is refused",
			build: func(t *testing.T) (layout, string) {
				root, _, latest, places := miseLatestLayout(t, misePlace)
				own := filepath.Join(root, "home/bin/entire")
				require.NoError(t, os.MkdirAll(filepath.Dir(own), 0o755))
				require.NoError(t, os.Symlink(latest, own))
				return layout{self: own, onPath: []string{own}, places: places}, ""
			},
			wantErr: "a mise-managed install",
		},
		{
			name: "mise: a latest link into a temporary build is refused",
			build: func(t *testing.T) (layout, string) {
				root := installLayout(t, "T/0.14.0/entire")
				require.NoError(t, os.MkdirAll(filepath.Join(root, "installs/entire"), 0o755))
				require.NoError(t, os.Symlink(filepath.Join(root, "T/0.14.0"), filepath.Join(root, "installs/entire/latest")))
				kind := misePlace
				kind.dir = filepath.Join(root, "installs")
				places := hookBinaryPlaces{temp: []string{filepath.Join(root, "T")}, managers: []versionManagerDir{kind}}
				return layout{self: filepath.Join(root, "installs/entire/latest/entire"), places: places}, ""
			},
			wantErr: "not a temporary build",
		},
		{
			name: "asdf keeps no latest link: a directory of that name is refused",
			build: func(t *testing.T) (layout, string) {
				_, versioned, latest, places := miseLatestLayout(t, asdfPlace)
				return layout{self: versioned, onPath: []string{latest}, places: places}, ""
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

// Only <installs>/<tool>/<link>/... counts as the manager's stable link: not
// the link itself, the name at another depth, or a path that is not clean.
func TestVersionManagerDir_ThroughStableLink(t *testing.T) {
	t.Parallel()
	installs := filepath.Join(t.TempDir(), "installs")
	sep := string(filepath.Separator)
	mise := versionManagerDir{dir: installs, stableLink: "latest"}
	for _, tc := range []struct {
		name string
		m    versionManagerDir
		path string
		want bool
	}{
		{name: "the binary under the link", m: mise, path: filepath.Join(installs, "entire", "latest", "entire"), want: true},
		{name: "deeper under the link", m: mise, path: filepath.Join(installs, "entire", "latest", "bin", "entire"), want: true},
		{name: "the link itself", m: mise, path: filepath.Join(installs, "entire", "latest")},
		{name: "a tool named like the link", m: mise, path: filepath.Join(installs, "latest", "0.14.0", "entire")},
		{name: "the name below a version", m: mise, path: filepath.Join(installs, "entire", "0.14.0", "latest", "entire")},
		{name: "a version", m: mise, path: filepath.Join(installs, "entire", "0.14.0", "entire")},
		{name: "through a version and back", m: mise, path: filepath.Join(installs, "entire", "0.14.0") + sep + ".." + sep + filepath.Join("latest", "entire")},
		{name: "through the link and out", m: mise, path: filepath.Join(installs, "entire", "latest") + sep + ".." + sep + filepath.Join("0.14.0", "entire")},
		{name: "outside the installs directory", m: mise, path: filepath.Join(filepath.Dir(installs), "entire", "latest", "entire")},
		{name: "a manager with no link", m: versionManagerDir{dir: installs}, path: filepath.Join(installs, "entire", "latest", "entire")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.m.throughStableLink(tc.path))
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
	require.NoError(t, os.Symlink("./1", filepath.Join(dir, "mise", "installs", "entire", "latest")))
	throughLatest := filepath.Join(dir, "mise", "installs", "entire", "latest", "bin", entireBinaryName)
	places := hookBinaryPlaces{managers: []versionManagerDir{{what: "a mise-managed install", dir: filepath.Join(dir, "mise", "installs"), stableLink: "latest"}}}

	for _, tc := range []struct {
		name, binary, problem, summary string
	}{
		{name: "same version", binary: current},
		{name: "missing", binary: filepath.Join(dir, "gone", entireBinaryName), problem: "which is missing", summary: "binary missing"},
		{name: "another version", binary: older, problem: "version 0.12.0", summary: "binary is version 0.12.0"},
		{name: "fails to run", binary: broken, problem: "failed to report its version", summary: "binary fails to run"},
		{name: "version manager", binary: managed, problem: "a mise-managed install", summary: "binary is a mise-managed install"},
		{name: "version manager's latest link", binary: throughLatest},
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
		if m.dir == installs {
			assert.Equal(t, "latest", m.stableLink, "mise keeps a latest link in each tool's directory")
		} else {
			assert.Empty(t, m.stableLink, "%s keeps no such link", m.what)
		}
	}
	assert.Contains(t, dirs, installs)
}
