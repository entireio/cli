package cli

import (
	"encoding/json"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestProjectTrailUpdateIntentPatch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ flag, want string }{
		{"--title=Work", `{"title":"Work"}`},
		{"--intent=Plan", `{"body":"Plan"}`},
		{"--body=Plan", `{"body":"Plan"}`},
		{"--intent=", `{"body":""}`},
		{"--body=", `{"body":""}`},
	} {
		t.Run(tt.flag, func(t *testing.T) {
			t.Parallel()
			var fields projectTrailFields
			cmd := &cobra.Command{}
			fields.flags(cmd)
			require.NoError(t, cmd.ParseFlags([]string{tt.flag}))
			wire, err := json.Marshal(projectTrailUpdatePatch(cmd, &fields))
			require.NoError(t, err)
			require.JSONEq(t, tt.want, string(wire))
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
