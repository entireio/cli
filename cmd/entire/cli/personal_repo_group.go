package cli

import (
	"github.com/spf13/cobra"
)

// newPersonalRepoGroupCmd is `entire personal-repo`: where the personal
// checkpoint store of sessions started outside any repository is uploaded.
func newPersonalRepoGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   personalRepoCmdName,
		Short: "Upload checkpoints of sessions started outside a repository to your private Entire repository",
		Long: "Sessions started outside any repository keep their checkpoints in a local personal store " +
			"(see `entire doctor`). Set a private Entire repository you own and they are uploaded there, " +
			"redacted with the built-in rules and your user_redaction rules.\n\n" +
			"Create the repository first, for example:\n" +
			"  entire repo create sessions --project <your-project>\n" +
			"  entire personal-repo set et/<your-project>/sessions",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newPersonalRepoSetCmd())
	cmd.AddCommand(newPersonalRepoStatusCmd())
	cmd.AddCommand(newPersonalRepoDisableCmd())
	cmd.AddCommand(newPersonalRepoPushCmd())
	return cmd
}
