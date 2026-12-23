package changelog

import "testing"

// TestEntryMatchesQuery tests the entryMatchesQuery function.
func TestEntryMatchesQuery(t *testing.T) {
	t.Parallel()

	// Test that an empty query matches
	if !entryMatchesQuery(Entry{}, "", true) {
		t.Errorf("expected empty query to match")
	}

	// Test that a matching title matches
	if !entryMatchesQuery(Entry{Title: "Subagents"}, "subagent", true) {
		t.Errorf("expected title to match")
	}
}
