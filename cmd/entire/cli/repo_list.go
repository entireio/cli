package cli

import (
	"context"
	"fmt"

	"github.com/entireio/cli/internal/coreapi"
	"github.com/spf13/cobra"
)

// repoListPaging is `repo list`'s walk and page flags.
type repoListPaging struct {
	limit, pageSize int
	pageToken       string
	all, noPager    bool
}

const repoListProjectEmpty = "No repositories found in this project."

// repoListProject is one `repo list --project` run: the project as resolved
// (set inside the core call, read by the row func at render time, which is
// always after the resolve) and the table it renders into.
type repoListProject struct {
	ref     string
	project resolvedRef
	headers []string
	row     func(coreapi.Repo) []string
}

// runRepoListProject lists one project's repositories, given as et/<name> or
// gh/<owner> (or, from older scripts, a bare name or ULID). Both kinds go
// through the project's own repo listing, which the server pages, so
// --project gh/<owner> pages like an Entire project rather than filtering
// the whole repo directory.
func runRepoListProject(cmd *cobra.Command, projectRef string, o repoListPaging) error {
	// The row func is built here, where the real writer decides color.
	l := &repoListProject{ref: projectRef}
	st := newStatusStyles(cmd.OutOrStdout())
	l.headers = styledHeaders(st, repoColumns)
	l.row = repoRowStyled(st, &l.project)
	if pageModeRequested(cmd) {
		return flushThroughPager(cmd, o.noPager, func() error {
			return runCore(cmd, func(ctx context.Context, c *coreapi.Client) error { return l.page(ctx, cmd, c, o) })
		})
	}
	view := listView[coreapi.Repo]{
		table:  func([]coreapi.Repo) ([]string, func(coreapi.Repo) []string) { return l.headers, l.row },
		toJSON: func(repos []coreapi.Repo) (any, error) { return repoListJSON(repos, l.project.Ref) },
	}
	return flushThroughPager(cmd, o.noPager, func() error {
		return runCoreListShaped(cmd, repoListProjectEmpty, view, func(ctx context.Context, c *coreapi.Client) ([]coreapi.Repo, error) {
			return l.walk(ctx, cmd, c, o)
		})
	})
}

func (l *repoListProject) resolve(ctx context.Context, c *coreapi.Client) error {
	var err error
	l.project, err = resolveProjectRefNamed(ctx, c, l.ref)
	return err
}

// fetch reads one page of the project's repositories.
func (l *repoListProject) fetch(ctx context.Context, c *coreapi.Client, cursor string, pageSize int) ([]coreapi.Repo, string, error) {
	params := coreapi.ListProjectReposParams{ProjectId: l.project.ID}
	if cursor != "" {
		params.PageToken = coreapi.NewOptString(cursor)
	}
	if pageSize > 0 {
		params.PageSize = coreapi.NewOptInt32(int32(pageSize)) //nolint:gosec // G115: validatePageSize bounds it
	}
	out, err := c.ListProjectRepos(ctx, params)
	if err != nil {
		return nil, "", err
	}
	return out.Repos, out.NextPageToken.Or(""), nil
}

// page is the single-page cursor passthrough (--page-size/--page-token).
func (l *repoListProject) page(ctx context.Context, cmd *cobra.Command, c *coreapi.Client, o repoListPaging) error {
	if err := l.resolve(ctx, c); err != nil {
		return err
	}
	repos, next, err := l.fetch(ctx, c, o.pageToken, o.pageSize)
	if err != nil {
		return err
	}
	if jsonRequested(cmd) {
		items, err := repoListJSON(repos, l.project.Ref)
		if err != nil {
			return err
		}
		return renderCoreListPage(cmd, repoListProjectEmpty, nil, nil, items, next)
	}
	return renderCoreListPage(cmd, repoListProjectEmpty, l.headers, l.row, repos, next)
}

// walk is the default bounded cursor walk. Rows render in server order with
// no local filters or sort, so --limit bounds the fetch directly; without it
// the default budget bounds the walk instead.
func (l *repoListProject) walk(ctx context.Context, cmd *cobra.Command, c *coreapi.Client, o repoListPaging) ([]coreapi.Repo, error) {
	if err := l.resolve(ctx, c); err != nil {
		return nil, err
	}
	budget := coreListFetchBudget
	switch {
	case o.all:
		budget = 0 // unbounded
	case o.limit > 0:
		budget = o.limit
	}
	repos, partial, err := fetchPagesBounded(ctx, budget, func(ctx context.Context, cursor string) ([]coreapi.Repo, string, error) {
		return l.fetch(ctx, c, cursor, 0)
	})
	if err != nil {
		return nil, err
	}
	// An explicit --limit is not a surprise, so only the default budget's
	// stop is disclosed. Printed for --json too: a script acting on silently
	// partial data is the worst outcome, and stderr never corrupts the
	// stdout JSON.
	if partial && o.limit == 0 {
		fmt.Fprintf(cmd.ErrOrStderr(),
			"Note: the project has more repositories; showing the first %d fetched — pass --all to fetch everything.\n",
			len(repos))
	}
	if o.limit > 0 && len(repos) > o.limit {
		repos = repos[:o.limit] // trim a page overshoot
	}
	return repos, nil
}
