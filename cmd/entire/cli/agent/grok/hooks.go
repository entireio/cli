package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// Hook verbs. These become subcommands under `entire hooks grok`.
const (
	HookNameSessionStart     = "session-start"
	HookNameSessionEnd       = "session-end"
	HookNameUserPromptSubmit = "user-prompt-submit"
	HookNameStop             = "stop"
	HookNameStopCancelled    = "stop-cancelled"
	HookNameStopFailure      = "stop-failure"
	HookNamePreCompact       = "pre-compact"
	HookNameSubagentStart    = "subagent-start"
	HookNameSubagentStop     = "subagent-stop"
	HookNamePostToolUse      = "post-tool-use"
)

// projectHookCommandPrefix starts every hook command in the project file.
const projectHookCommandPrefix = "entire hooks grok "

// hooksFileName is Entire's own file in a Grok hooks directory. Grok loads
// every *.json there.
const hooksFileName = "entire.json"

// grokEventForHook maps an Entire hook verb to the PascalCase event name Grok
// expects as a config key. The stdin payload spells the same event in
// snake_case; see types.go.
var grokEventForHook = map[string]string{
	HookNameSessionStart:     "SessionStart",
	HookNameSessionEnd:       "SessionEnd",
	HookNameUserPromptSubmit: "UserPromptSubmit",
	HookNameStop:             "Stop",
	HookNameStopCancelled:    "StopCancelled",
	HookNameStopFailure:      "StopFailure",
	HookNamePreCompact:       "PreCompact",
	HookNameSubagentStart:    "SubagentStart",
	HookNameSubagentStop:     "SubagentStop",
	HookNamePostToolUse:      "PostToolUse",
}

// hookInstallOrder is the order Entire's hooks are installed in.
var hookInstallOrder = []string{
	HookNameSessionStart,
	HookNameUserPromptSubmit,
	HookNamePostToolUse,
	HookNameStop,
	HookNameStopCancelled,
	HookNameStopFailure,
	HookNameSubagentStart,
	HookNameSubagentStop,
	HookNamePreCompact,
	HookNameSessionEnd,
}

// hookTimeoutSeconds bounds the non-gate hooks. Grok defaults those to 5s,
// which is tight for a cold `entire` invocation on a large repo, so ask for
// more.
const hookTimeoutSeconds = 30

// turnEndTimeoutSeconds is the budget for hooks that end a turn.
//
// Turn end is where the expensive work happens — redaction, condensation, the
// checkpoint write — and on a large repo it can exceed any short bound. Grok
// fails open on timeout, so a budget that is too small does not surface an
// error: the checkpoint is simply dropped. 600s matches what Grok already
// allows its own blocking gates.
const turnEndTimeoutSeconds = 600

// hookTimeout returns the timeout to write for a verb. Zero means "omit the
// field", leaving Grok's own default in place.
//
// Three tiers, because Grok's defaults are not uniform:
//
//   - Stop and SubagentStop are blocking gates Grok already defaults to 600s.
//     Writing anything here would only lower that, so the field is omitted.
//   - StopCancelled and StopFailure end a turn too — they map to TurnEnd and
//     run the identical checkpoint path — but Grok treats them as ordinary
//     events with a 5s default, so they need the long budget stated
//     explicitly. Omitting it would leave them at 5s, which is worse than the
//     30s this originally shipped with.
//   - Everything else is observational and comfortably fits the shorter bound.
func hookTimeout(verb string) int {
	switch verb {
	case HookNameStop, HookNameSubagentStop:
		return 0
	case HookNameStopCancelled, HookNameStopFailure:
		return turnEndTimeoutSeconds
	default:
		return hookTimeoutSeconds
	}
}

// HookNames returns the hook verbs Grok supports.
func (g *GrokAgent) HookNames() []string {
	out := make([]string, len(hookInstallOrder))
	copy(out, hookInstallOrder)
	return out
}

// GetSupportedHooks returns the hook types Grok supports.
func (g *GrokAgent) GetSupportedHooks() []agent.HookType {
	return []agent.HookType{
		agent.HookSessionStart,
		agent.HookSessionEnd,
		agent.HookUserPromptSubmit,
		agent.HookStop,
		agent.HookPostToolUse,
	}
}

// HookConfigRelPath implements agent.HookConfigLocator.
func (g *GrokAgent) HookConfigRelPath() string { return ".grok/hooks/" + hooksFileName }

// hooksConfig returns .grok/hooks/entire.json for the current worktree, opened
// through the worktree's root so a checked-in `.grok` symlink is never followed.
func hooksConfig(ctx context.Context) (*agent.HookConfigFile, error) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		//nolint:forbidigo // explicit fallback when WorktreeRoot fails (tests outside a repo)
		root, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve repo root: %w", err)
		}
	}
	return agent.OpenHookConfig(root, (&GrokAgent{}).HookConfigRelPath()) //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
}

