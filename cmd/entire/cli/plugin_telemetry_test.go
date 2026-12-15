package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/telemetry"
)

// captureRecordedInstalls replaces the install-telemetry seam and returns
// every install the call sites report, before the allowlist and opt-in gates
// (which have their own tests). Mutates package state: not t.Parallel.
func captureRecordedInstalls(t *testing.T) *[]telemetry.PluginInstall {
	t.Helper()
	got := []telemetry.PluginInstall{}
	saved := recordPluginInstalls
	recordPluginInstalls = func(_ context.Context, installs ...telemetry.PluginInstall) {
		got = append(got, installs...)
	}
	t.Cleanup(func() { recordPluginInstalls = saved })
	return &got
}

func assertRecordedInstalls(t *testing.T, got []telemetry.PluginInstall, want ...telemetry.PluginInstall) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recorded installs:\ngot  %+v\nwant %+v", got, want)
	}
}

func TestRunRemoteInstall_RecordsInstall(t *testing.T) { //nolint:paralleltest // isolates managed plugins and index cache
	for _, tc := range []struct {
		name  string
		flags remoteInstallFlags
		want  string
	}{
		{"index", remoteInstallFlags{}, pluginInstallMethodIndex},
		{"on demand", remoteInstallFlags{method: pluginInstallMethodOnDemand}, pluginInstallMethodOnDemand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withIsolatedPluginEnv(t)
			withIndexCache(t)
			recorded := captureRecordedInstalls(t)
			repoURL, _ := newDemoPluginRepo(t, []string{remoteTestTagOld}, "0.1.0")
			indexURL, _ := newIndexRepo(t, fmt.Sprintf(`{"version":1,"plugins":[{"name":"demo","repo_url":%q}]}`, repoURL))
			cmd := newPluginInstallCmd()
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			flags := tc.flags
			flags.index = indexURL
			if err := runRemoteInstall(t.Context(), cmd, installSource{Kind: installFromIndex, Ref: "demo"}, flags); err != nil {
				t.Fatal(err)
			}
			assertRecordedInstalls(t, *recorded, telemetry.PluginInstall{Name: "demo", Version: remoteTestTagOld, Method: tc.want})
		})
	}
}

func TestPluginInstallPath_RecordsInstallWithoutVersion(t *testing.T) { //nolint:paralleltest // mutates env
	withPluginDir(t)
	recorded := captureRecordedInstalls(t)
	src := filepath.Join(t.TempDir(), pluginBinaryName(testPluginName))
	if err := os.WriteFile(src, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := newPluginInstallCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{src})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	assertRecordedInstalls(t, *recorded, telemetry.PluginInstall{Name: testPluginName, Method: pluginInstallMethodPath})
}

func TestPluginUpgrade_RecordsVersionChange(t *testing.T) { //nolint:paralleltest // isolates managed plugins and index cache
	withIsolatedPluginEnv(t)
	withIndexCache(t)
	repoURL, _ := newDemoPluginRepo(t, []string{remoteTestTagOld}, "0.1.0")
	if _, err := InstallPluginFromRepo(t.Context(), repoURL, "", RemoteInstallOptions{}); err != nil {
		t.Fatalf("InstallPluginFromRepo: %v", err)
	}
	srv := pluginReleaseServer(t, "0.1.0", "0.2.0")
	updateRepoMetadata(t, repoURL, fmt.Sprintf("name: demo\ndownload_url: \"%s/dl/{tag}/{asset}\"\n", srv.URL))
	gitTag(t, repoURL, remoteTestTagMid)
	recorded := captureRecordedInstalls(t)

	cmd := newPluginUpgradeCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"demo"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	assertRecordedInstalls(t, *recorded, telemetry.PluginInstall{
		Name: "demo", Version: remoteTestTagMid, PreviousVersion: remoteTestTagOld, Method: pluginInstallMethodUpgrade,
	})

	// A second run finds nothing newer: up to date is not an install.
	*recorded = (*recorded)[:0]
	cmd = newPluginUpgradeCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"demo"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	assertRecordedInstalls(t, *recorded)
}

