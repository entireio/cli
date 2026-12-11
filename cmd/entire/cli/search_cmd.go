package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/codesearch"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/search"
	"github.com/entireio/cli/cmd/entire/cli/telemetry"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/spf13/cobra"
)

func newSearchCmd() *cobra.Command { //nolint:maintidx // command wiring is inherently complex
	var (
		jsonOutput       bool
		compactOutput    bool
		codeFlag         bool
		caseSensitive    bool
		limitFlag        int
		pageFlag         int
		authorFlag       string
		dateFlag         string
		branchFlag       string
		repoFlags        []string
		allReposFlag     bool
		insecureHTTPAuth bool
		typesFlag        []string
		trailStatusFlags []string
		filePathFlags    []string
	)

	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Search checkpoints, commits, sessions, and trails using semantic and keyword matching",
		Long: `Search checkpoints, commits, sessions, and trails using hybrid search (semantic + keyword),
powered by the Entire search service.

Requires authentication via 'entire login' (GitHub device flow).

By default, results are scoped to the current repository. Use --all-repos to
search across all accessible repos.

Run without arguments to open an interactive search. Results are
displayed in an interactive table. Use --json for machine-readable output,
and add --compact for a trimmed per-result shape suited to agents (implies
--json): id, type, repo, branch, author, date, files touched, score, match
snippet, and a truncated title instead of the full prompt (repo hits add
description and checkpoint count). Fetch full detail
for a single result with 'entire checkpoint explain <id>', or add --full to
that command to pull the checkpoint's entire session transcript; for a trail
hit, use 'entire trail show <id>' instead, adding --project gh/<owner> or
et/<project> for a trail outside this repo's namespace. For a
checkpoint or commit hit from another repo, add --repo gh/<owner>/<repo> for
a GitHub mirror or --repo et/<project>/<repo> for an Entire-native repo. The
forge prefix is required, and the hit's id must be ` + explainRepoTargetShapes + `
(a SHA is resolved to its checkpoint by that repo's Entire API). Prefixes
cannot be resolved in another repo. This is unrelated to this command's
--repo filter below.

CLI queries also support inline filters like author:<name>, date:<week|month>,
branch:<name>, repo:<owner/name>, and repo:* to search all accessible repos.

Results include trails by default; --types narrows the result types. A trail
hit is grouped by its parent Trail within the returned page and lists the
matched Changes with their number, status, matched sections, and files
touched; commits, checkpoints, and sessions stay separate results.
--trail-status filters trails only, so with it a search returns only trails;
with --types, the list must include trails. It matches the parent Trail's
status (open or closed), not its Changes'. --file-path keeps only work that
touched a path: an exact path, a directory (trailing /) or a glob, repeatable.
It applies to checkpoints, sessions and trails; a commit matches only when it
is linked to a checkpoint that touched the path, and repos and prs return
nothing under it. To find one Trail, put its
Trail ID (or a Change ID) in the query: it is looked up exactly. A project
Trail number such as #166 in the query is matched as text.`,
		Example: "  entire search \"retry backoff\" --json\n  entire search \"retry backoff\" --json --compact\n  entire search \"auth timeout author:alice date:week\"\n  entire search \"token refresh\" --trail-status open --compact\n  entire search \"retry\" --file-path internal/auth/\n  entire search 01M90E4H8Y1JNPHHXF935YK8PH --types trails\n  entire search --code \"parseToken\"",
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			query := strings.Join(args, " ")

			if caseSensitive && !codeFlag {
				return errors.New("--case-sensitive can only be used with --code")
			}

			if compactOutput {
				if codeFlag {
					return errors.New("--compact cannot be used with --code")
				}
				jsonOutput = true // compact is a JSON shape
			}

			if codeFlag {
				if err := codeSearchFlagConflict(cmd, authorFlag, dateFlag, branchFlag, typesFlag, trailStatusFlags, filePathFlags); err != nil {
					return err
				}

				// For code search, only extract repo: inline filters from
				// the query. Other checkpoint filters (author:, date:,
				// branch:) are not supported and must be preserved as
				// literal search text so "author:foo" searches for that
				// string in code rather than being silently consumed.
				codeQuery, inlineRepos := extractInlineRepoFilters(query)
				codeRepos := search.AppendUnique(nil, repoFlags...)
				codeRepos = search.AppendUnique(codeRepos, inlineRepos...)
				// repo:* or --all-repos means "all repos" — no filter.
				// Otherwise, if no explicit filter was given, scope to the
				// current repo (matching the checkpoint-search default).
				hasAllRepos := allReposFlag
				for _, r := range codeRepos {
					if r == search.AllReposFilter {
						hasAllRepos = true
					}
				}
				if hasAllRepos {
					codeRepos = nil
				} else {
					// Remove any stray "*" entries.
					filtered := codeRepos[:0]
					for _, r := range codeRepos {
						if r != search.AllReposFilter {
							filtered = append(filtered, r)
						}
					}
					codeRepos = filtered

					// No explicit repo filter → derive from git origin remote.
					// Use forge-prefixed slug so et/ forge repos match the index.
					if len(codeRepos) == 0 {
						slug := currentRepoSlugWithForge(ctx)
						if slug == "" {
							return errors.New("could not determine current repository for code search (use --repo or --all-repos)")
						}
						codeRepos = []string{slug}
					}
				}
				return runCodeSearch(ctx, cmd, codeSearchOpts{
					query:         codeQuery,
					repoFilters:   codeRepos,
					limit:         limitFlag,
					limitExplicit: cmd.Flags().Changed("limit"),
					caseSensitive: caseSensitive,
					jsonOutput:    jsonOutput,
					insecureHTTP:  insecureHTTPAuth,
					commandPath:   cmd.CommandPath(),
				})
			}

			trailStatusFlags = search.NormalizeTrailStatuses(trailStatusFlags)
			types, err := searchResultTypes(typesFlag, trailStatusFlags)
			if err != nil {
				return err
			}
			filePathFlags = search.NormalizeFilePaths(filePathFlags)
			if err := filePathTypesConflict(types, filePathFlags); err != nil {
				return err
			}

			// Extract inline filters (author:, date:, branch:, repo:) from query args.
			// Keep the raw query for code search (which preserves author:/date:/branch:
			// as literal text via extractInlineRepoFilters).

			rawQuery := query
			parsed := search.ParseSearchInput(query)
			query = parsed.Query
			if authorFlag == "" {
				authorFlag = parsed.Author
			}
			if dateFlag == "" {
				dateFlag = parsed.Date
			}
			if branchFlag == "" {
				branchFlag = parsed.Branch
			}
			// Merge --repo flag values with inline repo: filters (flags first),
			// deduped. Repeatable/comma-separated --repo mirrors code-search UX.
			repos := search.AppendUnique(nil, repoFlags...)
			repos = search.AppendUnique(repos, parsed.Repos...)
			if err := search.ValidateRepoFilters(repos); err != nil {
				return fmt.Errorf("validating repo filter: %w", err)
			}

			// Check for repo:* in inline filters
			allRepos := allReposFlag
			if len(repos) == 1 && repos[0] == search.AllReposFilter {
				allRepos = true
			}

			w := cmd.OutOrStdout()
			isTerminal := interactive.IsTerminalWriter(w)
			// Mirror search.Config.HasFilters (incl. --all-repos) so an empty
			// query with only filters isn't rejected here. This guard runs
			// before git/auth, so it can't call searchCfg.HasFilters() directly.
			hasFilters := authorFlag != "" || dateFlag != "" || branchFlag != "" || len(repos) > 0 || allRepos ||
				len(trailStatusFlags) > 0 || len(filePathFlags) > 0

			// Fast-fail: no query + non-interactive mode = error (before auth/git checks)
			if query == "" && !hasFilters && (jsonOutput || !isTerminal || IsAccessibleMode()) {
				return errors.New("query required when using --json, accessible mode, or piped output. Usage: entire search <query>")
			}

			// Default scope is the current repo, named with its forge like the
			// --code path, so an Entire-native clone (et/) searches as itself.
			// With an explicit scope the origin is not needed at all.
			forge, owner, repoName, err := resolveDefaultSearchRepo(ctx, allRepos || len(filterRepoWildcards(repos)) > 0)
			if err != nil {
				return err
			}

			// Semantic search goes to the v4 query-serve path (entire-api
			// cell gateway) via newSemanticSearcher, which fans out across
			// cells with the login JWT as bearer (ENT-1055).
			// Instrumented at the seam so the TUI's re-searches and
			// pagination emit outcome telemetry too, not just this one-shot.
			searcher := instrumentSemanticSearcher(cmd.CommandPath(), newSemanticSearcher(insecureHTTPAuth))

			searchCfg := search.Config{
				Forge:    forge,
				Owner:    owner,
				Repo:     repoName,
				Repos:    repos,
				AllRepos: allRepos,
				Query:    query,
				Limit:    limitFlag,
				Page:     pageFlag,
				Author:   authorFlag,
				Date:     dateFlag,
				Branch:   branchFlag,

				Types:         types,
				TrailStatuses: trailStatusFlags,
				FilePaths:     filePathFlags,
			}

			// Use wildcard query when only filters are provided
			if query == "" && searchCfg.HasFilters() {
				searchCfg.Query = search.WildcardQuery
			}

			// No query provided + interactive = open TUI with search bar focused
			if query == "" && !searchCfg.HasFilters() {
				if !hasSearchTab(types) {
					return errors.New("query required with --types " + strings.Join(types, ",") + ": the interactive search has no tab for them")
				}
				searchCfg.Limit = search.DefaultLimit
				styles := newStatusStyles(w)
				model := newSearchModel(nil, "", 0, searchCfg, styles, buildCodeSearchOpts(cmd.CommandPath(), forge, owner, repoName, nil, false, insecureHTTPAuth))
				model.semanticSearch = searcher
				configureSearchModelScope(ctx, &model, repoFlags, allReposFlag)
				model.mode = modeSearch
				model.input.Focus()
				model.codeLoading = false // don't fetch until a query is entered
				p := tea.NewProgram(model)
				if _, err := p.Run(); err != nil {
					return fmt.Errorf("TUI error: %w", err)
				}
				return nil
			}

			// Fetch a full page (DefaultLimit, matching the web UI) up front and
			// paginate client-side for all output modes; the requested --limit
			// only controls the client-side page size.
			requestedLimit := searchCfg.Limit
			requestedPage := searchCfg.Page
			searchCfg.Limit = search.DefaultLimit
			searchCfg.Page = 0 // let API default to page 1

			resp, err := searcher(ctx, searchCfg)
			if err != nil {
				return fmt.Errorf("search failed: %w", err)
			}
			for _, warning := range resp.Warnings {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+warning)
			}

			// JSON output: explicit flag or piped/redirected stdout
			if jsonOutput || !isTerminal {
				if compactOutput {
					return writeSearchCompactJSON(w, resp, requestedLimit, requestedPage)
				}
				return writeSearchJSON(w, resp, requestedLimit, requestedPage)
			}

			styles := newStatusStyles(w)

			// Static table in accessible mode, and for types with no tab.
			if IsAccessibleMode() || !hasSearchTab(types) {
				if len(resp.Results) == 0 {
					fmt.Fprintln(w, "No results found.")
					return nil
				}
				renderSearchStatic(w, resp.Results, query, resp.Total, searchTotalIsLowerBound(resp), styles)
				return nil
			}

			// Interactive TUI
			codeOpts := buildCodeSearchOpts(cmd.CommandPath(), forge, owner, repoName, repos, allRepos, insecureHTTPAuth)
			if codeOpts != nil {
				// Use extractInlineRepoFilters on the raw query so author:/date:/branch:
				// tokens are preserved as literal code-search text, matching --code and
				// the TUI submit path. Inline repo: filters override the flag-based
				// scope, consistent with TUI re-search behavior.
				codeQuery, inlineRepos := extractInlineRepoFilters(rawQuery)
				codeOpts.query = codeQuery // empty → no initial code search (gated in newSearchModel)
				if len(inlineRepos) > 0 {
					if hasAllReposFilter(inlineRepos) {
						codeOpts.repoFilters = nil
					} else {
						codeOpts.repoFilters = inlineRepos
					}
				}
			}
			model := newSearchModel(resp.Results, query, resp.Total, searchCfg, styles, codeOpts)
			model.semanticSearch = searcher
			configureSearchModelScope(ctx, &model, repoFlags, allReposFlag)
			model.warning = strings.Join(resp.Warnings, "; ")
			// The initial response's counts metadata must reach the model the
			// same way a re-search's does, or the tab counts and their
			// lower-bound "+" are missing on the first view (ENT-1777).
			model.counts = resp.Counts
			model.countsLowerBound = resp.CountsLowerBound
			p := tea.NewProgram(model)
			if _, err := p.Run(); err != nil {
				return fmt.Errorf("TUI error: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	cmd.Flags().BoolVar(&compactOutput, "compact", false, "Trimmed JSON output for agents: id, repo, files touched, score, match snippet, and a truncated title instead of the full prompt (implies --json)")
	cmd.Flags().BoolVar(&codeFlag, "code", false, "Search code content across repositories")
	cmd.Flags().BoolVar(&caseSensitive, "case-sensitive", false, "Case-sensitive code search (only with --code)")
	cmd.Flags().IntVar(&limitFlag, "limit", resultsPerPage, "Maximum number of results (per page for checkpoint search, total for --code)")
	cmd.Flags().IntVar(&pageFlag, "page", 1, "Page number (1-based)")
	cmd.Flags().StringVar(&authorFlag, "author", "", "Filter by author name")
	cmd.Flags().StringVar(&dateFlag, "date", "", "Filter by time period (week or month)")
	cmd.Flags().StringVar(&branchFlag, "branch", "", "Filter by branch name")
	cmd.Flags().StringSliceVar(&repoFlags, "repo", nil, "Filter by repository (gh/owner/repo, et/proj/repo, owner/repo, ULID, or *); repeatable and comma-separated for multiple repos")
	cmd.Flags().BoolVar(&allReposFlag, "all-repos", false, "Search all accessible repos instead of just the current one")
	cmd.Flags().StringSliceVar(&typesFlag, "types", nil, "Limit result types (repos, checkpoints, commits, prs, sessions, trails); comma-separated. Default: all")
	cmd.Flags().StringSliceVar(&trailStatusFlags, "trail-status", nil, "Filter trails by the parent Trail's status (open, closed), not its Changes'; repeatable. Searches trails only")
	// StringArray, not StringSlice: a glob such as "src/{a,b}/*.go" carries commas.
	cmd.Flags().StringArrayVar(&filePathFlags, "file-path", nil, "Only results that touched this path: an exact path, a directory (trailing /), or a glob; repeatable. Applies to checkpoints, sessions, trails, and commits linked to a checkpoint")
	addInsecureHTTPAuthFlag(cmd, &insecureHTTPAuth)

	cmd.RegisterFlagCompletionFunc("date", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) { //nolint:errcheck,gosec // only fails if the flag isn't defined; defined directly above
		return []string{"week", "month"}, cobra.ShellCompDirectiveNoFileComp
	})
	cmd.RegisterFlagCompletionFunc("trail-status", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) { //nolint:errcheck,gosec // only fails if the flag isn't defined; defined directly above
		return search.TrailStatuses, cobra.ShellCompDirectiveNoFileComp
	})
	cmd.RegisterFlagCompletionFunc("repo", completeRepoFlag) //nolint:errcheck,gosec // only fails if the flag isn't defined; defined directly above

	return cmd
}

