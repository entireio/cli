package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/palette"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/spf13/cobra"
)

type expertsAPIClient interface {
	Post(ctx context.Context, path string, body any) (*http.Response, error)
}

// newExpertsAPIClient builds the entire-api cell client for target, the cell
// hosting the repo's processing placement (resolved by the caller via
// resolveRepoCellPlacement for owner/repo, or resolveRepoCellTarget for a
// ULID). A seam so tests can substitute a stub without a live cell.
var newExpertsAPIClient = func(ctx context.Context, insecureHTTP bool, target *auth.CellTarget) (expertsAPIClient, error) {
	return auth.NewEntireAPICellClient(ctx, insecureHTTP, target)
}

type expertsFlags struct {
	repo         string
	branch       string
	limit        int
	json         bool
	staged       bool
	tui          bool
	insecureHTTP bool
}

const (
	expertsDefaultLimit = 8
	expertsMaxLimit     = 20
	// expertsAPIReposPath is the entire-api route prefix for the repo-scoped
	// experts POST route (see expertsAPIPath).
	expertsAPIReposPath = "/api/v1/repos"
)

// expertLocalScopeResult is the outcome of interpreting a scope argument as a
// local filesystem path (vs a natural-language query).
type expertLocalScopeResult struct {
	scope        string
	isLocal      bool
	validateRepo bool // when true, cross-check git origin against --repo
}

