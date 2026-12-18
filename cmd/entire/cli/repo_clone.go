package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/movedrepo"
)

// mirrorCloneRefRe parses the clone-ref shape `entire repo clone` accepts:
// the `/gh/<owner>/<repo>` path of a mirror's clone URL, with or without the
// leading slash. owner/repo reuse the GitHub identifier charsets from
// parseGitHubURL so the same metacharacter vectors are closed at the boundary
// (owner/repo flow unescaped into the synthesised entire:// clone URL).
var mirrorCloneRefRe = regexp.MustCompile(`^/?` + mirrorCloneForge + `/` + gitHubOwnerRepoPat + `$`)

// mirrorCloneForge is the path token of GitHub mirrors in entire:// clone URLs
// (`/gh/<owner>/<repo>`), the counterpart of nativeCloneForge. Scoped to the
// ref grammar: mirrorCloneURL still spells the token inline, because its doc
// comment documents that hardcoding as a reviewed assumption about the URL
// template rather than a token to swap.
const mirrorCloneForge = "gh"

// mirrorCloneProviderGitHub is the upstream provider the `gh` path token maps to
// — the value the control plane records and the list API filters on. Kept local
// to the clone path so the provider mapping is self-contained rather than
// borrowing a constant named for an unrelated (checkpoint) concern.
const mirrorCloneProviderGitHub = "github"

// entireCloneURLScheme is the scheme of a full mirror clone URL, which
// git-remote-entire resolves directly. Such a URL already names the cluster, so
// `repo clone` passes it through to `git clone` untouched.
const entireCloneURLScheme = "entire://"

// isEntireCloneURL reports whether ref is a full entire:// clone URL (vs. the
// `/gh/<owner>/<repo>` shorthand that needs a mirror lookup).
//
// It is a prefix test only — it answers "which branch of the ref grammar is
// this", not "is this well-formed". `repo clone` wants exactly that, since it
// forwards the string to git and lets git complain.
func isEntireCloneURL(ref string) bool {
	return strings.HasPrefix(strings.TrimSpace(ref), entireCloneURLScheme)
}

// forgeCloneURL synthesizes the entire:// clone URL for a repository placement
// from its cluster host and forge-qualified name — the form `git clone`
// accepts, which neither the mirror list API nor the repos index returns.
// Shared by the mirror table view (mirrorRow), the native placement view and
// `repo clone`, so the wire format lives in one place.
//
// The forge segment is a parameter rather than the literal "gh" it used to be:
// the same URL shape addresses an Entire-native repo as
// entire://<host>/et/<project>/<repo>, and a hardcoded token would have made
// every native URL lie. repoRemoteURL builds the same string from the server's
// own `path` field; the two must keep agreeing.
//
// This is a client-side RECONSTRUCTION, not the server's canonical URL. The
// index gives only a cluster slug, so callers resolve slug->host
// (clusterHostBySlug, via a separate ListClusters call) before calling this. If
// the index ever returns the clone URL directly, drop this synthesis and that
// extra round-trip.
func forgeCloneURL(forge, host, owner, repo string) string {
	return fmt.Sprintf("%s%s/%s/%s/%s", entireCloneURLScheme, host, forge, owner, repo)
}

// nativeCloneForge is the `et/` token in a native ref. It is the same token
// gitremote reads out of an entire:// URL path, so it is bound to that
// definition rather than spelled twice.
const nativeCloneForge = gitremote.ForgeNative

