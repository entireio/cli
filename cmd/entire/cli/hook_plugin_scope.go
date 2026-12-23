package cli

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"

	"github.com/spf13/cobra"
)

// A hook command from an agent's own plugin (Claude Code's `entire` plugin)
// carries --scope=user/plugin-v<N>. It is user scope for every user-scope
// behaviour, so CLIs that predate the plugin scope step aside for a project
// install as they do for user-level hooks. This CLI also lets the agent
// decide, from the hook payload, whether the user-level hooks will handle the
// event instead (agent.PluginCopySuperseder).

// hookScopeIsPlugin reports whether a --scope value marks a hook command from
// the agent's plugin.
func hookScopeIsPlugin(value string) bool {
	return strings.HasPrefix(value, claudecode.PluginScopePrefix)
}

// hookScopeValue is the hook command's --scope value, "" when it has none.
func hookScopeValue(cmd *cobra.Command) string {
	flag := cmd.Flag(hooksScopeFlag)
	if flag == nil {
		return ""
	}
	return flag.Value.String()
}

// pluginScopePayloadKey caches the plugin-scope hook payload for the rest of
// the command: preparePluginScopeHook reads stdin once and hands the same
// bytes to the step-aside decision and to the event parser.
type pluginScopePayloadKey struct{}

// preparePluginScopeHook runs first for a plugin-scope hook, before the
// set-up gate: it buffers the payload, and for an agent with plugin capture
// (agent.PluginCaptureReporter) notes that the plugin ran, in every directory
// the plugin fires in, enabled or not, so `entire enable --global` and doctor
// can tell whether the plugin is installed. A failed note never fails the
// hook. No-op for any other scope, and after its first run in a command.
func preparePluginScopeHook(cmd *cobra.Command, agentName types.AgentName) {
	if !hookScopeIsPlugin(hookScopeValue(cmd)) {
		return
	}
	if _, done := cmd.Context().Value(pluginScopePayloadKey{}).([]byte); done {
		return
	}
	pluginScopePayload(cmd)
	recordPluginRun(cmd.Context(), agentName)
}

// pluginScopePayload returns the hook payload, reading it from stdin on the
// first call and re-feeding stdin, so ParseHookEvent still reads it.
func pluginScopePayload(cmd *cobra.Command) []byte {
	if cached, ok := cmd.Context().Value(pluginScopePayloadKey{}).([]byte); ok {
		return cached
	}
	raw, err := agent.ReadHookInputRaw(cmd.InOrStdin())
	cmd.SetIn(bytes.NewReader(raw))
	if err != nil {
		logging.Debug(cmd.Context(), "plugin-scope hook: no payload", slog.String("error", err.Error()))
	}
	payload := []byte(raw)
	if payload == nil {
		payload = []byte{}
	}
	cmd.SetContext(context.WithValue(cmd.Context(), pluginScopePayloadKey{}, payload))
	return payload
}

// recordPluginRun has the agent note that its plugin ran; nothing for an
// agent without plugin capture.
func recordPluginRun(ctx context.Context, agentName types.AgentName) {
	ag, err := agent.Get(agentName)
	if err != nil {
		return
	}
	reporter, ok := agent.AsPluginCaptureReporter(ag)
	if !ok {
		return
	}
	if err := reporter.RecordPluginRun(ctx); err != nil {
		logging.Debug(ctx, "plugin-scope hook: could not record the plugin presence", slog.String("error", err.Error()))
	}
}

// pluginCopySupersededFor reports the plugin-scope step-aside decision, and
// false for ok when the agent has none (it then answers as user scope).
func pluginCopySupersededFor(cmd *cobra.Command, ag agent.Agent, hookName string) (superseded, ok bool) {
	superseder, ok := agent.AsPluginCopySuperseder(ag)
	if !ok {
		return false, false
	}
	return superseder.PluginCopySuperseded(cmd.Context(), hookName, pluginScopePayload(cmd)), true
}

// pluginHookInertKey marks a plugin-scope hook that pluginHookStaysOut sent
// away: the verb does nothing more.
type pluginHookInertKey struct{}

// pluginHookStaysOut is the `.entire` check's answer for a plugin-scope agent
// hook in a checkout whose `.entire` is unsafe: true when this copy would not
// capture the event anyway (another copy handles it, or Claude Code capture
// is not opted in here), so the hook exits 0 quietly instead of failing every
// event in a repository that never asked for the plugin's capture. The verb
// then does nothing (pluginHookInert). A plugin copy that would capture still
// fails, as any copy does. The decision reads agent and user-tier config,
// nothing under `.entire`.
func pluginHookStaysOut(cmd *cobra.Command) bool {
	if cmd.Annotations[agentHookAnnotation] != agentHookEnabled || cmd.Parent() == nil || !hookScopeIsPlugin(hookScopeValue(cmd)) {
		return false
	}
	agentName := types.AgentName(cmd.Parent().Name())
	preparePluginScopeHook(cmd, agentName)
	if !userScopeStepsAside(cmd, agentName, cmd.Name()) {
		return false
	}
	cmd.SetContext(context.WithValue(cmd.Context(), pluginHookInertKey{}, true))
	return true
}

// pluginHookInert reports whether pluginHookStaysOut sent this hook away.
func pluginHookInert(ctx context.Context) bool {
	inert, _ := ctx.Value(pluginHookInertKey{}).(bool) //nolint:errcheck // absent means the hook runs
	return inert
}

// pluginScopeHookKey marks a hook context whose command came from the agent's
// plugin.
type pluginScopeHookKey struct{}

func withPluginScopeHook(ctx context.Context, plugin bool) context.Context {
	return context.WithValue(ctx, pluginScopeHookKey{}, plugin)
}

// isPluginScopeHook reports whether the hook running in ctx came from the
// agent's plugin.
func isPluginScopeHook(ctx context.Context) bool {
	plugin, _ := ctx.Value(pluginScopeHookKey{}).(bool) //nolint:errcheck // absent means not the plugin
	return plugin
}

// writeSessionStartResponse writes the session-start banner. A plugin-scope
// SessionStart also carries the plugin's own context when the agent supplies
// one, so the hook still emits one JSON object (the plugin script prints its
// own only when the CLI printed nothing).
func writeSessionStartResponse(ctx context.Context, ag agent.Agent, writer agent.HookResponseWriter, message string) error {
	if isPluginScopeHook(ctx) {
		if w, ok := agent.AsSessionStartContextWriter(ag); ok {
			if text := w.PluginSessionContext(); text != "" {
				return w.WriteSessionStartResponse(message, text) //nolint:wrapcheck // the writer names what failed
			}
		}
	}
	if err := writer.WriteHookResponse(message); err != nil {
		return fmt.Errorf("write hook response: %w", err)
	}
	return nil
}

// newClaudePluginCapabilitiesCmd is `entire hooks claude-code
// plugin-capabilities`: the Entire plugin's probe of what this CLI supports.
// It prints claudecode.PluginCapabilitiesLine and nothing else, needs no
// repository, reads no stdin, and is exempt from the config and `.entire`
// checks, so a broken repository the probe happens to run in cannot make the
// plugin cache "unsupported" for every repository.
func newClaudePluginCapabilitiesCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "plugin-capabilities",
		Short:  "Print what the Entire plugin for Claude Code may run",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), claudecode.PluginCapabilitiesLine())
			if err != nil {
				return fmt.Errorf("print capabilities: %w", err)
			}
			return nil
		},
	}
}
