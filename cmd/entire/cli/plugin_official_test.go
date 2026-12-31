package cli

import (
	"slices"
	"testing"
)

// The allowlist decides which plugin names leave the machine. Changing it is a
// product decision, so the exact set is pinned here: update both together.
func TestOfficialPlugins_ExactSet(t *testing.T) {
	// Not t.Parallel: other tests in this package swap officialPlugins.
	want := []string{"brain", "graph", "investigate", "rsl", "run", "stream", "upgrade"}
	got := slices.Sorted(slices.Values(officialPlugins))
	if !slices.Equal(got, want) {
		t.Errorf("officialPlugins = %v, want exactly %v", got, want)
	}
}

func TestIsOfficialPlugin(t *testing.T) {
	// Snapshot the allowlist so the test is independent of shipped plugins.
	// Cannot t.Parallel — mutates package-level state.
	saved := officialPlugins
	t.Cleanup(func() { officialPlugins = saved })

	officialPlugins = []string{"pgr", "stack"}

	cases := []struct {
		name string
		want bool
	}{
		{"pgr", true},
		{"stack", true},
		{"PGR", false},  // case-sensitive
		{"pgr2", false}, // exact match only
		{"", false},
		{"unknown", false},
	}
	for _, tc := range cases {
		if got := IsOfficialPlugin(tc.name); got != tc.want {
			t.Errorf("IsOfficialPlugin(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