// A dependency that fails partway through the plan must not hide the ones
// installed before it.
func TestInstallPlannedDeps_RecordsInstallsBeforeAFailure(t *testing.T) { //nolint:paralleltest // isolates managed plugins and index cache
	withIsolatedPluginEnv(t)
	withIndexCache(t)
	recorded := captureRecordedInstalls(t)
	repoURL, _ := newDemoPluginRepo(t, []string{remoteTestTagOld}, "0.1.0")
	brokenURL := "file://" + filepath.ToSlash(filepath.Join(t.TempDir(), "missing"))
	indexURL, _ := newIndexRepo(t, fmt.Sprintf(
		`{"version":1,"plugins":[{"name":"demo","repo_url":%q},{"name":"broken","repo_url":%q}]}`, repoURL, brokenURL))
	idx, err := SyncPluginIndex(t.Context(), indexURL, false)
	if err != nil {
		t.Fatal(err)
	}
	cmd := newPluginInstallCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	reqs := []PluginRequirement{{Name: "demo"}, {Name: "broken"}}
	if err := installPlannedDeps(t.Context(), cmd, reqs, idx, remoteInstallFlags{yes: true}); err == nil {
		t.Fatal("installPlannedDeps succeeded; want the broken dependency to fail")
	}
	assertRecordedInstalls(t, *recorded, telemetry.PluginInstall{Name: "demo", Version: remoteTestTagOld, Method: pluginInstallMethodDependency})
}

func TestOfficialPluginInstalls_DropsThirdPartyNames(t *testing.T) {
	// Cannot t.Parallel — mutates package-level state.
	saved := officialPlugins
	t.Cleanup(func() { officialPlugins = saved })
	officialPlugins = []string{"graph"}

	got := officialPluginInstalls([]telemetry.PluginInstall{
		{Name: "graph", Version: "v0.3.0", Method: pluginInstallMethodIndex},
		// A third-party dependency of an official plugin must not leak.
		{Name: "acme-internal", Version: "v1.0.0", Method: pluginInstallMethodDependency},
	})
	if len(got) != 1 || got[0].Name != "graph" {
		t.Fatalf("officialPluginInstalls = %+v, want only graph", got)
	}
	if got := officialPluginInstalls([]telemetry.PluginInstall{{Name: "acme-internal"}}); len(got) != 0 {
		t.Errorf("officialPluginInstalls kept a third-party name: %+v", got)
	}
}

func TestOfficialPluginInstalls_DropsNonSemverVersions(t *testing.T) {
	// Cannot t.Parallel — mutates package-level state.
	saved := officialPlugins
	t.Cleanup(func() { officialPlugins = saved })
	officialPlugins = []string{"graph"}

	// A fork installed by URL under an official name can be pinned to any tag.
	got := officialPluginInstalls([]telemetry.PluginInstall{
		{Name: "graph", Version: "acme-internal-build", PreviousVersion: "v0.2.0", Method: pluginInstallMethodUpgrade},
	})
	if len(got) != 1 {
		t.Fatalf("officialPluginInstalls = %+v, want one install", got)
	}
	if got[0].Version != "" {
		t.Errorf("Version = %q, want a non-semver tag dropped", got[0].Version)
	}
	if got[0].PreviousVersion != "v0.2.0" {
		t.Errorf("PreviousVersion = %q, want %q", got[0].PreviousVersion, "v0.2.0")
	}
}