type expertsRequest struct {
	Scopes        []string `json:"scopes,omitempty"`
	Query         *string  `json:"query,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	EvidenceLimit int      `json:"evidence_limit,omitempty"`
}

type expertsResponse struct {
	RepoFullName string           `json:"repo_full_name"`
	Scopes       []string         `json:"scopes"`
	Query        *string          `json:"query"`
	Branch       string           `json:"branch"`
	Source       string           `json:"source"`
	Profiles     []expertsProfile `json:"profiles"`
}

type expertsFacetCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type expertsProfile struct {
	AgentID                   string                `json:"agent_id"`
	AgentLabel                string                `json:"agent_label"`
	RawAgents                 []string              `json:"raw_agents"`
	Models                    []string              `json:"models"`
	Labels                    []expertsFacetCount   `json:"labels"`
	Skills                    []expertsFacetCount   `json:"skills"`
	ToolMix                   []expertsFacetCount   `json:"tool_mix"`
	MCPServers                []expertsFacetCount   `json:"mcp_servers"`
	TranscriptTokens          int                   `json:"transcript_tokens"`
	FilesChanged              int                   `json:"files_changed"`
	LastActivityAt            string                `json:"last_activity_at"`
	SessionCount              int                   `json:"session_count"`
	CheckpointCount           int                   `json:"checkpoint_count"`
	StepCount                 int                   `json:"step_count"`
	AttributionAgentLines     *int                  `json:"attribution_agent_lines"`
	AttributionTotalCommitted *int                  `json:"attribution_total_committed"`
	MatchedFiles              []string              `json:"matched_files"`
	ExactFileMatches          int                   `json:"exact_file_matches"`
	PrefixFileMatches         int                   `json:"prefix_file_matches"`
	Sessions                  []expertsEvidenceItem `json:"sessions"`
}

type expertsEvidenceItem struct {
	SessionID                 string   `json:"session_id"`
	DisplayName               string   `json:"display_name"`
	Agent                     *string  `json:"agent"`
	Model                     *string  `json:"model"`
	LastActivityAt            string   `json:"last_activity_at"`
	CheckpointCount           int      `json:"checkpoint_count"`
	StepCount                 int      `json:"step_count"`
	AttributionAgentLines     *int     `json:"attribution_agent_lines,omitempty"`
	AttributionTotalCommitted *int     `json:"attribution_total_committed,omitempty"`
	MatchedFiles              []string `json:"matched_files"`
	ExactFileMatches          int      `json:"exact_file_matches"`
	PrefixFileMatches         int      `json:"prefix_file_matches"`
	CheckpointIDs             []string `json:"checkpoint_ids"`
}

type expertsStyles struct {
	colorEnabled bool

	title  lipgloss.Style
	agent  lipgloss.Style
	label  lipgloss.Style
	facet  lipgloss.Style
	muted  lipgloss.Style
	file   lipgloss.Style
	bullet lipgloss.Style
}

func newExpertsStyles(w io.Writer) expertsStyles {
	return expertsStylesForColor(shouldUseColor(w))
}

func expertsStylesForColor(useColor bool) expertsStyles {
	styles := expertsStyles{colorEnabled: useColor}
	if !useColor {
		return styles
	}

	styles.title = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Accent)).Bold(true)
	styles.agent = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Accent)).Bold(true)
	styles.label = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Info))
	styles.facet = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Blue))
	styles.muted = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted))
	styles.file = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Info))
	styles.bullet = lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Accent))
	return styles
}

func (s expertsStyles) render(style lipgloss.Style, text string) string {
	if !s.colorEnabled {
		return text
	}
	return style.Render(text)
}

// link renders text in the given style with an OSC 8 terminal hyperlink to url
// attached. Links are only emitted when styling is enabled (a capable, non-piped
// terminal); otherwise it falls back to plain styled text so scripts and dumb
// terminals are unaffected.
func (s expertsStyles) link(style lipgloss.Style, url, text string) string {
	if !s.colorEnabled || strings.TrimSpace(url) == "" {
		return s.render(style, text)
	}
	return style.Hyperlink(url).Render(text)
}

func newExpertsCmd() *cobra.Command {
	f := &expertsFlags{limit: 8}
	cmd := &cobra.Command{
		Use:   "experts [scope-or-query]",
		Short: "Rank agent provenance for code scopes",
		Long: `Rank which agents, skills, and tools have provenance over a code scope — who
and what has touched the given code.

The argument is either a single scope (a file or directory path) or a
natural-language query. A scope or query is required unless --staged is set,
which uses the staged file paths as scopes instead. Results come from the
entire-api cell keyed on the repo, so the repo must be mirrored.`,
		Example: "  entire experts src/payments --json\n  entire experts \"who owns token refresh\" --json\n  entire experts --staged",
		Hidden:  true,
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runExperts(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args, f)
		},
	}
	cmd.Flags().StringVar(&f.repo, "repo", "", "Repository as owner/repo")
	cmd.Flags().StringVar(&f.branch, "branch", "", "Branch to inspect")
	cmd.Flags().IntVar(&f.limit, "limit", expertsDefaultLimit, "Maximum profiles to return (1–20; values above 20 are clamped)")
	cmd.Flags().BoolVar(&f.json, "json", false, "Print JSON")
	cmd.Flags().BoolVar(&f.staged, "staged", false, "Use staged file paths as scopes")
	cmd.Flags().BoolVar(&f.tui, "tui", false, "Browse provenance in an interactive viewer (TTY only)")
	cmd.Flags().BoolVar(&f.insecureHTTP, "insecure-http-auth", false, "Allow plain-HTTP auth (local dev only)")
	if err := cmd.Flags().MarkHidden("insecure-http-auth"); err != nil {
		panic(fmt.Sprintf("hide experts insecure auth flag: %v", err))
	}
	return cmd
}

func runExperts(ctx context.Context, out, errOut io.Writer, args []string, f *expertsFlags) error {
	if f.staged && strings.TrimSpace(f.repo) != "" {
		return errors.New("--staged cannot be used with --repo")
	}
	if f.limit <= 0 {
		f.limit = expertsDefaultLimit
	}
	if f.limit > expertsMaxLimit {
		f.limit = expertsMaxLimit
	}

	// The data API (entire-api) is repo-ULID keyed. --repo may be a ULID (used
	// directly) or an owner/repo, which the control plane resolves to its
	// processing placement id below, before the cell client is built. With no
	// --repo we derive owner/repo from the git origin.
	repoOverride := strings.TrimSpace(f.repo)
	repoIsULID := looksLikeULID(repoOverride)
	if repoIsULID {
		repoOverride = strings.ToUpper(repoOverride) // canonicalize casing before it becomes a path segment
	}
	var repoFullName string
	if !repoIsULID {
		var err error
		repoFullName, err = resolveExpertsRepo(ctx, f.repo)
		if err != nil {
			return err
		}
	}

	req := expertsRequest{Limit: f.limit, EvidenceLimit: 3}
	if strings.TrimSpace(f.branch) != "" {
		req.Branch = strings.TrimSpace(f.branch)
	}

	if f.staged {
		scopes, err := stagedExpertScopes(ctx)
		if err != nil {
			return err
		}
		if len(scopes) == 0 {
			fmt.Fprintln(errOut, "No staged files found.")
			return NewSilentError(errors.New("no staged files"))
		}
		req.Scopes = scopes
	} else {
		input := strings.TrimSpace(strings.Join(args, " "))
		if input == "" {
			return errors.New("scope or query required unless --staged is set")
		}
		if strings.TrimSpace(f.repo) != "" && looksLikeExpertPath(input) {
			req.Scopes = []string{normalizeExpertScope(input)}
		} else {
			local, err := localExpertScope(ctx, input)
			if err != nil {
				return err
			}
			if local.isLocal {
				if !repoIsULID && repoOverride != "" && local.validateRepo {
					currentRepo, err := resolveExpertsRepo(ctx, "")
					if err == nil && !strings.EqualFold(currentRepo, repoFullName) {
						return fmt.Errorf("local path belongs to %s, not --repo %s", currentRepo, repoFullName)
					}
				}
				req.Scopes = []string{local.scope}
			} else {
				query := input
				req.Query = &query
			}
		}
	}

	// Resolve the repo id and its cell together, from one placement: entire-api
	// is keyed on the processing placement's id, which is only resolvable by
	// the cell hosting that placement, so the id and the cell must come from
	// the same lookup (see resolveRepoCellPlacement's doc comment).
	var repoID string
	var target *auth.CellTarget
	if repoIsULID {
		repoID = repoOverride
		var err error
		target, err = resolveRepoCellTarget(ctx, "", repoOverride)
		if err != nil {
			// renderRepoNotOnboarded falls back to naming no repo when the
			// ULID form has no owner/repo to show.
			if rendered := renderRepoNotOnboarded(errOut, "", err); rendered != nil {
				return rendered
			}
			return fmt.Errorf("resolve experts cell: %w", err)
		}
	} else {
		// resolveExpertsRepo already validated repoFullName as "owner/repo".
		owner, repo, _ := strings.Cut(repoFullName, "/")
		placement, err := resolveRepoCellPlacement(ctx, owner, repo)
		if err != nil {
			// Not-onboarded is the most common way cell resolution fails, and
			// its raw chain is internal resolution steps; render it like the
			// trail commands do instead of burying it under another wrap.
			if rendered := renderRepoNotOnboarded(errOut, repoFullName, err); rendered != nil {
				return rendered
			}
			return fmt.Errorf("resolve experts cell: %w", err)
		}
		repoID = placement.RepoID
		target = placement.Target
	}

	client, err := newExpertsAPIClient(ctx, f.insecureHTTP, target)
	if err != nil {
		return fmt.Errorf("create experts API client: %w", err)
	}

	resp, err := client.Post(ctx, expertsAPIPath(repoID), req)
	if err != nil {
		return fmt.Errorf("post experts request: %w", err)
	}
	defer resp.Body.Close()

	if err := api.CheckResponse(resp); err != nil {
		var httpErr *api.HTTPError
		if errors.As(err, &httpErr) {
			// A natural-language query needs code search on the cell. When it
			// isn't available the cell returns 503 — sometimes with only a bare
			// "Service Unavailable" body — so treat any 503 on a query as the
			// code-search-unavailable case. Path scopes don't need code search
			// and fall through to the generic error below.
			if httpErr.StatusCode == http.StatusServiceUnavailable && req.Query != nil {
				fmt.Fprintln(errOut, "Code search is not available for natural-language experts queries on this backend.")
				return NewSilentError(err)
			}
			// entire-api returns 404 "repo not in this region" when the repo is
			// homed in a different cell than the one reached. Surface that as an
			// actionable region hint instead of the raw service-to-service text.
			if httpErr.StatusCode == http.StatusNotFound &&
				strings.Contains(strings.ToLower(httpErr.Message), "region") {
				fmt.Fprintln(errOut, "This repo appears to be homed in a different Entire region than the cell this command reached; cross-region experts routing may be incomplete.")
				return NewSilentError(err)
			}
		}
		return fmt.Errorf("fetch experts: %w", err)
	}

	var decoded expertsResponse
	if err := api.DecodeJSON(resp, &decoded); err != nil {
		return fmt.Errorf("decode experts response: %w", err)
	}

	if f.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(decoded); err != nil {
			return fmt.Errorf("write experts JSON: %w", err)
		}
		return nil
	}

	// The interactive viewer is opt-in and only runs on a real terminal with
	// results to show. Piped/accessible output and empty results always fall
	// through to the deterministic plain renderer so agents and scripts get
	// stable output.
	if f.tui && len(decoded.Profiles) > 0 && interactive.IsTerminalWriter(out) && !IsAccessibleMode() {
		return runExpertsTUI(decoded, shouldUseColor(out))
	}

	// Text output renders stored provenance fields; renderExperts sanitizes
	// its own input, so every caller is covered. --json above keeps raw
	// values by contract (the encoder escapes controls itself).
	renderExperts(out, decoded)
	return nil
}

func resolveExpertsRepo(ctx context.Context, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return parseExpertsRepo(override)
	}
	_, owner, repo, err := gitremote.ResolveRemoteRepo(ctx, "origin")
	if err != nil {
		return "", fmt.Errorf("resolve repo from origin: %w", err)
	}
	if owner == "" || repo == "" {
		return "", errors.New("could not resolve owner/repo from origin")
	}
	return owner + "/" + repo, nil
}

// parseExpertsRepo normalizes --repo into the owner/repo pair the placement
// lookup takes, from either spelling the flag accepts: the bare pair, or a
// gh/<owner>/<repo> triple.
//
// A trailing `.git` is dropped from either spelling (see gitDirSuffix): the
// suffix is never part of a repo name, so dropping it here is what makes
// `--repo` agree with the pair resolveExpertsRepo derives from origin, which
// gitremote has already trimmed.
func parseExpertsRepo(value string) (string, error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(value), "/"), "/")
	if len(parts) == 3 && parts[0] == gitremote.ForgeGitHub {
		parts = parts[1:]
	}
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid --repo %q (use owner/repo)", value)
	}
	// Trimmed before the checks below, so a name the trim empties (".git") or
	// turns dot-only ("..git" → ".") is refused here rather than forwarded to
	// placement resolution. See dotOnlyRe.
	owner := parts[0]
	repo, _ := gitremote.CutGitDirSuffix(parts[1])
	if owner == "" || repo == "" || dotOnlyRe.MatchString(owner) || dotOnlyRe.MatchString(repo) {
		return "", fmt.Errorf("invalid --repo %q (use owner/repo)", value)
	}
	return owner + "/" + repo, nil
}

func expertsAPIPath(repoID string) string {
	return expertsAPIReposPath + "/" + url.PathEscape(repoID) + "/experts"
}

// expertsWebBaseURL is the origin used to build user-facing session links.
//
// Session links must point at the real Entire web app, not at whatever data API
// the CLI happens to be talking to. So:
//   - ENTIRE_WEB_BASE_URL wins when set (e.g. http://localhost:5173 for a local
//     frontend during dev).
//   - otherwise, if the data API is an Entire site (prod/staging), use that
//     site's web origin.
//   - otherwise (local dev API like 127.0.0.1) fall back to the canonical
//     https://entire.com so links still resolve to the proper site.
func expertsWebBaseURL() string {
	if raw, ok := api.WebBaseURLOverride(); ok {
		return raw
	}
	if base, err := auth.DataBaseURL(); err == nil {
		if web := auth.WebOrigin(base); web != "" {
			return web
		}
	}
	return api.DefaultWebBaseURL
}

// expertsSessionURL builds the Entire web URL for a session, matching the
// frontend route /gh/:org/:repo/session/:sessionId. Returns "" when the inputs
// can't form a valid link.
func expertsSessionURL(repoFullName, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	owner, repo, ok := strings.Cut(repoFullName, "/")
	if !ok || owner == "" || repo == "" || sessionID == "" {
		return ""
	}
	return fmt.Sprintf("%s/gh/%s/%s/session/%s",
		expertsWebBaseURL(), url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sessionID))
}

func localExpertScope(ctx context.Context, input string) (expertLocalScopeResult, error) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		if looksLikeExpertPath(input) {
			return expertLocalScopeResult{
				scope: normalizeExpertScope(input), isLocal: true,
			}, nil
		}
		return expertLocalScopeResult{}, nil
	}

	candidates := make([]string, 0, 2)
	if filepath.IsAbs(input) {
		candidates = append(candidates, input)
	} else {
		cwdAbs, err := filepath.Abs(input)
		if err != nil {
			return expertLocalScopeResult{}, fmt.Errorf("resolve cwd-relative path: %w", err)
		}
		candidates = append(candidates, cwdAbs, filepath.Join(root, input))
	}
	candidates = uniqueStrings(candidates)

	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return expertLocalScopeResult{}, fmt.Errorf("stat local scope: %w", err)
		}
		scope, err := localPathScope(root, candidate, input)
		if err != nil {
			return expertLocalScopeResult{}, err
		}
		if info.IsDir() && !strings.HasSuffix(scope, "/") {
			scope += "/"
		}
		return expertLocalScopeResult{scope: scope, isLocal: true, validateRepo: true}, nil
	}

	if looksLikeExpertPath(input) {
		missingCandidates := make([]string, 0, 3)
		if filepath.IsAbs(input) {
			missingCandidates = append(missingCandidates, input)
		} else {
			cwdAbs, err := filepath.Abs(input)
			if err != nil {
				return expertLocalScopeResult{}, fmt.Errorf("resolve cwd-relative path: %w", err)
			}
			missingCandidates = append(missingCandidates, cwdAbs, filepath.Join(root, input))
		}
		for _, candidate := range uniqueStrings(missingCandidates) {
			scope, err := localPathScope(root, candidate, input)
			if err != nil {
				continue
			}
			return expertLocalScopeResult{scope: scope, isLocal: true}, nil
		}
		return expertLocalScopeResult{
			scope: normalizeExpertScope(input), isLocal: true,
		}, nil
	}
	return expertLocalScopeResult{}, nil
}

func localPathScope(root, candidate, original string) (string, error) {
	rel, err := filepath.Rel(canonicalPathForRel(root), canonicalPathForRel(candidate))
	if err != nil {
		return "", fmt.Errorf("relativize local scope: %w", err)
	}
	if rel == "." {
		return "./", nil
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", fmt.Errorf("path %q is outside the git worktree", original)
	}
	return filepath.ToSlash(rel), nil
}

func canonicalPathForRel(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}

	var missing []string
	current := path
	for {
		parent := filepath.Dir(current)
		base := filepath.Base(current)
		if parent == current {
			return path
		}
		missing = append([]string{base}, missing...)
		resolvedParent, err := filepath.EvalSymlinks(parent)
		if err == nil {
			return filepath.Join(append([]string{resolvedParent}, missing...)...)
		}
		current = parent
	}
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func looksLikeExpertPath(input string) bool {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\n\r") {
		return false
	}
	return strings.ContainsAny(trimmed, `/\`) ||
		strings.HasPrefix(trimmed, ".") ||
		strings.HasSuffix(trimmed, "/") ||
		filepath.Ext(trimmed) != ""
}

func normalizeExpertScope(input string) string {
	scope := strings.TrimSpace(filepath.ToSlash(input))
	scope = strings.TrimPrefix(scope, "./")
	scope = strings.TrimLeft(scope, "/")
	return scope
}

func stagedExpertScopes(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "--cached", "--name-only", "--diff-filter=ACMRD")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read staged files: %w", err)
	}
	return parseGitStagedScopeLines(string(output)), nil
}

// parseGitStagedScopeLines normalizes git name-only output into repo-relative
// path scopes. Windows git may emit CRLF line endings; strip them before split.
func parseGitStagedScopeLines(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.ReplaceAll(trimmed, "\r\n", "\n")
	lines := strings.Split(trimmed, "\n")
	scopes := make([]string, 0, len(lines))
	seen := make(map[string]bool, len(lines))
	for _, line := range lines {
		scope := strings.TrimSpace(filepath.ToSlash(line))
		if scope == "" || seen[scope] {
			continue
		}
		seen[scope] = true
		scopes = append(scopes, scope)
	}
	return scopes
}

func renderExperts(w io.Writer, resp expertsResponse) {
	// Stored provenance fields are attacker-craftable via the checkpoints ref
	// (GHSA-ccf9-h2wr-2rj3 threat model): sanitize at the render boundary so a
	// renderer called directly with stored metadata cannot print escape
	// sequences either.
	renderExpertsWithStyles(w, sanitizeExpertsForTerminal(resp), newExpertsStyles(w))
}

// sanitizeExpertsForTerminal returns a copy of resp with terminal control
// sequences and bidi controls stripped from every field rendered to the
// terminal. The fields aggregate agent-provenance data derived from
// checkpoint metadata and session state, which the Entire security advisory
// GHSA-ccf9-h2wr-2rj3 establishes as attacker-craftable via push access to
// the checkpoints ref (same threat model as the tokens renderers).
func sanitizeExpertsForTerminal(resp expertsResponse) expertsResponse {
	clean := tuiutil.SanitizeDisplayLine
	resp.RepoFullName = clean(resp.RepoFullName)
	resp.Branch = clean(resp.Branch)
	for i := range resp.Scopes {
		resp.Scopes[i] = clean(resp.Scopes[i])
	}
	if resp.Query != nil {
		q := clean(*resp.Query)
		resp.Query = &q
	}
	for i := range resp.Profiles {
		p := &resp.Profiles[i]
		p.AgentID = clean(p.AgentID)
		p.AgentLabel = clean(p.AgentLabel)
		for j := range p.RawAgents {
			p.RawAgents[j] = clean(p.RawAgents[j])
		}
		for j := range p.Models {
			p.Models[j] = clean(p.Models[j])
		}
		for _, facets := range []*[]expertsFacetCount{&p.Labels, &p.Skills, &p.ToolMix, &p.MCPServers} {
			for j := range *facets {
				(*facets)[j].Name = clean((*facets)[j].Name)
			}
		}
		for j := range p.MatchedFiles {
			p.MatchedFiles[j] = clean(p.MatchedFiles[j])
		}
		for j := range p.Sessions {
			p.Sessions[j].SessionID = clean(p.Sessions[j].SessionID)
			p.Sessions[j].DisplayName = clean(p.Sessions[j].DisplayName)
			if p.Sessions[j].Agent != nil {
				a := clean(*p.Sessions[j].Agent)
				p.Sessions[j].Agent = &a
			}
			if p.Sessions[j].Model != nil {
				m := clean(*p.Sessions[j].Model)
				p.Sessions[j].Model = &m
			}
			for k := range p.Sessions[j].MatchedFiles {
				p.Sessions[j].MatchedFiles[k] = clean(p.Sessions[j].MatchedFiles[k])
			}
		}
	}
	return resp
}

func renderExpertsWithStyles(w io.Writer, resp expertsResponse, styles expertsStyles) {
	scopeLabel := strings.Join(resp.Scopes, ", ")
	if resp.Query != nil && strings.TrimSpace(*resp.Query) != "" {
		scopeLabel = *resp.Query
	}
	if scopeLabel == "" {
		scopeLabel = resp.RepoFullName
	}
	if len(resp.Profiles) == 0 {
		fmt.Fprintf(w, "No agent provenance found for %s.\n", styles.render(styles.file, scopeLabel))
		return
	}

	fmt.Fprintf(w, "%s for %s", styles.render(styles.title, "Agent provenance"), styles.render(styles.file, resp.RepoFullName))
	if resp.Branch != "" {
		fmt.Fprintf(w, " %s", styles.render(styles.muted, "("+resp.Branch+")"))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w)

	for i, profile := range resp.Profiles {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%s\n", styles.render(styles.agent, profile.AgentLabel))
		fmt.Fprintf(w, "  %s: %d sessions, %d matching checkpoints, %d steps", styles.render(styles.label, "evidence"), profile.SessionCount, profile.CheckpointCount, profile.StepCount)
		if profile.AttributionAgentLines != nil {
			fmt.Fprintf(w, ", %d agent-attributed lines", *profile.AttributionAgentLines)
		}
		fmt.Fprintln(w)
		writeFacetLineWithStyles(w, "skills", profile.Skills, styles)
		writeFacetLineWithStyles(w, "tools", profile.ToolMix, styles)
		writeFacetLineWithStyles(w, "mcp", profile.MCPServers, styles)
		if len(profile.MatchedFiles) > 0 {
			fmt.Fprintf(w, "  %s: %s\n", styles.render(styles.label, "files"), strings.Join(renderExpertFiles(profile.MatchedFiles, styles), ", "))
		}
		for _, session := range profile.Sessions {
			sessionURL := expertsSessionURL(resp.RepoFullName, session.SessionID)
			fmt.Fprintf(w, "  %s %s", styles.render(styles.bullet, "-"), styles.link(styles.facet, sessionURL, session.DisplayName))
			if session.CheckpointCount > 0 || session.StepCount > 0 {
				fmt.Fprintf(w, " %s %s", styles.render(styles.muted, "-"), styles.render(styles.muted, fmt.Sprintf("%d checkpoints, %d steps", session.CheckpointCount, session.StepCount)))
			}
			fmt.Fprintln(w)
		}
	}
}

func writeFacetLineWithStyles(w io.Writer, label string, facets []expertsFacetCount, styles expertsStyles) {
	if len(facets) == 0 {
		return
	}
	trimmedLabel := strings.TrimSpace(label)
	indent := label[:len(label)-len(strings.TrimLeft(label, " \t"))]
	if indent == "" {
		indent = "  "
	}
	parts := make([]string, 0, len(facets))
	for _, facet := range facets {
		if styles.colorEnabled {
			parts = append(parts, styles.render(styles.facet, facet.Name)+styles.render(styles.muted, fmt.Sprintf(" (%d)", facet.Count)))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%d)", facet.Name, facet.Count))
	}
	fmt.Fprintf(w, "%s%s: %s\n", indent, styles.render(styles.label, trimmedLabel), strings.Join(parts, ", "))
}

func renderExpertFiles(files []string, styles expertsStyles) []string {
	if !styles.colorEnabled {
		return files
	}
	rendered := make([]string, 0, len(files))
	for _, file := range files {
		rendered = append(rendered, styles.render(styles.file, file))
	}
	return rendered
}
