package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/internal/coreapi"
)

func newSAGetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "get <service-account>",
		Short: "Show a service account",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
				r, err := resolveSARef(ctx, c, args[0])
				if err != nil {
					return err
				}
				sa := r.record
				if sa == nil {
					if sa, err = c.GetServiceAccount(ctx, coreapi.GetServiceAccountParams{AccountId: r.ID}); err != nil {
						return err
					}
				}
				if jsonRequested(cmd) {
					return printJSON(cmd.OutOrStdout(), sa)
				}
				project, err := saProjectRef(ctx, c, cmd.ErrOrStderr(), r, sa.ProjectID.Or(""))
				if err != nil {
					return err
				}
				return printFields(cmd.OutOrStdout(), saColumns, saRow(*sa, project))
			})
		},
	}
	addJSONFlag(cmd)
	return cmd
}
