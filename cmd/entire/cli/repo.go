package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/internal/coreapi"
)

// newRepoCmd is the `entire repo` command group: control-plane
// repository lifecycle (create, list within a project, view, edit, delete),
// the `mirror`, `remote`, `visibility`, `protection` and `grant`
// subtrees, plus the `clone` convenience that resolves a mirror and shells
// out to `git clone`. Other git content operations (log, diff, …) remain
// intentionally out of scope here.
func newRepoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdRepo,
		Short: "Manage Entire repositories",
	}
	addControlPlaneFlags(cmd)
	cmd.AddCommand(newRepoCreateCmd())
	cmd.AddCommand(newRepoListCmd())
	cmd.AddCommand(newRepoViewCmd())
	cmd.AddCommand(newRepoEditCmd())
	cmd.AddCommand(newRepoDeleteCmd())
	cmd.AddCommand(newRepoCloneCmd())
	cmd.AddCommand(newRepoMirrorCmd())
	cmd.AddCommand(newRepoRemoteCmd())
	cmd.AddCommand(newRepoVisibilityCmd())
	cmd.AddCommand(newRepoProtectionCmd())
	cmd.AddCommand(newRepoDefaultBranchCmd())
	cmd.AddCommand(newRepoGrantCmd())
	cmd.AddCommand(newRepoInviteCmd())
	return requireSubcommand(cmd)
}

// repoColumns is the human table for `repo list`, headed the way `repo mirror
// list` heads the same facts so the two directories read alike.
//
// NAME is the et/<project>/<repo> reference, NOT the bare name: a name is unique
// only inside its project, so the old column printed a string no verb accepts
// on its own — and `repo view` now takes the path and nothing else, which left
// the table with no cell a reader could act on. The ULID and project columns
// went with it; `--json` carries both for anything that needs them.
//
// STATUS speaks the placement vocabulary, as `mirror list`'s does: a repo says
// `active` where a placement says `ready`, and one column should not carry two
// words for one fact (primaryPlacementStatus). It dashes where the listing
// returns no state, which happens per repo rather than per project.
//
// ACCESS is the one column of `mirror list` left out: it is candidate-only,
// describing a GitHub repo not yet onboarded, and nothing in a project listing
// can ever be one — so it would dash on every row, and an always-empty column
// costs every reader something one reader wants.
var repoColumns = []string{
	colName.header, colHeaderCluster, colVisibility.header, colStatus.header,
}

// repoListFlagShowObjectFormat opts the `repo list` table into an OBJECT FORMAT
// column. It is off by default because nearly every repository is sha1, and a
// column that says the same thing on every row costs every reader something.
// --json carries the server's objectFormat either way.
const repoListFlagShowObjectFormat = "show-object-format"

// repoListTable builds the `repo list` table's styled headers and row func.
// project is read at render time, after the project ref is resolved.
//
// With showObjectFormat the table gains an OBJECT FORMAT column. A format the
// server did not send prints as a dash. It is unknown, and assuming sha1 for
// it would be the one wrong guess (COR-1631).
func repoListTable(st statusStyles, project *resolvedRef, showObjectFormat bool) ([]string, func(coreapi.Repo) []string) {
	columns := repoColumns
	if showObjectFormat {
		columns = append(slices.Clone(repoColumns), colHeaderObjectFormat)
	}
	return styledHeaders(st, columns), func(r coreapi.Repo) []string {
		cells := repoRowStyled(st, project)(r)
		if showObjectFormat {
			cells = append(cells, orDash(r.ObjectFormat.Or("")))
		}
		return cells
	}
}

// repoRow renders one row against the project the listing was scoped to. The
// repo records carry only the project's ULID, so the path comes from
// resolving the caller's ref once: et/<project>/<repo> for an Entire project,
// gh/<owner>/<repo> (the record's fullName) for a GitHub owner's.
func repoRow(project resolvedRef, r coreapi.Repo) []string {
	name := r.Name
	switch fullName := r.FullName.Or(""); {
	case project.Mirror && fullName != "":
		name = qualifyRepoRef(mirrorCloneForge, fullName)
	case !project.Mirror && project.Name != "":
		name = nativeRepoPath(project.Name + "/" + r.Name)
	}
	return []string{
		name,
		r.ClusterHost.Or("-"),
		visibilityDisplay(visibilityOf(r.Visibility.Or(""))),
		orDash(primaryPlacementStatus(r.State.Or(""))),
	}
}

