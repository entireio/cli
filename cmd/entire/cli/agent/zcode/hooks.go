package zcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

var (
	_ agent.HookSupport   = (*ZCodeAgent)(nil)
	_ agent.HookFreshness = (*ZCodeAgent)(nil)
)

const (
	hookCommandPrefix        = "entire hooks zcode "
	captureHookTimeoutMs     = 30_000
	checkpointHookTimeoutMs  = 120_000
	subagentToolMatcher      = "Agent|Task"
	postToolUseHookMatcher   = "Write|Edit|ApplyPatch|Agent|Task"
	workspaceTrustCmdTimeout = 5 * time.Second
)

type managedHookSpec struct {
	event     string
	matcher   string
	verb      string
	timeoutMs int
}

var managedHookSpecs = []managedHookSpec{
	{event: EventSessionStart, matcher: "", verb: HookNameSessionStart, timeoutMs: captureHookTimeoutMs},
	{event: EventUserPromptSubmit, matcher: "", verb: HookNameUserPromptSubmit, timeoutMs: captureHookTimeoutMs},
	{event: EventPreToolUse, matcher: subagentToolMatcher, verb: HookNamePreToolUse, timeoutMs: captureHookTimeoutMs},
	{event: EventPostToolUse, matcher: postToolUseHookMatcher, verb: HookNamePostToolUse, timeoutMs: captureHookTimeoutMs},
	{event: EventStop, matcher: "", verb: HookNameStop, timeoutMs: checkpointHookTimeoutMs},
}

func wrapHookCommandForHost(verb string, windowsHost bool) string {
	cmd := hookCommandPrefix + verb
	if windowsHost {
		// ZCode executes type:"command" hooks via Node spawn(..., { shell: "cmd.exe" })
		// on Windows regardless of whether Git Bash is on PATH. The direct unquoted
		// cmd.exe body composes cleanly inside Node's outer `/d /s /c "..."` wrapper.
		return agent.WrapWindowsProductionSilentHookCommandDirect(cmd)
	}
	return agent.WrapProductionSilentHookCommand(cmd)
}

func (a *ZCodeAgent) hookConfig(ctx context.Context) (*agent.HookConfigFile, error) {
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		repoRoot = "."
	}
	return agent.OpenHookConfig(repoRoot, a.HookConfigRelPath()) //nolint:wrapcheck // HookConfigFile already names the file
}

// InstallHooks installs Entire's lifecycle hooks in .zcode/config.json while
// preserving all existing ZCode configuration fields and foreign hooks.
func (a *ZCodeAgent) InstallHooks(ctx context.Context, force bool) (int, error) {
	cfg, err := a.hookConfig(ctx)
	if err != nil {
		return 0, err
	}

	rawConfig, rawHooks, rawEvents, existed, err := readRawConfig(cfg)
	if err != nil {
		return 0, err
	}

	// Respect an explicit `"hooks": {"enabled": false}` opt-out when Entire hooks
	// are already installed and --force was not requested.
	if existed && !force && hooksExplicitlyDisabled(rawHooks) && eventsContainEntireHook(rawEvents) {
		return 0, nil
	}

	windowsHost := agent.HookHostIsWindows()
	added, modified, err := mergeManagedHooks(rawEvents, windowsHost, force)
	if err != nil {
		return 0, err
	}

	enabledSet := false
	if !hooksExplicitlyEnabled(rawHooks) {
		rawHooks["enabled"] = json.RawMessage("true")
		enabledSet = true
	}

	if added == 0 && !modified && !enabledSet {
		return 0, nil
	}

	eventsBytes, err := jsonutil.MarshalWithNoHTMLEscape(rawEvents)
	if err != nil {
		return 0, fmt.Errorf("marshal zcode hook events: %w", err)
	}
	rawHooks["events"] = eventsBytes

	hooksBytes, err := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
	if err != nil {
		return 0, fmt.Errorf("marshal zcode hooks block: %w", err)
	}
	rawConfig["hooks"] = hooksBytes

	out, err := jsonutil.MarshalIndentWithNewline(rawConfig, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("marshal zcode config.json: %w", err)
	}
	if err := cfg.Write(out, 0o600); err != nil {
		return 0, err //nolint:wrapcheck // HookConfigFile already names the file
	}
	return added, nil
}