// nativeProjectRe / nativeRepoRe are the server's project- and repo-name shape,
// as enforced by entiredb `core/resource/project_name.go` (normalizeName, behind
// both the repo-create path and the admin handlers):
//
//   - project: 3–32 characters of letters, digits and '-', no leading or
//     trailing '-'
//   - repo: 1–100 characters, additionally allowing '.' and '_' (so
//     "entire-trails.el", "advent_of_code" and ".github" are names, matching
//     GitHub's repo names since entiredb #5699), no leading or trailing '-',
//     no trailing '.', and no consecutive dots — that last rule is checked
//     separately in parseNativeCloneRef, since RE2 has no negative lookahead
//
// Uppercase is accepted even though the server rejects it when a name is
// CREATED, because both lookups the native path performs fold case (the project
// through foldProjectName, the repo on lower(name)), so `Paul/DogBark` resolves
// the stored lowercase names.
//
// Matching the server's whole shape rather than just its charset is what keeps
// a ref the server can never match from costing a control-plane round trip:
// `paul/..`, `paul/foo.` and `paul/-x` are all refused locally.
//
// The bounds are server parity and nothing more. They used to carry a second
// job — the 3-character project minimum was what made the removed
// `<project>/<repo>` shorthand unambiguous against the two-character `gh`/`et`
// forge tokens — but a native ref now has to name its token, so the grammar no
// longer rests on them.
//
// Drift is one-directional, which is why the messages above phrase a failure as
// what the server accepts rather than as a rule of ours: if the server tightens
// we are merely lax, but if it loosens we refuse a ref that would resolve, and
// only a ULID or a full entire:// URL gets past. `repo create` does not run
// this check, so a loosening the server ships first yields repos it creates
// but no /et/ path command can name: update this alongside the server rule.
var (
	nativeProjectRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{1,30}[A-Za-z0-9]$`)
	nativeRepoRe    = regexp.MustCompile(`^(?:[A-Za-z0-9_]|[A-Za-z0-9._][A-Za-z0-9._-]{0,98}[A-Za-z0-9_])$`)
)

// parseNativeCloneRef turns a native clone ref — `/et/<project>/<repo>`,
// leading slash optional — into its project and repo names. The `et/` token is
// required: the bare `<project>/<repo>` shorthand was removed because nothing
// in it says which forge was meant, and both take that shape (#2252).
//
// A non-nil error is not necessarily user-facing: for a ref that never named
// `et/` it only means "try the mirror grammar", and the caller discards it (see
// invalidCloneRefError, which decides when a parser's reason is shown).
func parseNativeCloneRef(ref string) (project, repo string, err error) {
	segs := strings.Split(trimRefPrefix(ref), "/")
	if segs[0] != nativeCloneForge {
		return "", "", fmt.Errorf("not a native ref: expected the %s/ forge token", nativeCloneForge)
	}
	// Counting names rather than segments is what makes `/et/paul` read as a
	// missing <repo> instead of a project named "et".
	names := segs[1:]
	if len(names) != 2 {
		return "", "", fmt.Errorf("expected %s/<project>/<repo> (2 names after the %s token, got %d)", nativeCloneForge, nativeCloneForge, len(names))
	}
	project, repo = names[0], names[1]
	// Drop `.git` before the name is validated, not after: `.git` alone then
	// fails the shape check as an empty name rather than passing as a dotted
	// one. See gitDirSuffix for why the suffix is never part of a name, and
	// gitremote.CutGitDirSuffix for why the cut ignores case — this grammar
	// admits uppercase (the server folds it on resolution), so `.GIT` is a ref
	// a user can actually reach here.
	repo, _ = gitremote.CutGitDirSuffix(repo)
	if !nativeProjectRe.MatchString(project) {
		return "", "", fmt.Errorf("project %q is not a name the server accepts: 3-32 characters of letters, digits and '-', not starting or ending with '-'", project)
	}
	if !nativeRepoRe.MatchString(repo) || strings.Contains(repo, "..") {
		return "", "", fmt.Errorf("repo %q is not a name the server accepts: 1-100 characters of letters, digits, '.', '_' and '-', not starting or ending with '-', not ending with '.', and with no consecutive dots", repo)
	}
	return project, repo, nil
}

// resolveNativeRepo performs the canonical /et/<project>/<repo> identity
// lookup shared by clone and repo-scoped data commands. It bypasses
// resolveRepoRef: both segments are names, and a ULID-shaped project name
// must not be read as an id.
func resolveNativeRepo(ctx context.Context, c repoRefClient, project, repoName string) (*coreapi.Repo, error) {
	resolved, err := resolveNativeRepoByPath(ctx, c, project, repoName)
	if err != nil {
		return nil, err
	}
	repo, err := c.GetRepo(ctx, coreapi.GetRepoParams{RepoId: resolved.ID})
	if err != nil {
		return nil, fmt.Errorf("get repo: %w", err)
	}
	return &repo.Response, nil
}

// resolveNativeCloneURL resolves an Entire-native repo (by project and repo
// name) to its entire:// clone URL: name → ULID via the pull-gated path lookup,
// then GetRepo — the one call that returns both clusterHost and path. The URL
// is the server's own coordinates, never synthesized from the user's ref: the
// path is the repo's, and the host is one of its readable placements — the
// home cluster or a ready native mirror, chosen through the same
// selectPlacement flow as the /gh/ mirror path (clusterSel honors --cluster;
// with several placements and no selector it prompts). A native mirror serves
// the same public path as its data primary (that is the placement's routing
// path on the target cluster), so only the host varies. repoName arrives with
// any `.git` suffix already dropped by the parser (see gitDirSuffix).
func resolveNativeCloneURL(ctx context.Context, cmd *cobra.Command, c *coreapi.Client, project, repoName, clusterSel string, picker placementPicker) (string, error) {
	repo, err := resolveNativeRepo(ctx, c, project, repoName)
	if err != nil {
		return "", err
	}
	// The host is server-provided but interpolated into the entire:// clone URL,
	// so apply the same anti-token-leak guard as the mirror path (see the
	// validateClusterHost call on the /gh/ branch). Checked before the URL is
	// built: repoRemoteURL applies the same guard and answers "" for a bad
	// host, which would otherwise be reported as a repo still provisioning.
	if host := strings.TrimSpace(repo.ClusterHost.Or("")); host != "" {
		if err := validateClusterHost(host); err != nil {
			return "", fmt.Errorf("repo has an invalid cluster host %q: %w", host, err)
		}
	}
	// The home-cluster URL doubles as the readiness probe: empty means the repo
	// has no host or path yet, and a placement listing would only obscure that.
	if repoRemoteURL(*repo) == "" {
		return "", fmt.Errorf("repo %s/%s has no clone URL yet (still provisioning?)", project, repoName)
	}
	placements, err := nativePlacements(ctx, c, repo, clusterSel != "")
	if err != nil {
		return "", err
	}
	// The home cluster is the repo's data primary, so it is what a run with no
	// terminal resolves to.
	chosen, err := selectPlacement(cmd, placements, clusterSel, strings.TrimSpace(repo.ClusterHost.Or("")), picker)
	if err != nil {
		return "", err
	}
	// Defense-in-depth, as on the /gh/ branch: every host here already passed
	// the guard (home above, mirrors via hostFromPublicURL), but the value is
	// about to be interpolated into the URL git dials.
	if err := validateClusterHost(chosen.ClusterHost); err != nil {
		return "", fmt.Errorf("placement has an invalid cluster host %q: %w", chosen.ClusterHost, err)
	}
	path := strings.TrimSpace(repo.Path.Or(""))
	return entireCloneURLScheme + chosen.ClusterHost + "/" + strings.TrimPrefix(path, "/"), nil
}

// nativePlacements lists the clusters a native repo is readable from: its home
// cluster plus every native-mirror placement that is ready and still meant to
// exist. Mirror rows carry only a cluster slug, so hosts (and the picker's
// jurisdiction labels) are joined against the cluster catalog, the same
// slug→host reconstruction the mirror table does (clusterHostBySlug); a slug
// the catalog can't resolve to a safe host is omitted rather than guessed.
//
// Both lookups behind the extra placements — the mirror listing and the
// cluster catalog — are best-effort unless the caller passed a cluster
// selector: the mirror endpoint 404s on older cores and 503s where native
// mirroring is not configured, the catalog can be transiently down, and
// failing the whole resolution on either would regress the home-cluster clone
// that has always worked. With a selector the placement list IS the answer, so
// the error surfaces. A done context also surfaces: a cancelled command must
// fail, not quietly resolve the home cluster and exit 0: a clone that silently
// used the wrong cluster after Ctrl+C is worse than one that stops.
func nativePlacements(ctx context.Context, c *coreapi.Client, repo *coreapi.Repo, explicitCluster bool) ([]coreapi.ResolvedPlacement, error) {
	home := coreapi.ResolvedPlacement{
		ClusterHost:  strings.TrimSpace(repo.ClusterHost.Or("")),
		Cell:         repo.ClusterSlug,
		Jurisdiction: repo.Jurisdiction,
	}
	mirrors, err := c.ListNativeMirrors(ctx, coreapi.ListNativeMirrorsParams{RepoId: repo.ID})
	if err != nil {
		if explicitCluster || ctx.Err() != nil {
			return nil, fmt.Errorf("list native mirrors: %w", err)
		}
		logging.Debug(ctx, "native-mirror listing failed; resolving the home cluster only", "error", err)
		return []coreapi.ResolvedPlacement{home}, nil
	}
	var ready []coreapi.NativeMirrorPlacement
	for _, m := range mirrors.NativeMirrors {
		if m.Status == coreapi.NativeMirrorPlacementStatusReady && m.DesiredState == coreapi.NativeMirrorPlacementDesiredStateActive {
			ready = append(ready, m)
		}
	}
	placements := []coreapi.ResolvedPlacement{home}
	if len(ready) == 0 {
		return placements, nil
	}
	clusters, err := c.ListClusters(ctx)
	if err != nil {
		if explicitCluster || ctx.Err() != nil {
			return nil, fmt.Errorf("list clusters: %w", err)
		}
		logging.Debug(ctx, "cluster catalog fetch failed; resolving the home cluster only", "error", err)
		return placements, nil
	}
	bySlug := make(map[string]coreapi.Cluster, len(clusters.Clusters))
	for _, cl := range clusters.Clusters {
		bySlug[cl.Slug] = cl
	}
	for _, m := range ready {
		cl, ok := bySlug[m.ClusterSlug]
		if !ok {
			continue
		}
		host, err := hostFromPublicURL(cl.PublicUrl)
		if err != nil {
			continue // unsafe/malformed publicUrl: omit the placement, never a spoofable host
		}
		p := coreapi.ResolvedPlacement{ClusterHost: host, Cell: coreapi.NewOptString(m.ClusterSlug)}
		if cl.Jurisdiction != "" {
			p.Jurisdiction = coreapi.NewOptString(cl.Jurisdiction)
		}
		placements = append(placements, p)
	}
	return placements, nil
}

// gitDirSuffix is the suffix git tools habitually append to a repo path, and it
// is never part of a repo name — on either backend. Every ref parser in this
// package drops it before the name is used, nothing appends it to an Entire
// path, and `repo create` refuses a name ending in it. `/et/p/foo` and
// `/et/p/foo.git` therefore address one repository, spelled `foo` everywhere the
// CLI echoes it back, caches it, or sends it to Entire's API.
//
// The rule is one rule, not a per-forge choice. On both, the suffix is an alias
// the transport accepts, which is what lets a pasted `git clone` URL resolve.
// Names have to stay free of it because git tooling reserves it: Git LFS, for
// one, derives its endpoint by appending `.git` to the remote, so a repo
// literally named `foo.git` is indistinguishable from `foo` to anything that
// follows the convention — and by the time that bites, renaming someone's
// repository is the only fix left.
//
// The constant and the cut that applies it (gitremote.CutGitDirSuffix) live in
// gitremote, which this package already imports, so there is one copy of the
// rule rather than two kept in sync by comments.
const gitDirSuffix = gitremote.GitDirSuffix

// trimRefPrefix normalizes a ref for segment work: surrounding space gone, one
// optional leading slash gone. Every place that reads a ref's leading token
// goes through it, so the parsers and invalidCloneRefError's dispatch cannot
// disagree about what the first segment is — three near-copies of this, one of
// them missing the TrimSpace, is what made "the token check IS the dispatch
// test" true only because RunE happened to trim first.
func trimRefPrefix(ref string) string {
	return strings.TrimPrefix(strings.TrimSpace(ref), "/")
}

// declaresForge reports whether ref opens with a forge token (leading slash
// optional). Declaring a token is what says the user meant that grammar, so a
// malformed ref gets that parser's reason — the bad owner, project or repo name
// — instead of a list of every shape `repo clone` accepts.
func declaresForge(ref, token string) bool {
	return strings.HasPrefix(trimRefPrefix(ref), token+"/")
}

// bareRefSuggestions returns the forge-qualified refs a bare `<a>/<b>` could
// have meant — one per grammar that would actually accept it, so a suggestion
// is never itself a ref that would fail next. Nil unless ref is exactly two
// slash-separated segments.
//
// forges narrows the grammars considered to those the calling command serves;
// empty means both, which is `repo clone`. A command that serves one forge must
// name it, or it suggests a ref it refuses on the next line — the mirror verbs
// are GitHub-only, and that is exactly how this contract was first broken.
//
// This is the input the removed `<project>/<repo>` shorthand used to take
// (#2252), so it is what arrives from habit, and both forges take that shape.
// Naming both candidates is the honest answer: the ambiguity is precisely why
// the shorthand went, so guessing one would reintroduce it, and printing the
// whole grammar makes the reader do the substitution themselves. Re-running the
// parsers rather than re-deriving their charsets is what keeps the two in step.
func bareRefSuggestions(ref string, forges ...string) []string {
	trimmed := trimRefPrefix(ref)
	if strings.Count(trimmed, "/") != 1 {
		return nil
	}
	var out []string
	native := qualifyRepoRef(nativeCloneForge, trimmed)
	if suggestsForge(forges, nativeCloneForge) {
		if _, _, err := parseNativeCloneRef(native); err == nil {
			out = append(out, native)
		}
	}
	mirror := qualifyRepoRef(mirrorCloneForge, trimmed)
	if suggestsForge(forges, mirrorCloneForge) {
		if _, _, _, err := parseMirrorCloneRef(mirror); err == nil {
			out = append(out, mirror)
		}
	}
	return out
}

// suggestsForge reports whether a caller that named forges wants this one. No
// forges named means every grammar, so the common caller says nothing.
func suggestsForge(forges []string, forge string) bool {
	if len(forges) == 0 {
		return true
	}
	for _, f := range forges {
		if f == forge {
			return true
		}
	}
	return false
}

// cloneRefShapes lists every ref shape `repo clone` accepts, for error text.
const cloneRefShapes = "et/<project>/<repo>, gh/<owner>/<repo>, an entire.com URL for either, or a full entire:// URL"

// invalidCloneRefError explains why ref matched none of the clone grammars, in
// four descending degrees of confidence about what the user meant: a ref that
// names github.com is pointed at the `/gh/` form it should have been; a ref
// that declared a forge token keeps the reason its own parser gave (a bad
// owner, project or repo name, a dot-only repo, a missing segment); a bare pair
// that either grammar would accept is offered both readings; and anything left
// gets the list of accepted shapes.
//
// Declaring a token is the whole test for showing a parser's reason: for every
// other ref both parsers failed only because it was not their grammar, so
// neither reason describes anything the user did.
func invalidCloneRefError(ref string, nativeErr, mirrorErr error) error {
	// Host-qualified forms only — an unqualified `x/y` names no forge, and the
	// suggestion branch below handles it without guessing one. A truncated
	// `gh/foo` would otherwise read as owner "gh", and the parser's dot-only
	// guard keeps `github.com/foo/..` out of the hint.
	if owner, repo, err := parseHostedGitHubURL(ref); err == nil {
		return fmt.Errorf("invalid <repo> %q: pass GitHub mirrors as gh/%s/%s", ref, owner, repo)
	}
	if declaresForge(ref, mirrorCloneForge) {
		return fmt.Errorf("invalid <repo> %q: %w", ref, mirrorErr)
	}
	if declaresForge(ref, nativeCloneForge) {
		return fmt.Errorf("invalid <repo> %q: %w", ref, nativeErr)
	}
	if s := bareRefSuggestions(ref); len(s) > 0 {
		return fmt.Errorf("invalid <repo> %q: a ref must name its forge — did you mean %s?", ref, strings.Join(s, " or "))
	}
	return fmt.Errorf("invalid <repo> %q: expected %s", ref, cloneRefShapes)
}

// parseMirrorCloneRef turns a clone ref like `/gh/entirehq/entire-api` into the
// API provider ("github") and the lowercased owner/repo. The `gh` token is the
// path provider used in entire:// clone URLs; it maps to the "github" upstream
// provider the control plane records.
func parseMirrorCloneRef(ref string) (provider, owner, repo string, err error) {
	m := mirrorCloneRefRe.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil {
		return "", "", "", fmt.Errorf("expected gh/<owner>/<repo> (leading slash optional; owner: letters, digits, '-'; repo: letters, digits, '.', '_', '-'), got %q", ref)
	}
	owner, repo = strings.ToLower(m[1]), strings.ToLower(m[2])
	// Drop `.git` (see gitDirSuffix) BEFORE the dot-only guard, which is
	// what keeps `..git` — not dot-only as typed — from resolving to a "." repo.
	//
	// gitremote.CutGitDirSuffix, not TrimSuffix: the ToLower above happens to
	// make a case-sensitive cut work here, which is the kind of correctness
	// that survives only until someone reorders two lines. The sibling parsers
	// had the same two operations in the other order and were wrong.
	repo, _ = gitremote.CutGitDirSuffix(repo)
	if repo == "" {
		return "", "", "", fmt.Errorf("repo name is empty once the %s suffix is dropped: %s", gitDirSuffix, ref)
	}
	if dotOnlyRe.MatchString(repo) {
		return "", "", "", fmt.Errorf("repo cannot be dot-only: %s", ref)
	}
	return mirrorCloneProviderGitHub, owner, repo, nil
}

func newRepoCloneCmd() *cobra.Command {
	var (
		cluster string
		nearest bool
	)
	cmd := &cobra.Command{
		Use:   "clone <repo> [target-dir]",
		Short: "Clone an Entire repository",
		Long: "Clone an Entire-native repo by its `et/<project>/<repo>` ref, a " +
			"GitHub mirror by its `gh/<owner>/<repo>` ref, or a full `entire://` " +
			"clone URL. A pasted `https://entire.com/et/<project>/<repo>` (or " +
			"`gh/...`) URL is accepted for either ref form.\n\n" +
			"Either ref looks up where the repo is readable — a native repo's home " +
			"cluster and its ready native mirrors, or a GitHub repo's mirror " +
			"clusters. On a single cluster it clones directly; on more than one, it " +
			"prompts you to pick which to clone from, and without a terminal it " +
			"uses the repo's primary cluster. Pass --cluster to choose either way.\n\n" +
			"--nearest times a connection to each cluster and clones from the " +
			"fastest, ordering the prompt by distance and replacing the primary as " +
			"the no-terminal default, when the primary was measured and lost.\n\n" +
			"The timing is local and the control plane is never told where you " +
			"are. Each candidate cluster does see a connection from you, where " +
			"without the flag only the one you clone from would.\n\n" +
			"A full `entire://` URL already names the cluster, so it's cloned " +
			"as given with no lookup (and --cluster is ignored). [target-dir] " +
			"defaults to the repo name, as with `git clone`.\n\n" +
			"The clone leaves out the `" + paths.MetadataBranchName + "` branch, " +
			"and a negative refspec on origin keeps later fetches from pulling it. " +
			"Entire fetches checkpoint history itself when a command needs it. " +
			"Requires git 2.41 or newer.",
		Example: "  entire repo clone et/project/example\n" +
			"  entire repo clone https://entire.com/et/project/example\n" +
			"  entire repo clone gh/entirehq/entire-api\n" +
			"  entire repo clone gh/entirehq/entire-api ./entire-api\n" +
			"  entire repo clone gh/entirehq/entire-api --cluster aws-us-east-2.entire.io\n" +
			"  entire repo clone gh/entirehq/entire-api --nearest\n" +
			"  entire repo clone entire://aws-us-east-2.entire.io/gh/entirehq/entire-api",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			// Both name the cluster to clone from, and they disagree whenever
			// --cluster is not already the nearest. Refuse rather than rank
			// them: a silent winner here picks the remote URL the user lives
			// with, and neither order is obviously right to the person who
			// typed both.
			if nearest && cluster != "" {
				return errors.New("--nearest and --cluster both choose a cluster; pass one")
			}
			picker := clonePlacementPicker()
			if nearest {
				picker = withLatencyProbe(picker)
			}
			cloneURL, err := resolveRepoRemoteURL(cmd, args[0], cluster, picker)
			if err != nil {
				return err
			}
			var targetDir string
			if len(args) > 1 {
				targetDir = args[1]
			}
			return runGitClone(cmd.Context(), cmd, cloneURL, targetDir)
		},
	}
	cmd.Flags().StringVar(&cluster, "cluster", "", "Cluster host to clone from when the repo is readable on more than one (for gh/ refs it may belong to another auth context)")
	cmd.Flags().BoolVar(&nearest, "nearest", false, "Time a connection to each cluster and clone from the fastest, instead of prompting")
	return cmd
}

