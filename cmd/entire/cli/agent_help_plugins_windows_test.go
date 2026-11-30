package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// installWindowsReleaseStub lays out a release install of entire-<name> as
// Windows places one (the bin entry a hardlink to the pkg/ binary) with a
// manifest declaring agent_help. The binary is never run, so an empty file
// stands in for it.
func installWindowsReleaseStub(t *testing.T, name string) {
	t.Helper()
	pkg, err := PluginPkgDir(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(pkg, pluginBinaryName(name))
	if err := os.WriteFile(release, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	binDir, err := EnsurePluginBinDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(release, filepath.Join(binDir, pluginBinaryName(name))); err != nil {
		t.Fatal(err)
	}
	m := &PluginManifest{Name: name, RepoURL: "https://example.com/entire-" + name, Tag: "v1.0.0", AgentHelp: new(true)}
	if err := SavePluginManifest(m); err != nil {
		t.Fatal(err)
	}
}

// On Windows, without NoDefaultCurrentDirectoryInExePath, an entire-<name>.exe
// in the working directory makes delegation's lookup refuse with ErrDot, so
// `entire agent-help <name>` would answer "unknown command". The listing must
// not name it then; with no such file it does.
func TestAgentHelpGuidedPlugins_WindowsWorkingDirectoryCollision(t *testing.T) { //nolint:paralleltest // mutates env and CWD
	for name, tc := range map[string]struct {
		collide bool
		listed  bool
	}{
		"no collision":             {listed: true},
		"same name in working dir": {collide: true},
	} {
		t.Run(name, func(t *testing.T) {
			withPluginDir(t)
			t.Setenv("NoDefaultCurrentDirectoryInExePath", "")
			if err := os.Unsetenv("NoDefaultCurrentDirectoryInExePath"); err != nil {
				t.Fatal(err)
			}
			installWindowsReleaseStub(t, "foo")
			cwd := t.TempDir()
			if tc.collide {
				if err := os.WriteFile(filepath.Join(cwd, pluginBinaryName("foo")), nil, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(cwd)

			got := agentHelpGuidedPlugins(NewRootCmd())
			if slices.Contains(got, "foo") != tc.listed {
				t.Errorf("agentHelpGuidedPlugins() = %q; want foo listed: %v", got, tc.listed)
			}
		})
	}
}

// entire-foo.exe and entire-foo.cmd in the bin dir are both foo to
// ListInstalledPlugins; the listing still names foo once.
func TestAgentHelpGuidedPlugins_WindowsOneLinePerName(t *testing.T) { //nolint:paralleltest // mutates env
	withPluginDir(t)
	installWindowsReleaseStub(t, "foo")
	binDir, err := EnsurePluginBinDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, pluginBinaryPrefix+"foo.cmd"), nil, 0o755); err != nil {
		t.Fatal(err)
	}

	got := agentHelpGuidedPlugins(NewRootCmd())
	if want := []string{"foo"}; !slices.Equal(got, want) {
		t.Errorf("agentHelpGuidedPlugins() = %q, want %q", got, want)
	}
}
