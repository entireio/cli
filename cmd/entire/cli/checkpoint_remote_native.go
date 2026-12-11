package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/internal/coreapi"
)

// Preflight for an Entire-native checkpoint_remote (entire:<project>/<repo>).
//
// entire-api links a code repository to its checkpoint repository only when
// the checkpoint repository is hosted in the same cell as the place the code
// repository is processed; otherwise checkpoints are stored but never shown on
// entire.io for the code. Users do not know about cells or placements, so this
// check runs once, when the destination is configured, and explains a problem
// in terms of where each repository is hosted. It never runs on the hook path.

// nativeStoreCheckTimeout bounds the control-plane lookups. The check is
// advisory except for a store that does not exist, so a slow core degrades to
// "skipped" rather than holding the command.
const nativeStoreCheckTimeout = 15 * time.Second

// nativeStoreDryRunTimeout bounds the write-access probe.
const nativeStoreDryRunTimeout = 30 * time.Second

// nativeCheckpointRemoteName is the git remote configure adds so the hook can
// derive the store's URL without calling the API.
const nativeCheckpointRemoteName = "entire-checkpoints"

// nativeStoreClient is the control-plane surface the preflight needs;
// *coreapi.Client satisfies it.
type nativeStoreClient interface {
	ResolveRepos(ctx context.Context, request *coreapi.ResolveReposInputBody) (*coreapi.ResolveReposResponse, error)
	ListClusters(ctx context.Context) (*coreapi.ListClustersOutputBody, error)
}

// newNativeStoreClient builds the control-plane client. Swapped in tests.
var newNativeStoreClient = func() (nativeStoreClient, error) { return coreapi.New() }

// nativeStoreDryRunPush probes write access to the store. Swapped in tests.
var nativeStoreDryRunPush = dryRunPushToStore

type nativeStoreSeverity int

const (
	nativeStoreNote nativeStoreSeverity = iota
	nativeStoreWarn
	nativeStoreBlock
)

type nativeStoreFinding struct {
	severity nativeStoreSeverity
	message  string
}

// nativeStoreReport is the outcome of the hosting check.
type nativeStoreReport struct {
	findings []nativeStoreFinding
	// canonicalRepo is the store's project/repo as the server spells it, so the
	// committed setting matches what entire-api looks up. Empty when unknown.
	canonicalRepo string
	// pushURL is the entire:// URL on the cluster checkpoints should be pushed
	// to. Empty when no placement's cluster could be resolved.
	pushURL string
	// ownerMismatch: the store's project differs from origin's owner, so the
	// ownership vote refuses a committed store and checkpoints go to origin.
	ownerMismatch bool
}

func (r *nativeStoreReport) add(sev nativeStoreSeverity, format string, args ...any) {
	// Messages quote server-supplied names (cells, jurisdictions, repo names):
	// strip anything that could drive the terminal.
	r.findings = append(r.findings, nativeStoreFinding{severity: sev, message: tuiutil.SanitizeDisplayText(fmt.Sprintf(format, args...))})
}

func (r *nativeStoreReport) blocked() (string, bool) {
	for _, f := range r.findings {
		if f.severity == nativeStoreBlock {
			return f.message, true
		}
	}
	return "", false
}

// nativeCodeRef names the code repository for the hosting check, derived from
// origin. ref is nil when origin is not a repository Entire can know about.
type nativeCodeRef struct {
	ref     *coreapi.RepoReference
	display string
}

// codeRepoReference maps origin to the repository reference Core resolves: a
// GitHub repository (direct or through an Entire mirror) or an Entire-native
// one. Anything else (self-hosted git, GitLab, a path) yields no reference.
func codeRepoReference(originURL string) nativeCodeRef {
	info, err := gitremote.ParseURL(originURL)
	if err != nil || info.Owner == "" || info.Repo == "" {
		return nativeCodeRef{}
	}
	fullName := info.Owner + "/" + info.Repo
	if info.Protocol == gitremote.ProtocolEntire && info.Forge == gitremote.ForgeNative {
		return nativeCodeRef{
			ref:     &coreapi.RepoReference{Provider: repoProviderEntire, FullName: fullName},
			display: gitremote.ForgeNative + "/" + fullName,
		}
	}
	if repo, ok := info.Repository(); ok && repo.Forge == gitremote.ForgeGitHub {
		return nativeCodeRef{
			ref:     &coreapi.RepoReference{Provider: repoProviderGitHub, FullName: fullName},
			display: fullName,
		}
	}
	return nativeCodeRef{}
}

