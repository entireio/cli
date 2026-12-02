package cli

import (
	"context"
	"regexp"

	"golang.org/x/mod/semver"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/telemetry"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
)

// Values of the install_method property on cli_plugin_installed.
const (
	pluginInstallMethodIndex      = "index"
	pluginInstallMethodURL        = "url"
	pluginInstallMethodPath       = "path"
	pluginInstallMethodOnDemand   = "on_demand"
	pluginInstallMethodDependency = "dependency"
	pluginInstallMethodUpgrade    = "upgrade"
)

// pluginTelemetryEnabled reports whether plugin events may be sent, and
// whether Entire is enabled in the repository (an event property). Settings
// that fail to load mean no telemetry: the user's opt-in cannot be confirmed.
func pluginTelemetryEnabled(ctx context.Context) (enabled, entireEnabled bool) {
	s, err := LoadEntireSettings(ctx)
	if err != nil || !s.IsTelemetryEnabled() {
		return false, false
	}
	return true, s.Enabled
}

// installedPluginVersion returns the tag recorded in the plugin's install
// manifest for the binary at binPath, or "" when that tag does not describe
// it. The manifest describes the release binary under pkg/<name>/, and it
// outlives a local install over the release (plugin install ./entire-<name>
// --force replaces only the bin/ entry), so it speaks only while the executed
// entry is the managed bin entry and that entry is the pkg binary, the same
// test agentHelpGuidedPlugins applies. A local build, a plugin resolved from
// elsewhere on PATH, or an unreadable manifest reports no version. Best
// effort: telemetry must never fail the command.
func installedPluginVersion(ctx context.Context, name, binPath string) string {
	if !isManagedBinEntry(binPath) || !managedEntryIsPkgBinary(binPath, name) {
		return ""
	}
	m, err := LoadPluginManifest(name)
	if err != nil {
		logging.Debug(ctx, "plugin telemetry: read manifest", "plugin", name, "error", err.Error())
		return ""
	}
	if m == nil || m.Name != name {
		return ""
	}
	return telemetryPluginVersion(m.Tag)
}

// telemetryPrereleasePattern is the only prerelease shape sent (with its
// leading "-"): alpha, beta or rc, optionally numbered.
var telemetryPrereleasePattern = regexp.MustCompile(`^-(alpha|beta|rc)(\.\d+)?$`)

// telemetryPluginVersion returns tag as canonical semver (v1 → v1.0.0, build
// metadata dropped), or "" when it is not semver or carries a prerelease other
// than alpha/beta/rc. The name allowlist does not vouch for the tag: a fork
// installed by URL under an official name can be pinned to any tag, and both
// a non-semver tag and semver's free-form prerelease and build parts
// (v1.0.0-acme-corp.internal, v1.0.0+customer.acme) can carry the identifiers
// the allowlist exists to keep out.
func telemetryPluginVersion(tag string) string {
	v := semver.Canonical(canonicalSemver(tag))
	if v == "" {
		return ""
	}
	if pre := semver.Prerelease(v); pre != "" && !telemetryPrereleasePattern.MatchString(pre) {
		return ""
	}
	return v
}

// maybeTrackPluginInvocation fires telemetry only for plugins on the
// official allowlist. Third-party plugin names are never sent — see
// IsOfficialPlugin for the rationale.
// binPath is the executable that ran, which decides whether the install
// manifest's version applies (see installedPluginVersion).
func maybeTrackPluginInvocation(ctx context.Context, pluginName, binPath string) {
	if !IsOfficialPlugin(pluginName) {
		return
	}
	enabled, entireEnabled := pluginTelemetryEnabled(ctx)
	if !enabled {
		return
	}
	telemetry.TrackPluginDetached(pluginName, installedPluginVersion(ctx, pluginName, binPath), entireEnabled, versioninfo.Version)
}

// officialPluginInstalls keeps only installs of allowlisted plugins. A
// third-party name never leaves the machine, even as a dependency of an
// official plugin.
func officialPluginInstalls(installs []telemetry.PluginInstall) []telemetry.PluginInstall {
	var out []telemetry.PluginInstall
	for _, inst := range installs {
		if IsOfficialPlugin(inst.Name) {
			inst.Version = telemetryPluginVersion(inst.Version)
			inst.PreviousVersion = telemetryPluginVersion(inst.PreviousVersion)
			out = append(out, inst)
		}
	}
	return out
}

// recordPluginInstalls is where install call sites report completed installs.
// Tests replace it to assert what each call site reports.
//
//nolint:gochecknoglobals // test seam, set and restored by in-package tests.
var recordPluginInstalls = maybeTrackPluginInstalls

// maybeTrackPluginInstalls records completed installs of allowlisted plugins
// when the user has opted in to telemetry.
func maybeTrackPluginInstalls(ctx context.Context, installs ...telemetry.PluginInstall) {
	installs = officialPluginInstalls(installs)
	if len(installs) == 0 {
		return
	}
	enabled, entireEnabled := pluginTelemetryEnabled(ctx)
	if !enabled {
		return
	}
	telemetry.TrackPluginInstallsDetached(installs, entireEnabled, versioninfo.Version)
}