// repoRowStyled colours the cells `mirror list` colours for the same facts: the
// cluster cyan, the visibility by what it says, and the status by its lifecycle
// (repoDirCellsStyled). One directory should not paint a private or a failed
// repo one way and the other another.
func repoRowStyled(st statusStyles, project *resolvedRef) func(coreapi.Repo) []string {
	return func(r coreapi.Repo) []string {
		cells := repoRow(*project, r)
		if !st.colorEnabled {
			return cells
		}
		if cells[1] != "-" {
			cells[1] = st.render(st.cyan, cells[1])
		}
		cells[2] = st.render(visibilityColor(st, visibilityOf(r.Visibility.Or(""))), cells[2])
		if style, ok := repoStatusColor(st, primaryPlacementStatus(r.State.Or(""))); ok {
			cells[3] = st.render(style, cells[3])
		}
		return cells
	}
}

// repoListJSON is repos' --json: each wire object plus its owning project's
// reference as projectRef.
func repoListJSON(repos []coreapi.Repo, projectRef string) ([]map[string]json.RawMessage, error) {
	return mergeSynthesizedEach(repos, "projectRef", func(coreapi.Repo) string { return projectRef })
}

// repoRemoteURL synthesizes the entire:// clone/remote URL for a repo from
// its resolved cluster host and path — the form `git clone` and
// `git remote add` accept, which git-remote-entire reads back as the repo
// slug from the URL path. Returns "" when either coordinate is missing (a
// still-provisioning repo may not have them yet) or when the host is not a
// bare host[:port] (validateClusterHost): the URL is pasted straight into
// `git clone`, which reads `real-host@evil.com` as userinfo and sends the repo
// token to evil.com, so a spoofable URL is worse than none. `repo clone`
// refuses the same host at its end; this keeps the printed and --json copies
// from handing out what clone would refuse.
func repoRemoteURL(r coreapi.Repo) string {
	host := strings.TrimSpace(r.ClusterHost.Or(""))
	path := strings.TrimSpace(r.Path.Or(""))
	if path == "" || validateClusterHost(host) != nil {
		return ""
	}
	return "entire://" + host + "/" + strings.TrimPrefix(path, "/")
}

// repoCreateOutput renders a created repo as JSON with a synthesized `remote`
// field merged in — the entire:// URL callers paste into `git clone` or
// `git remote add` (see mergeSynthesizedField for the merge rules). The field
// is omitted when the clone coordinates aren't resolvable yet rather than
// emitted half-formed.
//
// ref is the repo's et/<project>/<repo> reference when known, from which the
// project's et/ reference is added as projectRef.
func repoCreateOutput(r *coreapi.Repo, ref string) (any, error) {
	if r == nil {
		return nil, errors.New("nil repo")
	}
	projectRef := ""
	if project, _, err := parseNativeCloneRef(ref); err == nil {
		projectRef = nativeCloneForge + "/" + strings.ToLower(project)
	}
	obj, err := mergeSynthesizedField(r, "projectRef", func() string { return projectRef })
	if err != nil {
		return nil, err
	}
	return mergeSynthesizedField(obj, "remote", func() string { return repoRemoteURL(*r) })
}

// resolveRepoCreateProject resolves repo create's --project. A GitHub
// owner's project holds its mirrors only; Entire repositories go in an
// Entire project. A project ULID is not looked up here (the create would pay
// a request for it): Core refuses a create in a mirror project itself.
func resolveRepoCreateProject(ctx context.Context, c *coreapi.Client, ref string) (resolvedRef, error) {
	project, err := resolveProjectRefResolved(ctx, c, ref)
	if err == nil && project.Mirror {
		return resolvedRef{}, fmt.Errorf("%s is a GitHub owner's project; create the repository in an Entire project (--project %s/<name>)", project.Ref, nativeCloneForge)
	}
	return project, err
}

// parseObjectFormat maps the CLI flag value to the wire enum, rejecting
// anything other than the two accepted values so a typo fails fast
// client-side rather than as an opaque 422 from the server.
func parseObjectFormat(s string) (coreapi.CreateRepoInputBodyObjectFormat, error) {
	switch s {
	case "sha1":
		return coreapi.CreateRepoInputBodyObjectFormatSHA1, nil
	case "sha256":
		return coreapi.CreateRepoInputBodyObjectFormatSHA256, nil
	default:
		return "", fmt.Errorf("invalid object format %q: must be \"sha1\" or \"sha256\"", s)
	}
}