// resolveRepoRemoteURL owns `repo clone`'s ref parsing, cluster routing and URL
// validation. Full URLs pass through without a lookup. The wording that varies
// with the calling verb lives in the placementPicker rather than here.
func resolveRepoRemoteURL(cmd *cobra.Command, rawRef, cluster string, picker placementPicker) (string, error) {
	// Canonicalize a pasted entire.com URL to its path form before anything
	// classifies the ref, so the entire:// passthrough below and the grammars
	// agree on what the ref is. It also trims, which is what keeps the value
	// forwarded to git clone and the entire:// detection in agreement (the
	// shorthand path trims inside parseMirrorCloneRef). Errors echo the ref as
	// typed (redacted), not the canonical form.
	tr := newTypedRef(rawRef)
	cloneURL, err := resolveCanonicalCloneURL(cmd, tr, cluster, picker)
	return cloneURL, tr.wrapErr(err)
}

// extraSegmentsError recognizes a pasted entire.com URL that failed only
// because it continues past the repo (`/tree/main`, `?x`, `#x`) and says so,
// instead of a shape list. It returns nil for anything else, including refs the
// user typed in path form: only a stripped URL is a paste from a browser.
func extraSegmentsError(tr typedRef) error {
	if tr.typed == tr.canon {
		return nil
	}
	base := tr.canon
	cut := false
	if i := strings.IndexAny(base, "?#"); i >= 0 {
		base, cut = base[:i], true
	}
	segs := strings.Split(trimRefPrefix(base), "/")
	if len(segs) > 3 {
		segs, cut = segs[:3], true
	}
	if !cut || len(segs) != 3 {
		return nil
	}
	head := strings.Join(segs, "/")
	switch segs[0] {
	case nativeCloneForge:
		if _, _, err := parseNativeCloneRef(head); err == nil {
			return fmt.Errorf("invalid <repo> %q: URL has extra path segments; use %s/<project>/<repo>", tr.canon, nativeCloneForge)
		}
	case mirrorCloneForge:
		if _, _, _, err := parseMirrorCloneRef(head); err == nil {
			return fmt.Errorf("invalid <repo> %q: URL has extra path segments; use %s/<owner>/<repo>", tr.canon, mirrorCloneForge)
		}
	}
	return nil
}

