package entirecli_test

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli"
)

//go:embed skills/entire-cli/SKILL.md
var skill string

//go:embed plugin.json
var manifest string

func TestPluginManifest(t *testing.T) {
	t.Parallel()

	var plugin struct {
		Schema string `json:"$schema"`
		Name   string `json:"name"`
	}
	require.NoError(t, json.Unmarshal([]byte(manifest), &plugin))
	require.Equal(t, "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json", plugin.Schema)
	require.Equal(t, "entire-cli", plugin.Name)
}

func TestSkillCommandExamples(t *testing.T) {
	t.Parallel()

	// The skill uses inline, whitespace-separated examples. Parse them without
	// executing handlers, which would require a repository or a login.
	examples := regexp.MustCompile("`entire ([^`]+)`").FindAllStringSubmatch(skill, -1)
	require.NotEmpty(t, examples)
	for _, example := range examples {
		t.Run(example[1], func(t *testing.T) {
			t.Parallel()

			cmd, args, err := cli.NewRootCmd().Find(strings.Fields(example[1]))
			require.NoError(t, err)
			require.True(t, cmd.Runnable(), "expected a runnable command")
			require.NoError(t, cmd.ParseFlags(args))
			require.NoError(t, cmd.ValidateArgs(cmd.Flags().Args()))
		})
	}
}