// findResolution returns the resolution answering ref, matching the requested
// name case-insensitively as resolveNativeRepoByPath does.
func findResolution(resolutions []coreapi.RepoResolution, ref coreapi.RepoReference) (coreapi.RepoResolution, bool) {
	for _, r := range resolutions {
		if strings.EqualFold(r.Provider, ref.Provider) && strings.EqualFold(r.RequestedFullName, ref.FullName) {
			return r, true
		}
	}
	return coreapi.RepoResolution{}, false
}

// processingPlacement returns the placement named by primaries.processing.
// ok is false when the primary is unknown or not among the placements the
// caller can see (placements is filtered to what the caller can pull).
func processingPlacement(r coreapi.RepoResolution) (coreapi.RepoPlacement, bool) {
	prim, ok := r.Primaries.Get()
	if !ok || strings.TrimSpace(prim.Processing) == "" {
		return coreapi.RepoPlacement{}, false
	}
	for _, p := range r.Placements {
		if p.ID == prim.Processing {
			return p, true
		}
	}
	return coreapi.RepoPlacement{}, false
}

func firstSegment(fullName string) string {
	owner, _, _ := strings.Cut(strings.TrimSpace(fullName), "/")
	return owner
}

// hostedIn renders where a set of placements lives, for messages.
func hostedIn(placements []coreapi.RepoPlacement) string {
	var cells []string
	for _, p := range placements {
		if p.Cell != "" && !slices.Contains(cells, p.Cell) {
			cells = append(cells, p.Cell)
		}
	}
	if len(cells) == 0 {
		return "an unknown location"
	}
	return strings.Join(cells, ", ")
}

func jurisdictionLabel(j string) string {
	if j = strings.TrimSpace(j); j == "" {
		return "another region"
	}
	return "the " + strings.ToUpper(j)
}

// analyzeNativeStore applies the hosting rules to a ResolveRepos answer. It is
// pure so every case is table-testable; hostBySlug maps a placement's cluster
// slug to its git host (nil or missing entries leave pushURL empty).
func analyzeNativeStore(code nativeCodeRef, storeRepo string, resolutions []coreapi.RepoResolution, hostBySlug map[string]string) nativeStoreReport {
	var rep nativeStoreReport
	storeDisplay := gitremote.ForgeNative + "/" + storeRepo
	store, ok := findResolution(resolutions, coreapi.RepoReference{Provider: repoProviderEntire, FullName: storeRepo})
	if !ok || store.Status == coreapi.RepoResolutionStatusUnavailable || store.Status == coreapi.RepoResolutionStatusNoMirror {
		rep.add(nativeStoreBlock, "%s doesn't exist or you don't have access to it. Create it with `entire repo create`, or ask its owner for access", storeDisplay)
		return rep
	}
	if store.Status == coreapi.RepoResolutionStatusMoved {
		if to, ok := store.MovedTo.Get(); ok && to.FullName != "" {
			rep.add(nativeStoreBlock, "%s has moved to %s; use that name instead", storeDisplay, to.FullName)
		} else {
			rep.add(nativeStoreBlock, "%s has moved; use its new name instead", storeDisplay)
		}
		return rep
	}
	// The server's spelling is used only when it names the requested store:
	// it ends up in a git remote URL and the saved setting.
	if name := strings.TrimSpace(store.FullName.Or("")); name != "" && strings.EqualFold(name, storeRepo) && validNativeRepoName(name) {
		rep.canonicalRepo = name
		storeDisplay = gitremote.ForgeNative + "/" + name
	}
	if store.Status == coreapi.RepoResolutionStatusProcessing {
		rep.add(nativeStoreNote, "%s is still being set up; checkpoints pushed before it is ready may fail and are retried on a later push", storeDisplay)
	}

	// The placement to push to: the one next to the code's processing place
	// when there is one, else the store's own processing primary, else the
	// first placement with a known host.
	pushPlacement, havePush := processingPlacement(store)
	if code.ref != nil {
		storeName := rep.canonicalRepo
		if storeName == "" {
			storeName = storeRepo
		}
		if codeOwner, storeProject := firstSegment(code.ref.FullName), firstSegment(storeName); !strings.EqualFold(codeOwner, storeProject) {
			rep.ownerMismatch = true
			rep.add(nativeStoreWarn, "Checkpoints for %s won't appear on entire.io: the checkpoint repository's project (%s) must match %s's owner (%s). Until they match, clones that haven't confirmed %s/%s for themselves (entire configure --local) push checkpoints to %s instead",
				code.display, storeProject, code.display, codeOwner, gitremote.ForgeNative, storeName, code.display)
		}
		analyzeCodeHosting(&rep, code, storeDisplay, store, resolutions, &pushPlacement, &havePush)
	} else {
		rep.add(nativeStoreNote, "origin is not a GitHub or Entire repository, so whether its checkpoints will appear on entire.io was not checked")
	}
	if !havePush || hostBySlug[pushPlacement.ClusterSlug] == "" {
		havePush = false
		for _, p := range store.Placements {
			if hostBySlug[p.ClusterSlug] != "" {
				pushPlacement, havePush = p, true
				break
			}
		}
	}
	if havePush {
		if host := hostBySlug[pushPlacement.ClusterSlug]; host != "" {
			name := rep.canonicalRepo
			if name == "" {
				name = storeRepo
			}
			rep.pushURL = "entire://" + host + "/" + gitremote.ForgeNative + "/" + name
		}
	}
	return rep
}

