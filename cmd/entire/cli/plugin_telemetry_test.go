package cli

import (
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/telemetry"
)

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
		"0.3.0":          "0.3.0",
		"v1.2.3-rc.1":    "v1.2.3-rc.1",
		"":               "",
		"customer-acme":  "",
		"release/2026-1": "",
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

func TestInstalledPluginVersion_NoManifestIsEmpty(t *testing.T) { //nolint:paralleltest // mutates env
	withPluginDir(t)
	if got := installedPluginVersion(t.Context(), "graph"); got != "" {
		t.Errorf("installedPluginVersion = %q, want empty for a plugin with no manifest", got)
	}
}

func TestInstalledPluginVersion_DropsNonSemverTag(t *testing.T) { //nolint:paralleltest // mutates env
	withPluginDir(t)
	if err := SavePluginManifest(&PluginManifest{Name: "graph", RepoURL: "https://example.invalid/graph", Tag: "acme-internal"}); err != nil {
		t.Fatal(err)
	}
	if got := installedPluginVersion(t.Context(), "graph"); got != "" {
		t.Errorf("installedPluginVersion = %q, want empty for a non-semver tag", got)
	}
}

func TestInstalledPluginVersion_ReadsManifestTag(t *testing.T) { //nolint:paralleltest // mutates env
	withPluginDir(t)
	if err := SavePluginManifest(&PluginManifest{Name: "graph", RepoURL: "https://example.invalid/graph", Tag: "v0.3.0"}); err != nil {
		t.Fatal(err)
	}
	if got := installedPluginVersion(t.Context(), "graph"); got != "v0.3.0" {
		t.Errorf("installedPluginVersion = %q, want %q", got, "v0.3.0")
	}
}
