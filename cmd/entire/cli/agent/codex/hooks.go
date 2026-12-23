package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
)

// HooksFileName is the hooks config file used by Codex.
const HooksFileName = "hooks.json"

const maxHooksFileBytes = 1 << 20

// defaultHookTimeoutSec is the timeout Entire configures for Codex hooks that
// run between turns, where Codex allows up to its standard 600s.
const defaultHookTimeoutSec = 30

// HookEventSpec is the shared Codex event metadata used by installation,
// trust inspection, and the Codex integration tests.
type HookEventSpec struct {
	Event   string
	Label   string
	Verb    string
	Timeout int
	Managed bool
	Core    bool
	// JSONWarning marks the hook that warns the user when the Entire CLI is
	// missing (sh hosts only; see jsonWarningHookCommand).
	JSONWarning bool
}

var hookEventSpecs = []HookEventSpec{
	{Event: "SessionStart", Label: "session_start", Verb: HookNameSessionStart, Timeout: defaultHookTimeoutSec, Managed: true, Core: true, JSONWarning: true},
	{Event: "SessionEnd", Label: "session_end", Verb: HookNameSessionEnd, Timeout: SessionEndTimeoutSec, Managed: true},
	{Event: "UserPromptSubmit", Label: "user_prompt_submit", Verb: HookNameUserPromptSubmit, Timeout: defaultHookTimeoutSec, Managed: true, Core: true},
	{Event: "Stop", Label: "stop", Verb: HookNameStop, Timeout: defaultHookTimeoutSec, Managed: true, Core: true},
	{Event: "PostToolUse", Label: "post_tool_use", Verb: HookNamePostToolUse, Timeout: defaultHookTimeoutSec, Managed: true, Core: true},
	{Event: "SubagentStart", Label: "subagent_start", Verb: HookNameSubagentStart, Timeout: defaultHookTimeoutSec, Managed: true},
	{Event: "SubagentStop", Label: "subagent_stop", Verb: HookNameSubagentStop, Timeout: defaultHookTimeoutSec, Managed: true},
	{Event: "PreToolUse", Label: "pre_tool_use"},
	{Event: "PermissionRequest", Label: "permission_request"},
	{Event: "PreCompact", Label: "pre_compact"},
	{Event: "PostCompact", Label: "post_compact"},
}

// HookEventSpecs returns a copy so callers cannot mutate the canonical table.
func HookEventSpecs() []HookEventSpec {
	return append([]HookEventSpec(nil), hookEventSpecs...)
}

// managedHook adds the platform-specific command wrapper to one canonical
// event specification.
type managedHook struct {
	event   string // hooks.json key
	label   string // Codex trust-state key
	verb    string // `entire hooks codex <verb>`
	timeout int
	wrap    func(cmd string, windows bool) string
	// jsonWarning marks a hook whose sh form warns through a JSON
	// systemMessage when Entire is missing (see jsonWarningHookCommand).
	jsonWarning bool

	// core marks the events whose absence means Codex was never enabled in this
	// repo, as opposed to enabled against an older release that installed fewer
	// events. Only these gate AreHooksInstalled — see the comment there.
	core bool
}

func buildManagedHooks() []managedHook {
	managed := make([]managedHook, 0, len(hookEventSpecs))
	for _, spec := range hookEventSpecs {
		if !spec.Managed {
			continue
		}
		wrap := agent.WrapProductionSilentHookCommandForOS
		if spec.JSONWarning {
			wrap = jsonWarningHookCommand
		}
		managed = append(managed, managedHook{
			event: spec.Event, label: spec.Label, verb: spec.Verb,
			timeout: spec.Timeout, core: spec.Core, wrap: wrap, jsonWarning: spec.JSONWarning,
		})
	}
	return managed
}

// hookForms is the pair of command fields one managed hook is written as:
// Command always, and CommandWindows only on a host that cannot run the sh
// wrapper (see agent.UseWindowsProductionHooks). Codex prefers CommandWindows
// on a Windows host when it is present, so a Windows host with no sh still has
// a form Codex can run.
type hookForms struct {
	command        string
	commandWindows string
}