// analyzeCodeHosting adds the findings that compare where the code repository
// is processed with where the store is hosted, and steers pushPlacement to the
// store placement next to the code when one exists.
func analyzeCodeHosting(rep *nativeStoreReport, code nativeCodeRef, storeDisplay string, store coreapi.RepoResolution, resolutions []coreapi.RepoResolution, pushPlacement *coreapi.RepoPlacement, havePush *bool) {
	codeRes, ok := findResolution(resolutions, *code.ref)
	if !ok || codeRes.Status == coreapi.RepoResolutionStatusNoMirror || codeRes.Status == coreapi.RepoResolutionStatusUnavailable {
		rep.add(nativeStoreWarn, "%s isn't connected to Entire, so its checkpoints won't appear on entire.io. They will still be saved to %s", code.display, storeDisplay)
		return
	}
	primary, ok := processingPlacement(codeRes)
	if !ok {
		rep.add(nativeStoreNote, "Couldn't verify where %s is processed, so whether its checkpoints will appear on entire.io was not checked", code.display)
		return
	}
	for _, p := range store.Placements {
		if strings.EqualFold(p.Cell, primary.Cell) {
			*pushPlacement, *havePush = p, true
			return
		}
	}
	sameJurisdiction := false
	for _, p := range store.Placements {
		if strings.EqualFold(p.Jurisdiction, primary.Jurisdiction) {
			sameJurisdiction = true
			break
		}
	}
	if sameJurisdiction {
		rep.add(nativeStoreWarn, "Checkpoints for %s won't appear on entire.io: %s is hosted in %s, but %s is hosted in %s. Create the checkpoint repository in a project homed in %s",
			code.display, code.display, primary.Cell, storeDisplay, hostedIn(store.Placements), primary.Cell)
	} else {
		storeJ := ""
		if len(store.Placements) > 0 {
			storeJ = store.Placements[0].Jurisdiction
		}
		rep.add(nativeStoreWarn, "Checkpoints for %s won't appear on entire.io: %s's data stays in %s, but %s is in %s. Checkpoints can't cross that data-residency boundary; create the checkpoint repository in a project homed in %s",
			code.display, code.display, jurisdictionLabel(primary.Jurisdiction), storeDisplay, jurisdictionLabel(storeJ), jurisdictionLabel(primary.Jurisdiction))
		// Native repos live in their project's home cell and are never
		// replicated across jurisdictions, so the only fix is a store in a
		// project homed there.
	}
}

