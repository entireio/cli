package cli

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectTrailIntentFlags(t *testing.T) {
	// Serial: replaces the project client seam.
	for _, verb := range []string{"create", "update"} {
		t.Run(verb, func(t *testing.T) {
			for _, tt := range []struct {
				name string
				args []string
				want string
			}{
				{name: "omitted"},
				{name: "canonical", args: []string{"--intent", "line one\nline two"}, want: "line one\nline two"},
				{name: "alias", args: []string{"--body", "legacy"}, want: "legacy"},
				{name: "empty canonical", args: []string{"--intent="}},
				{name: "empty alias", args: []string{"--body="}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					var writes int
					setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
						if r.Method != http.MethodGet {
							writes++
							var wire map[string]any
							assert.NoError(t, json.NewDecoder(r.Body).Decode(&wire))
							want := map[string]any{"title": "Work"}
							if tt.want != "" || (verb == "update" && len(tt.args) > 0) {
								want["body"] = tt.want
							}
							assert.Equal(t, want, wire)
						}
						w.Header().Set("ETag", `"version"`)
						assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
					})
					args := []string{verb, "--project", "gh/acme", "--title", "Work"}
					if verb == "create" {
						args = append(args, "--no-branch")
					} else {
						args = append(args, projectTrailTestID)
					}
					_, _, err := executeProjectTrailTest(t, append(args, tt.args...)...)
					require.NoError(t, err)
					require.Equal(t, 1, writes)
				})
			}
		})
	}
}

func TestProjectTrailIntentFlagHelpAndConflict(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"create", "update"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			out, _, err := executeProjectTrailTest(t, verb, "--help")
			require.NoError(t, err)
			require.Contains(t, out, "--intent")
			require.NotContains(t, out, "--body")

			_, _, err = executeProjectTrailTest(t, verb, "--title", "Work", "--body=", "--intent=Plan")
			require.ErrorContains(t, err, "none of the others can be")
		})
	}
}