func (h managedHook) forms(binary, cmd string, windows bool) hookForms {
	forms := hookForms{command: h.command(binary, cmd, windows)}
	if windows {
		forms.commandWindows = forms.command
	}
	return forms
}

// command is h's hook command for cmd running binary: wrap's bare form when
// binary is "", else the pinned form of the same wrapper (see
// agent.UserHookBinary). binary must have passed agent.ValidateHookBinary for
// the chosen form.
func (h managedHook) command(binary, cmd string, windows bool) string {
	switch {
	case binary == "":
		return h.wrap(cmd, windows)
	case windows:
		return agent.WrapWindowsSilentHookCommand(binary, cmd)
	case h.jsonWarning:
		return agent.WrapJSONWarningHookCommand(binary, cmd, agent.WarningFormatSingleLine)
	default:
		return agent.WrapSilentHookCommand(binary, cmd)
	}
}

var managedHooks = buildManagedHooks()

// jsonWarningHookCommand wraps a hook that tells the user, through a JSON
// systemMessage, when the Entire CLI is missing. On a native Windows host it
// is the silent nested wrapper instead: Codex's hook shell is the session
// shell, PowerShell by default, and the JSON's quotes cannot sit inside the
// nested `cmd.exe /d /s /c "…"` block PowerShell needs, while the unnested
// cmd.exe line does not parse under PowerShell at all, so the hook never ran.
// Codex shows a SessionStart message to the user only as JSON systemMessage
// (plain stdout becomes model context), so there the hook skips silently like
// Codex's other hooks.
func jsonWarningHookCommand(cmd string, windows bool) string {
	if windows {
		return agent.WrapWindowsProductionSilentHookCommand(cmd)
	}
	return agent.WrapProductionJSONWarningHookCommand(cmd, agent.WarningFormatSingleLine)
}

// InstallHooks installs Codex hooks in .codex/hooks.json.
func (c *CodexAgent) InstallHooks(ctx context.Context, force bool) (int, error) {
	worktreeHooks, err := ResolveWorktreeHooksPath(ctx)
	if err != nil {
		return 0, err
	}
	if err := validateMutableHookTarget(worktreeHooks); err != nil {
		return 0, err
	}
	cfg, err := worktreeHooks.hookConfig()
	if err != nil {
		return 0, err
	}
	existingData, exists, err := readHooksFileForMutation(cfg)
	if err != nil {
		return 0, err
	}
	useWindowsProductionHooks := agent.UseWindowsProductionHooks(ctx)
	output, count, err := mergeEntireHooks(existingData, exists, force, func(h managedHook) hookForms {
		return h.forms("", projectHookCommandPrefix+h.verb, useWindowsProductionHooks)
	})
	if err != nil || count == 0 {
		return 0, err
	}
	if err := validateMutableHookTarget(worktreeHooks); err != nil {
		return 0, err
	}
	// Write creates .codex with MkdirAllNoSymlink, anchored on the worktree
	// root rather than on .codex itself.
	if err := cfg.Write(output, 0o600); err != nil {
		return 0, err //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
	}

	// No .codex/config.toml is written: hooks are enabled by default in
	// Codex (since 0.124.0), and a TOML file inside Codex's reserved
	// <CODEX_HOME>/agents tree would be rejected by its agent-role scanner
	// at every startup (entireio/cli#842). A leftover config.toml written
	// by an older entire version must be removed manually.
	return count, nil
}

// UninstallHooks removes Entire hooks from Codex hooks.json.
func (c *CodexAgent) UninstallHooks(ctx context.Context) error {
	worktreeHooks, err := ResolveWorktreeHooksPath(ctx)
	if err != nil {
		return err
	}
	if err := validateMutableHookTarget(worktreeHooks); err != nil {
		return err
	}
	cfg, err := worktreeHooks.hookConfig()
	if err != nil {
		return err
	}
	data, exists, err := readHooksFileForMutation(cfg)
	if err != nil {
		// readHooksFileForMutation reports an absent file as !exists with no
		// error, so a real read failure never masquerades as "nothing to
		// uninstall" — that would leave the hooks on disk and report success.
		return err
	}
	if !exists {
		return nil
	}
	output, changed, err := stripEntireHooks(data)
	if err != nil || !changed {
		return err
	}
	if err := validateMutableHookTarget(worktreeHooks); err != nil {
		return err
	}
	return cfg.Write(output, 0o600) //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
}