// UninstallHooks removes Entire-managed hooks from .zcode/config.json while
// preserving all user configuration fields and non-Entire hooks.
func (a *ZCodeAgent) UninstallHooks(ctx context.Context) error {
	cfg, err := a.hookConfig(ctx)
	if err != nil {
		return err
	}

	rawConfig, rawHooks, rawEvents, existed, err := readRawConfig(cfg)
	if err != nil {
		return err
	}
	if !existed || len(rawEvents) == 0 {
		return nil
	}

	changed, err := stripAllManagedHooks(rawEvents)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}

	if len(rawEvents) == 0 {
		delete(rawHooks, "events")
		// If only `"enabled"` remained inside `"hooks"`, remove the empty `"hooks"` block.
		if len(rawHooks) == 0 || (len(rawHooks) == 1 && hasKey(rawHooks, "enabled")) {
			delete(rawConfig, "hooks")
		} else {
			hooksBytes, marshalErr := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
			if marshalErr != nil {
				return fmt.Errorf("marshal zcode hooks block: %w", marshalErr)
			}
			rawConfig["hooks"] = hooksBytes
		}
	} else {
		eventsBytes, marshalErr := jsonutil.MarshalWithNoHTMLEscape(rawEvents)
		if marshalErr != nil {
			return fmt.Errorf("marshal zcode hook events: %w", marshalErr)
		}
		rawHooks["events"] = eventsBytes
		hooksBytes, marshalErr := jsonutil.MarshalWithNoHTMLEscape(rawHooks)
		if marshalErr != nil {
			return fmt.Errorf("marshal zcode hooks block: %w", marshalErr)
		}
		rawConfig["hooks"] = hooksBytes
	}

	out, err := jsonutil.MarshalIndentWithNewline(rawConfig, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal zcode config.json: %w", err)
	}
	return cfg.Write(out, 0o600) //nolint:wrapcheck // HookConfigFile already names the file
}

// AreHooksInstalled reports whether any Entire-managed hook is present in .zcode/config.json.
func (a *ZCodeAgent) AreHooksInstalled(ctx context.Context) (bool, error) {
	cfg, err := a.hookConfig(ctx)
	if err != nil {
		return false, err
	}
	_, _, rawEvents, existed, err := readRawConfig(cfg)
	if err != nil {
		return false, err
	}
	if !existed {
		return false, nil
	}
	return eventsContainEntireHook(rawEvents), nil
}

// HooksDisabled reports whether Entire's hooks are present in .zcode/config.json
// while `"hooks": {"enabled": false}` switches hooks off.
func (a *ZCodeAgent) HooksDisabled(ctx context.Context) (bool, error) {
	cfg, err := a.hookConfig(ctx)
	if err != nil {
		return false, err
	}
	_, rawHooks, rawEvents, existed, err := readRawConfig(cfg)
	if err != nil || !existed {
		return false, err
	}
	if !eventsContainEntireHook(rawEvents) {
		return false, nil
	}
	return hooksExplicitlyDisabled(rawHooks), nil
}

// CheckHookConfig implements agent.HookFreshness.
func (a *ZCodeAgent) CheckHookConfig(ctx context.Context) agent.HookConfigState {
	cfg, err := a.hookConfig(ctx)
	if err != nil {
		return agent.HooksAbsent
	}
	_, rawHooks, rawEvents, existed, err := readRawConfig(cfg)
	if err != nil || !existed || !eventsContainEntireHook(rawEvents) {
		return agent.HooksAbsent
	}
	if hooksExplicitlyDisabled(rawHooks) {
		return agent.HooksCurrent
	}

	windowsHost := agent.HookHostIsWindows()
	otherHostCmds := expectedCommandsForHost(!windowsHost)
	for _, cmd := range collectManagedCommands(rawEvents) {
		if slices.Contains(otherHostCmds, cmd) {
			return agent.HooksForOtherHost
		}
	}

	if !hooksExplicitlyEnabled(rawHooks) {
		return agent.HooksOutdated
	}

	if !managedEventsAreCurrent(rawEvents, windowsHost) {
		return agent.HooksOutdated
	}
	return agent.HooksCurrent
}