// validNativeRepoName reports whether name is a <project>/<repo> the native
// name grammar accepts.
func validNativeRepoName(name string) bool {
	_, _, err := parseNativeCloneRef(gitremote.ForgeNative + "/" + name)
	return err == nil
}

// checkNativeCheckpointStore resolves the store (and the code repository) and
// analyzes the answer. A control-plane failure is reported as a skipped check,
// never as a block.
func checkNativeCheckpointStore(ctx context.Context, c nativeStoreClient, code nativeCodeRef, storeRepo string) nativeStoreReport {
	ctx, cancel := context.WithTimeout(ctx, nativeStoreCheckTimeout)
	defer cancel()
	refs := []coreapi.RepoReference{{Provider: repoProviderEntire, FullName: storeRepo}}
	if code.ref != nil {
		refs = append(refs, *code.ref)
	}
	out, err := c.ResolveRepos(ctx, &coreapi.ResolveReposInputBody{Repositories: refs})
	if err != nil {
		logging.Debug(ctx, "native checkpoint store check: resolve failed", "error", err.Error())
		var rep nativeStoreReport
		rep.add(nativeStoreNote, "Couldn't reach Entire to check %s/%s, so the check was skipped", gitremote.ForgeNative, storeRepo)
		return rep
	}
	var hostBySlug map[string]string
	if clusters, err := c.ListClusters(ctx); err == nil {
		hostBySlug = clusterHostBySlug(clusters.Clusters)
	} else {
		logging.Debug(ctx, "native checkpoint store check: list clusters failed", "error", err.Error())
	}
	return analyzeNativeStore(code, storeRepo, out.Resolutions, hostBySlug)
}

// checkCheckpointRemoteChange runs, once per invocation, everything that
// belongs to setting --checkpoint-remote before it is saved: the notice that
// switching stores hides the old store's history on entire.io, the
// Entire-native hosting preflight, and the git-refs backend requirement for an
// Entire-native store. backend is the checkpoint backend this invocation will
// apply ("" when it leaves the current one in place).
func (opts *EnableOptions) checkCheckpointRemoteChange(ctx context.Context, w io.Writer, backend string) error {
	if opts.CheckpointRemote == "" || opts.checkpointRemoteChecked {
		return nil
	}
	opts.checkpointRemoteChecked = true
	warnCheckpointRemoteSwitch(ctx, w, opts.CheckpointRemote)
	if err := opts.preflightNativeCheckpointRemote(ctx, w); err != nil {
		return err
	}
	warnEntireStoreBackend(ctx, w, opts.CheckpointRemote, backend)
	return nil
}

// warnCheckpointRemoteSwitch tells the user that replacing a configured
// checkpoint_remote leaves the old store's checkpoints behind: entire.io shows
// a repository's checkpoints from its current store only.
func warnCheckpointRemoteSwitch(ctx context.Context, w io.Writer, next string) {
	provider, repo, err := parseCheckpointRemoteFlag(next)
	if err != nil {
		return
	}
	s, err := settings.Load(ctx)
	if err != nil {
		return
	}
	old := s.GetCheckpointRemote()
	if old == nil || (strings.EqualFold(strings.TrimSpace(old.Provider), provider) && strings.EqualFold(strings.TrimSpace(old.Repo), repo)) {
		return
	}
	fmt.Fprintf(w, "Note: checkpoints already saved to %s:%s stay there, and entire.io will stop showing them for this repository. New checkpoints go to %s:%s.\n",
		tuiutil.SanitizeDisplayText(strings.TrimSpace(old.Provider)), tuiutil.SanitizeDisplayText(strings.TrimSpace(old.Repo)), provider, repo)
}

