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
		Short: "Manage the store of sessions started outside a repository",
		Long: "Sessions started outside any repository (with global enable) are kept, redacted with the " +
			"built-in rules and your user_redaction rules, in a local personal store under the Entire " +
			"data directory. `entire doctor` reports where it is. Set a private Entire repository that " +
			"only you can read and they are uploaded there. These commands act as your `entire login`; " +
			"ENTIRE_TOKEN and ENTIRE_CHECKPOINT_TOKEN are ignored.\n\n" +
			"Create the repository first, for example:\n" +
			"  entire repo create sessions --project <your-project>\n" +
			"  entire personal-repo set et/<your-project>/sessions",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	// --insecure-http-auth reaches set, status and push, which call the
	// control plane (insecureHTTPRequested).
	addControlPlaneFlags(cmd)
	cmd.AddCommand(newPersonalRepoSetCmd())
	cmd.AddCommand(newPersonalRepoStatusCmd())
	cmd.AddCommand(newPersonalRepoDisableCmd())
	cmd.AddCommand(newPersonalRepoPushCmd())
	cmd.AddCommand(newPersonalRepoResetCmd())
	cmd.AddCommand(newPersonalRepoShareCopiesCmd())
	return cmd
}
