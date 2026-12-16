package cli

import (
	"github.com/spf13/cobra"
)

// personalRepoCmdName is the `entire personal-repo` group.
const personalRepoCmdName = "personal-repo"

// newPersonalRepoGroupCmd is `entire personal-repo`: the personal store that
// keeps sessions started outside any repository.
func newPersonalRepoGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   personalRepoCmdName,
		Short: "Manage the local store of sessions started outside a repository",
		Long: "Sessions started outside any repository (with global enable) are kept, redacted with the " +
			"built-in rules and your user_redaction rules, in a local personal store under the Entire " +
			"data directory. `entire doctor` reports where it is.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newPersonalRepoResetCmd())
	return cmd
}