// warnEntireStoreBackend warns when an Entire-native store would receive the
// legacy entire/checkpoints/v1 branch: Entire repositories apply branch
// protection to it, and entire.io reads native stores through the git-refs
// backend's refs/entire/checkpoints/* refs.
func warnEntireStoreBackend(ctx context.Context, w io.Writer, flagValue, backend string) {
	provider, repo, err := parseCheckpointRemoteFlag(flagValue)
	if err != nil || provider != checkpointProviderEntire {
		return
	}
	if typ, err := resolveCheckpointBackendType(backend); backend != "" && err == nil {
		backend = typ // the "refs"/"branch" aliases name the same backends
	}
	if backend == "" {
		cfg, err := settings.LoadCheckpointsConfig(ctx)
		if err != nil || cfg == nil || checkpoint.PrimaryIsRefs(cfg) {
			return
		}
		backend = cfg.Primary.Type
	}
	if backend == checkpoint.BackendTypeGitRefs {
		return
	}
	fmt.Fprintf(w, "Warning: %s/%s needs the git-refs checkpoint backend, but this repository uses the entire/checkpoints/v1 branch, which an Entire repository's branch protection can refuse. Switch with `entire configure --checkpoint-backend %s`.\n",
		gitremote.ForgeNative, repo, checkpoint.BackendTypeGitRefs)
}

// commitEntireCheckpointRemote copies an Entire-native checkpoint_remote held
// in local settings into the committed settings.json, the only file entire-api
// reads when it links a repository to its checkpoint store. It never replaces
// a different committed checkpoint_remote (the team's store: changing it for
// everyone takes --project) and never commits a store whose project differs
// from origin's owner or for an origin that is neither GitHub nor Entire
// (teammates' ownership vote would refuse it and send their checkpoints to
// origin; see entireStoreCommitBlocker). note says why nothing was mirrored, "" when
// there is nothing to say. A no-op for other providers and when settings.json
// already agrees.
func commitEntireCheckpointRemote(ctx context.Context, local *EntireSettings) (wrote bool, note string, err error) {
	cr := local.GetCheckpointRemote()
	if cr == nil || !strings.EqualFold(strings.TrimSpace(cr.Provider), checkpointProviderEntire) {
		return false, "", nil
	}
	repo := strings.TrimSpace(cr.Repo)
	if note := entireStoreCommitBlocker(ctx, repo); note != "" {
		return false, note, nil
	}
	abs, err := paths.AbsPath(ctx, settings.EntireSettingsFile)
	if err != nil {
		return false, "", fmt.Errorf("resolve %s: %w", settings.EntireSettingsFile, err)
	}
	project, err := settings.LoadFromFile(abs)
	if err != nil {
		return false, "", fmt.Errorf("load %s: %w", settings.EntireSettingsFile, err)
	}
	if existing := project.GetCheckpointRemote(); existing != nil {
		if strings.EqualFold(strings.TrimSpace(existing.Provider), checkpointProviderEntire) && strings.EqualFold(strings.TrimSpace(existing.Repo), repo) {
			return false, "", nil
		}
		kept := tuiutil.SanitizeDisplayText(strings.TrimSpace(existing.Provider) + ":" + strings.TrimSpace(existing.Repo))
		return false, "Left " + kept + ", the checkpoint_remote committed in .entire/settings.json, in place: entire.io keeps reading checkpoints from it. To change it for everyone, run the same command with --project.", nil
	}
	if project.StrategyOptions == nil {
		project.StrategyOptions = map[string]any{}
	}
	project.StrategyOptions["checkpoint_remote"] = map[string]any{"provider": checkpointProviderEntire, "repo": repo}
	if err := settings.SaveOptionsToFile(ctx, project, settings.EntireSettingsFile); err != nil {
		return false, "", fmt.Errorf("save %s: %w", settings.EntireSettingsFile, err)
	}
	return true, "", nil
}

// entireStoreCommitBlocker says why an Entire store must not be committed for
// this repository, "" when it may be: only a GitHub or Entire-native origin of
// the store's owner can have entire-api link it, and only then does a
// teammate's ownership vote accept it instead of sending checkpoints to origin.
func entireStoreCommitBlocker(ctx context.Context, repo string) string {
	const cloneOnly = " The setting applies to this clone only."
	originURL, err := remote.GetRemoteURL(ctx, "origin")
	if err != nil {
		return "Didn't save checkpoint_remote to .entire/settings.json: this repository has no origin for entire.io to link the store to." + cloneOnly
	}
	code := codeRepoReference(originURL)
	if code.ref == nil {
		return "Didn't save checkpoint_remote to .entire/settings.json: origin isn't a GitHub or Entire repository, so entire.io won't link the store." + cloneOnly
	}
	if owner := firstSegment(code.ref.FullName); !strings.EqualFold(owner, firstSegment(repo)) {
		return tuiutil.SanitizeDisplayText(fmt.Sprintf("Didn't save checkpoint_remote to .entire/settings.json: %s/%s belongs to project %s, not to %s's owner %s, so entire.io won't link it.",
			gitremote.ForgeNative, repo, firstSegment(repo), code.display, owner)) + cloneOnly
	}
	return ""
}