// suggestRepoName returns the name worth recommending in place of one that
// carried the `.git` suffix, and whether there is one at all. It answers only
// the question "is this advice the user can act on?".
//
// Lowercased, because `repo create` is the one path where the server does NOT
// fold case: resolution folds (which is why nativeRepoRe accepts uppercase),
// but an uppercase name is refused outright at create time. So the answer to
// "WEB.git" is "web". Suggesting "WEB" — the typed string minus four bytes —
// earned the user a second refusal naming a rule the first message had not
// mentioned.
//
// The shape checks are nativeRepoRe's, which already carries the server's
// accepted name shape, plus the two rules a regexp cannot: no consecutive
// dots (RE2 has no negative lookahead, so parseNativeCloneRef checks it
// separately too) and no raw ULID.
//
// This gates only whether the CLI SPEAKS, never whether it refuses, and that
// is the whole reason it is safe to run locally. nativeRepoRe drifts one way
// (see its comment): if the server loosens, a local check refuses names that
// would in fact work. A ref survives that — a ULID or a full entire:// URL
// gets past it — but a refused `create` has no such escape hatch, so the name
// itself stays the server's to judge. Going quiet costs a hint; guessing wrong
// costs a name the user cannot create.
func suggestRepoName(rest string) (string, bool) {
	s := strings.ToLower(rest)
	// A doubled suffix is the one case the shape checks below cannot catch,
	// because there is nothing malformed about what it leaves. The cut runs
	// exactly once (see gitremote.CutGitDirSuffix), so "widgets.git.git" leaves
	// "widgets.git" — an interior dot, which nativeRepoRe rightly allows.
	// Recommending it would send the user straight back into the guard that
	// called this, refused a second time by the rule they had just been told.
	if _, stillCarriesSuffix := gitremote.CutGitDirSuffix(s); stillCarriesSuffix {
		return "", false
	}
	if s == "" || !nativeRepoRe.MatchString(s) || strings.Contains(s, "..") || looksLikeULID(s) {
		return "", false
	}
	return s, true
}

// parseRepoCreateArgs is the request the command line names, before any
// default or prompt fills it in.
func parseRepoCreateArgs(args []string, objectFormat, visibility string) (repoCreateRequest, error) {
	req := repoCreateRequest{}
	if len(args) == 1 {
		// Trimmed once for both paths, as the wizard trims what is
		// typed, so ' web ' names the same repo either way and a blank
		// name counts as missing. The trimmed name is what gets checked
		// AND what gets sent.
		req.name = strings.TrimSpace(args[0])
	}
	if err := refuseGitSuffixRepoName(req.name); err != nil {
		return req, err
	}
	if objectFormat != "" {
		parsed, err := parseObjectFormat(objectFormat)
		if err != nil {
			return req, err
		}
		req.objectFormat = parsed
	}
	if visibility != "" {
		parsed, err := parseVisibility(visibility)
		if err != nil {
			return req, err
		}
		req.visibility = parsed
	}
	return req, nil
}

