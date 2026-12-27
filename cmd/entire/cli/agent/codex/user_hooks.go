package codex

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

var (
	_ agent.UserHookInstaller    = (*CodexAgent)(nil)
	_ agent.PromptRepeatReporter = (*CodexAgent)(nil)
)

// userHooksVersion is the Entire hook version of the user-level hooks,
// stamped into their --scope value. Bump it when what the user-level install
// writes changes; Codex asks the user to approve changed hooks in /hooks
// either way.
const userHooksVersion = 1

// UserScopePrefix starts the --scope value of every user-level hook command:
// `entire hooks codex --scope=user/v<N> <verb>`. The hooks command reads it to
// step aside where a project install takes over.
const UserScopePrefix = "user/v"

// userHookCommandPrefix starts every hook command in the user-level
// hooks.json.
func userHookCommandPrefix() string {
	return "entire hooks codex --scope=" + UserScopePrefix + strconv.Itoa(userHooksVersion) + " "
}

// userHooksPath is $CODEX_HOME/hooks.json (default ~/.codex/hooks.json),
// which Codex loads in every project. Resolved on its own rather than through
// ResolveHookDiscovery, which describes the project file and refuses a hook
// root that is the user's.
func userHooksPath() (string, error) {
	home, err := resolveCodexHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, HooksFileName), nil
}

// userHookCommand picks the command form for the user-level hooks, each
// running binary (see agent.UserHookBinary). A file that already carries
// every hook in one form keeps it without re-running the Windows sh probe: a
// slow or failed probe would otherwise flip the form, rewrite every command,
// and make Codex ask for approval again.
func userHookCommand(ctx context.Context, existing []byte, exists bool, binary string) (func(managedHook) string, error) {
	prefix := userHookCommandPrefix()
	formFor := func(windows bool) func(managedHook) string {
		return func(h managedHook) string { return h.command(binary, prefix+h.verb, windows) }
	}
	windows := false
	found := false
	if exists {
		for _, form := range []bool{false, true} {
			if allHooksInstalled(existing, formFor(form)) {
				windows, found = form, true
				break
			}
		}
	}
	if !found {
		windows = agent.UseWindowsProductionHooks(ctx)
	}
	if binary != "" {
		if err := agent.ValidateHookBinary(binary, windows); err != nil {
			return nil, fmt.Errorf("cannot pin the entire binary in Codex's hooks: %w", err)
		}
	}
	return formFor(windows), nil
}

// allHooksInstalled reports whether data holds every managed hook as
// commandFor writes it.
func allHooksInstalled(data []byte, commandFor func(managedHook) string) bool {
	document, err := decodeHooksDocument("", data)
	if err != nil {
		return false
	}
	for _, h := range managedHooks {
		var groups []MatcherGroup
		if parseHookType(document.rawHooks, h.event, &groups) != nil ||
			!hookCommandExists(groups, commandFor(h), h.timeout) {
			return false
		}
	}
	return true
}

// userHooksFile is the user-level hooks.json, merged with the project
// install's merge under user-scoped commands.
func userHooksFile(ctx context.Context) (agent.MergedUserFile, error) {
	path, err := userHooksPath()
	if err != nil {
		return agent.MergedUserFile{}, err
	}
	return agent.MergedUserFile{
		Path:     path,
		MaxBytes: maxHooksFileBytes,
		Perm:     0o600,
		HasEntire: func(data []byte) bool {
			document, err := decodeHooksDocument(path, data)
			// A file that does not parse is left to the merge to report.
			return err != nil || len(entireHookLabels(document)) > 0
		},
		Merge: func(data []byte, exists bool, binary string) ([]byte, int, error) {
			commandFor, err := userHookCommand(ctx, data, exists, binary)
			if err != nil {
				return nil, 0, err
			}
			return mergeEntireHooks(data, exists, false, commandFor)
		},
		Strip: stripEntireHooks,
	}, nil
}

