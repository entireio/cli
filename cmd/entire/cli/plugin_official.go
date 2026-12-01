package cli

import "slices"

// Telemetry is recorded only for plugin names listed here. Third-party
// plugin names can carry sensitive identifiers (project, vendor), so
// everything outside this allowlist is invoked silently — see gh's
// extension-telemetry posture for the reasoning. Match is case-sensitive
// and exact; the binary on disk is `entire-<name>`.
//
// Entire-shipped plugins: the entries marked official in
// github.com/entireio/plugin-index. Deliberately an explicit list: not read
// from the index, which --index and ENTIRE_PLUGIN_INDEX_URL can point at a
// catalog that marks anything official, and not derived from other plugin
// lists such as onDemandInstallPluginNames, so no change elsewhere widens what
// telemetry reports. Adding a name is a product decision;
// TestOfficialPlugins_ExactSet pins the set so it cannot change unnoticed.
//
//nolint:gochecknoglobals // package-level allowlist; mutated by tests via snapshot/restore.
var officialPlugins = []string{
	"brain",
	"graph",
	investigatePluginName,
	"rsl",
	"run",
	"stream",
	"upgrade",
}

func IsOfficialPlugin(name string) bool {
	return slices.Contains(officialPlugins, name)
}
