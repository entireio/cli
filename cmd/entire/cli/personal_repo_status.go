package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/coreapi"
)

// personalRepoReachTimeout bounds status's upload check.
const personalRepoReachTimeout = 10 * time.Second

// personalRepoStatus is `personal-repo status --json`.
type personalRepoStatus struct {
	Repo        string `json:"repo,omitempty"`
	RepoID      string `json:"repo_id,omitempty"`
	AllowShared bool   `json:"allow_shared,omitempty"`
	// Uploadable is whether an upload would proceed now; HeldBack says why
	// not. Both are omitted when no repository is set.
	Uploadable  *bool  `json:"uploadable,omitempty"`
	HeldBack    string `json:"held_back,omitempty"`
	StorePath   string `json:"store_path,omitempty"`
	Checkpoints int    `json:"checkpoints"`
	SizeBytes   int64  `json:"size_bytes"`
	Unpushed    int    `json:"unpushed"`
	// Remedy is the command that uploads waiting checkpoints, when any wait
	// and a repository is set.
	Remedy string `json:"remedy,omitempty"`
}

func newPersonalRepoStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdStatus,
		Short: "Show the personal repository and what is waiting to upload",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return runPersonalRepoStatus(cmd.Context(), cmd.OutOrStdout(), jsonRequested(cmd), activeCoreClient)
		},
	}
	addJSONFlag(cmd)
	return cmd
}

func runPersonalRepoStatus(ctx context.Context, w io.Writer, asJSON bool, newClient func(context.Context) (*coreapi.Client, error)) error {
	st, ps, err := collectPersonalRepoStatus(ctx)
	if err != nil {
		return err
	}
	if ps != nil {
		ok, reason := personalRepoUploadable(ctx, ps, newClient)
		st.Uploadable, st.HeldBack = &ok, reason
		if st.Unpushed > 0 {
			st.Remedy = personalRepoPushRemedy
		}
	}
	if asJSON {
		return printJSON(w, st)
	}
	printPersonalRepoStatus(w, st)
	return nil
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
		st.Repo, st.RepoID, st.AllowShared = ps.Repo, ps.RepoID, ps.AllowShared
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

// personalRepoUploadable runs the checks an upload runs (personalRepoTarget)
// and reports whether it would proceed, and why not.
func personalRepoUploadable(ctx context.Context, ps *settings.PersonalStore, newClient func(context.Context) (*coreapi.Client, error)) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, personalRepoReachTimeout)
	defer cancel()
	c, err := newClient(ctx)
	if err != nil {
		return false, err.Error()
	}
	if _, err := personalRepoTarget(ctx, c, ps); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func printPersonalRepoStatus(w io.Writer, st personalRepoStatus) {
	if st.Repo == "" {
		fmt.Fprintln(w, "Personal repository: not set (checkpoints stay local)")
		fmt.Fprintln(w, "  Set one with: entire personal-repo set et/<project>/<repo>")
	} else {
		fmt.Fprintf(w, "Personal repository: et/%s", st.Repo)
		if st.AllowShared {
			fmt.Fprint(w, " (shared repository allowed)")
		}
		fmt.Fprintln(w)
		switch {
		case st.Uploadable != nil && *st.Uploadable:
			fmt.Fprintln(w, "  Uploads: ready")
		case st.Uploadable != nil:
			fmt.Fprintf(w, "  Uploads: held back (%s)\n", st.HeldBack)
		}
	}
	if st.StorePath == "" {
		fmt.Fprintln(w, "Local store: empty")
		return
	}
	fmt.Fprintf(w, "Local store: %d %s, %s at %s\n", st.Checkpoints, pluralize("checkpoint", st.Checkpoints), humanizeBytes(int(st.SizeBytes)), st.StorePath)
	fmt.Fprintf(w, "Waiting to upload: %d\n", st.Unpushed)
	if st.Remedy != "" {
		fmt.Fprintf(w, "  Upload them now: %s\n", st.Remedy)
	}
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