func newRepoCreateCmd() *cobra.Command {
	var (
		projectRef   string
		objectFormat string
		visibility   string
		noWait       bool
		waitTimeout  time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create [<name>]",
		Short: "Create a repository in a project",
		Long: `Create a repository and wait for provisioning to become active by
default. Active means provisioning completed; later pushes or mirror
creation can still fail for other reasons.

With both a name and --project the repository is created directly.

In an interactive terminal, 'entire repo create' or 'entire repo create
<name>' opens a wizard instead. It asks for the project, name,
visibility and advanced options, starting from the given name (or the
current folder's), and shows a summary before creating anything. With
--json the prompts stay off stdout, which carries only the repository
object.

--project, --visibility and --object-format are the flag form: give any
of them and both a name and --project are required.

Without --object-format, a run inside a git repository creates the
repository with that repository's object format (sha1 or sha256) and
says so on stderr. The wizard starts from it too. Outside a git
repository the server's default applies.

--visibility is set once the repository is ready, or straight after
creation with --no-wait: public grants read-only (pull) access to any
authenticated Entire user, private restricts it to explicit grantees.
New repositories are private, so omitting it (or the wizard's default)
leaves the repository private. If setting it fails, the command exits
nonzero, keeps the repository and prints the 'entire repo edit' that
finishes the job.

--wait-timeout must be positive. It bounds project resolution, creation,
and readiness polling after client setup, including creation with
--no-wait. The wizard's loading and create share that one budget; time
spent answering the wizard does not count. Use --no-wait
to return without confirming readiness.

If creation succeeds but readiness cannot be confirmed, the command exits
nonzero and preserves the repository result. Do not create again to
recover. With --json, stdout contains one repository object; progress
and recovery instructions go to stderr.`,
		Example: "  entire repo create web --project acme\n" +
			"  entire repo create web --project acme --visibility public\n" +
			"  entire repo create web --project acme --no-wait\n" +
			"  entire repo create web --project acme --wait-timeout=5m\n\n" +
			"  # Pick the project and settings interactively\n" +
			"  entire repo create web",
		PreRunE: func(_ *cobra.Command, _ []string) error {
			// Invalid flag values are usage errors, including zero/negative
			// durations; match mirror add and Cobra's malformed-value path.
			if waitTimeout <= 0 {
				return errors.New("--wait-timeout must be positive")
			}
			return nil
		},
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := parseRepoCreateArgs(args, objectFormat, visibility)
			if err != nil {
				cmd.SilenceUsage = true
				return err
			}
			opts := repoCreateOptions{noWait: noWait, waitTimeout: waitTimeout}
			if req.name == "" || projectRef == "" {
				// Settled from the command line alone, before any request: a
				// run that cannot be prompted must not cost a lookup. Flags
				// mean the flag form, so a create flag with an input missing
				// is refused even in a terminal: the wizard takes only the
				// positional name. --json still prompts, as `grant add` does:
				// the form renders on stderr or the controlling terminal and
				// stdout carries only the result.
				// No terminal is checked first: the flag-form refusal suggests
				// running without flags to be prompted, which nothing can do
				// without one.
				cmd.SilenceUsage = true
				if !interactive.CanPromptInteractively() {
					return repoCreateMissingInput(req.name, projectRef, errRepoCreateNeedsInput)
				}
				if repoCreateFlagsGiven(cmd) {
					return repoCreateMissingInput(req.name, projectRef, errRepoCreateFlagsNeedInput)
				}
				return runRepoCreateWizard(cmd, req.name, opts)
			}
			if req.objectFormat == "" {
				local, err := defaultRepoObjectFormat(cmd)
				if err != nil {
					return err
				}
				req.objectFormat = local
			}
			return runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
				ctx, cancel := context.WithTimeout(ctx, waitTimeout)
				defer cancel()
				project, err := resolveRepoCreateProject(ctx, c, projectRef)
				if err != nil {
					return err
				}
				req.projectID, req.projectName = project.ID, project.Name
				created, commitToken, err := createRepo(ctx, c, req)
				if err != nil {
					return err
				}
				return finishRepoCreate(ctx, cmd, c, req, created, commitToken, opts)
			})
		},
	}
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "Return after creation without confirming provisioning readiness")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 10*time.Minute, "Time limit for project resolution, creation, and provisioning readiness")
	// "(required)" stays in the text although the flag is not cobra-required
	// (the wizard asks for it): agents read this list and never have a
	// terminal, so it is the only place they learn it.
	cmd.Flags().StringVar(&projectRef, projectFlagName, "", "Owning project, as et/<name> (required; run in a terminal without --project, --visibility or --object-format to be asked instead)")
	cmd.Flags().StringVar(&objectFormat, repoCreateFlagObjectFormat, "", "Git object format for the repository: sha1 or sha256 (defaults to the current git repository's format, else the server default)")
	cmd.Flags().StringVar(&visibility, repoCreateFlagVisibility, "", "Visibility to set after creation: public or private (new repositories are private)")
	addJSONFlag(cmd)
	return cmd
}