func readRawConfig(cfg *agent.HookConfigFile) (
	rawConfig, rawHooks, rawEvents map[string]json.RawMessage,
	existed bool,
	err error,
) {
	rawConfig = make(map[string]json.RawMessage)
	rawHooks = make(map[string]json.RawMessage)
	rawEvents = make(map[string]json.RawMessage)

	data, readErr := cfg.Read()
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return rawConfig, rawHooks, rawEvents, false, nil
		}
		return nil, nil, nil, false, readErr //nolint:wrapcheck // HookConfigFile names the file
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return rawConfig, rawHooks, rawEvents, true, nil
	}
	if err := json.Unmarshal(data, &rawConfig); err != nil {
		return nil, nil, nil, true, fmt.Errorf("failed to parse %s: %w", cfg.Path(), err)
	}
	if hooksRaw, ok := rawConfig["hooks"]; ok && len(bytes.TrimSpace(hooksRaw)) > 0 && !bytes.Equal(bytes.TrimSpace(hooksRaw), []byte("null")) {
		if err := json.Unmarshal(hooksRaw, &rawHooks); err != nil {
			return nil, nil, nil, true, fmt.Errorf("failed to parse hooks in %s: %w", cfg.Path(), err)
		}
		if eventsRaw, ok := rawHooks["events"]; ok && len(bytes.TrimSpace(eventsRaw)) > 0 && !bytes.Equal(bytes.TrimSpace(eventsRaw), []byte("null")) {
			if err := json.Unmarshal(eventsRaw, &rawEvents); err != nil {
				return nil, nil, nil, true, fmt.Errorf("failed to parse hooks.events in %s: %w", cfg.Path(), err)
			}
		}
	}
	return rawConfig, rawHooks, rawEvents, true, nil
}

func hooksExplicitlyEnabled(rawHooks map[string]json.RawMessage) bool {
	raw, ok := rawHooks["enabled"]
	if !ok {
		return false
	}
	var enabled bool
	return json.Unmarshal(raw, &enabled) == nil && enabled
}

func hooksExplicitlyDisabled(rawHooks map[string]json.RawMessage) bool {
	raw, ok := rawHooks["enabled"]
	if !ok {
		return false
	}
	var enabled bool
	return json.Unmarshal(raw, &enabled) == nil && !enabled
}

func hasKey(m map[string]json.RawMessage, k string) bool {
	_, ok := m[k]
	return ok
}

func commandOfRawHook(entry map[string]json.RawMessage) string {
	raw, ok := entry["command"]
	if !ok {
		return ""
	}
	var cmd string
	if err := json.Unmarshal(raw, &cmd); err != nil {
		return ""
	}
	return cmd
}

func timeoutMsOfRawHook(entry map[string]json.RawMessage) int {
	raw, ok := entry["timeoutMs"]
	if !ok {
		return 0
	}
	var ms int
	if err := json.Unmarshal(raw, &ms); err != nil {
		return 0
	}
	return ms
}

func eventsContainEntireHook(rawEvents map[string]json.RawMessage) bool {
	return len(collectManagedCommands(rawEvents)) > 0
}

func collectManagedCommands(rawEvents map[string]json.RawMessage) []string {
	var cmds []string
	for _, rawList := range rawEvents {
		var matchers []HookMatcher
		if err := json.Unmarshal(rawList, &matchers); err != nil {
			continue
		}
		for _, m := range matchers {
			for _, h := range m.Hooks {
				if cmd := commandOfRawHook(h); agent.IsManagedHookCommand(cmd) {
					cmds = append(cmds, cmd)
				}
			}
		}
	}
	return cmds
}