// AreHooksInstalled reports whether Codex is wired up to Entire in this repo.
//
// It requires only the core events, not everything InstallHooks writes today.
// The two questions are different: this one decides whether Codex is listed as
// an installed agent (`entire status`, the review and investigate pickers), and
// answering it with the full set would drop Codex out of all of them the moment
// a release adds an event — every existing install predates the addition. Drift
// against today's set is part of hook-config inspection, which `entire doctor`
// reports with the fix (`entire enable`).
//
// A missing config file is an answer, not a failure: that file is where the
// state lives, so its absence means no hooks. Anything that stops us reading the
// answer — an unreadable file, malformed config — is returned as an error, since
// "we could not tell" and "there are none" are different things to a caller
// deciding whether hooks can be left alone.
func (c *CodexAgent) AreHooksInstalled(ctx context.Context) (bool, error) {
	worktreeHooks, err := ResolveWorktreeHooksPath(ctx)
	if err != nil {
		logging.Warn(ctx, "codex: failed to resolve hooks path", "err", err)
		return false, fmt.Errorf("resolve Codex hooks path: %w", err)
	}
	hooksPath := worktreeHooks.Path()
	if err := validateMutableHookTarget(worktreeHooks); err != nil {
		logging.Warn(ctx, "codex: hooks path is not usable", "path", hooksPath, "err", err)
		return false, err
	}
	cfg, err := worktreeHooks.hookConfig()
	if err != nil {
		return false, err
	}
	data, exists, err := readHooksFileForMutation(cfg)
	if err != nil {
		logging.Warn(ctx, "codex: failed to read hooks file", "path", hooksPath, "err", err)
		return false, err
	}
	if !exists {
		return false, nil
	}
	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(data, &topLevel); err != nil {
		logging.Warn(ctx, "codex: failed to parse hooks file", "path", hooksPath, "err", err)
		return false, fmt.Errorf("parse hook config: %w", err)
	}
	var rawHooks map[string]json.RawMessage
	if hooksRaw, ok := topLevel["hooks"]; ok {
		if err := json.Unmarshal(hooksRaw, &rawHooks); err != nil {
			logging.Warn(ctx, "codex: failed to parse hooks object", "path", hooksPath, "err", err)
			return false, fmt.Errorf("parse hook config: %w", err)
		}
	}
	for _, h := range managedHooks {
		if !h.core {
			continue
		}
		var groups []MatcherGroup
		if err := parseHookType(rawHooks, h.event, &groups); err != nil {
			logging.Warn(ctx, "codex: failed to parse hook event", "path", hooksPath, "event", h.event, "err", err)
			return false, fmt.Errorf("parse hook config: %w", err)
		}
		if !hasEntireHook(groups) {
			return false, nil
		}
	}
	return true, nil
}

// CheckHookConfig reports whether the current checkout's Codex hook
// configuration is absent, current, or needs installation.
func (c *CodexAgent) CheckHookConfig(ctx context.Context) agent.HookConfigState {
	worktreeHooks, err := ResolveWorktreeHooksPath(ctx)
	if err != nil {
		return agent.HooksAbsent
	}
	inspection := inspectWorktreeHookConfig(ctx, worktreeHooks)
	switch inspection.State {
	case HookFileMalformed, HookFileUnavailable:
		return agent.HooksAbsent
	case HookFileEntire:
		if inspection.Current {
			return agent.HooksCurrent
		}
		return agent.HooksOutdated
	case HookFileAbsent, HookFileUserOnly:
		return agent.HooksAbsent
	}
	return agent.HooksAbsent
}

type managedHookSpec struct {
	event          string
	label          string
	command        string
	commandWindows string
	timeout        int
	core           bool
}

func (s managedHookSpec) forms() hookForms {
	return hookForms{command: s.command, commandWindows: s.commandWindows}
}

// HookFileState distinguishes Entire's installation from unrelated user
// configuration, malformed JSON, and a file that cannot be inspected.
type HookFileState uint8

const (
	HookFileAbsent HookFileState = iota
	HookFileUserOnly
	HookFileEntire
	HookFileMalformed
	HookFileUnavailable
)