func newRepoListCmd() *cobra.Command {
	var limit, pageSize int
	var all, noPager, showObjectFormat bool
	var pageToken, project string
	cmd := &cobra.Command{
		Use:   cmdList,
		Short: "List repositories: every one you can see, or one project's",
		Long: "Without --project, list every repository your login can see: Entire " +
			"repositories and GitHub mirrors, in one table (GitHub repos you could " +
			"still mirror are in `entire repo mirror list --available`). With " +
			"--project, list one project's repositories: et/<name> for an Entire " +
			"project, gh/<owner> for a GitHub owner's mirrors.\n\n" +
			"By default at most " + strconv.Itoa(coreListFetchBudget) + " repositories are fetched; when there " +
			"are more, a note on stderr says so — pass --all to fetch everything, or " +
			"--limit N for exactly the first N.\n\n" +
			"For manual paging, --page-size/--page-token fetch exactly one page and " +
			"report the cursor to resume from (--json wraps rows in an {items, " +
			"nextPageToken} envelope).\n\n" +
			"--" + repoListFlagShowObjectFormat + " adds an OBJECT FORMAT column (sha1 or " +
			"sha256, a dash when the server did not say). --json always carries " +
			"objectFormat when the server sends it.",
		Example: "  entire repo list\n" +
			"  entire repo list --project et/widgets\n" +
			"  entire repo list --project gh/acme",
		Args: cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 0 {
				return fmt.Errorf("--limit must be zero or positive, got %d", limit)
			}
			return validatePageSize(cmd, pageSize)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := repoMirrorListOpts{limit: limit, pageSize: pageSize, pageToken: pageToken, noPager: noPager, all: all}
			if project != "" {
				return runRepoListProject(cmd, project, o, showObjectFormat)
			}
			if showObjectFormat {
				// The repo directory does not report object formats, so the column
				// would dash on every row; say so instead of ignoring the flag.
				return fmt.Errorf("--%s needs --project: the list of every repository does not report object formats", repoListFlagShowObjectFormat)
			}
			// The repo directory already merges both forges; drop the
			// onboarding candidates, which are not repositories yet.
			o.filters, o.forge, o.repoList = repoDirLocalFilters{mirroredOnly: true, serverOrder: pageModeRequested(cmd)}, forgeFilterAll, true
			return runRepoMirrorList(cmd, o)
		},
	}
	cmd.Flags().StringVar(&project, projectFlagName, "", "Project to list: et/<name> or gh/<owner> (default: every repository you can see)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Fetch and show only the first N repositories (0 uses the default fetch budget)")
	cmd.Flags().BoolVar(&all, "all", false, "Fetch every repository instead of the first "+strconv.Itoa(coreListFetchBudget)+" (slower on large projects)")
	cmd.Flags().BoolVar(&noPager, "no-pager", false, "Print directly to stdout instead of a pager for long output")
	cmd.Flags().BoolVar(&showObjectFormat, repoListFlagShowObjectFormat, false, "Add an OBJECT FORMAT column (sha1 or sha256) to the table")
	pageModeFlags(cmd, &pageSize, &pageToken)
	addJSONFlag(cmd)
	setFlagGroup(cmd, flagGroupScope, projectFlagName)
	setFlagGroup(cmd, flagGroupNavigation, "all", "limit", "page-size", "page-token")
	setFlagGroup(cmd, flagGroupFormatting, "json", "no-pager", repoListFlagShowObjectFormat)
	useGroupedFlagHelp(cmd,
		flagGroup{name: flagGroupScope},
		flagGroup{name: flagGroupNavigation},
		flagGroup{name: flagGroupFormatting},
	)
	return cmd
}

func newRepoViewCmd() *cobra.Command {
	var authoritative bool
	cmd := &cobra.Command{
		Use:   "view [repo]",
		Short: "Show a repository and every cluster holding a copy of it",
		Long: "Show a repository: its identity, visibility, and one row per cluster " +
			"it is placed on, with that cluster's clone URL and status.\n\n" +
			"With no repository argument, resolve the current clone's origin remote.\n" +
			"--json includes repoId and apiUrl for the responsible API cell when resolvable.\n\n" +
			"A GitHub mirror whose owner refused the Entire app's access while syncing " +
			"(an org IP allow list, or a suspension Entire hit mid-sync; a suspension " +
			"GitHub reported directly shows as placement status suspended instead) " +
			"shows a Sync section with the fix and the resync command; --json carries " +
			"it as syncBlock. When that read fails " +
			"the text view prints a note and --json sets syncStatus to \"unavailable\", " +
			"so a missing syncBlock means not blocked only when syncStatus is absent.\n\n" +
			"An explicit <repo> names its forge:\n\n" +
			"  - et/<project>/<repo> — an Entire-native repo, shown with its\n" +
			"    primary cluster and each mirror of it, plus how far a seed in\n" +
			"    progress has got\n" +
			"  - gh/<owner>/<repo> — a GitHub upstream, shown with its mirror on\n" +
			"    every cluster\n" +
			"  - an entire:// clone URL, as `git clone` takes it. A trailing .git\n" +
			"    is decoration on either forge — pasting one from `git remote -v`\n" +
			"    resolves the same repository as the bare URL\n\n" +
			"A clone URL is looked up on the login server fronting its cluster, so it " +
			"resolves even when that cluster belongs to a federation other than the " +
			"active auth context; every other form is looked up on the active " +
			"context's login server.\n\n" +
			"A native repo's state is read authoritatively, so the primary's STATUS " +
			"says whether it is usable. Pass --authoritative to fail rather than " +
			"dash that cell when the server cannot answer.\n\n" +
			"--web prints the repository's page in the Entire web app and opens it in " +
			"the browser instead of showing the repository; nothing is looked up. An " +
			"entire:// URL opens on the web app of its cluster's Entire site; every " +
			"other form opens on the active login's web origin.",
		Example: "  entire repo view --json\n" +
			"  entire repo view et/acme/web\n" +
			"  entire repo view gh/octocat/hello-world\n" +
			"  entire repo view et/acme/web --json\n" +
			"  entire repo view gh/octocat/hello-world --web\n" +
			"  entire repo view entire://aws-us-east-2.entire.io/et/acme/web",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			var ref string
			var tr typedRef
			if len(args) == 0 {
				var err error
				ref, err = currentRepoViewRef(cmd.Context())
				if err != nil {
					return err
				}
			} else {
				tr = newTypedRef(args[0])
				ref = tr.canon
			}
			// A clone URL names its own cluster, so it is looked up on the core
			// fronting that cluster. Recognised by its scheme so a malformed one
			// keeps the clone-URL parser's reason instead of being reported as a
			// bad repository reference.
			if strings.HasPrefix(strings.ToLower(ref), entireCloneURLScheme) {
				clusterHost, target, err := parseEntireCloneURL(ref)
				if err != nil {
					return badRepoRefErr(err)
				}
				if webRequested(cmd) {
					return openRepoInWeb(cmd, target, clusterHost, authoritative)
				}
				if target.forge == nativeCloneForge {
					return tr.wrapErr(runNativeRepoView(cmd, target.qualified(), clusterHost, authoritative))
				}
				warnFlagsGitHubViewIgnores(cmd, authoritative)
				return runRepoMirrorViewByName(cmd, target.owner+"/"+target.repo, clusterHost)
			}
			// A repository is named /<forge>/<a>/<b> (or its entire.com URL,
			// canonicalized above), so a bare `acme/web` is REFUSED — with both spellings suggested, since
			// this verb serves both forges and naming one would send the reader
			// to a ref the other half of the time.
			//
			// A /gh/ ref is a GitHub upstream: Entire holds no repo record for
			// it, only the mirrors of it, so it takes the directory lookup
			// rather than the repo resolver the native path uses.
			target, err := parseMirrorRepoRef(ref)
			if err != nil {
				return tr.wrapErr(err)
			}
			if webRequested(cmd) {
				return openRepoInWeb(cmd, target, "", authoritative)
			}
			if target.forge == mirrorCloneForge {
				warnFlagsGitHubViewIgnores(cmd, authoritative)
				return runRepoMirrorViewByName(cmd, target.owner+"/"+target.repo, "")
			}
			return tr.wrapErr(runNativeRepoView(cmd, target.qualified(), "", authoritative))
		},
	}
	cmd.Flags().BoolVar(&authoritative, "authoritative", false, "Fail if the server cannot confirm provisioning state")
	addJSONFlag(cmd)
	addWebFlag(cmd)
	return cmd
}