// resolveDefaultSearchRepo derives the current repo's forge-qualified
// coordinates from the origin remote for the default (current-repo) scope,
// mirroring the --code path: native (et/) and GitHub (gh/) repos keep their
// forge so same-named repos across forges cannot be conflated. When the
// caller supplied an explicit scope (--repo, repo:, --all-repos), an
// unreadable origin is not an error — the search does not need the current
// repo — and empty coordinates are returned.
func resolveDefaultSearchRepo(ctx context.Context, explicitScope bool) (forge, owner, repo string, err error) {
	if explicitScope {
		return "", "", "", nil
	}
	forge, owner, repo, err = gitremote.ResolveRemoteRepo(ctx, "origin")
	if err == nil && (owner == "" || repo == "") {
		err = errors.New("origin remote names no owner/repo")
	}
	if err != nil {
		return "", "", "", fmt.Errorf("could not determine current repository for search (use --repo or --all-repos): %w", err)
	}
	return forge, owner, repo, nil
}

// configureSearchModelScope separates persistent command flags from removable
// inline filters. Origin discovery stays lazy until a search needs the default.
func configureSearchModelScope(ctx context.Context, model *searchModel, repoFlags []string, allRepos bool) {
	model.fallbackRepos = repoFlags
	model.searchCfg.AllRepos = allRepos || hasAllReposFilter(repoFlags)
	cfg := model.searchCfg
	defaults := buildCodeSearchOpts(model.codeSearchOpts.commandPath, cfg.Forge, cfg.Owner, cfg.Repo, repoFlags, model.searchCfg.AllRepos, model.codeSearchOpts.insecureHTTP)
	model.codeSearchDefaults = defaults
	if model.searchCfg.AllRepos || len(repoFlags) > 0 || (cfg.Owner != "" && cfg.Repo != "") {
		return
	}
	resolve := func() ([]string, error) {
		forge, owner, repo, err := resolveDefaultSearchRepo(ctx, false)
		if err != nil {
			return nil, err
		}
		slugs, _ := (search.Config{Forge: forge, Owner: owner, Repo: repo}).ScopeSlugs()
		return slugs, nil
	}
	defaults.resolveRepos = resolve
	searcher := model.semanticSearch
	model.semanticSearch = func(searchCtx context.Context, cfg search.Config) (*search.Response, error) {
		if !cfg.AllRepos && len(cfg.Repos) == 0 {
			repos, err := resolve()
			if err != nil {
				return nil, err
			}
			cfg.Repos = repos
		}
		return searcher(searchCtx, cfg)
	}
}