// HookConfigInspection is the single parsed view used by Codex presence,
// freshness, missing-hook, and doctor reporting.
type HookConfigInspection struct {
	State         HookFileState
	Missing       []string
	Declared      []string
	Current       bool
	CoreInstalled bool
	Err           error
}

type hooksDocument struct {
	topLevel map[string]json.RawMessage
	rawHooks map[string]json.RawMessage
	exists   bool
}

func managedHookSpecs(ctx context.Context) []managedHookSpec {
	return managedHookSpecsWithPrefix(ctx, projectHookCommandPrefix)
}

func managedHookSpecsWithPrefix(ctx context.Context, cmdPrefix string) []managedHookSpec {
	useWindowsProductionHooks := agent.UseWindowsProductionHooks(ctx)
	specs := make([]managedHookSpec, 0, len(managedHooks))
	for _, hook := range managedHooks {
		forms := hook.forms("", cmdPrefix+hook.verb, useWindowsProductionHooks)
		specs = append(specs, managedHookSpec{
			event:          hook.event,
			label:          hook.label,
			command:        forms.command,
			commandWindows: forms.commandWindows,
			timeout:        hook.timeout,
			core:           hook.core,
		})
	}
	return specs
}

func inspectWorktreeHookConfig(ctx context.Context, hooks WorktreeHooksPath) HookConfigInspection {
	projectDir, err := validateWorktreeHookTarget(hooks)
	if err != nil {
		return HookConfigInspection{State: HookFileUnavailable, Err: err}
	}
	if err := validateExistingProjectDir(projectDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HookConfigInspection{State: HookFileAbsent}
		}
		return HookConfigInspection{State: HookFileUnavailable, Err: err}
	}
	return inspectHookConfigAt(ctx, hooks.Path())
}

func inspectDiscoveredHookConfig(ctx context.Context, hooks DiscoveredHooksPath) HookConfigInspection {
	if err := validateDiscoveredHookTarget(hooks); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HookConfigInspection{State: HookFileAbsent}
		}
		return HookConfigInspection{State: HookFileUnavailable, Err: err}
	}
	return inspectHookConfigAt(ctx, hooks.Path())
}

func inspectWorktreeHookConfigLightweight(hooks WorktreeHooksPath) HookConfigInspection {
	projectDir, err := validateWorktreeHookTarget(hooks)
	if err != nil {
		return HookConfigInspection{State: HookFileUnavailable, Err: err}
	}
	if err := validateExistingProjectDir(projectDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HookConfigInspection{State: HookFileAbsent}
		}
		return HookConfigInspection{State: HookFileUnavailable, Err: err}
	}
	return inspectHookConfigLightweightAt(hooks.Path())
}

func inspectDiscoveredHookConfigLightweight(hooks DiscoveredHooksPath) HookConfigInspection {
	if err := validateDiscoveredHookTarget(hooks); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HookConfigInspection{State: HookFileAbsent}
		}
		return HookConfigInspection{State: HookFileUnavailable, Err: err}
	}
	return inspectHookConfigLightweightAt(hooks.Path())
}

func inspectHookConfigLightweightAt(path string) HookConfigInspection {
	document, err := readHooksDocument(path)
	if err != nil {
		return HookConfigInspection{State: hookFileStateForReadError(err), Err: err}
	}
	if !document.exists {
		return HookConfigInspection{State: HookFileAbsent}
	}
	inspection := HookConfigInspection{State: HookFileUserOnly, Current: true, CoreInstalled: true}
	inspection.Declared, err = declaredCodexEventsFromDocument(document)
	if err != nil {
		return HookConfigInspection{State: HookFileMalformed, Err: err}
	}
	for _, hook := range managedHooks {
		var groups []MatcherGroup
		if err := parseHookType(document.rawHooks, hook.event, &groups); err != nil {
			return HookConfigInspection{State: HookFileMalformed, Err: err}
		}
		if hasEntireHook(groups) {
			inspection.State = HookFileEntire
		} else if hook.core {
			inspection.CoreInstalled = false
		}
	}
	if inspection.State == HookFileUserOnly {
		inspection.Current = false
		inspection.CoreInstalled = false
	}
	return inspection
}

