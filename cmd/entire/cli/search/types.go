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

// NormalizeTrailStatuses trims, lowercases and dedupes --trail-status values
// as NormalizeTypes does --types; the service still validates them.
func NormalizeTrailStatuses(statuses []string) []string {
	var out []string
	for _, st := range statuses {
		if st = strings.ToLower(strings.TrimSpace(st)); st != "" {
			out = AppendUnique(out, st)
		}
	}
	return out
}

// FilePathTypes are the result types a --file-path filter applies to. A
// commit matches only through a checkpoint that touched the path; the other
// types (repos, prs) return nothing under the filter.
var FilePathTypes = []string{"checkpoints", "sessions", "commits", TypesTrails}

// NormalizeFilePaths trims and dedupes --file-path values, keeping their
// order and case; the service validates the paths themselves.
func NormalizeFilePaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		if p = strings.TrimSpace(p); p != "" {
			out = AppendUnique(out, p)
		}
	}
	return out
}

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