// repoWebURL builds the browser URL of a repository's page in the Entire web
// app: <web-origin>/<forge>/<owner>/<repo>, where forge is the path token
// ("gh" or "et") and owner is the GitHub owner or the Entire project.
//
// The route is the web app's repository overview page, /$forge/$project/$repo,
// which is also the prefix of trailWebURL's /<forge>/<owner>/<repo>/trails/<n>.
// Segments are path-escaped so a name can never add a path segment or a query.
func repoWebURL(base, forge, owner, repo string) string {
	return strings.TrimRight(base, "/") + "/" +
		url.PathEscape(forge) + "/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

// openRepoInWeb serves `repo view --web`: it opens the repo's web page without
// reading the repo from the control plane, so it works for a repo the CLI
// cannot resolve. clusterHost is the cluster an entire:// clone URL named, or
// "" for any other ref.
//
// The page is on the web app of the site that holds the repo. A cluster on a
// known Entire site (entire.io, partial.to) belongs to that site's web app
// whichever login is active, so a clone URL from another federation opens
// there rather than at a same-named repo on the active login's site.
// ENTIRE_WEB_BASE_URL still wins, and every other ref, or a cluster on a
// custom host, uses the active login's web origin.
func openRepoInWeb(cmd *cobra.Command, target mirrorRepoRef, clusterHost string, authoritative bool) error {
	if authoritative {
		fmt.Fprintln(cmd.ErrOrStderr(), "Note: --authoritative is ignored with --web; the repository is opened in the browser, not read.")
	}
	if _, overridden := api.WebBaseURLOverride(); !overridden && clusterHost != "" {
		if site := auth.WebOrigin("https://" + clusterHost); site != "" {
			return openInWebOn(cmd, repoWebURL(site, target.forge, target.owner, target.repo), site)
		}
	}
	base, err := auth.WebBaseURL()
	if err != nil {
		return fmt.Errorf("resolve the Entire web app URL: %w", err)
	}
	return openInWeb(cmd, repoWebURL(base, target.forge, target.owner, target.repo))
}

// Keep Entire clone URLs intact so the normal view path selects the login
// server fronting that cluster, including origins in another federation.
func currentRepoViewRef(ctx context.Context) (string, error) {
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		if errors.Is(err, paths.ErrNotARepository) {
			return "", fmt.Errorf("not in a git repository; pass gh/<owner>/<repo> or et/<project>/<repo> explicitly: %w", err)
		}
		return "", fmt.Errorf("resolve current git repository: %w", err)
	}
	remoteURL, err := gitremote.GetRemoteURL(ctx, "origin")
	if err != nil {
		return "", fmt.Errorf("%w; pass gh/<owner>/<repo> or et/<project>/<repo> explicitly", err)
	}
	if strings.HasPrefix(strings.ToLower(remoteURL), entireCloneURLScheme) {
		return remoteURL, nil
	}
	forge, owner, repo, err := gitremote.ResolveRemoteRepo(ctx, "origin")
	if err != nil {
		return "", fmt.Errorf("resolve origin remote: %w", err)
	}
	if forge != mirrorCloneForge {
		return "", errors.New("origin must name a GitHub or Entire repository; pass a gh/ or et/ repository reference explicitly")
	}
	return "gh/" + owner + "/" + repo, nil
}