// resolveCanonicalCloneURL turns a canonical repo ref (tr.canon) into the URL
// handed to git: an entire:// URL passes through, a native or mirror ref is
// resolved against the control plane. It takes a typedRef rather than a string
// so refs are canonicalized once, by newTypedRef, before any parsing happens.
func resolveCanonicalCloneURL(cmd *cobra.Command, tr typedRef, cluster string, picker placementPicker) (string, error) {
	ref := tr.canon

	// A full entire:// URL already embeds the cluster host (it's what --cluster
	// would otherwise resolve to), so it needs no mirror lookup or cluster
	// resolution and --cluster is irrelevant here.
	//
	// For `repo clone` it is deliberately NOT run through validateClusterHost:
	// it is a raw URL the user typed, forwarded to `git clone` exactly as given
	// (the whole point of that branch), so it's equivalent to running
	// `git clone entire://…` directly. The guard applies on the shorthand path
	// where we *synthesize* the URL from a --cluster flag or an API-supplied
	// host — values that flow into the STS audience under our own construction.
	if isEntireCloneURL(ref) {
		return ref, nil
	}

	// Native ref: resolve the repo via the active-context control plane, then
	// pick among its readable placements — the home cluster plus any ready
	// native mirrors — with the same --cluster/prompt flow as the /gh/ branch.
	// Unlike that branch, the lookup itself always runs on the active context:
	// a native name resolves within its own federation, and --cluster only
	// selects which placement of the resolved repo to use.
	project, repoName, nativeErr := parseNativeCloneRef(ref)
	if nativeErr == nil {
		if cluster != "" {
			if err := validateClusterHost(cluster); err != nil {
				return "", fmt.Errorf("invalid --cluster: %w", err)
			}
		}
		var cloneURL string
		if err := runCore(cmd, func(ctx context.Context, c *coreapi.Client) error {
			url, err := resolveNativeCloneURL(ctx, cmd, c, project, repoName, cluster, picker)
			if err != nil {
				return err
			}
			cloneURL = url
			return nil
		}); err != nil {
			return "", err
		}
		return cloneURL, nil
	}

	return resolveMirrorCloneURL(cmd, tr, nativeErr, cluster, picker)
}

