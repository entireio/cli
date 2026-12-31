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

			root := cli.NewRootCmd()
			cmd, args, err := root.Find(strings.Fields(example[1]))
			require.NoError(t, err)
			require.True(t, cmd.Runnable(), "expected a runnable command")
			require.NoError(t, cmd.ParseFlags(args))
			require.NoError(t, cmd.ValidateArgs(cmd.Flags().Args()))
			if cmd.Name() == "agent-help" {
				checkHelpTopic(t, cmd.Flags().Args())
			}
		})
	}
}

func checkHelpTopic(t *testing.T, topic []string) {
	t.Helper()

	path := strings.Join(topic, " ")
	if path == "" || path == "<command>" {
		return
	}
	if topic[0] == "stream" {
		// Stream is external. Pin the help paths verified against
		// entire-stream 0.3.0 without requiring it on the test host.
		require.Contains(t, []string{"stream", "stream list", "stream attach", "stream version"}, path)
		return
	}
	cmd, rest, err := cli.NewRootCmd().Find(topic)
	require.NoError(t, err)
	require.Empty(t, rest)
	require.False(t, cmd.Hidden)
}