// repoVisibility is the field/JSON view shared by `visibility get` and
// `edit --visibility`. Repo is the reference the user passed (name or ULID); Visibility is
// the server's authoritative value after the call.
type repoVisibility struct {
	Repo       string `json:"repo"`
	Visibility string `json:"visibility"`
}

var visibilityColumns = []string{colHeaderRepo, "VISIBILITY"}

func visibilityRow(v repoVisibility) []string {
	return []string{v.Repo, v.Visibility}
}

// parseVisibility maps the CLI argument to the wire enum, rejecting anything
// other than the two accepted values so a typo fails fast client-side rather
// than as an opaque 422 from the server.
func parseVisibility(s string) (coreapi.SetRepoVisibilityInputBodyVisibility, error) {
	switch s {
	case "public":
		return coreapi.SetRepoVisibilityInputBodyVisibilityPublic, nil
	case "private":
		return coreapi.SetRepoVisibilityInputBodyVisibilityPrivate, nil
	default:
		return "", fmt.Errorf("invalid visibility %q: must be \"public\" or \"private\"", s)
	}
}

// newRepoVisibilityCmd holds the visibility read verb; the write is
// `repo edit --visibility`. "public" sets the SpiceDB public_viewer wildcard, which grants pull (read)
// to any authenticated account but never push or manage; "private" restricts
// the repo to explicit grantees. The data plane still requires authentication,
// so "public" means read-only-to-any-user, not anonymous/unauthenticated.
func newRepoVisibilityCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "visibility",
		Short: "Show a repository's visibility",
	}
	cmd.AddCommand(newRepoVisibilityGetCmd())
	return requireSubcommand(cmd)
}

func newRepoVisibilityGetCmd() *cobra.Command {
	var project string
	cmd := &cobra.Command{
		Use:   "get <repo>",
		Short: "Show a repository's visibility (public or private)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCoreObject(cmd, visibilityColumns, visibilityRow, func(ctx context.Context, c *coreapi.Client) (*repoVisibility, error) {
				tr := newTypedRef(args[0])
				repoID, err := resolveRepoRef(ctx, c, tr.canon, project)
				if err != nil {
					return nil, tr.wrapErr(err)
				}
				out, err := c.GetRepoVisibility(ctx, coreapi.GetRepoVisibilityParams{RepoId: repoID})
				if err != nil {
					return nil, err
				}
				return &repoVisibility{Repo: tr.canon, Visibility: string(out.Visibility)}, nil
			})
		},
	}
	bindRepoProjectFlag(cmd, &project)
	addJSONFlag(cmd)
	return cmd
}

// newRepoEditCmd changes a repository's settings. Visibility is the only one
// today, so --visibility is required; further settings become further flags
// on this command.
func newRepoEditCmd() *cobra.Command {
	var project, visibility string
	cmd := &cobra.Command{
		Use:   "edit <repo>",
		Short: "Edit a repository's settings",
		Long: "Edit a repository's settings.\n\n" +
			"--visibility public grants read-only (pull) access to any authenticated Entire user; " +
			"push and management stay restricted to grantees. --visibility private restricts the repo " +
			"to explicit grantees. Requires manage permission on the repo.",
		Example: "  entire repo edit et/my-project/my-repo --visibility private",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			vis, err := parseVisibility(visibility)
			if err != nil {
				cmd.SilenceUsage = true
				return err
			}
			return runCoreObject(cmd, visibilityColumns, visibilityRow, func(ctx context.Context, c *coreapi.Client) (*repoVisibility, error) {
				tr := newTypedRef(args[0])
				repoID, err := resolveRepoRef(ctx, c, tr.canon, project)
				if err != nil {
					return nil, tr.wrapErr(err)
				}
				out, err := c.SetRepoVisibility(ctx, &coreapi.SetRepoVisibilityInputBody{Visibility: vis}, coreapi.SetRepoVisibilityParams{RepoId: repoID})
				if err != nil {
					return nil, err
				}
				return &repoVisibility{Repo: tr.canon, Visibility: string(out.Visibility)}, nil
			})
		},
	}
	cmd.Flags().StringVar(&visibility, "visibility", "", "Visibility to set: public or private (required)")
	markRequired(cmd, "visibility")
	bindRepoProjectFlag(cmd, &project)
	addJSONFlag(cmd)
	return cmd
}