func inspectHookConfigAt(ctx context.Context, path string) HookConfigInspection {
	document, err := readHooksDocument(path)
	if err != nil {
		return HookConfigInspection{State: hookFileStateForReadError(err), Err: err}
	}
	if !document.exists {
		return HookConfigInspection{State: HookFileAbsent}
	}

	inspection := HookConfigInspection{
		State:         HookFileUserOnly,
		Current:       true,
		CoreInstalled: true,
	}
	inspection.Declared, err = declaredCodexEventsFromDocument(document)
	if err != nil {
		return HookConfigInspection{State: HookFileMalformed, Err: err}
	}
	for _, spec := range managedHookSpecs(ctx) {
		var groups []MatcherGroup
		if err := parseHookType(document.rawHooks, spec.event, &groups); err != nil {
			return HookConfigInspection{State: HookFileMalformed, Err: err}
		}
		installed := hasEntireHook(groups)
		if installed {
			inspection.State = HookFileEntire
		} else {
			inspection.Missing = append(inspection.Missing, spec.label)
			if spec.core {
				inspection.CoreInstalled = false
			}
		}
		if !managedHookIsCurrent(groups, spec.forms(), spec.timeout) {
			inspection.Current = false
		}
	}
	if inspection.State == HookFileUserOnly {
		inspection.Missing = nil
		inspection.Current = false
		inspection.CoreInstalled = false
	}
	return inspection
}

// hooksDocumentRoot opens the project root containing path and returns
// path's name inside it.
//
// path is always <project-root>/.codex/hooks.json — built that way by every
// caller from a resolved root — so the root is recovered by removing exactly
// that known suffix rather than by taking filepath.Dir. The difference matters:
// Dir() would anchor inside `.codex`, which is the component that needs
// containing. A path that does not have the expected shape is refused rather
// than opened somewhere else.
func hooksDocumentRoot(path string) (*os.Root, string, error) {
	name := filepath.Join(".codex", HooksFileName)
	if !strings.HasSuffix(path, string(filepath.Separator)+name) {
		return nil, "", fmt.Errorf("codex hooks path %q is not a .codex/%s", path, HooksFileName)
	}
	projectRoot := strings.TrimSuffix(path, string(filepath.Separator)+name)
	cfg, err := agent.OpenHookConfig(projectRoot, (&CodexAgent{}).HookConfigRelPath())
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller names the path it asked about
	}
	root, rootName := cfg.Root()
	return root, rootName, nil
}

func readHooksDocument(path string) (*hooksDocument, error) {
	document := &hooksDocument{
		topLevel: make(map[string]json.RawMessage),
		rawHooks: make(map[string]json.RawMessage),
	}
	// Anchored on the project root, with ".codex/hooks.json" as the name
	// inside it — not on filepath.Dir(path), which would put `.codex` ABOVE the
	// root and leave the containment covering only the final component. A root
	// is only as trustworthy as the directory it is opened on, and `.codex`
	// arrives with the checkout.
	root, name, err := hooksDocumentRoot(path)
	if errors.Is(err, os.ErrNotExist) {
		return document, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open Codex project directory for %q: %w", path, err)
	}
	file, err := osroot.OpenNoFollow(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return document, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open Codex hooks file %q: %w", path, err)
	}
	defer file.Close()

	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened Codex hooks file %q: %w", path, err)
	}
	if !opened.Mode().IsRegular() {
		return nil, fmt.Errorf("codex hooks path %q is not a regular file", path)
	}
	if opened.Size() > maxHooksFileBytes {
		return nil, fmt.Errorf("codex hooks file %q exceeds %d bytes", path, maxHooksFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxHooksFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Codex hooks file %q: %w", path, err)
	}
	if len(data) > maxHooksFileBytes {
		return nil, fmt.Errorf("codex hooks file %q exceeds %d bytes", path, maxHooksFileBytes)
	}
	return decodeHooksDocument(path, data)
}