// committedEntireCheckpointRemoteNote is printed after commitEntireCheckpointRemote wrote.
const committedEntireCheckpointRemoteNote = "Also saved checkpoint_remote to .entire/settings.json: entire.io reads the committed settings to find this repository's checkpoints. Commit it."

// preflightNativeCheckpointRemote runs the hosting check for an
// entire:<project>/<repo> --checkpoint-remote, prints its findings, refuses a
// store that does not exist, rewrites the flag to the server's spelling, adds
// the entire-checkpoints remote the hook derives the push URL from, and probes
// write access. A no-op for other providers.
func (opts *EnableOptions) preflightNativeCheckpointRemote(ctx context.Context, w io.Writer) error {
	if opts.CheckpointRemote == "" {
		return nil
	}
	provider, repo, err := parseCheckpointRemoteFlag(opts.CheckpointRemote)
	if err != nil || provider != checkpointProviderEntire {
		return nil //nolint:nilerr // the caller reports an invalid flag its own way
	}

	var code nativeCodeRef
	if originURL, err := remote.GetRemoteURL(ctx, "origin"); err == nil {
		code = codeRepoReference(originURL)
	}
	var rep nativeStoreReport
	if c, err := newNativeStoreClient(); err != nil {
		rep.add(nativeStoreNote, "Couldn't reach Entire to check %s/%s (%v), so the check was skipped", gitremote.ForgeNative, repo, err)
	} else {
		rep = checkNativeCheckpointStore(ctx, c, code, repo)
	}
	if msg, blocked := rep.blocked(); blocked {
		return fmt.Errorf("checkpoint remote: %s", msg)
	}
	printNativeStoreFindings(w, rep.findings)
	if rep.canonicalRepo != "" {
		opts.CheckpointRemote = checkpointProviderEntire + ":" + rep.canonicalRepo
	}
	if rep.ownerMismatch && !opts.UseLocalSettings {
		// Checkpoints go to origin until the owners match or this clone
		// confirms the store; a remote for the store would only make origin
		// one of two candidate destinations.
		return nil
	}
	if rep.pushURL == "" {
		if !remote.HasEntireRemote(ctx) {
			fmt.Fprintf(w, "Warning: couldn't find which Entire cluster hosts %s/%s, so no git remote was added and pushes will fail until one points at it: git remote add %s entire://<cluster>/%s/%s\n",
				gitremote.ForgeNative, repo, nativeCheckpointRemoteName, gitremote.ForgeNative, repo)
		}
		return nil
	}
	if note := ensureNativeCheckpointGitRemote(ctx, rep.pushURL); note != "" {
		fmt.Fprintln(w, note)
	}
	if err := nativeStoreDryRunPush(ctx, rep.pushURL); err != nil {
		fmt.Fprintf(w, "Warning: couldn't confirm you can push to %s: %v\n", remote.RedactURL(rep.pushURL), err)
	}
	return nil
}

// statusNativeStoreCheckTimeout keeps `entire status` responsive: the hosting
// check is the only control-plane call status makes, and only for an
// Entire-native checkpoint_remote.
const statusNativeStoreCheckTimeout = 5 * time.Second