// projectFlagName is the --project flag's name, in the one place the repo
// commands register, require, group and read it. The same word is also a NOUN
// in `entire project` and in the grant family's messages; those are a different
// thing that happens to be spelled alike, so they keep their own literals.
const projectFlagName = "project"

// bindRepoProjectFlag wires the shared --project scope used to resolve a repo
// addressed by a BARE NAME. That is the only form it serves: a repo name is
// unique only within its project, and the control plane has no by-name route
// that is not project-scoped (ListProjectRepos takes the project as a path
// segment), so without the flag a bare name is not an address at all.
//
// The other two spellings carry their own project, so the flag cannot change
// what they resolve to — and the two used to disagree about saying so. A
// /et/<project>/<repo> path is checked for agreement by resolveRepoPathRef,
// which costs nothing because it resolves that project anyway. A ULID
// short-circuits resolveRepoRef before projectRef is ever read, so a flatly
// wrong project was accepted in silence; warnRedundantProjectFlag is what ends
// that.
func bindRepoProjectFlag(cmd *cobra.Command, project *string) {
	cmd.Flags().StringVar(project, projectFlagName, "", "Owning project, as et/<name> or gh/<owner>; required when <repo> is a bare name, redundant with a /"+nativeCloneForge+"/<project>/<repo> or /"+mirrorCloneForge+"/<owner>/<repo> path or a ULID")
	warnRedundantProjectFlag(cmd, project)
}

// warnRedundantProjectFlag reports on stderr that --project cannot affect the
// lookup, when the ref identifies the repo on its own.
//
// It WARNS rather than refusing because addressing a repo by ULID with an
// unconditional --project has been accepted since the flag shipped (ece9fb3dc,
// June 2026) and is plausibly scripted; breaking that to report a flag that was
// already being ignored is a poor trade. It does not VALIDATE because that
// needs GetRepo's owningProjectId, an extra round trip on every command that
// binds this flag. `repo view` used to be the exemption, since it fetches the
// repo anyway — it no longer binds the flag at all, taking the
// /et/<project>/<repo> path that names its own project instead.
//
// Wired as a PreRunE because the answer needs only the flag and args[0]: no
// resolution, no network, and every command binding this flag takes the repo
// ref as args[0]. An existing PreRunE is chained rather than clobbered, so a
// command that grows one later does not silently lose the warning (or its own
// hook).
func warnRedundantProjectFlag(cmd *cobra.Command, project *string) {
	prev := cmd.PreRunE
	cmd.PreRunE = func(c *cobra.Command, args []string) error {
		if prev != nil {
			if err := prev(c, args); err != nil {
				return err
			}
		}
		// Changed(), not a non-empty value: an explicit --project "" is still
		// the user saying something, and reporting it is the point.
		if len(args) > 0 && c.Flags().Changed(projectFlagName) && looksLikeULID(args[0]) {
			fmt.Fprintf(c.ErrOrStderr(), "Note: --project %q is ignored — %s is a repo ULID, which identifies the repo on its own.\n", *project, args[0])
		}
		return nil
	}
}

// warnFlagsGitHubViewIgnores reports --authoritative reaching the GitHub half of
// `repo view`, where it means nothing: Entire holds no repo record for an
// upstream, so there is no provisioning state to confirm and the directory
// lookup takes no such value.
//
// It matters because the flag's help promises to FAIL if the server cannot
// confirm that state, so a script gating on the guarantee would otherwise get
// exit 0 with no check performed. Warning rather than erroring keeps a
// `for repo in ...` loop over mixed forges working.
//
// --project is not checked: `repo view` does not register it, so Changed()
// could only ever answer false.
//
// The VALUE is what decides, not Changed(): --authoritative=false asks for
// exactly what the GitHub path does, so reporting it as ignored tells the
// caller a flag they turned off was disregarded. warnRedundantProjectFlag tests
// Changed() alone on purpose — an explicit --project "" still states a scope —
// but false is this flag's default and states nothing.
func warnFlagsGitHubViewIgnores(cmd *cobra.Command, authoritative bool) {
	if authoritative {
		fmt.Fprintln(cmd.ErrOrStderr(), "Note: --authoritative is ignored for a GitHub repository; Entire holds no repository record for an upstream, only the mirrors of it.")
	}
}