// decodeHooksDocument parses hooks.json content read from path.
func decodeHooksDocument(path string, data []byte) (*hooksDocument, error) {
	document := &hooksDocument{
		topLevel: make(map[string]json.RawMessage),
		rawHooks: make(map[string]json.RawMessage),
		exists:   true,
	}
	where := "hooks.json"
	if path != "" {
		where = fmt.Sprintf("hooks.json %q", path)
	}
	if err := json.Unmarshal(data, &document.topLevel); err != nil {
		return nil, fmt.Errorf("failed to parse existing %s: %w", where, err)
	}
	if document.topLevel == nil {
		document.topLevel = make(map[string]json.RawMessage)
	}
	if hooksRaw, ok := document.topLevel["hooks"]; ok {
		if err := json.Unmarshal(hooksRaw, &document.rawHooks); err != nil {
			return nil, fmt.Errorf("failed to parse hooks in %s: %w", where, err)
		}
	}
	if document.rawHooks == nil {
		document.rawHooks = make(map[string]json.RawMessage)
	}
	return document, nil
}

func readHooksFileForMutation(cfg *agent.HookConfigFile) ([]byte, bool, error) {
	// Bounded before the read rather than measured after it, matching
	// readHooksDocument above. cfg.Read is an unbounded io.ReadAll, and
	// .codex/hooks.json arrives with the checkout, so a large committed file
	// was read into memory in full before the size was ever checked.
	root, name := cfg.Root()
	file, err := osroot.OpenNoFollow(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open Codex hooks file %q: %w", cfg.Path(), err)
	}
	defer file.Close()

	opened, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("inspect opened Codex hooks file %q: %w", cfg.Path(), err)
	}
	if !opened.Mode().IsRegular() {
		return nil, false, fmt.Errorf("codex hooks path %q is not a regular file", cfg.Path())
	}
	if opened.Size() > maxHooksFileBytes {
		return nil, false, fmt.Errorf("codex hooks file %q exceeds %d bytes", cfg.Path(), maxHooksFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxHooksFileBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read Codex hooks file %q: %w", cfg.Path(), err)
	}
	if len(data) > maxHooksFileBytes {
		return nil, false, fmt.Errorf("codex hooks file %q exceeds %d bytes", cfg.Path(), maxHooksFileBytes)
	}
	return data, true, nil
}

func hookFileStateForReadError(err error) HookFileState {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return HookFileMalformed
	}
	if strings.Contains(err.Error(), "failed to parse") {
		return HookFileMalformed
	}
	return HookFileUnavailable
}

func managedHookIsCurrent(groups []MatcherGroup, forms hookForms, timeoutSec int) bool {
	count := 0
	for _, group := range groups {
		for _, hook := range group.Hooks {
			if !isEntireHook(hook.Command) {
				continue
			}
			if hook.Command != forms.command || hook.CommandWindows != forms.commandWindows || hook.Timeout != timeoutSec {
				return false
			}
			count++
		}
	}
	return count == 1
}

// projectHookCommandPrefix starts every hook command in a project hooks.json.
const projectHookCommandPrefix = "entire hooks codex "

// mergeEntireHooks merges Entire's managed hooks, each written as formsFor(h),
// into a hooks.json document, keeping everything else in it. It returns the
// new document and how many events changed; 0 means nothing to write.
func mergeEntireHooks(existing []byte, exists, force bool, formsFor func(managedHook) hookForms) ([]byte, int, error) {
	topLevel, rawHooks := make(map[string]json.RawMessage), make(map[string]json.RawMessage)
	if exists {
		document, err := decodeHooksDocument("", existing)
		if err != nil {
			return nil, 0, err
		}
		topLevel, rawHooks = document.topLevel, document.rawHooks
	}
	count := 0
	updated := make([][]MatcherGroup, len(managedHooks))
	for i, h := range managedHooks {
		var groups []MatcherGroup
		if err := parseHookType(rawHooks, h.event, &groups); err != nil {
			return nil, 0, err
		}
		if force {
			groups = removeEntireHooks(groups)
		}
		if synced, changed := syncHookCommand(groups, formsFor(h), h.timeout); changed {
			groups = synced
			count++
		}
		updated[i] = groups
	}
	if count == 0 {
		return nil, 0, nil
	}
	for i, h := range managedHooks {
		marshalHookType(rawHooks, h.event, updated[i])
	}
	hooksJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to marshal hooks: %w", err)
	}
	topLevel["hooks"] = hooksJSON
	output, err := encodeHooksDocument(topLevel)
	if err != nil {
		return nil, 0, err
	}
	return output, count, nil
}