// hookGroup is one matcher group. Fields Entire does not write are kept.
type hookGroup map[string]json.RawMessage

// hookFile is a parsed hooks file, everything Entire does not own kept as is.
type hookFile struct {
	doc    map[string]json.RawMessage
	events map[string][]hookGroup
}

func parseHookFile(data []byte) (hookFile, error) {
	f := hookFile{doc: map[string]json.RawMessage{}, events: map[string][]hookGroup{}}
	if len(bytes.TrimSpace(data)) == 0 {
		return f, nil
	}
	if err := json.Unmarshal(data, &f.doc); err != nil {
		return f, fmt.Errorf("parse Grok hooks: %w", err)
	}
	if raw, ok := f.doc["hooks"]; ok {
		if err := json.Unmarshal(raw, &f.events); err != nil {
			return f, fmt.Errorf("parse Grok hooks: %w", err)
		}
	}
	// JSON null leaves a nil map, which cannot be written to.
	if f.doc == nil {
		f.doc = map[string]json.RawMessage{}
	}
	if f.events == nil {
		f.events = map[string][]hookGroup{}
	}
	return f, nil
}

func (f hookFile) encode() ([]byte, error) {
	events, err := jsonutil.MarshalWithNoHTMLEscape(f.events)
	if err != nil {
		return nil, fmt.Errorf("encode Grok hooks: %w", err)
	}
	f.doc["hooks"] = events
	out, err := jsonutil.MarshalIndentWithNewline(f.doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode Grok hooks: %w", err)
	}
	return out, nil
}

// holdsNothing reports a file with nothing in it but empty hooks.
func (f hookFile) holdsNothing() bool {
	return len(f.events) == 0 && (len(f.doc) == 0 || len(f.doc) == 1 && f.doc["hooks"] != nil)
}

// isEntireCommand reports whether Entire wrote command, this CLI or the
// external entire-agent-grok plugin, whose wrapper names entire by absolute
// path.
func isEntireCommand(command string) bool {
	return agent.IsManagedHookCommand(command) ||
		strings.HasPrefix(command, "sh -c 'if command -v ") && strings.Contains(command, " hooks grok ")
}

// commands splits a group's hooks into Entire's commands and the other hooks.
func (g hookGroup) commands() (entire []string, others []json.RawMessage) {
	var hooks []json.RawMessage
	if json.Unmarshal(g["hooks"], &hooks) != nil {
		return nil, nil
	}
	for _, raw := range hooks {
		var hook struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &hook) == nil && isEntireCommand(hook.Command) {
			entire = append(entire, hook.Command)
		} else {
			others = append(others, raw)
		}
	}
	return entire, others
}

func (f hookFile) hasEntireHooks() bool {
	for _, groups := range f.events {
		for _, group := range groups {
			if entire, _ := group.commands(); len(entire) > 0 {
				return true
			}
		}
	}
	return false
}

// strip removes Entire's hooks from event and reports whether there were any.
func (f hookFile) strip(event string) (bool, error) {
	changed := false
	kept := []hookGroup{}
	for _, group := range f.events[event] {
		entire, others := group.commands()
		if len(entire) == 0 {
			kept = append(kept, group)
			continue
		}
		changed = true
		if len(others) == 0 {
			continue
		}
		raw, err := jsonutil.MarshalWithNoHTMLEscape(others)
		if err != nil {
			return false, fmt.Errorf("encode Grok hooks: %w", err)
		}
		group["hooks"] = raw
		kept = append(kept, group)
	}
	if changed {
		f.events[event] = kept
	}
	if len(f.events[event]) == 0 {
		delete(f.events, event)
	}
	return changed, nil
}

// entireGroup is the group Entire installs for verb.
func entireGroup(verb, command string) (hookGroup, error) {
	hook := map[string]any{"type": "command", "command": command}
	if timeout := hookTimeout(verb); timeout > 0 {
		hook["timeout"] = timeout
	}
	raw, err := jsonutil.MarshalWithNoHTMLEscape([]any{hook})
	if err != nil {
		return nil, fmt.Errorf("encode Grok hooks: %w", err)
	}
	return hookGroup{"hooks": raw}, nil
}