// completeRepoFlag returns shell-completion suggestions for the search
// command's --repo flag. "*" is always offered so the wildcard works
// regardless of auth state. Errors are swallowed (rather than surfaced via
// ShellCompDirectiveError) because completion runs on every TAB press and
// must never pollute the user's prompt with error output.
func completeRepoFlag(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	suggestions := []string{"*"}
	repos, err := listCompletionRepoIndex(cmd.Context(), toComplete)
	if err != nil {
		return suggestions, cobra.ShellCompDirectiveNoFileComp
	}
	for _, slug := range checkpointRepoSlugs(repos) {
		if strings.HasPrefix(strings.ToLower(slug), strings.ToLower(toComplete)) {
			suggestions = append(suggestions, slug)
		}
	}
	return suggestions, cobra.ShellCompDirectiveNoFileComp
}

type codeSearchOpts struct {
	// resolveRepos lazily supplies the current repo after an inline scope is removed.
	resolveRepos    func() ([]string, error)
	query           string
	repoFilters     []string
	resolvedRepoIDs []string // ULIDs resolved from repoFilters via repo index
	limit           int
	limitExplicit   bool // user passed --limit; don't override for text display
	caseSensitive   bool
	jsonOutput      bool
	insecureHTTP    bool
	// commandPath is the invoking cobra command path, carried here because
	// searchAllCells emits outcome telemetry and the TUI's code tab calls it
	// long after the command layer returns.
	commandPath string
}

