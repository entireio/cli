package search

import (
	"fmt"
	"slices"
	"strings"
)

// TypesTrails is the types value for trail results.
const TypesTrails = "trails"

// searchTypes are the types the search service accepts, sent in full when the
// caller names none. The service drops unknown entries silently, so
// NormalizeTypes refuses them: a quietly narrowed list would read as no match.
var searchTypes = []string{"repos", "checkpoints", "commits", "prs", "sessions", TypesTrails}

// TrailStatuses are the trail_status values the search service accepts: the
// parent Trail's status, not a Change's. The service validates them itself,
// so the cli uses this list only for completion.
var TrailStatuses = []string{"open", "closed"}

// NormalizeTypes validates and dedupes a --types list, keeping its order.
func NormalizeTypes(types []string) ([]string, error) {
	var out []string
	for _, t := range types {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if !slices.Contains(searchTypes, t) {
			return nil, fmt.Errorf("invalid --types value %q: must be one of %s", t, strings.Join(searchTypes, ", "))
		}
		out = AppendUnique(out, t)
	}
	return out, nil
}
