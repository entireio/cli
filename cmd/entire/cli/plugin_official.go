package cli

import "slices"

// Telemetry is recorded only for plugin names listed here. Third-party
// plugin names can carry sensitive identifiers (project, vendor), so
// everything outside this allowlist is invoked silently — see gh's
// extension-telemetry posture for the reasoning. Match is case-sensitive
// and exact; the binary on disk is `entire-<name>`.
//
// Entire-shipped plugins: the entries marked official in
// github.com/entireio/plugin-index (every on-demand name is one of them). Add
// new ones here as they're released. Deliberately static rather than read
// from the index, which --index and ENTIRE_PLUGIN_INDEX_URL can point at a
// catalog that marks anything official.
//
//nolint:gochecknoglobals // package-level allowlist; mutated by tests via snapshot/restore.
var officialPlugins = append(slices.Clone(onDemandInstallPluginNames), "run", selfUpdatePluginName)

func IsOfficialPlugin(name string) bool {
	return slices.Contains(officialPlugins, name)
}