// resolveMirrorCloneURL resolves a `/gh/<owner>/<repo>` ref: it lists the
// mirror's pullable placements, picks one and builds the entire:// clone URL.
// nativeErr is the native grammar's verdict on the same ref, kept so a ref
// neither grammar accepts gets the combined error.
func resolveMirrorCloneURL(cmd *cobra.Command, tr typedRef, nativeErr error, cluster string, picker placementPicker) (string, error) {
	ref := tr.canon

	// provider is always "github" for the /gh/ shorthand; the pull-gated
	// resolver pins the provider itself, so it's not threaded through.
	_, owner, repo, mirrorErr := parseMirrorCloneRef(ref)
	if mirrorErr != nil {
		if err := extraSegmentsError(tr); err != nil {
			return "", err
		}
		return "", invalidCloneRefError(ref, nativeErr, mirrorErr)
	}

	placements, err := listCloneMirrorPlacements(cmd, owner, repo, cluster)
	if err != nil {
		return "", err
	}

	if len(placements) == 0 {
		return "", fmt.Errorf("no mirror found for gh/%s/%s; run 'entire repo mirror add gh/%s/%s' to onboard it", owner, repo, owner, repo)
	}

	// Onboarding a GitHub repo always places it on defaultClusterHost, so it is
	// the one placement every mirror set has in common and the run with no
	// terminal resolves it.
	chosen, err := selectPlacement(cmd, placements, cluster, defaultClusterHost, picker)
	if err != nil {
		return "", err
	}

	// chosen.ClusterHost is server-provided, but it's interpolated into the
	// entire:// clone URL just like the user-supplied --cluster, so apply the
	// same anti-token-leak guard (validateClusterHost) before building it —
	// defense-in-depth against a malformed host reaching git / the STS audience.
	if err := validateClusterHost(chosen.ClusterHost); err != nil {
		return "", fmt.Errorf("mirror has an invalid cluster host %q: %w", chosen.ClusterHost, err)
	}
	cloneURL := forgeCloneURL(mirrorCloneForge, chosen.ClusterHost, owner, repo)
	return cloneURL, nil
}

// listCloneMirrorPlacements lists the pullable placements of a mirror: from the
// cluster named by --cluster when one is given, otherwise from the active
// context.
func listCloneMirrorPlacements(cmd *cobra.Command, owner, repo, cluster string) ([]coreapi.ResolvedPlacement, error) {
	var placements []coreapi.ResolvedPlacement
	lister := func(ctx context.Context, c *coreapi.Client) error {
		ps, err := resolvePullablePlacements(ctx, c, owner, repo)
		if err != nil {
			// Only here, not in the shared resolver: the message tells the
			// user to clone, which is advice for `repo clone` alone.
			if detached := detachedAddressFrom(err, owner, repo); detached != nil {
				return detached
			}
			return err
		}
		placements = ps
		return nil
	}
	// An explicit --cluster may name a cluster in a different federation
	// than the active context, whose mirrors the active-context core can't
	// see (the original bug: cloning a royalcanin.partial.to mirror while a
	// different context is active failed with "not mirrored on ..."). Dial
	// the core fronting that cluster — discovered from its well-known and
	// authenticated with the matching local context, the same path
	// `mirror add <repo> --cluster <host>` uses — so the lookup resolves against
	// the right federation. With no --cluster, list from the active context.
	if cluster != "" {
		if err := validateClusterHost(cluster); err != nil {
			return nil, fmt.Errorf("invalid --cluster: %w", err)
		}
		if err := runCoreForCluster(cmd, cluster, lister); err != nil {
			var detached *detachedAddressError
			if errors.As(err, &detached) {
				return nil, detached.answeredByOtherCore()
			}
			// A name that does not resolve, and nothing else. DNS answering
			// "no such host" is the one failure that says the host is not a
			// cluster at all, so the active context can be asked instead and
			// selectPlacement can name the clusters the repo IS on — the
			// answer the /et/ path gives for the same typo.
			//
			// Deliberately narrower than ErrUnreachable, which also covers a
			// timeout, a refused connection and a TLS failure; its own doc
			// says the client cannot tell a typo from a real-but-down cluster.
			// Treating those as typos would let a momentary blip on a cluster
			// in another federation answer "not mirrored" — or, with nothing
			// mirrored here, tell the user to onboard a repo that is already
			// mirrored there. That is the exact bug the cluster-addressed dial
			// above exists to fix, so every other failure surfaces unchanged.
			if !hostDoesNotResolve(err) {
				return nil, err
			}
			logging.Debug(cmd.Context(), "cluster host does not resolve; listing placements from the active context", "cluster", cluster, "error", err)
			if fallbackErr := runCore(cmd, lister); fallbackErr != nil {
				// A detached answer is the active context answering, not failing:
				// the DNS error stays a debug detail, as with a placement list.
				var detached *detachedAddressError
				if errors.As(fallbackErr, &detached) {
					return nil, detached
				}
				// Both routes to a placement list are gone. Each half names a
				// different thing the user may have to fix — a mistyped host,
				// and whatever stopped the active context from standing in
				// (an expired login, say) — and they would otherwise learn the
				// second only after fixing the first. Nothing is joined on the
				// path that matters, where the fallback answers.
				return nil, errors.Join(err, fallbackErr)
			}
		}
	} else if err := runCore(cmd, lister); err != nil {
		return nil, err
	}
	return placements, nil
}