func expectedCommandsForHost(windowsHost bool) []string {
	cmds := make([]string, 0, len(managedHookSpecs))
	for _, spec := range managedHookSpecs {
		cmds = append(cmds, wrapHookCommandForHost(spec.verb, windowsHost))
	}
	return cmds
}

func wantedSpecsByEvent() map[string][]managedHookSpec {
	wanted := make(map[string][]managedHookSpec, len(managedHookSpecs))
	for _, spec := range managedHookSpecs {
		wanted[spec.event] = append(wanted[spec.event], spec)
	}
	return wanted
}

func mergeManagedHooks(rawEvents map[string]json.RawMessage, windowsHost, force bool) (added int, modified bool, err error) {
	pruned, err := pruneStaleManagedHooks(rawEvents, wantedSpecsByEvent(), windowsHost, force)
	if err != nil {
		return 0, false, err
	}
	modified = pruned

	for _, spec := range managedHookSpecs {
		specAdded, specModified, err := ensureManagedHookSpec(rawEvents, spec, windowsHost)
		if err != nil {
			return 0, false, err
		}
		if specAdded {
			added++
		}
		if specModified {
			modified = true
		}
	}
	return added, modified, nil
}

func pruneStaleManagedHooks(rawEvents map[string]json.RawMessage, wantedByEvent map[string][]managedHookSpec, windowsHost, force bool) (bool, error) {
	modified := false
	for eventName, rawList := range rawEvents {
		var matchers []HookMatcher
		if err := json.Unmarshal(rawList, &matchers); err != nil {
			return false, fmt.Errorf("failed to parse hooks.events.%s: %w", eventName, err)
		}
		prunedMatchers, eventChanged := pruneEventMatchers(matchers, wantedByEvent[eventName], windowsHost, force)
		if !eventChanged {
			continue
		}
		modified = true
		if err := storeOrDeleteEventMatchers(rawEvents, eventName, prunedMatchers); err != nil {
			return false, err
		}
	}
	return modified, nil
}

func pruneEventMatchers(matchers []HookMatcher, specs []managedHookSpec, windowsHost, force bool) ([]HookMatcher, bool) {
	var wantCmds []string
	if !force {
		for _, s := range specs {
			wantCmds = append(wantCmds, wrapHookCommandForHost(s.verb, windowsHost))
		}
	}
	pruned := make([]HookMatcher, 0, len(matchers))
	changed := false
	for _, m := range matchers {
		kept, dropped := agent.DropStaleManagedHooks(m.Hooks, commandOfRawHook, wantCmds)
		if dropped {
			changed = true
		}
		filtered, wrongMatcherDropped := dropMismatchedMatcherHooks(kept, specs, m.Matcher, windowsHost)
		if wrongMatcherDropped {
			changed = true
		}
		if len(filtered) > 0 {
			m.Hooks = filtered
			pruned = append(pruned, m)
		} else if len(m.Hooks) > 0 {
			changed = true
		}
	}
	return pruned, changed
}

func dropMismatchedMatcherHooks(hooks []map[string]json.RawMessage, specs []managedHookSpec, matcher string, windowsHost bool) ([]map[string]json.RawMessage, bool) {
	filtered := make([]map[string]json.RawMessage, 0, len(hooks))
	dropped := false
	for _, h := range hooks {
		cmd := commandOfRawHook(h)
		if agent.IsManagedHookCommand(cmd) && !matcherAllowedForCommand(specs, matcher, cmd, windowsHost) {
			dropped = true
			continue
		}
		filtered = append(filtered, h)
	}
	return filtered, dropped
}

func storeOrDeleteEventMatchers(rawEvents map[string]json.RawMessage, eventName string, matchers []HookMatcher) error {
	if len(matchers) == 0 {
		delete(rawEvents, eventName)
		return nil
	}
	b, err := jsonutil.MarshalWithNoHTMLEscape(matchers)
	if err != nil {
		return fmt.Errorf("marshal hooks.events.%s: %w", eventName, err)
	}
	rawEvents[eventName] = b
	return nil
}