// extractInlineRepoFilters extracts only repo: prefixed filters from a query
// string, returning the remaining query text and the list of repo values.
// Unlike search.ParseSearchInput, this does NOT consume author:, date:, or
// branch: tokens — those are checkpoint-search-only and should be treated as
// literal text in code search queries.
func extractInlineRepoFilters(query string) (remaining string, repos []string) {
	var kept []string
	for _, part := range strings.Fields(query) {
		if strings.HasPrefix(part, "repo:") {
			// Split comma-separated values (repo:a,b → [a, b]), matching
			// checkpoint search's parseListFilter behavior. Trim quotes so
			// repo:"gh/owner/repo" works like the unquoted form.
			for _, v := range strings.Split(part[5:], ",") {
				v = strings.Trim(v, `"'`)
				if v != "" {
					repos = append(repos, v)
				}
			}
		} else {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, " "), repos
}

// hasAllReposFilter returns true if repos contains the wildcard "*" filter.
func hasAllReposFilter(repos []string) bool {
	for _, r := range repos {
		if r == search.AllReposFilter {
			return true
		}
	}
	return false
}

// searchTotalIsLowerBound reports whether a per-type cap cut the results, so
// the static total is a floor. Not CountsLowerBound: trails are always marked
// there, which would put "+" on every search that returns trails.
func searchTotalIsLowerBound(resp *search.Response) bool {
	return len(resp.TruncatedTypes) > 0
}

// codeSearchFlagConflict refuses the first set flag that only applies to
// checkpoint search.
func codeSearchFlagConflict(cmd *cobra.Command, author, date, branch string, types, trailStatuses, filePaths []string) error {
	for _, f := range []struct {
		set  bool
		name string
	}{
		{author != "", "--author"},
		{date != "", "--date"},
		{branch != "", "--branch"},
		{cmd.Flags().Changed("page"), "--page"},
		{len(types) > 0, "--types"},
		{len(trailStatuses) > 0, "--trail-status"},
		{len(filePaths) > 0, "--file-path"},
	} {
		if f.set {
			return fmt.Errorf("%s cannot be used with --code", f.name)
		}
	}
	return nil
}

// searchResultTypes validates --types and --trail-status and returns the types
// to request.
func searchResultTypes(typesFlag, trailStatuses []string) ([]string, error) {
	types, err := search.NormalizeTypes(typesFlag)
	if err != nil {
		return nil, fmt.Errorf("validating --types: %w", err)
	}
	return trailFilterTypes(types, len(trailStatuses) > 0)
}

// trailFilterTypes narrows a search with no --types to trails when
// --trail-status is set, and refuses an explicit --types that leaves trails
// out: the search service would reject the filter (400) rather than apply it.
func trailFilterTypes(types []string, trailStatus bool) ([]string, error) {
	if !trailStatus || slices.Contains(types, search.TypesTrails) {
		return types, nil
	}
	if len(types) == 0 {
		return []string{search.TypesTrails}, nil
	}
	return nil, errors.New("--trail-status needs --types to include trails")
}

// filePathTypesConflict refuses --file-path with a --types list none of whose
// types can take it: the search service would reject the filter (400) rather
// than apply it. No --types searches every type, which always includes one.
func filePathTypesConflict(types, filePaths []string) error {
	if len(filePaths) == 0 || len(types) == 0 {
		return nil
	}
	for _, t := range types {
		if slices.Contains(search.FilePathTypes, t) {
			return nil
		}
	}
	return fmt.Errorf("--file-path needs --types to include one of: %s", strings.Join(search.FilePathTypes, ", "))
}

// filterRepoWildcards returns repos with AllReposFilter entries removed.
func filterRepoWildcards(repos []string) []string {
	var out []string
	for _, r := range repos {
		if r != search.AllReposFilter {
			out = append(out, r)
		}
	}
	return out
}

// buildCodeSearchOpts returns a *codeSearchOpts pre-populated with repo filters.
// It honors --repo, --all-repos, and inline repo: filters from the command line;
// when none are specified, it reuses the already-resolved origin coordinates.
func buildCodeSearchOpts(commandPath, forge, owner, repoName string, repos []string, allRepos, insecureHTTP bool) *codeSearchOpts {
	var repoFilters []string
	switch {
	case allRepos:
		// nil repoFilters → searchAllCells searches all repos
	case len(repos) > 0:
		repoFilters = repos
	default:
		slug := owner + "/" + repoName
		if forge != "" {
			slug = forge + "/" + slug
		}
		repoFilters = []string{slug}
	}
	return &codeSearchOpts{
		repoFilters:  repoFilters,
		limit:        search.DefaultLimit,
		insecureHTTP: insecureHTTP,
		commandPath:  commandPath,
	}
}

// codeSearchCellTimeout bounds each per-cell search call (login refresh + API).
const codeSearchCellTimeout = 30 * time.Second

// runCodeSearch handles the --code flag path: search code content via peregrine.
//
// When a repo filter is specified, it routes to that repo's owning cell.
// Without a filter, it fans out across all cells that host the user's repos
// (mirroring the BFF's /api/v1/stream endpoint): list repos from the control
// plane, group by cell/jurisdiction, search each cell in parallel, merge.
func runCodeSearch(ctx context.Context, cmd *cobra.Command, opts codeSearchOpts) error {
	if opts.query == "" {
		return errors.New("query required for code search. Usage: entire search --code <query>")
	}

	w := cmd.OutOrStdout()
	textOutput := !opts.jsonOutput && interactive.IsTerminalWriter(w)

	// Text output shows up to maxCodeSearchFiles files with a few matches
	// each, so fetch a deeper result set than the default --limit (which is
	// tuned for flat JSON output) unless the user asked for a specific limit.
	if textOutput && !opts.limitExplicit {
		opts.limit = codeSearchTextFetchLimit
	}

	// Always fan out via searchAllCells — it fetches the repo index,
	// resolves slugs to ULIDs, and handles single- vs multi-jurisdiction.
	// searchAllCells emits the outcome telemetry itself, so the TUI's code
	// tab (which calls it directly) is covered too.
	resp, err := searchAllCells(ctx, opts)
	if err != nil {
		return err
	}

	if !textOutput {
		return writeCodeSearchJSON(w, resp)
	}

	writeCodeSearchText(w, resp, newStatusStyles(w), opts.caseSensitive)
	return nil
}

// searchAllCells fans out code search across all cells that host the user's
// repos, using the shared cell-routing foundation (cell_fanout.go):
//  1. List repos from the control plane (entire-core) to discover cells
//  2. Resolve repo slug filters to ULIDs
//  3. Group by cell and resolve baseURLs via the shared helpers
//  4. Fan out via fanOutCells with per-cell codesearch.Search calls
//  5. Merge results (sorted by score, capped to limit)
//
// Every call emits one cli_search_completed outcome — this is the code-search
// seam shared by the one-shot --code path and the TUI's code tab, so
// instrumenting here covers both by construction.
func searchAllCells(ctx context.Context, opts codeSearchOpts) (resp *codesearch.SearchResponse, err error) {
	start := time.Now()
	defer func() {
		var result searchOutcomeResult
		if resp != nil {
			result = searchOutcomeResult{
				count:              len(resp.Results),
				coverageIncomplete: len(resp.FailedJurisdictions) > 0 || len(resp.SkippedRepos) > 0,
			}
		}
		emitSearchOutcome(ctx, opts.commandPath, telemetry.SearchModeCode, result, time.Since(start), err)
	}()
	// Step 1: Get repos index from the control plane. *coreapi.Client
	// satisfies cellCoreClient (passed to resolveCellBaseURLs below as such).
	coreClient, err := coreapi.New()
	if err != nil {
		if errors.Is(err, auth.ErrNotLoggedIn) {
			return nil, loginHintErr(err)
		}
		return nil, fmt.Errorf("resolving control-plane client: %w", err)
	}

	reposCtx, reposCancel := context.WithTimeout(ctx, 10*time.Second)
	defer reposCancel()

	repoIndex, err := coreClient.ListRepos(reposCtx, coreapi.ListReposParams{})
	if err != nil {
		return nil, fmt.Errorf("listing repos for cell discovery: %w", err)
	}

	if repoIndex.Truncated {
		logging.Warn(ctx, "repo index truncated; code search results may be incomplete")
	}

	// Step 2: Resolve repo slug filters to ULIDs and narrow to matching cells.
	indexRepos := repoIndex.Repos
	if len(opts.repoFilters) > 0 {
		resolved, filtered := resolveRepoFilters(opts.repoFilters, repoIndex.Repos)
		if len(resolved) == 0 {
			hint := ""
			if repoIndex.Truncated {
				hint = " (repo index was truncated — the repo may exist but was not included)"
			}
			return nil, fmt.Errorf("no matching repositories found for filter %q%s", opts.repoFilters, hint)
		}
		opts.resolvedRepoIDs = resolved
		indexRepos = filtered
	}

	// Step 3: Group repos by cell and resolve baseURLs via shared helpers.
	// Routes by routedRepoPlacement like semantic search (see its doc). The
	// CLI is deliberately ahead of the BFF's code-search.ts here, which stays
	// canonical until its code-read chain (/symbols, /usages, file viewer)
	// flips with it — identical behavior until then, and core electing
	// divergent primaries is gated on that web flip (tracked on ENT-1776).
	pinned := len(opts.repoFilters) > 0
	cells, skippedRepos := groupReposByCell(indexRepos)
	skippedRepos = reportableSkippedRepos(ctx, pinned, len(cells), skippedRepos)
	if len(cells) == 0 {
		return &codesearch.SearchResponse{SkippedRepos: skippedRepos}, nil
	}
	resolveCellBaseURLs(ctx, coreClient, cells)

	// Step 4: Fan out via the shared fanOutCells helper.
	// Each cell gets the full limit for single-cell, or 2x for multi-cell so
	// the merge sees enough candidates from every region for proper global
	// ranking. mergeSearchResults applies the final cap.
	perCellLimit := opts.limit
	if len(cells) > 1 && perCellLimit > 0 {
		perCellLimit *= 2
	}
	results, err := fanOutCells(ctx, opts.insecureHTTP, codeSearchCellTimeout, cells, func(ctx context.Context, group cellGroup, client *api.Client) (*codesearch.SearchResponse, error) {
		var repoIDs []string
		if len(opts.resolvedRepoIDs) > 0 {
			repoIDs = group.repoIDs
		}
		req := codesearch.SearchRequest{
			Query:         opts.query,
			Repos:         repoIDs,
			CaseSensitive: opts.caseSensitive,
		}
		if perCellLimit > 0 {
			req.MaxResults = perCellLimit
		}
		return codesearch.Search(ctx, client, req)
	})
	if err != nil {
		if errors.Is(err, auth.ErrNotLoggedIn) {
			return nil, loginHintErr(err)
		}
		return nil, fmt.Errorf("code search: %w", err)
	}

	merged, err := mergeSearchResults(ctx, opts.limit, results)
	if err != nil {
		return nil, err
	}
	merged.SkippedRepos = skippedRepos
	return merged, nil
}

// resolveRepoFilters matches user-provided filters against the repo index,
// returning the ULID list for peregrine and the subset of index entries whose
// repos matched (for cell grouping).
//
// IDs match directly; bare names match FullName. Forge-qualified names match
// the same provider-aware slugs offered by completion, never another forge.
// Old index entries with no forge signal retain their legacy GitHub spelling
// (or their explicit three-component forge prefix).
func resolveRepoFilters(filters []string, repos []coreapi.RepoIndexEntry) (repoIDs []string, matched []coreapi.RepoIndexEntry) {
	byName := make(map[string][]coreapi.RepoIndexEntry, len(repos))
	bySlug := make(map[string][]coreapi.RepoIndexEntry, len(repos))
	byID := make(map[string]coreapi.RepoIndexEntry, len(repos))
	for _, r := range repos {
		name := strings.ToLower(strings.Trim(strings.TrimSpace(r.FullName), "/"))
		byName[name] = append(byName[name], r)
		byID[r.ID] = r
		slug := checkpointRepoSlug(r)
		if forge, _ := forgeOfEntry(r); forge == "" && !r.Provider.IsSet() {
			// Legacy rows omit provider and placements; their names were
			// bare GitHub names or explicitly forge-qualified native names.
			if strings.Count(name, "/") == 2 && (strings.HasPrefix(name, "gh/") || strings.HasPrefix(name, "et/")) {
				slug = name
			} else if strings.Count(name, "/") == 1 {
				slug = "gh/" + name
			}
		}
		if slug != "" {
			key := strings.ToLower(slug)
			bySlug[key] = append(bySlug[key], r)
		}
	}
	seen := make(map[string]bool) // dedup by ID
	for _, f := range filters {
		filter := strings.TrimSpace(f)
		name := strings.ToLower(strings.Trim(filter, "/"))
		qualified := strings.Count(name, "/") == 2 && (strings.HasPrefix(name, "gh/") || strings.HasPrefix(name, "et/"))
		var candidates []coreapi.RepoIndexEntry
		if r, ok := byID[filter]; ok {
			candidates = []coreapi.RepoIndexEntry{r}
		} else if qualified {
			candidates = bySlug[name]
		} else {
			candidates = byName[name]
		}
		for _, r := range candidates {
			if !seen[r.ID] {
				repoIDs = append(repoIDs, r.ID)
				matched = append(matched, r)
				seen[r.ID] = true
			}
		}
	}
	return repoIDs, matched
}

// mergeSearchResults merges responses from multiple cells into one, combining
// results, stats, and repo_stats. Results are sorted by Score (descending) for
// global relevance ranking and truncated to limit. Individual cell errors are
// logged and skipped, but if ALL cells fail the error is surfaced.
func mergeSearchResults(ctx context.Context, limit int, results []cellCallResult[*codesearch.SearchResponse]) (*codesearch.SearchResponse, error) {
	merged := &codesearch.SearchResponse{}
	var lastErr error
	successCount := 0
	for _, r := range results {
		if r.err != nil {
			lastErr = r.err
			continue
		}
		if r.value == nil {
			continue
		}
		successCount++
		merged.Results = append(merged.Results, r.value.Results...)
		merged.RepoStats = append(merged.RepoStats, r.value.RepoStats...)
		merged.Stats.TotalMatches += r.value.Stats.TotalMatches
		merged.Stats.TotalFiles += r.value.Stats.TotalFiles
		merged.Stats.ReposSearched += r.value.Stats.ReposSearched
		if r.value.Stats.DurationMs > merged.Stats.DurationMs {
			merged.Stats.DurationMs = r.value.Stats.DurationMs // wall-clock = slowest cell
		}
		if merged.Query == "" {
			merged.Query = r.value.Query
		}
	}

	if successCount == 0 && lastErr != nil {
		return nil, fmt.Errorf("code search failed: %w", lastErr)
	}

	// Track partial failures so consumers (especially --json) can see them.
	var failedJurisdictions []string
	for _, r := range results {
		if r.err == nil {
			continue
		}
		failedJurisdictions = append(failedJurisdictions, r.group.label())
	}
	if len(failedJurisdictions) > 0 {
		logging.Warn(ctx, "code search partial failure; results may be incomplete",
			"succeeded", successCount,
			"total", len(results),
			"failed_cells", failedJurisdictions)
	}

	// Sort by score descending so results are globally ranked by relevance,
	// not grouped by whichever cell returned first. Stable sort with a
	// tiebreaker keeps --json output deterministic across runs.
	sort.SliceStable(merged.Results, func(i, j int) bool {
		a, b := merged.Results[i], merged.Results[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Line < b.Line
	})

	// Deduplicate results that may appear from overlapping cells (e.g. a repo
	// with empty jurisdiction searched via both home and explicit cell).
	seen := make(map[string]bool, len(merged.Results))
	deduped := merged.Results[:0]
	for _, r := range merged.Results {
		key := r.Repo + "\x00" + r.Path + "\x00" + fmt.Sprintf("%d:%d", r.Line, r.Column)
		if seen[key] {
			continue
		}
		seen[key] = true
		deduped = append(deduped, r)
	}
	merged.Results = deduped

	// Deduplicate RepoStats by repo name. The fan-out routes each repo to one
	// canonical cell (ENT-1672), so a repo appearing in more than one cell
	// response should no longer happen via placements — this remains as a
	// guard for overlapping cell scopes (e.g. a repo with empty jurisdiction
	// searched via both home and explicit cell) returning the SAME content,
	// not additional matches. Keep one representative
	// entry per repo (the max of each count; mirror copies are identical, max
	// only guards against minor per-cell skew) instead of summing, and record
	// the duplicated portion so the aggregate stats can drop the double-count.
	type repoStatAcc struct {
		idx                    int
		sumMatches, maxMatches int
		sumFiles, maxFiles     int
		cellCount              int
	}
	accByRepo := make(map[string]*repoStatAcc, len(merged.RepoStats))
	var dedupedStats []codesearch.RepoStats
	for _, rs := range merged.RepoStats {
		acc, ok := accByRepo[rs.Repo]
		if !ok {
			acc = &repoStatAcc{idx: len(dedupedStats)}
			accByRepo[rs.Repo] = acc
			dedupedStats = append(dedupedStats, codesearch.RepoStats{Repo: rs.Repo})
		}
		acc.cellCount++
		acc.sumMatches += rs.MatchCount
		acc.sumFiles += rs.FileCount
		acc.maxMatches = max(acc.maxMatches, rs.MatchCount)
		acc.maxFiles = max(acc.maxFiles, rs.FileCount)
	}
	var overcountMatches, overcountFiles, overcountRepos int
	for _, acc := range accByRepo {
		dedupedStats[acc.idx].MatchCount = acc.maxMatches
		dedupedStats[acc.idx].FileCount = acc.maxFiles
		overcountMatches += acc.sumMatches - acc.maxMatches
		overcountFiles += acc.sumFiles - acc.maxFiles
		overcountRepos += acc.cellCount - 1
	}
	merged.RepoStats = dedupedStats

	// The per-cell Stats were summed above, so a repo answered by more than
	// one cell was counted once per cell. Subtract the duplicated copies
	// identified via RepoStats so the totals reflect distinct content, not
	// the same content seen twice. This preserves per-cell truncation (the
	// base is peregrine's own totals; we only remove the provable duplicate
	// portion) and zero-match repos (they contribute 0 to the subtraction).
	// A repo with matches but no RepoStats row, or a zero-match mirror repo,
	// can't be de-duplicated from the response and keeps its summed
	// contribution — a mild over-count, far less misleading than reporting
	// every mirrored match twice. Clamp at zero against inconsistent input.
	merged.Stats.TotalMatches = max(0, merged.Stats.TotalMatches-overcountMatches)
	merged.Stats.TotalFiles = max(0, merged.Stats.TotalFiles-overcountFiles)
	merged.Stats.ReposSearched = max(0, merged.Stats.ReposSearched-overcountRepos)

	// Cap to the caller's requested limit.
	if limit > 0 && len(merged.Results) > limit {
		merged.Results = merged.Results[:limit]
	}

	// Surface partial failures in the response so JSON consumers can detect them.
	merged.FailedJurisdictions = failedJurisdictions

	return merged, nil
}

// writeCodeSearchJSON writes code search results as JSON.
func writeCodeSearchJSON(w io.Writer, resp *codesearch.SearchResponse) error {
	out := struct {
		Query               string                 `json:"query"`
		Results             []codesearch.Result    `json:"results"`
		Total               int                    `json:"total"`
		Stats               codesearch.Stats       `json:"stats"`
		RepoStats           []codesearch.RepoStats `json:"repo_stats,omitempty"`
		FailedJurisdictions []string               `json:"failed_jurisdictions,omitempty"`
		SkippedRepos        []string               `json:"skipped_repos,omitempty"`
	}{
		Query:               resp.Query,
		Results:             resp.Results,
		Total:               len(resp.Results),
		Stats:               resp.Stats,
		RepoStats:           resp.RepoStats,
		FailedJurisdictions: resp.FailedJurisdictions,
		SkippedRepos:        resp.SkippedRepos,
	}
	if out.Results == nil {
		out.Results = []codesearch.Result{}
	}
	data, err := jsonutil.MarshalIndentWithNewline(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling code search results: %w", err)
	}
	fmt.Fprint(w, string(data))
	return nil
}

// maxContextLineLen is the maximum number of characters to display for a
// context_line in grep-style text output. Lines longer than this are truncated
// with an ellipsis so that JSONL/minified files don't blow up the terminal.
const maxContextLineLen = 200

// Text output display caps: show breadth (files) over depth (in-file matches).
// The fetch limit leaves headroom beyond files×matches so per-file overflow
// ("+ N matches") counts have data to count.
const (
	maxCodeSearchFiles       = 10  // files shown in text output
	maxCodeSearchFileMatches = 3   // matches shown per file
	codeSearchTextFetchLimit = 100 // results fetched for text display
)

// writeCodeSearchText renders code search results grouped by file (ripgrep
// style): a colored "repo:path" header per file, indented line-numbered
// matches beneath it, and a dimmed stats footer. Colors are applied only when
// the writer supports them (styles.colorEnabled); piped output stays plain.
func writeCodeSearchText(w io.Writer, resp *codesearch.SearchResponse, styles statusStyles, caseSensitive bool) {
	if len(resp.Results) == 0 {
		// Both causes can hold at once; reporting only the first leaves the
		// user to discover the other from a bare result count.
		var causes []string
		if len(resp.FailedJurisdictions) > 0 {
			causes = append(causes, "some regions failed: "+strings.Join(resp.FailedJurisdictions, ", "))
		}
		if len(resp.SkippedRepos) > 0 {
			causes = append(causes, "skipped repos with no searchable placement: "+strings.Join(resp.SkippedRepos, ", "))
		}
		if len(causes) > 0 {
			fmt.Fprintf(w, "No code search results found (%s)\n", strings.Join(causes, "; "))
		} else {
			fmt.Fprintln(w, "No code search results found.")
		}
		return
	}

	// Group results by repo:path, preserving first-appearance order so the
	// best-scored file stays on top (results arrive globally score-sorted).
	type fileGroup struct {
		key     string
		results []codesearch.Result
	}
	var groups []fileGroup
	idx := make(map[string]int, len(resp.Results))
	for _, r := range resp.Results {
		key := r.Repo + ":" + r.Path
		i, ok := idx[key]
		if !ok {
			i = len(groups)
			idx[key] = i
			groups = append(groups, fileGroup{key: key})
		}
		groups[i].results = append(groups[i].results, r)
	}

	shown := 0
	for gi, g := range groups {
		if gi == maxCodeSearchFiles {
			break
		}
		fmt.Fprintln(w)
		fmt.Fprintln(w, styles.render(styles.cyan, g.key))
		for mi, r := range g.results {
			if mi == maxCodeSearchFileMatches {
				break
			}
			// Truncate before highlighting but append the ellipsis after,
			// so the non-ASCII "…" doesn't disable case-insensitive
			// highlighting (isASCII) for the rest of the line.
			line := r.ContextLine
			ellipsis := ""
			if runes := []rune(line); len(runes) > maxContextLineLen {
				line = string(runes[:maxContextLineLen])
				ellipsis = "…"
			}
			lineNo := styles.render(styles.dim, fmt.Sprintf("%d:", r.Line))
			fmt.Fprintf(w, "  %s %s%s\n", lineNo, highlightCodeMatches(line, resp.Query, styles, caseSensitive), ellipsis)
			shown++
		}
		// ponytail: overflow counts only what this page fetched (peregrine
		// has no per-file totals); a hot file shows "+ 97 matches" at most.
		if extra := len(g.results) - maxCodeSearchFileMatches; extra > 0 {
			label := "matches"
			if extra == 1 {
				label = "match"
			}
			fmt.Fprintln(w, styles.render(styles.dim, fmt.Sprintf("  + %d %s", extra, label)))
		}
	}

	var summary string
	if resp.Stats.TotalMatches > shown {
		summary = fmt.Sprintf("Showing %d of %d matches across %d files in %d repos (%.0fms)",
			shown, resp.Stats.TotalMatches, resp.Stats.TotalFiles, resp.Stats.ReposSearched, resp.Stats.DurationMs)
	} else {
		summary = fmt.Sprintf("%d matches across %d files in %d repos (%.0fms)",
			resp.Stats.TotalMatches, resp.Stats.TotalFiles, resp.Stats.ReposSearched, resp.Stats.DurationMs)
	}
	fmt.Fprintf(w, "\n%s\n", styles.render(styles.dim, summary))
	if len(resp.FailedJurisdictions) > 0 {
		warning := fmt.Sprintf("Warning: results may be incomplete (failed jurisdictions: %s)",
			strings.Join(resp.FailedJurisdictions, ", "))
		fmt.Fprintln(w, styles.render(styles.yellow, warning))
	}
	if len(resp.SkippedRepos) > 0 {
		warning := "Warning: skipped repo(s) with no searchable placement (missing or not ready): " + strings.Join(resp.SkippedRepos, ", ")
		fmt.Fprintln(w, styles.render(styles.yellow, warning))
	}
}

// highlightCodeMatches bold-red highlights occurrences of query in line
// (grep convention). Matching mirrors the search: case-insensitive unless
// caseSensitive is set. Case folding is only applied when both strings are
// pure ASCII, since Unicode case mappings can change byte widths and
// misalign offsets against the original line; non-ASCII input falls back to
// exact matching. Returns line unchanged when color is disabled or there's
// nothing to highlight.
func highlightCodeMatches(line, query string, styles statusStyles, caseSensitive bool) string {
	if !styles.colorEnabled || query == "" {
		return line
	}
	haystack, needle := line, query
	if !caseSensitive && isASCII(line) && isASCII(query) {
		haystack, needle = strings.ToLower(line), strings.ToLower(query)
	}
	matchStyle := styles.red.Bold(true)
	var b strings.Builder
	i := 0
	for {
		j := strings.Index(haystack[i:], needle)
		if j < 0 {
			break
		}
		j += i
		b.WriteString(line[i:j])
		b.WriteString(matchStyle.Render(line[j : j+len(needle)]))
		i = j + len(needle)
	}
	if i == 0 {
		return line // no matches; skip the builder copy
	}
	b.WriteString(line[i:])
	return b.String()
}

// isASCII reports whether s contains only ASCII bytes.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// paginateSearchResults slices results for the requested client-side page,
// normalizing limit and page, and returns the page slice (never nil) plus the
// normalized pagination values.
func paginateSearchResults(results []search.Result, limit, page int) (pageResults []search.Result, total, totalPages, normLimit, normPage int) {
	if limit <= 0 {
		limit = resultsPerPage
	}
	total = len(results)
	totalPages = (total + limit - 1) / limit
	if totalPages < 1 {
		totalPages = 1
	}
	if page < 1 {
		page = 1
	}
	start := (page - 1) * limit
	end := start + limit
	if start < total {
		if end > total {
			end = total
		}
		pageResults = results[start:end]
	}
	if pageResults == nil {
		pageResults = []search.Result{}
	}
	return pageResults, total, totalPages, limit, page
}

// writeSearchJSON writes client-side paginated search results as JSON.
func writeSearchJSON(w io.Writer, resp *search.Response, limit, page int) error {
	pageResults, total, totalPages, limit, page := paginateSearchResults(resp.Results, limit, page)

	out := struct {
		Results    []search.Result    `json:"results"`
		Total      int                `json:"total"`
		Page       int                `json:"page"`
		TotalPages int                `json:"total_pages"`
		Limit      int                `json:"limit"`
		Counts     *search.TypeCounts `json:"counts,omitempty"`
		// Completeness metadata, passed through from the merged response with
		// the BFF's names and semantics (ENT-1777).
		Partial            bool            `json:"partial,omitempty"`
		Truncated          bool            `json:"truncated,omitempty"`
		CoverageIncomplete bool            `json:"coverage_incomplete,omitempty"`
		TruncatedTypes     map[string]bool `json:"truncated_types,omitempty"`
		CountsLowerBound   map[string]bool `json:"counts_lower_bound,omitempty"`
		Reranked           *bool           `json:"reranked,omitempty"`
		Grouping           string          `json:"grouping,omitempty"`
	}{
		Results:            pageResults,
		Total:              total,
		Page:               page,
		TotalPages:         totalPages,
		Limit:              limit,
		Counts:             resp.Counts,
		Partial:            resp.Partial,
		Truncated:          resp.Truncated,
		CoverageIncomplete: resp.CoverageIncomplete,
		TruncatedTypes:     resp.TruncatedTypes,
		CountsLowerBound:   resp.CountsLowerBound,
		Reranked:           resp.Reranked,
		Grouping:           resp.Grouping,
	}
	data, err := jsonutil.MarshalIndentWithNewline(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling results: %w", err)
	}
	fmt.Fprint(w, string(data))
	return nil
}

// compactTitleMaxLen caps the title snippet length (in runes) in --compact
// output so a hit never carries a full multi-KB prompt (ENT-1527).
const compactTitleMaxLen = 200

// compactSearchHit is the trimmed per-result shape emitted by --compact.
// Field names follow the full JSON wire format's camelCase convention.
type compactSearchHit struct {
	ID           string   `json:"id"`
	Type         string   `json:"type"`
	Repo         string   `json:"repo,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	Author       string   `json:"author,omitempty"`
	Date         string   `json:"date,omitempty"`
	Title        string   `json:"title"`
	FilesTouched []string `json:"filesTouched,omitempty"`
	// CheckpointCount only appears on repo rows — without it a repo hit is
	// just {id, repo, title, score}, too thin for the skill's "summarize from
	// the compact fields alone" instruction. The repo description is not
	// carried: its only source was the retired MySQL repos table, so the v1
	// wire keeps the key but it is always null (ENT-1912, entire-search#198).
	CheckpointCount int     `json:"checkpointCount,omitempty"`
	Score           float64 `json:"score"`
	// Snippet is the matched text (the title is just the commit subject or
	// prompt head) — it's what lets an agent pick which hit to explain.
	Snippet   string `json:"snippet,omitempty"`
	MatchType string `json:"matchType,omitempty"`
	// Trail carries a trail hit's grouped shape; absent on other types.
	Trail *compactTrail `json:"trail,omitempty"`
}

// compactTrail is a trail hit in --compact output: the parent Trail (absent
// for a Change with no parent) and its matched Changes on this page.
type compactTrail struct {
	Number  int                  `json:"number,omitempty"`
	Title   string               `json:"title,omitempty"`
	Status  string               `json:"status,omitempty"`
	Changes []compactTrailChange `json:"changes"`
}

// compactTrailChange is one matched Change of a compact trail hit.
type compactTrailChange struct {
	Number          int                   `json:"number"`
	Title           string                `json:"title,omitempty"`
	Status          string                `json:"status"`
	Repo            string                `json:"repo,omitempty"`
	Branch          string                `json:"branch,omitempty"`
	Author          string                `json:"author,omitempty"`
	URL             string                `json:"url,omitempty"`
	MatchedSections []compactTrailSection `json:"matchedSections,omitempty"`
	FilesTouched    []string              `json:"filesTouched,omitempty"`
	// FilesTouchedComplete is false when the server capped FilesTouched.
	FilesTouchedComplete bool `json:"filesTouchedComplete"`
}

// compactTrailSection is one matched section of a Change, snippet truncated.
type compactTrailSection struct {
	Section string `json:"section"`
	Snippet string `json:"snippet,omitempty"`
}

// compactRepo is the owner/name slug of a compact hit, or the bare name when
// the owner is unknown.
func compactRepo(org, repo string) string {
	if org != "" && repo != "" {
		return org + "/" + repo
	}
	return repo
}

// newCompactTrail trims a trail result for --compact. Server text (titles,
// snippets) is flattened to one line and truncated like every compact title.
func newCompactTrail(t *search.TrailResult) *compactTrail {
	out := &compactTrail{Changes: make([]compactTrailChange, 0, len(t.Changes))}
	if p := t.ProjectTrail; p != nil {
		out.Number = p.Number
		out.Title = truncateOneLine(p.Title, compactTitleMaxLen)
		out.Status = p.Status
	}
	for _, c := range t.Changes {
		change := compactTrailChange{
			Number:               c.Number,
			Title:                truncateOneLine(c.Title, compactTitleMaxLen),
			Status:               c.Status,
			Repo:                 compactRepo(c.Org, c.Repo),
			Branch:               c.Branch,
			Author:               c.Author.Login,
			URL:                  c.HTMLURL,
			FilesTouched:         c.FilesTouched,
			FilesTouchedComplete: c.FilesTouchedComplete,
			MatchedSections:      make([]compactTrailSection, 0, len(c.MatchedSections)),
		}
		for _, sec := range c.MatchedSections {
			change.MatchedSections = append(change.MatchedSections, compactTrailSection{
				Section: sec.Section,
				Snippet: truncateOneLine(sec.Snippet, compactTitleMaxLen),
			})
		}
		out.Changes = append(out.Changes, change)
	}
	return out
}

// compactSnippet drops a truncated snippet that duplicates the truncated
// title. When a checkpoint has no commit subject its title falls back to the
// prompt, and the backend's snippet for that row is the prompt's first
// indexed chunk ("Prompt: " + the same text) — the hit would carry the same
// 200 runes twice (~20% of a typical compact payload). The snippet is a
// duplicate when, after stripping the indexer's "Prompt: " prefix and either
// side's truncation ellipsis, it is a prefix of the title; a later-chunk
// snippet fails that test and is kept, since it shows where the match landed.
func compactSnippet(title, snippet string) string {
	s := strings.TrimSuffix(strings.TrimPrefix(snippet, "Prompt: "), "…")
	t := strings.TrimSuffix(title, "…")
	if t != "" && strings.HasPrefix(t, s) {
		return ""
	}
	return snippet
}

// writeSearchCompactJSON writes client-side paginated search results as
// compact JSON: per hit only identifiers, ranking, files touched, and a
// truncated title snippet — never the full prompt. Agents fetch full detail
// for a single hit via `entire checkpoint explain <id>` (add --full for the
// checkpoint's entire session transcript), or `entire trail show <id>` for a
// trail hit.
func writeSearchCompactJSON(w io.Writer, resp *search.Response, limit, page int) error {
	pageResults, total, totalPages, limit, page := paginateSearchResults(resp.Results, limit, page)

	hits := make([]compactSearchHit, 0, len(pageResults))
	for i := range pageResults {
		r := &pageResults[i]
		title := truncateOneLine(r.ResultTitle(), compactTitleMaxLen)
		hit := compactSearchHit{
			ID:              r.ResultID(),
			Type:            r.Type,
			Repo:            compactRepo(r.ResultOrg(), r.ResultRepo()),
			Branch:          r.ResultBranch(),
			Author:          r.ResultAuthor(),
			Date:            r.ResultCreatedAt(),
			Title:           title,
			CheckpointCount: r.ResultCheckpointCount(),
			Score:           r.Meta.Score,
			Snippet:         compactSnippet(title, truncateOneLine(r.Meta.Snippet, compactTitleMaxLen)),
			MatchType:       r.Meta.MatchType,
		}
		if r.Checkpoint != nil {
			hit.FilesTouched = r.Checkpoint.FilesTouched
		}
		if r.Trail != nil {
			hit.Trail = newCompactTrail(r.Trail)
		}
		hits = append(hits, hit)
	}

	out := struct {
		Results    []compactSearchHit `json:"results"`
		Total      int                `json:"total"`
		Page       int                `json:"page"`
		TotalPages int                `json:"total_pages"`
		Limit      int                `json:"limit"`
		Counts     *search.TypeCounts `json:"counts,omitempty"`
		// Completeness metadata, passed through from the merged response with
		// the BFF's names and semantics (ENT-1777).
		Partial            bool            `json:"partial,omitempty"`
		Truncated          bool            `json:"truncated,omitempty"`
		CoverageIncomplete bool            `json:"coverage_incomplete,omitempty"`
		TruncatedTypes     map[string]bool `json:"truncated_types,omitempty"`
		CountsLowerBound   map[string]bool `json:"counts_lower_bound,omitempty"`
		Reranked           *bool           `json:"reranked,omitempty"`
		Grouping           string          `json:"grouping,omitempty"`
	}{
		Results:            hits,
		Total:              total,
		Page:               page,
		TotalPages:         totalPages,
		Limit:              limit,
		Counts:             resp.Counts,
		Partial:            resp.Partial,
		Truncated:          resp.Truncated,
		CoverageIncomplete: resp.CoverageIncomplete,
		TruncatedTypes:     resp.TruncatedTypes,
		CountsLowerBound:   resp.CountsLowerBound,
		Reranked:           resp.Reranked,
		Grouping:           resp.Grouping,
	}
	data, err := jsonutil.MarshalIndentWithNewline(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling compact results: %w", err)
	}
	fmt.Fprint(w, string(data))
	return nil
}