// hostDoesNotResolve reports whether err bottoms out in DNS answering "no such
// host" for the name that was dialled.
//
// This is the only transport failure that is evidence about the HOST rather
// than about the network between here and it: a name that does not resolve
// cannot be a cluster, whereas a timeout or a refused connection says nothing
// about whether the cluster exists. Callers use it to decide when they may
// speak about a host they never reached.
func hostDoesNotResolve(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// resolvePullablePlacements returns every cluster placement of one GitHub
// upstream the caller may pull (clone). It backs `repo clone /gh/<owner>/<repo>`
// and deliberately avoids the affiliation-scoped mirror list (repo#list): that
// list omits public mirrors the caller holds no grant on, so the shorthand used
// to fail on a public repo that clones fine by full entire:// URL. This hits the pull-gated /mirrors/placements
// endpoint instead — the same authority the clone's STS exchange enforces — so
// anything clonable resolves, public or private-with-grant.
//
// owner/repo arrive already lowercased from parseMirrorCloneRef; the server
// matches case-insensitively regardless. An empty result means not mirrored or
// not pullable, and the caller surfaces that.
func resolvePullablePlacements(ctx context.Context, c *coreapi.Client, owner, repo string) ([]coreapi.ResolvedPlacement, error) {
	out, err := c.ResolveMirrorPlacements(ctx, coreapi.ResolveMirrorPlacementsParams{
		Provider: coreapi.ResolveMirrorPlacementsProviderGithub,
		Owner:    owner,
		Repo:     repo,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve mirror placements: %w", err)
	}
	return out.Placements, nil
}

// detachedAddressError is a clone of a released gh/ address. The message is
// rebuilt from what core's detail named rather than echoed, so the address is
// the one the user typed, the names have passed the native grammar, and the
// clone command can name the right core (see answeredByOtherCore) — and an
// older core's wording reads the same as a current one's.
//
// It deliberately does not wrap the core error: runCore renders any API
// problem it finds in the chain down to the bare detail.
type detachedAddressError struct {
	from string // gh/<owner>/<repo>, as the user asked for it
	// nativeRef is /et/<project>/<repo>, which resolves on the active context.
	nativeRef string
	// remote is the entire:// URL core named, which resolves on the core
	// fronting its host.
	remote string
	// cloneArg is what the user is told to clone.
	cloneArg string
	// otherCore is set when a core other than the active context's answered,
	// so nativeRef may name nothing (or another repo) on the active context.
	otherCore bool
}

func (e *detachedAddressError) Error() string {
	return fmt.Sprintf(`%s was detached and moved to %s. Clone using "entire repo clone %s" or update your remote using "git remote set-url origin %s"`,
		e.from, strings.TrimPrefix(e.nativeRef, "/"), e.cloneArg, e.remote)
}

// answeredByOtherCore re-aims the clone command at the full URL for an answer
// from a core other than the active context's (`--cluster`): the /et/
// shorthand resolves on the active context, which may be another federation —
// one where the path names nothing, or a different repo.
func (e *detachedAddressError) answeredByOtherCore() *detachedAddressError {
	detached := *e
	detached.cloneArg = detached.remote
	detached.otherCore = true
	return &detached
}

// detachedAddressFrom returns the detached answer err carries for
// gh/<owner>/<repo>, or nil. Only core's 404 qualifies, and only with a detail
// parseDetachedDetail accepts, so a detail that is not a detached answer never
// puts a made-up command in front of the user.
func detachedAddressFrom(err error, owner, repo string) *detachedAddressError {
	if !isCoreNotFound(err) {
		return nil
	}
	target, ok := parseDetachedDetail(coreapi.APIError(err))
	if !ok {
		return nil
	}
	nativeRef := nativeRepoPath(target.project + "/" + target.repo)
	return &detachedAddressError{
		from:      mirrorCloneForge + "/" + owner + "/" + repo,
		nativeRef: nativeRef,
		remote:    forgeCloneURL(nativeCloneForge, target.host, target.project, target.repo),
		cloneArg:  nativeRef,
	}
}

// detachedTarget is the native repo a detached answer names, and the cluster
// host of the remote core gave for it.
type detachedTarget struct {
	project, repo, host string
}

// parseDetachedDetail reads a detached answer: an et/ path the native grammar
// accepts, a remote that repeats it, and a host validateClusterHost admits.
// movedrepo.Parse, which git-remote-entire shares, reads the wording; the
// checks here are on top of it.
// The names come back parsed, so what is printed is canonical (no .git
// suffix) and nothing from the server reaches it unvalidated.
func parseDetachedDetail(detail string) (detachedTarget, bool) {
	answer, ok := movedrepo.Parse(detail)
	if !ok {
		return detachedTarget{}, false
	}
	project, repo, err := parseNativeCloneRef(answer.Path)
	if err != nil || validateClusterHost(answer.Host) != nil {
		return detachedTarget{}, false
	}
	return detachedTarget{project: project, repo: repo, host: answer.Host}, true
}

// placementPicker adapts selectPlacement's messages to the calling verb. The
// picker logic is identical for every consumer (dedupe by host, honor an
// explicit selector, prompt only when there's a real choice); only the words
// differ, so they're passed in rather than duplicated per command.
type placementPicker struct {
	// selector names the non-interactive way to choose a cluster, as the user
	// would type it (e.g. `--cluster`). Interpolated into the no-terminal error
	// so the pointer names a flag the calling command actually accepts.
	selector string
	// title is the interactive single-select's prompt.
	title string
	// action names the operation in the cancellation message, capitalized
	// ("Clone", "Remote update") — handleFormCancellation prints
	// "<action> cancelled."
	action string
	// probe measures round-trip time to each candidate cluster, so the picker
	// can offer the nearest first and a non-interactive caller can be given a
	// default instead of an error. A nil probe disables latency ordering
	// entirely and restores the alphabetical picker — which is what every
	// unit test wants, since a probe is the one part of this file that dials.
	probe latencyProbe
}

const clusterSelectorFlag = "--cluster"

// clonePlacementPicker is `repo clone`'s wording for selectPlacement. A verb
// supplies a placementPicker value rather than its own selection function:
// the struct already parameterises everything that differs between verbs, so a
// per-verb wrapper would be an identical function body around three strings.
func clonePlacementPicker() placementPicker {
	return placementPicker{
		selector: clusterSelectorFlag,
		title:    "This repo is mirrored on more than one cluster — pick one to clone from",
		action:   "Clone",
	}
}

// withLatencyProbe turns on nearest-placement selection for one invocation.
// `repo clone --nearest` is the only caller today; the picker is otherwise
// probe-less, which is what keeps the default path from dialling anything.
func withLatencyProbe(p placementPicker) placementPicker {
	p.probe = dialLatencies
	return p
}

// probeableHosts returns the hosts that are safe to dial: those validateClusterHost
// admits. Everything else is dropped with a debug line rather than an error,
// because a host this rejects is refused after selection anyway — the probe
// simply must not reach it first.
func probeableHosts(ctx context.Context, hosts []string) []string {
	out := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if err := validateClusterHost(host); err != nil {
			logging.Debug(ctx, "skipping an invalid cluster host in the latency probe", "host", host, "error", err)
			continue
		}
		out = append(out, host)
	}
	return out
}

// selectPlacement resolves which mirror placement a verb should act on. With one
// placement it returns it directly. With an explicit clusterSel it picks the
// matching one (or errors listing the available hosts). With more than one and no
// selector it prompts interactively, and where there is no terminal it resolves
// defaultHost — the repo's primary cluster, which the caller names because the
// two forges hold it in different places (a native repo's home cluster comes
// back on the repo itself; a GitHub repo's mirror set always includes
// defaultClusterHost). A script therefore gets the primary rather than a
// refusal, and only a repo whose placements don't include it has to be told to
// pass p.selector.
//
// A picker carrying a probe (today: `repo clone --nearest`) measures the
// candidates first, offers them nearest-first, and takes the fastest as the
// no-terminal default INSTEAD of defaultHost — that substitution is what the
// flag asks for. defaultHost still backs it: an unmeasurable network falls
// through to the primary rather than to an error. Every other caller has no
// probe, dials nothing, and behaves exactly as described above.
func selectPlacement(cmd *cobra.Command, placements []coreapi.ResolvedPlacement, clusterSel, defaultHost string, p placementPicker) (coreapi.ResolvedPlacement, error) {
	// Dedupe by cluster host: one placement per cluster is what a caller acts on,
	// and the same host appearing twice would only confuse the picker. Key on the
	// case-folded host — DNS is case-insensitive, so a selector value differing
	// only in case from the API's ClusterHost must still match (the alternative is
	// a misleading "not mirrored on ..." after a successful lookup + dial).
	byHost := make(map[string]coreapi.ResolvedPlacement, len(placements))
	hosts := make([]string, 0, len(placements))
	for _, p := range placements {
		key := strings.ToLower(p.ClusterHost)
		if _, seen := byHost[key]; seen {
			continue
		}
		byHost[key] = p
		hosts = append(hosts, key)
	}
	sort.Strings(hosts)

	// Probe only when there is a choice left to make — one host is not a
	// choice, and an explicit --cluster is a choice already made, so neither
	// earns a dial. p.probe is nil unless the caller opted in.
	var rtt map[string]probeResult
	if clusterSel == "" && len(hosts) > 1 && p.probe != nil {
		// validateClusterHost gates the CHOSEN placement further down, as
		// "defense-in-depth against a malformed host reaching git". Dialling
		// first would walk in front of that guard: these hosts arrive from the
		// API unvalidated, an empty one dials ":443" (the local machine), and
		// probeAddress honours an embedded port, so the target is not even
		// pinned to 443. Validate before connecting, not after choosing.
		//
		// A rejected host is dropped from the probe, not from the picker: it is
		// refused after selection anyway, with a message that names it.
		rtt = p.probe(cmd.Context(), probeableHosts(cmd.Context(), hosts))
		hosts = orderHostsByLatency(hosts, rtt)
		logging.Debug(cmd.Context(), "probed placement latency", "hosts", hosts, "measured", len(rtt))
	}

	if clusterSel != "" {
		match, ok := byHost[strings.ToLower(strings.TrimSpace(clusterSel))]
		if !ok {
			return coreapi.ResolvedPlacement{}, fmt.Errorf("repo is not mirrored on %q; available: %s", clusterSel, strings.Join(hosts, ", "))
		}
		return match, nil
	}

	if len(hosts) == 1 {
		return byHost[hosts[0]], nil
	}

	if !interactive.CanPromptInteractively() {
		wanted := strings.TrimSpace(defaultHost)
		// --nearest displaces the primary as the default, and says so. The host
		// is about to be written into .git/config and followed by every later
		// fetch, and swapping the primary for a mirror is exactly the trade a
		// reader should see named: a mirror lags its primary, which matters to
		// a clone that is about to be read back from. The line goes to stderr,
		// clear of anything a caller may be capturing on stdout.
		//
		// nearestHost answers only when the primary was itself measured and
		// beaten, so reaching here means both numbers exist and the winner is
		// not the primary — the message can state the trade unconditionally.
		if nearest, ok := nearestHost(hosts, wanted, rtt); ok {
			fmt.Fprintf(cmd.ErrOrStderr(), "Nearest placement: %s [%s], not the primary %s [%s] — pass %s to choose another\n",
				nearest, formatProbedRTT(rtt[nearest], true),
				wanted, formatProbedRTT(rtt[strings.ToLower(wanted)], true), p.selector)
			return byHost[nearest], nil
		}
		// An unmeasurable network — or an unmeasured primary, or a primary that
		// was already the nearest — falls through to the primary, which is a
		// better answer than the error --nearest used to end at and the same
		// answer a caller who never passed the flag would get.
		if match, ok := byHost[strings.ToLower(wanted)]; ok {
			return match, nil
		}
		// No default at all is the caller saying it could not determine a
		// primary — a native repo whose response omitted its cluster, say —
		// which is a different thing from a primary missing from the list, and
		// naming it would print an empty host. Then the selector is all there
		// is to ask for.
		missing := ""
		if wanted != "" {
			missing = " and none of them is " + wanted
		}
		return coreapi.ResolvedPlacement{}, fmt.Errorf("repo is on %d clusters%s; pass %s to choose one of: %s", len(hosts), missing, p.selector, strings.Join(hosts, ", "))
	}

	// hosts is already nearest-first, and huh preselects the first option, so
	// the ordering IS the recommendation — no separate default to keep in sync.
	options := make([]huh.Option[string], len(hosts))
	for i, h := range hosts {
		measured, ok := rtt[h]
		options[i] = huh.NewOption(mirrorCellLabel(byHost[h], formatProbedRTT(measured, ok)), h)
	}

	// The answer is read from the terminal, so the question has to be visible
	// there. runPromptForm owns that routing and hands back the writer it
	// rendered on, which is also where the outcome goes.
	var selected string
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title(p.title).
				Options(options...).
				Value(&selected),
		),
	)
	render, err := runPromptForm(cmd, form)
	if err != nil {
		// handleFormCancellation prints "<action> cancelled." and returns nil for a
		// Ctrl+C / cancelled-context abort. Surface that as a SilentError so the
		// caller stops instead of falling through to act on a zero-value target
		// (the `entire:///gh/...` empty-host bug) without main.go reprinting the
		// message handleFormCancellation already wrote; a real form error propagates.
		if cerr := handleFormCancellation(render, p.action, err); cerr != nil {
			return coreapi.ResolvedPlacement{}, cerr
		}
		return coreapi.ResolvedPlacement{}, NewSilentError(fmt.Errorf("%s cancelled", strings.ToLower(p.action)))
	}
	match, ok := byHost[selected]
	if !ok {
		// The form succeeded but handed back a host that is not on offer. Nothing
		// has been printed here, so this must NOT be a SilentError — main.go
		// suppresses those, and the command would exit non-zero with no message.
		return coreapi.ResolvedPlacement{}, fmt.Errorf("no cluster selected from the %d offered", len(hosts))
	}
	return match, nil
}

