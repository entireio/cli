package cli

import (
	"context"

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
// manifest, or "" when there is none (local-dev and raw-PATH installs) or it
// cannot be read. Best effort: telemetry must never fail the command.
func installedPluginVersion(ctx context.Context, name string) string {
	m, err := LoadPluginManifest(name)
	if err != nil {
		logging.Debug(ctx, "plugin telemetry: read manifest", "plugin", name, "error", err.Error())
		return ""
	}
	if m == nil {
		return ""
	}
	return telemetryPluginVersion(m.Tag)
}

// telemetryPluginVersion returns tag only when it is a semver version, and ""
// otherwise. The name allowlist does not vouch for the tag: a fork installed
// by URL under an official name can be pinned to any tag (--pin accepts
// non-semver ones), and a free-form tag can carry the same identifiers the
// allowlist exists to keep out.
func telemetryPluginVersion(tag string) string {
	if !semver.IsValid(canonicalSemver(tag)) {
		return ""
	}
	return tag
}

// maybeTrackPluginInvocation fires telemetry only for plugins on the
// official allowlist. Third-party plugin names are never sent — see
// IsOfficialPlugin for the rationale.
func maybeTrackPluginInvocation(ctx context.Context, pluginName string) {
	if !IsOfficialPlugin(pluginName) {
		return
	}
	enabled, entireEnabled := pluginTelemetryEnabled(ctx)
	if !enabled {
		return
	}
	telemetry.TrackPluginDetached(pluginName, installedPluginVersion(ctx, pluginName), entireEnabled, versioninfo.Version)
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