func ensureManagedHookSpec(rawEvents map[string]json.RawMessage, spec managedHookSpec, windowsHost bool) (added, modified bool, err error) {
	wantCmd := wrapHookCommandForHost(spec.verb, windowsHost)
	var matchers []HookMatcher
	if rawList, ok := rawEvents[spec.event]; ok {
		if err := json.Unmarshal(rawList, &matchers); err != nil {
			return false, false, fmt.Errorf("failed to parse hooks.events.%s: %w", spec.event, err)
		}
	}

	if found, patched := patchExistingManagedHook(matchers, spec, wantCmd); found {
		if patched {
			if err := storeOrDeleteEventMatchers(rawEvents, spec.event, matchers); err != nil {
				return false, false, err
			}
		}
		return false, patched, nil
	}

	entryMap, err := marshalCommandEntry(HookCommandEntry{
		Type:      hookTypeCommand,
		Command:   wantCmd,
		TimeoutMs: spec.timeoutMs,
	})
	if err != nil {
		return false, false, err
	}
	matchers = appendHookToMatcher(matchers, spec.matcher, entryMap)
	if err := storeOrDeleteEventMatchers(rawEvents, spec.event, matchers); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func patchExistingManagedHook(matchers []HookMatcher, spec managedHookSpec, wantCmd string) (found, patched bool) {
	for mIdx := range matchers {
		if matchers[mIdx].Matcher != spec.matcher {
			continue
		}
		for hIdx := range matchers[mIdx].Hooks {
			if commandOfRawHook(matchers[mIdx].Hooks[hIdx]) != wantCmd {
				continue
			}
			if timeoutMsOfRawHook(matchers[mIdx].Hooks[hIdx]) == 0 && spec.timeoutMs > 0 {
				matchers[mIdx].Hooks[hIdx]["timeoutMs"] = json.RawMessage(strconv.Itoa(spec.timeoutMs))
				return true, true
			}
			return true, false
		}
	}
	return false, false
}

func appendHookToMatcher(matchers []HookMatcher, matcher string, entry map[string]json.RawMessage) []HookMatcher {
	for mIdx := range matchers {
		if matchers[mIdx].Matcher == matcher {
			matchers[mIdx].Hooks = append(matchers[mIdx].Hooks, entry)
			return matchers
		}
	}
	return append(matchers, HookMatcher{
		Matcher: matcher,
		Hooks:   []map[string]json.RawMessage{entry},
	})
}

func matcherAllowedForCommand(specs []managedHookSpec, matcher, cmd string, windowsHost bool) bool {
	for _, s := range specs {
		if wrapHookCommandForHost(s.verb, windowsHost) == cmd && s.matcher == matcher {
			return true
		}
	}
	return false
}

func marshalCommandEntry(entry HookCommandEntry) (map[string]json.RawMessage, error) {
	b, err := jsonutil.MarshalWithNoHTMLEscape(entry)
	if err != nil {
		return nil, fmt.Errorf("marshal zcode hook entry: %w", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("unmarshal zcode hook entry: %w", err)
	}
	return m, nil
}

func stripAllManagedHooks(rawEvents map[string]json.RawMessage) (bool, error) {
	changed := false
	for eventName, rawList := range rawEvents {
		var matchers []HookMatcher
		if err := json.Unmarshal(rawList, &matchers); err != nil {
			return false, fmt.Errorf("failed to parse hooks.events.%s: %w", eventName, err)
		}
		keptMatchers := make([]HookMatcher, 0, len(matchers))
		eventChanged := false
		for _, m := range matchers {
			keptHooks, dropped := agent.DropStaleManagedHooks(m.Hooks, commandOfRawHook, nil)
			if dropped {
				eventChanged = true
			}
			if len(keptHooks) > 0 {
				m.Hooks = keptHooks
				keptMatchers = append(keptMatchers, m)
			} else if len(m.Hooks) > 0 {
				eventChanged = true
			}
		}
		if eventChanged {
			changed = true
			if len(keptMatchers) == 0 {
				delete(rawEvents, eventName)
			} else {
				b, marshalErr := jsonutil.MarshalWithNoHTMLEscape(keptMatchers)
				if marshalErr != nil {
					return false, fmt.Errorf("marshal hooks.events.%s: %w", eventName, marshalErr)
				}
				rawEvents[eventName] = b
			}
		}
	}
	return changed, nil
}

func managedEventsAreCurrent(rawEvents map[string]json.RawMessage, windowsHost bool) bool {
	if !noUnexpectedManagedHooks(rawEvents, wantedSpecsByEvent(), windowsHost) {
		return false
	}
	for _, spec := range managedHookSpecs {
		if !eventHasCurrentSpec(rawEvents, spec, windowsHost) {
			return false
		}
	}
	return true
}

func noUnexpectedManagedHooks(rawEvents map[string]json.RawMessage, wantedByEvent map[string][]managedHookSpec, windowsHost bool) bool {
	for eventName, rawList := range rawEvents {
		var matchers []HookMatcher
		if err := json.Unmarshal(rawList, &matchers); err != nil {
			return false
		}
		if !matchersContainOnlyValidManagedHooks(matchers, wantedByEvent[eventName], windowsHost) {
			return false
		}
	}
	return true
}

func matchersContainOnlyValidManagedHooks(matchers []HookMatcher, specs []managedHookSpec, windowsHost bool) bool {
	for _, m := range matchers {
		for _, h := range m.Hooks {
			cmd := commandOfRawHook(h)
			if !agent.IsManagedHookCommand(cmd) {
				continue
			}
			if !matcherAllowedForCommand(specs, m.Matcher, cmd, windowsHost) || timeoutMsOfRawHook(h) <= 0 {
				return false
			}
		}
	}
	return true
}

func eventHasCurrentSpec(rawEvents map[string]json.RawMessage, spec managedHookSpec, windowsHost bool) bool {
	rawList, ok := rawEvents[spec.event]
	if !ok {
		return false
	}
	var matchers []HookMatcher
	if err := json.Unmarshal(rawList, &matchers); err != nil {
		return false
	}
	wantCmd := wrapHookCommandForHost(spec.verb, windowsHost)
	for _, m := range matchers {
		if m.Matcher != spec.matcher {
			continue
		}
		for _, h := range m.Hooks {
			if commandOfRawHook(h) == wantCmd && timeoutMsOfRawHook(h) > 0 {
				return true
			}
		}
	}
	return false
}

// WorkspaceTrustStatus decodes `zcode hooks trust status --workspace <path> --json`.
type WorkspaceTrustStatus struct {
	WorkspacePath     string `json:"workspacePath"`
	WorkspaceIdentity string `json:"workspaceIdentity"`
	BundleDigest      string `json:"bundleDigest"`
	ReasonCode        string `json:"reasonCode"`
}

// IsTrusted reports whether ZCode's persistent trust store has approved the current bundle.
func (s *WorkspaceTrustStatus) IsTrusted() bool {
	return s != nil && s.ReasonCode == "workspace_hooks_trusted_persistent"
}

// InspectWorkspaceTrust queries `zcode hooks trust status --workspace <repoRoot> --json`
// read-only when the `zcode` binary is on PATH.
func InspectWorkspaceTrust(ctx context.Context, workspacePath string) (*WorkspaceTrustStatus, error) {
	zcodeBin, err := exec.LookPath("zcode")
	if err != nil {
		return nil, fmt.Errorf("lookup zcode binary: %w", err)
	}
	tctx, cancel := context.WithTimeout(ctx, workspaceTrustCmdTimeout)
	defer cancel()

	cmd := exec.CommandContext(tctx, zcodeBin, "hooks", "trust", "status", "--workspace", workspacePath, "--json")
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("zcode hooks trust status: %w (%s)", err, detail)
		}
		return nil, fmt.Errorf("zcode hooks trust status: %w", err)
	}
	var status WorkspaceTrustStatus
	if err := json.Unmarshal(stdout.Bytes(), &status); err != nil {
		return nil, fmt.Errorf("parse zcode hooks trust status: %w", err)
	}
	return &status, nil
}