// mergeHooks returns data with exactly Entire's current hooks in it, and how
// many events that changed. Everything the user added is kept.
func mergeHooks(data []byte, commandFor func(verb string) string) ([]byte, int, error) {
	f, err := parseHookFile(data)
	if err != nil {
		return nil, 0, err
	}
	changed := 0
	current := map[string]bool{}
	for _, verb := range hookInstallOrder {
		event := grokEventForHook[verb]
		current[event] = true
		want, err := entireGroup(verb, commandFor(verb))
		if err != nil {
			return nil, 0, err
		}
		if f.hasOnly(event, want) {
			continue
		}
		if _, err := f.strip(event); err != nil {
			return nil, 0, err
		}
		f.events[event] = append(f.events[event], want)
		changed++
	}
	// Events only the external plugin hooked.
	for event := range f.events {
		if current[event] {
			continue
		}
		stripped, err := f.strip(event)
		if err != nil {
			return nil, 0, err
		}
		if stripped {
			changed++
		}
	}
	if changed == 0 {
		return data, 0, nil
	}
	out, err := f.encode()
	return out, changed, err
}

// hasOnly reports whether want is Entire's only group for event.
func (f hookFile) hasOnly(event string, want hookGroup) bool {
	found := 0
	for _, group := range f.events[event] {
		entire, _ := group.commands()
		if len(entire) == 0 {
			continue
		}
		if len(group) != len(want) || !sameJSON(group["hooks"], want["hooks"]) {
			return false
		}
		found++
	}
	return found == 1
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// stripHooks returns data without Entire's hooks and whether that changed it.
func stripHooks(data []byte) (hookFile, bool, error) {
	f, err := parseHookFile(data)
	if err != nil {
		return f, false, err
	}
	changed := false
	for event := range f.events {
		stripped, err := f.strip(event)
		if err != nil {
			return f, false, err
		}
		changed = changed || stripped
	}
	return f, changed, nil
}

// projectHookCommand builds the project file's command for verb.
func projectHookCommand(windows bool) func(string) string {
	return func(verb string) string {
		return agent.WrapProductionSilentHookCommandForOS(projectHookCommandPrefix+verb, windows)
	}
}

// InstallHooks merges Entire's hooks into .grok/hooks/entire.json, replacing
// ones an older CLI or the external entire-agent-grok plugin wrote. It returns
// the number of events changed. Current hooks are always rewritten to match, so
// force has nothing to add.
func (g *GrokAgent) InstallHooks(ctx context.Context, _ bool) (int, error) {
	cfg, err := hooksConfig(ctx)
	if err != nil {
		return 0, err
	}
	data, err := cfg.Read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read %s: %w", cfg.Path(), err)
	}
	out, changed, err := mergeHooks(data, projectHookCommand(agent.UseWindowsProductionHooks(ctx)))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", cfg.Path(), err)
	}
	if changed == 0 {
		return 0, nil
	}
	// 0644 because the file is meant to be committed.
	if err := cfg.Write(out, 0o644); err != nil {
		return 0, err //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
	}
	return changed, nil
}

// UninstallHooks removes Entire's hooks, and the file when nothing else is in
// it.
func (g *GrokAgent) UninstallHooks(ctx context.Context) error {
	cfg, err := hooksConfig(ctx)
	if err != nil {
		return err
	}
	data, err := cfg.Read()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", cfg.Path(), err)
	}
	f, changed, err := stripHooks(data)
	if err != nil {
		return fmt.Errorf("%s: %w", cfg.Path(), err)
	}
	if !changed {
		return nil
	}
	if f.holdsNothing() {
		return cfg.Remove() //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
	}
	out, err := f.encode()
	if err != nil {
		return err
	}
	return cfg.Write(out, 0o644) //nolint:wrapcheck // agent.HookConfigFile already names the file in its error
}

// AreHooksInstalled reports whether the project file has any of Entire's hooks.
// A file that cannot be read or parsed is an error: "unknown", not "none".
func (g *GrokAgent) AreHooksInstalled(ctx context.Context) (bool, error) {
	cfg, err := hooksConfig(ctx)
	if err != nil {
		return false, err
	}
	data, err := cfg.Read()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", cfg.Path(), err)
	}
	f, err := parseHookFile(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", cfg.Path(), err)
	}
	return f.hasEntireHooks(), nil
}

// CheckHookConfig implements agent.HookFreshness. Grok's hooks fail open, so
// nothing else shows that a committed file has gone stale.
func (g *GrokAgent) CheckHookConfig(ctx context.Context) agent.HookConfigState {
	if installed, err := g.AreHooksInstalled(ctx); err != nil || !installed {
		return agent.HooksAbsent
	}
	cfg, err := hooksConfig(ctx)
	if err != nil {
		return agent.HooksAbsent
	}
	data, err := cfg.Read()
	if err != nil {
		return agent.HooksAbsent
	}
	windows := agent.UseWindowsProductionHooks(ctx)
	if _, changed, err := mergeHooks(data, projectHookCommand(windows)); err == nil && changed == 0 {
		return agent.HooksCurrent
	}
	if _, changed, err := mergeHooks(data, projectHookCommand(!windows)); err == nil && changed == 0 {
		return agent.HooksForOtherHost
	}
	return agent.HooksOutdated
}