// EnsureUserHooks implements agent.UserHookInstaller. Codex runs these hooks
// only once the user approves them in /hooks.
func (c *CodexAgent) EnsureUserHooks(ctx context.Context, wanted func(context.Context) bool) (agent.UserHookInstall, error) {
	file, err := userHooksFile(ctx)
	if err != nil {
		return agent.UserHookInstall{}, err
	}
	profile, err := ReadPluginProfile()
	if err != nil {
		return agent.UserHookInstall{}, err
	}
	if profile.Mode == CapturePlugin {
		return agent.UserHookInstall{ViaPlugin: true, Path: file.Path}, nil
	}
	stillWanted := func(ctx context.Context) bool {
		current, readErr := ReadPluginProfile()
		return readErr == nil && current.Mode != CapturePlugin && (wanted == nil || wanted(ctx))
	}
	return file.Ensure(ctx, stillWanted) //nolint:wrapcheck // names the file or its lock
}

// RemoveUserHooks implements agent.UserHookInstaller.
func (c *CodexAgent) RemoveUserHooks(ctx context.Context) (bool, string, error) {
	file, err := userHooksFile(ctx)
	if err != nil {
		return false, "", err
	}
	removed, err := file.Remove(ctx)
	return removed, file.Path, err //nolint:wrapcheck // names the file or its lock
}

// InspectUserHooks implements agent.UserHookInstaller, including whether
// Codex has approval records for the user-level hooks.
func (c *CodexAgent) InspectUserHooks(ctx context.Context) agent.UserHookReport {
	file, err := userHooksFile(ctx)
	if err != nil {
		return agent.UserHookReport{State: agent.UserHooksUnavailable, Err: err}
	}
	var document *hooksDocument
	file.Version = func(data []byte) int {
		decoded, err := decodeHooksDocument(file.Path, data)
		if err != nil {
			return 0
		}
		document = decoded
		_, version := userHookLabelsAndVersion(decoded)
		return version
	}
	report := file.Inspect()
	if report.State != agent.UserHooksCurrent && report.State != agent.UserHooksOutdated {
		return report
	}
	if document == nil {
		return report
	}
	// Compare trusted hashes, not just record presence: Codex stops running a
	// hook whose definition changed since approval (an upgrade's new version
	// stamp does that), so a stale record is still an approval gap.
	trust, _ := inspectEntireHookApprovals(file.Path, document)
	switch {
	case !trust.Known:
		report.Notes = append(report.Notes, "Codex runs these hooks only after you approve them: open /hooks in Codex.")
	case len(trust.Gaps) > 0:
		report.Notes = append(report.Notes, fmt.Sprintf("%d of these Codex hooks await approval (%s): open /hooks in Codex to approve them.",
			len(trust.Gaps), strings.Join(trust.Gaps, ", ")))
	}
	return report
}

// entireHookLabels lists the trust labels of the events where the document
// has an Entire hook.
func entireHookLabels(document *hooksDocument) []string {
	labels, _ := userHookLabelsAndVersion(document)
	return labels
}

// userHookLabelsAndVersion walks the document's Entire hooks once: the trust
// labels of the events that have one, and the version stamped in the first
// user-scoped command (0 when none carries one).
func userHookLabelsAndVersion(document *hooksDocument) ([]string, int) {
	marker := "--scope=" + UserScopePrefix
	var labels []string
	version := 0
	for _, h := range managedHooks {
		var groups []MatcherGroup
		if parseHookType(document.rawHooks, h.event, &groups) != nil {
			continue
		}
		if hasEntireHook(groups) {
			labels = append(labels, h.label)
		}
		for _, g := range groups {
			for _, hook := range g.Hooks {
				_, rest, ok := strings.Cut(hook.Command, marker)
				if version != 0 || !ok || !isEntireHook(hook.Command) {
					continue
				}
				digits, _, _ := strings.Cut(rest, " ")
				if v, err := strconv.Atoi(digits); err == nil {
					version = v
				}
			}
		}
	}
	return labels, version
}