// encodeHooksDocument writes a hooks.json document out, indented. Every reader
// refuses a file over maxHooksFileBytes, and indenting alone can take a compact
// file past it (removing Entire's hooks included), so a document that only fits
// compact is written compact. One that does not fit even then is refused rather
// than written over a file Entire can still read.
func encodeHooksDocument(topLevel map[string]json.RawMessage) ([]byte, error) {
	output, err := jsonutil.MarshalIndentWithNewline(topLevel, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal hooks.json: %w", err)
	}
	if len(output) <= maxHooksFileBytes {
		return output, nil
	}
	compact, err := jsonutil.MarshalWithNoHTMLEscape(topLevel)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal hooks.json: %w", err)
	}
	compact = append(compact, '\n')
	if len(compact) <= maxHooksFileBytes {
		return compact, nil
	}
	return nil, fmt.Errorf("codex hooks file would exceed %d bytes once rewritten", maxHooksFileBytes)
}

// stripEntireHooks removes Entire's managed hooks from a hooks.json
// document, keeping everything else, and reports whether any were there.
func stripEntireHooks(data []byte) ([]byte, bool, error) {
	document, err := decodeHooksDocument("", data)
	if err != nil {
		return nil, false, err
	}
	topLevel, rawHooks := document.topLevel, document.rawHooks
	changed := false
	for _, h := range managedHooks {
		var groups []MatcherGroup
		if err := parseHookType(rawHooks, h.event, &groups); err != nil {
			return nil, false, err
		}
		if hasEntireHook(groups) {
			changed = true
		}
		marshalHookType(rawHooks, h.event, removeEntireHooks(groups))
	}
	if !changed {
		return nil, false, nil
	}
	if len(rawHooks) > 0 {
		hooksJSON, err := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
		if err != nil {
			return nil, false, fmt.Errorf("failed to marshal hooks: %w", err)
		}
		topLevel["hooks"] = hooksJSON
	} else {
		delete(topLevel, "hooks")
	}
	output, err := encodeHooksDocument(topLevel)
	if err != nil {
		return nil, false, err
	}
	return output, true, nil
}

// --- Helpers ---

func parseHookType(rawHooks map[string]json.RawMessage, hookType string, target *[]MatcherGroup) error {
	if data, ok := rawHooks[hookType]; ok {
		if err := json.Unmarshal(data, target); err != nil {
			return fmt.Errorf("failed to parse %s hooks: %w", hookType, err)
		}
	}
	return nil
}

func marshalHookType(rawHooks map[string]json.RawMessage, hookType string, groups []MatcherGroup) {
	if len(groups) == 0 {
		delete(rawHooks, hookType)
		return
	}
	data, err := jsonutil.MarshalWithNoHTMLEscape(groups)
	if err != nil {
		return
	}
	rawHooks[hookType] = data
}

// hookCommandExists reports whether the exact command is already configured
// with the timeout we want. The timeout is part of the match so an upgrade
// rewrites a hook installed by an older Entire with a different budget —
// notably SessionEnd, where a leftover 30s makes Codex print a clamping warning
// at every startup.
func hookCommandExists(groups []MatcherGroup, forms hookForms, timeoutSec int) bool {
	return containsHook(groups, func(e HookEntry) bool {
		return e.Command == forms.command && e.CommandWindows == forms.commandWindows && e.Timeout == timeoutSec
	})
}

// containsHook reports whether any handler in groups satisfies match.
func containsHook(groups []MatcherGroup, match func(HookEntry) bool) bool {
	for _, group := range groups {
		if slices.ContainsFunc(group.Hooks, match) {
			return true
		}
	}
	return false
}

// syncHookCommand ensures groups contains exactly the requested Entire hook and
// removes stale commands left by an older install.
func syncHookCommand(groups []MatcherGroup, forms hookForms, timeoutSec int) ([]MatcherGroup, bool) {
	groups, set := setCommandWindows(groups, forms, timeoutSec)
	groups, dropped := dropStaleEntireHooks(groups, forms, timeoutSec)
	if hookCommandExists(groups, forms, timeoutSec) {
		return groups, set || dropped
	}
	return addHook(groups, forms, timeoutSec), true
}

