package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// personalRepoReachTimeout bounds status's reachability check.
const personalRepoReachTimeout = 10 * time.Second

// personalRepoStatus is `personal-repo status --json`.
type personalRepoStatus struct {
	Repo        string `json:"repo,omitempty"`
	RepoID      string `json:"repo_id,omitempty"`
	Reachable   *bool  `json:"reachable,omitempty"`
	Unreachable string `json:"unreachable_reason,omitempty"`
	StorePath   string `json:"store_path,omitempty"`
	Checkpoints int    `json:"checkpoints"`
	SizeBytes   int64  `json:"size_bytes"`
	Unpushed    int    `json:"unpushed"`
}

func newPersonalRepoStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdStatus,
		Short: "Show the personal repository and what is waiting to upload",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			ctx := cmd.Context()
			st, ps, err := collectPersonalRepoStatus(ctx)
			if err != nil {
				return err
			}
			if ps != nil {
				reachable, reason := personalRepoReachable(ctx, ps)
				st.Reachable, st.Unreachable = &reachable, reason
			}
			if jsonRequested(cmd) {
				return printJSON(cmd.OutOrStdout(), st)
			}
			printPersonalRepoStatus(cmd.OutOrStdout(), st)
			return nil
		},
	}
	addJSONFlag(cmd)
	return cmd
}

// collectPersonalRepoStatus reads the setting and the local store; it never
// reaches the network.
func collectPersonalRepoStatus(ctx context.Context) (personalRepoStatus, *settings.PersonalStore, error) {
	var st personalRepoStatus
	ps, err := settings.LoadPersonalStore(ctx)
	if err != nil {
		return st, nil, err //nolint:wrapcheck // settings names the block
	}
	if ps != nil {
		st.Repo, st.RepoID = ps.Repo, ps.RepoID
	}
	path, checkpoints, size, err := strategy.PersonalStoreUsage(ctx)
	if err != nil {
		return st, ps, fmt.Errorf("read the personal checkpoint store: %w", err)
	}
	st.StorePath, st.Checkpoints, st.SizeBytes = path, checkpoints, size
	if st.Unpushed, err = strategy.PersonalStoreUnpushed(ctx); err != nil {
		return st, ps, fmt.Errorf("read the personal store's upload queue: %w", err)
	}
	return st, ps, nil
}

// personalRepoReachable reports whether the configured repository resolves to
// a usable URL, and why not.
func personalRepoReachable(ctx context.Context, ps *settings.PersonalStore) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, personalRepoReachTimeout)
	defer cancel()
	c, err := activeCoreClient(ctx)
	if err != nil {
		return false, err.Error()
	}
	if _, err := personalRepoURL(ctx, c, ps); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func printPersonalRepoStatus(w io.Writer, st personalRepoStatus) {
	if st.Repo == "" {
		fmt.Fprintln(w, "Personal repository: not set (checkpoints stay local)")
		fmt.Fprintln(w, "  Set one with: entire personal-repo set et/<project>/<repo>")
	} else {
		fmt.Fprintf(w, "Personal repository: et/%s\n", st.Repo)
		switch {
		case st.Reachable != nil && *st.Reachable:
			fmt.Fprintln(w, "  Reachable: yes")
		case st.Reachable != nil:
			fmt.Fprintf(w, "  Reachable: no (%s)\n", st.Unreachable)
		}
	}
	if st.StorePath == "" {
		fmt.Fprintln(w, "Local store: empty")
		return
	}
	fmt.Fprintf(w, "Local store: %d %s, %s at %s\n", st.Checkpoints, pluralize("checkpoint", st.Checkpoints), humanizeBytes(int(st.SizeBytes)), st.StorePath)
	fmt.Fprintf(w, "Waiting to upload: %d\n", st.Unpushed)
}

// requirePersonalStore loads the setting, failing when none is set.
func requirePersonalStore(ctx context.Context) (*settings.PersonalStore, error) {
	ps, err := settings.LoadPersonalStore(ctx)
	if err != nil {
		return nil, err //nolint:wrapcheck // settings names the block
	}
	if ps == nil {
		return nil, errPersonalRepoNotSet
	}
	return ps, nil
}