// mirrorCellLabel is the human label for a mirror placement in the clone picker:
// the physical cell and jurisdiction when known, always anchored by the cluster
// host that goes into the clone URL — the value the same command takes as
// --cluster, so a reader who cancels the picker knows what to type next.
func mirrorCellLabel(p coreapi.ResolvedPlacement, rtt string) string {
	cell := strings.TrimSpace(p.Cell.Or(""))
	jur := strings.TrimSpace(p.Jurisdiction.Or(""))
	var label string
	switch {
	case cell != "" && jur != "":
		label = fmt.Sprintf("%s (%s) — %s", cell, jur, p.ClusterHost)
	case cell != "":
		label = fmt.Sprintf("%s — %s", cell, p.ClusterHost)
	default:
		label = p.ClusterHost
	}
	// An unmeasured host is labelled like any other. Annotating it as unknown
	// would read as a warning about the placement, when all it records is that
	// one 400ms probe went unanswered.
	if rtt != "" {
		label += " [" + rtt + "]"
	}
	return label
}

// cloneRemoteName is the remote a clone sets up, as `git clone` names it by
// default.
const cloneRemoteName = "origin"

// gitRemoteAddVerb is `git remote add`'s subcommand.
const gitRemoteAddVerb = "add"

// cloneExcludedRefspec keeps the checkpoints branch out of a clone and out of
// every later `git fetch origin`. Entire fetches checkpoint history itself, with
// explicit refspecs that a configured negative refspec does not block, so the
// working clone never needs it. Negative refspecs need git 2.29 or newer, and
// the clone as a whole needs 2.41 (see fetchInto).
const cloneExcludedRefspec = "^refs/heads/" + paths.MetadataBranchName