// setCommandWindows gives the wanted commandWindows, in place, to the first
// handler that runs forms.command with timeoutSec, such as one written before
// Entire wrote that field, when no handler has it yet. Codex keys a handler's
// approval on its slot in the file, so updating it where it stands, rather than
// dropping it and appending a new one, keeps the handlers after it in their
// slots. dropStaleEntireHooks then drops any other copy.
func setCommandWindows(groups []MatcherGroup, forms hookForms, timeoutSec int) ([]MatcherGroup, bool) {
	if hookCommandExists(groups, forms, timeoutSec) {
		return groups, false
	}
	for gi, group := range groups {
		for hi, hook := range group.Hooks {
			if hook.Command == forms.command && hook.Timeout == timeoutSec {
				result := slices.Clone(groups)
				result[gi].Hooks = slices.Clone(group.Hooks)
				result[gi].Hooks[hi].CommandWindows = forms.commandWindows
				return result, true
			}
		}
	}
	return groups, false
}

func dropStaleEntireHooks(groups []MatcherGroup, forms hookForms, timeoutSec int) ([]MatcherGroup, bool) {
	staleTimeout := func(e HookEntry) bool {
		return e.Command == forms.command && (e.Timeout != timeoutSec || e.CommandWindows != forms.commandWindows)
	}
	result := make([]MatcherGroup, 0, len(groups))
	dropped := false
	for _, group := range groups {
		kept, removed := agent.DropStaleManagedHooks(group.Hooks, hookEntryCommand, []string{forms.command})
		dropped = dropped || removed
		if slices.ContainsFunc(kept, staleTimeout) {
			kept = slices.DeleteFunc(slices.Clone(kept), staleTimeout)
			dropped = true
		}
		if len(kept) > 0 {
			group.Hooks = kept
			result = append(result, group)
		}
	}
	if !dropped {
		return groups, false
	}
	return result, true
}

func hookEntryCommand(e HookEntry) string { return e.Command }

func addHook(groups []MatcherGroup, forms hookForms, timeoutSec int) []MatcherGroup {
	entry := HookEntry{
		Type:           codexCommandHandlerType,
		Command:        forms.command,
		CommandWindows: forms.commandWindows,
		Timeout:        timeoutSec,
	}

	// Add to an existing group with null matcher, or create a new one
	for i, group := range groups {
		if group.Matcher == nil {
			groups[i].Hooks = append(groups[i].Hooks, entry)
			return groups
		}
	}
	return append(groups, MatcherGroup{
		Matcher: nil,
		Hooks:   []HookEntry{entry},
	})
}

func isEntireHook(command string) bool {
	return agent.IsManagedHookCommand(command)
}

func hasEntireHook(groups []MatcherGroup) bool {
	for _, group := range groups {
		for _, hook := range group.Hooks {
			if isEntireHook(hook.Command) {
				return true
			}
		}
	}
	return false
}

func removeEntireHooks(groups []MatcherGroup) []MatcherGroup {
	result := make([]MatcherGroup, 0, len(groups))
	for _, group := range groups {
		filtered := make([]HookEntry, 0, len(group.Hooks))
		for _, hook := range group.Hooks {
			if !isEntireHook(hook.Command) {
				filtered = append(filtered, hook)
			}
		}
		if len(filtered) > 0 {
			group.Hooks = filtered
			result = append(result, group)
		}
	}
	return result
}

// HookConfigRelPath implements agent.HookConfigLocator.
func (c *CodexAgent) HookConfigRelPath() string { return ".codex/" + HooksFileName }

// EntireHookCommands returns the exact commands Entire installs, by event, in
// both the sh and Windows wrappers. Callers must match whole commands.
func EntireHookCommands() map[string][]string {
	const cmdPrefix = "entire hooks codex "
	out := make(map[string][]string)
	for _, hook := range managedHooks {
		for _, windows := range []bool{false, true} {
			out[hook.event] = append(out[hook.event], hook.wrap(cmdPrefix+hook.verb, windows))
		}
	}
	return out
}