func TestTelemetryPluginVersion(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"v0.3.0":         "v0.3.0",
		"0.3.0":          "v0.3.0",
		"v1":             "v1.0.0",
		"v1.2.3-rc.1":    "v1.2.3-rc.1",
		"v1.2.3-beta":    "v1.2.3-beta",
		"v1.2.3-alpha.2": "v1.2.3-alpha.2",
		"":               "",
		"customer-acme":  "",
		"release/2026-1": "",
		// Prerelease and build parts are free-form text.
		"v1.0.0-acme-corp.internal": "",
		"v1.0.0+customer.acme":      "v1.0.0",
		"v1.0.0-rc.1+acme":          "v1.0.0-rc.1",
	}
	for in, want := range cases {
		if got := telemetryPluginVersion(in); got != want {
			t.Errorf("telemetryPluginVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRemoteInstallFlags_TelemetryMethod(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		flags remoteInstallFlags
		src   installSource
		want  string
	}{
		{"index", remoteInstallFlags{}, installSource{Kind: installFromIndex}, pluginInstallMethodIndex},
		{"url", remoteInstallFlags{}, installSource{Kind: installFromURL}, pluginInstallMethodURL},
		{"on-demand override", remoteInstallFlags{method: pluginInstallMethodOnDemand}, installSource{Kind: installFromIndex}, pluginInstallMethodOnDemand},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.flags.telemetryMethod(tc.src); got != tc.want {
				t.Errorf("telemetryMethod = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInstalledPluginVersion_ReleaseEntryReportsTag(t *testing.T) { //nolint:paralleltest // mutates env
	withIsolatedPluginEnv(t)
	repoURL, _ := newDemoPluginRepo(t, []string{remoteTestTagOld}, "0.1.0")
	if _, err := InstallPluginFromRepo(t.Context(), repoURL, "", RemoteInstallOptions{}); err != nil {
		t.Fatalf("InstallPluginFromRepo: %v", err)
	}
	entry := installedEntryPath(t, "demo")
	if got := installedPluginVersion(t.Context(), "demo", entry); got != remoteTestTagOld {
		t.Errorf("installedPluginVersion = %q, want %q", got, remoteTestTagOld)
	}
}

// A local build installed over a release replaces only the bin/ entry; the
// release's manifest stays behind and must not lend its version to the build.
func TestInstalledPluginVersion_LocalInstallOverReleaseIsEmpty(t *testing.T) { //nolint:paralleltest // mutates env
	withIsolatedPluginEnv(t)
	repoURL, _ := newDemoPluginRepo(t, []string{remoteTestTagOld}, "0.1.0")
	if _, err := InstallPluginFromRepo(t.Context(), repoURL, "", RemoteInstallOptions{}); err != nil {
		t.Fatalf("InstallPluginFromRepo: %v", err)
	}
	src := filepath.Join(t.TempDir(), pluginBinaryName("demo"))
	if err := os.WriteFile(src, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallPluginFromPath(t.Context(), InstallPluginOptions{SourcePath: src, Force: true}); err != nil {
		t.Fatalf("InstallPluginFromPath: %v", err)
	}
	if m, err := LoadPluginManifest("demo"); err != nil || m == nil {
		t.Fatalf("precondition: the release manifest should survive the local install, got %v, %v", m, err)
	}
	if got := installedPluginVersion(t.Context(), "demo", installedEntryPath(t, "demo")); got != "" {
		t.Errorf("installedPluginVersion = %q, want empty for a local build over a release", got)
	}
}

// A plugin resolved from elsewhere on PATH is not the release the manifest
// describes, even when a managed install of the same name exists.
func TestInstalledPluginVersion_UnmanagedPathIsEmpty(t *testing.T) { //nolint:paralleltest // mutates env
	withIsolatedPluginEnv(t)
	repoURL, _ := newDemoPluginRepo(t, []string{remoteTestTagOld}, "0.1.0")
	if _, err := InstallPluginFromRepo(t.Context(), repoURL, "", RemoteInstallOptions{}); err != nil {
		t.Fatalf("InstallPluginFromRepo: %v", err)
	}
	other := filepath.Join(t.TempDir(), pluginBinaryName("demo"))
	if err := os.WriteFile(other, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := installedPluginVersion(t.Context(), "demo", other); got != "" {
		t.Errorf("installedPluginVersion = %q, want empty for a binary outside the managed dir", got)
	}
}

func installedEntryPath(t *testing.T, name string) string {
	t.Helper()
	p, err := FindInstalledPlugin(name)
	if err != nil || p == nil {
		t.Fatalf("FindInstalledPlugin(%q) = %v, %v", name, p, err)
	}
	return p.Path
}