// runGitClone clones cloneURL into targetDir without the checkpoints branch.
//
// `git clone` cannot do this: it ignores negative refspecs during its initial
// fetch, so the branch and its objects would be downloaded anyway. Instead it
// initialises the repository, configures the remote with the exclusion, fetches
// once and checks out the remote's default branch.
//
// The children's stdio is wired through so git-remote-entire's auth prompts and
// fetch progress reach the user. Failures of git itself are wrapped as a
// SilentError: git already printed its own diagnostics.
func runGitClone(ctx context.Context, cmd *cobra.Command, cloneURL, targetDir string) error {
	if targetDir == "" {
		dir, err := cloneTargetDir(cloneURL)
		if err != nil {
			return err
		}
		targetDir = dir
	}
	created, err := checkCloneTarget(targetDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Cloning %s into %s\n", cloneURL, targetDir)

	g := cloneGit{ctx: ctx, cmd: cmd, dir: targetDir}
	if err := g.fetchInto(cloneURL); err != nil {
		discardFailedClone(cmd, targetDir, created)
		return NewSilentError(fmt.Errorf("git clone failed: %w", err))
	}
	return g.checkoutDefaultBranch()
}

// cloneTargetDir names the directory a clone lands in when none is given: the
// last path segment of the URL without a ".git" suffix, as `git clone` picks it.
func cloneTargetDir(cloneURL string) (string, error) {
	u, err := url.Parse(cloneURL)
	if err != nil {
		return "", fmt.Errorf("cannot derive a directory name from %q: %w", cloneURL, err)
	}
	p := strings.TrimRight(u.Path, "/")
	p = strings.TrimSuffix(p, "/.git")
	p = strings.TrimSuffix(p, gitDirSuffix)
	name := path.Base(p)
	if p == "" || name == "." || name == ".." || name == "/" || filepath.Base(name) != name {
		return "", fmt.Errorf("cannot derive a directory name from %q; pass [target-dir]", cloneURL)
	}
	return name, nil
}

// checkCloneTarget refuses a target that exists and is not an empty directory,
// as `git clone` does. It reports whether the directory still has to be
// created, which decides how much a failed clone removes.
func checkCloneTarget(dir string) (bool, error) {
	f, err := os.Open(dir) //nolint:gosec // G304: the clone target the user named, which git clone would also take
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot use %s as the clone target: %w", dir, err)
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("destination path %q already exists and is not an empty directory", dir)
	}
	return false, nil
}

// discardFailedClone removes what a failed clone left behind: the whole
// directory when the clone created it, only its .git when the user supplied
// an empty directory.
func discardFailedClone(cmd *cobra.Command, dir string, created bool) {
	target := dir
	if !created {
		target = filepath.Join(dir, ".git")
	}
	if err := os.RemoveAll(target); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not remove %s: %v\n", target, err)
	}
}

// cloneGit runs git for one clone. Every command targets the new repository
// explicitly, so inherited repository selectors such as GIT_DIR are stripped:
// left in place they would point `git init` and the rest at another repository.
type cloneGit struct {
	ctx context.Context
	cmd *cobra.Command
	dir string
}

// run executes a git command whose output belongs to the user.
func (g cloneGit) run(args ...string) error {
	return g.runTo(g.cmd.OutOrStdout(), args...)
}

// runTo executes a git command with its stdout sent to stdout. Stdin and stderr
// stay the user's: git-remote-entire prompts there, and git draws progress on
// stderr when it is a terminal.
func (g cloneGit) runTo(stdout io.Writer, args ...string) error {
	c := exec.CommandContext(g.ctx, "git", args...)
	c.Env = gitrepo.EnvWithoutRepoOverrides()
	c.Stdin = g.cmd.InOrStdin()
	c.Stdout = stdout
	c.Stderr = g.cmd.ErrOrStderr()
	if err := c.Run(); err != nil {
		return fmt.Errorf("git: %w", err)
	}
	return nil
}

// query executes a read-only git command inside the new repository and returns
// its trimmed stdout.
func (g cloneGit) query(args ...string) (string, error) {
	c := exec.CommandContext(g.ctx, "git", append([]string{"-C", g.dir}, args...)...)
	c.Env = gitrepo.EnvWithoutRepoOverrides()
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

// fetchInto creates the repository, configures its remote with the checkpoints
// exclusion and fetches it. --tags matches `git clone`, which fetches every tag.
//
// The fetch's output is shaped like a clone's. A plain fetch lists every new
// branch and tag on stderr, which a clone never does. --porcelain moves that
// list to stdout, where it is discarded, and leaves the transfer progress on
// stderr. -q would drop the list too, but it also turns the local progress
// meter off, even with --progress. --porcelain needs git 2.41 or newer.
func (g cloneGit) fetchInto(cloneURL string) error {
	setup := [][]string{
		{"init", "-q", "--", g.dir},
		{"-C", g.dir, "remote", gitRemoteAddVerb, cloneRemoteName, cloneURL},
		{"-C", g.dir, "config", "--add", "remote." + cloneRemoteName + ".fetch", cloneExcludedRefspec},
	}
	for _, args := range setup {
		if err := g.run(args...); err != nil {
			return err
		}
	}
	return g.runTo(io.Discard, "-C", g.dir, "fetch", "--porcelain", "--tags", "--no-write-fetch-head", cloneRemoteName)
}

// checkoutDefaultBranch checks out a local branch tracking the remote's default
// branch. Git 2.48 and newer record that branch as origin/HEAD during the fetch.
// Older git does not, so only then is it asked for, at the cost of one more
// round trip. A remote with no branches at all is an empty repository, which
// `git clone` reports with a warning rather than an error.
func (g cloneGit) checkoutDefaultBranch() error {
	head, err := g.remoteHead()
	if err != nil {
		if refs, qerr := g.query("for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/"+cloneRemoteName+"/"); qerr == nil && refs == "" {
			fmt.Fprintln(g.cmd.ErrOrStderr(), "warning: You appear to have cloned an empty repository.")
			return nil
		}
		if err := g.run("-C", g.dir, "remote", "set-head", cloneRemoteName, "--auto"); err != nil {
			return NewSilentError(fmt.Errorf("cloned into %s, but could not determine the remote's default branch: %w", g.dir, err))
		}
		if head, err = g.remoteHead(); err != nil {
			return fmt.Errorf("cloned into %s, but could not determine the remote's default branch: %w", g.dir, err)
		}
	}
	if err := g.run("-C", g.dir, "switch", "-q", "--track", head); err != nil {
		return NewSilentError(fmt.Errorf("cloned into %s, but checking out %s failed: %w", g.dir, head, err))
	}
	return nil
}

func (g cloneGit) remoteHead() (string, error) {
	head, err := g.query("symbolic-ref", "--quiet", "--short", "refs/remotes/"+cloneRemoteName+"/HEAD")
	if err == nil && head == "" {
		err = errors.New("refs/remotes/" + cloneRemoteName + "/HEAD is empty")
	}
	return head, err
}