// statusNativeStoreFinding is one hosting-check line in `entire status --json`.
type statusNativeStoreFinding struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// nativeStoreStatusFindings re-runs the hosting check for a configured
// Entire-native checkpoint_remote, since where repositories are hosted can
// change after configure. Nil for every other provider. Never blocks.
func nativeStoreStatusFindings(ctx context.Context, s *EntireSettings) []statusNativeStoreFinding {
	cr := s.GetCheckpointRemote()
	if cr == nil || !strings.EqualFold(strings.TrimSpace(cr.Provider), checkpointProviderEntire) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusNativeStoreCheckTimeout)
	defer cancel()
	var code nativeCodeRef
	if originURL, err := remote.GetRemoteURL(ctx, "origin"); err == nil {
		code = codeRepoReference(originURL)
	}
	var rep nativeStoreReport
	if c, err := newNativeStoreClient(); err != nil {
		rep.add(nativeStoreNote, "Couldn't reach Entire to check %s/%s, so the check was skipped", gitremote.ForgeNative, cr.Repo)
	} else {
		rep = checkNativeCheckpointStore(ctx, c, code, cr.Repo)
	}
	out := make([]statusNativeStoreFinding, 0, len(rep.findings))
	for _, f := range rep.findings {
		level := "note"
		if f.severity != nativeStoreNote {
			level = "warning"
		}
		out = append(out, statusNativeStoreFinding{Level: level, Message: f.message})
	}
	return out
}

func printNativeStoreFindings(w io.Writer, findings []nativeStoreFinding) {
	for _, f := range findings {
		prefix := "Note: "
		if f.severity == nativeStoreWarn {
			prefix = "Warning: "
		}
		fmt.Fprintln(w, prefix+f.message)
	}
}

// ensureNativeCheckpointGitRemote makes sure some git remote points at the
// store's URL, adding entire-checkpoints when none does, so the pre-push hook
// can derive the push URL without the API. Returns a line to print, or "".
func ensureNativeCheckpointGitRemote(ctx context.Context, pushURL string) string {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return ""
	}
	names, err := gitRunner(ctx, root, "remote")
	if err != nil {
		return ""
	}
	existing := ""
	for name := range strings.FieldsSeq(names) {
		u, err := gitRunner(ctx, root, "config", "--get", "remote."+name+".url")
		if err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(u), pushURL) {
			return ""
		}
		if name == nativeCheckpointRemoteName {
			existing = strings.TrimSpace(u)
		}
	}
	if existing != "" {
		// Ours when it names a native store: repoint it, or the hook keeps
		// pushing to the previous store or cluster.
		if info, err := gitremote.ParseURL(existing); err == nil && info.Protocol == gitremote.ProtocolEntire && info.Forge == gitremote.ForgeNative {
			if _, err := gitRunner(ctx, root, "remote", "set-url", nativeCheckpointRemoteName, pushURL); err != nil {
				return fmt.Sprintf("Warning: couldn't point remote %q at %s: %v", nativeCheckpointRemoteName, pushURL, err)
			}
			return fmt.Sprintf("Pointed git remote %q at %s (was %s)", nativeCheckpointRemoteName, pushURL, existing)
		}
		return fmt.Sprintf("Warning: remote %q already exists with another URL; add a remote for %s so checkpoints reach their repository", nativeCheckpointRemoteName, pushURL)
	}
	if _, err := gitRunner(ctx, root, "remote", "add", nativeCheckpointRemoteName, pushURL); err != nil {
		return fmt.Sprintf("Warning: couldn't add remote %q for %s: %v", nativeCheckpointRemoteName, pushURL, err)
	}
	return fmt.Sprintf("Added git remote %q (%s) so checkpoints reach their repository", nativeCheckpointRemoteName, pushURL)
}

// dryRunPushToStore runs a dry-run push to the store through
// git-remote-entire, which asks the server for push access without sending
// objects. --no-verify keeps our own pre-push hook out of it.
func dryRunPushToStore(ctx context.Context, pushURL string) error {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		// No repository to probe from; nothing to report.
		return nil
	}
	if _, err := gitRunner(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		// No commit to name in the refspec yet (fresh repo).
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, nativeStoreDryRunTimeout)
	defer cancel()
	cmd := execx.NonInteractive(ctx, "git", "push", "--dry-run", "--no-verify", "--quiet", pushURL, "HEAD:refs/entire/checkpoints/preflight")
	cmd.Dir = root
	cmd.WaitDelay = execx.KillWaitDelay
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	stderr := &limitedWriter{limit: maxGitStderr}
	cmd.Stdout, cmd.Stderr = io.Discard, stderr
	if err := cmd.Run(); err != nil {
		if detail := redactGitStderr(stderr.buf.String()); detail != "" {
			return fmt.Errorf("%s", detail)
		}
		return fmt.Errorf("git push --dry-run: %w", err)
	}
	return nil
}
