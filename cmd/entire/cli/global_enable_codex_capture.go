package cli

import (
	"context"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

const flagCodexCapture = "codex-capture"

func codexCaptureReport(ctx context.Context) string {
	return codexCaptureScope(ctx, true)
}

func codexCaptureScope(ctx context.Context, project bool) string {
	if !settings.UserTierEnablesEverywhere(ctx) {
		return ""
	}
	profile, err := codex.ReadPluginProfile()
	if err != nil {
		return "Codex capture preference unavailable. Check codex-plugin.json and run entire doctor."
	}
	if profile.Mode != codex.CapturePlugin {
		return ""
	}
	ag := &codex.CodexAgent{}
	if project && ag.ProjectHooksSupersede(ctx) {
		return "Codex project hooks take precedence over the plugin."
	}
	if ag.InspectUserHooks(ctx).State != agent.UserHooksAbsent {
		return "Codex plugin selected. Check user hooks and retry entire enable --global --codex-capture=plugin."
	}
	if codex.PluginDisabled() {
		return "Codex plugin selected but disabled in user settings. Enable Entire CLI and review /hooks, or run entire enable --global --codex-capture=hooks."
	}
	return "Codex plugin selected. " + codexPluginHealth(profile, time.Now())
}

func codexPluginHealth(profile codex.PluginProfile, now time.Time) string {
	const remedy = " Review the Entire CLI plugin in /hooks or restore hooks with entire enable --global --codex-capture=hooks."
	switch {
	case profile.LastSeen.IsZero():
		return "No plugin hook seen yet." + remedy
	case profile.LastSeen.After(now) || now.Sub(profile.LastSeen) >= 14*24*time.Hour:
		return "No recent plugin hook confirmed in the past 14 days." + remedy
	default:
		return "Last hook seen " + profile.LastSeen.UTC().Format(time.RFC3339) + ". Check /hooks for event coverage."
	}
}