// PromptHookMayFireTwice implements agent.PromptRepeatReporter. Codex loads
// both the user-level and the project hooks.json, so Entire's prompt hook
// runs twice for one prompt when both carry Entire's hooks and the user-level
// ones do not step aside (ProjectHooksSupersede): for example the project's
// prompt hook is approved but another project hook is not. Codex sends no
// turn ID, so the second run is recognised only as a repeat.
func (c *CodexAgent) PromptHookMayFireTwice(ctx context.Context) bool {
	file, err := userHooksFile(ctx)
	if err != nil {
		return false
	}
	if state := file.Inspect().State; state != agent.UserHooksCurrent && state != agent.UserHooksOutdated {
		return false
	}
	discovery := ResolveHookDiscovery(ctx)
	if discovery.State != HookDiscoveryResolved || !discovery.ProjectLayerExists() {
		return false
	}
	if inspectDiscoveredHookConfigLightweight(discovery.DiscoveredHooks).State != HookFileEntire {
		return false
	}
	return !c.ProjectHooksSupersede(ctx)
}

// ProjectHooksSupersede implements agent.UserHookInstaller. Codex loads both
// the user-level and the project hooks.json, so the user-level hooks step
// aside where the hooks file Codex discovers for this checkout is Entire's,
// the project layer exists, and Codex's approval for every Entire hook in it
// matches the hook's current definition. Unapproved or since-changed project
// hooks do not run, so then the user-level ones must. A discovered file that is the user-level one (a home directory that
// is itself a repository) never supersedes it.
func (c *CodexAgent) ProjectHooksSupersede(ctx context.Context) bool {
	discovery := ResolveHookDiscovery(ctx)
	if discovery.State != HookDiscoveryResolved || !discovery.ProjectLayerExists() {
		return false
	}
	projectPath := discovery.DiscoveredHooks.Path()
	if userPath, err := userHooksPath(); err == nil {
		canonicalUser, userErr := canonicalPath(userPath)
		canonicalProject, projectErr := canonicalPath(projectPath)
		if userErr == nil && projectErr == nil && canonicalUser == canonicalProject {
			return false
		}
	}
	inspection := inspectDiscoveredHookConfigLightweight(discovery.DiscoveredHooks)
	if inspection.State != HookFileEntire || !inspection.CoreInstalled {
		return false
	}
	document, err := readHooksDocument(projectPath)
	if err != nil {
		return false
	}
	// Codex re-asks for approval after a hook changes, so a record for the
	// event is not enough: it must cover the hook as currently written.
	return entireHooksApprovedAsDeclared(projectPath, document)
}

// HookSessionID returns the session_id a hook payload names.
func (*CodexAgent) HookSessionID(raw []byte) string {
	return agent.PayloadSessionIDField(raw)
}

const pluginCaptureEnv = "ENTIRE_CODEX_CAPTURE"

// AllowPluginHook checks the Codex opt-in before inspecting hook files.
func (*CodexAgent) AllowPluginHook(ctx context.Context, userRule bool, getenv func(string) string) bool {
	profile, err := ReadPluginProfile()
	if err != nil || profile.Mode == CaptureHooks {
		return false
	}
	notePluginRun(ctx)
	mode := getenv(pluginCaptureEnv)
	return (mode == "plugin" || (mode == "" && userRule)) && pluginHooksAvailable(ctx)
}

// pluginHooksAvailable reports that neither settings layer owns capture.
// Never fill gaps in an incomplete or unapproved hook set: that could
// silently bypass a trust decision, or record the same prompt twice.
func pluginHooksAvailable(ctx context.Context) bool {
	user, err := userHooksFile(ctx)
	if err != nil || user.Inspect().State != agent.UserHooksAbsent {
		return false
	}
	discovery := ResolveHookDiscovery(ctx)
	if discovery.State != HookDiscoveryResolved {
		return false
	}
	free := func(file HookConfigInspection) bool {
		return file.State == HookFileAbsent || file.State == HookFileUserOnly
	}
	if !free(inspectDiscoveredHookConfigLightweight(discovery.DiscoveredHooks)) {
		return false
	}
	// Linked worktrees can have a different local and discovered target.
	local, err := resolveWorktreeHooksPath(discovery.worktreeRoot)
	return err == nil && (local.Path() == discovery.DiscoveredHooks.Path() ||
		free(inspectWorktreeHookConfigLightweight(local)))
}
