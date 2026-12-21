package claudecode

import (
	"context"
	"os"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// PluginSeenWindow is how recently a plugin hook must have run for the Entire
// plugin to count as running for a Claude Code profile: doctor offers the
// switch to the plugin only within it, and status and doctor report a profile
// set to record through the plugin as not recorded once the plugin has gone
// unseen for longer.
const PluginSeenWindow = 14 * 24 * time.Hour

var _ agent.PluginCaptureReporter = (*ClaudeCodeAgent)(nil)

// CapturesThroughPlugin implements agent.PluginCaptureReporter.
func (c *ClaudeCodeAgent) CapturesThroughPlugin() bool { return CapturesThroughPlugin() }

// PluginCaptureStatus implements agent.PluginCaptureReporter, judging now.
func (c *ClaudeCodeAgent) PluginCaptureStatus(ctx context.Context, inRepo bool) agent.PluginCaptureState {
	return PluginCaptureStatus(ctx, time.Now(), inRepo)
}

// RecordPluginRun implements agent.PluginCaptureReporter: RecordPluginSeen
// with the version in the manifest under PluginRootEnvVar, rate-limited.
func (c *ClaudeCodeAgent) RecordPluginRun(ctx context.Context) error {
	_, err := RecordPluginSeen(ctx, PluginManifestVersion(os.Getenv(PluginRootEnvVar)), time.Now())
	return err
}

// PluginCaptureStatus judges whether the Entire plugin records the current
// profile's Claude Code sessions, for a profile set to record through it.
// With inRepo it judges for a session launched in the working directory's
// repository, whose project settings can turn the plugin on or off (the
// project's enabledPlugins entry outranks the user's); without, or outside a
// repository, it judges for every project, by the user settings alone. It
// mirrors the plugin's own opt-in (PluginCopySuperseded), but reads the
// working directory's .claude/settings.json as a status command must, since
// no $CLAUDE_PROJECT_DIR is set outside a session. It judges the plugin
// alone: a project that turns the plugin off is PluginCaptureOffInProject
// whatever Entire hooks of its own it has, which callers report separately
// (agent.UserHookInstaller.ProjectHooksSupersede).
func PluginCaptureStatus(ctx context.Context, now time.Time, inRepo bool) agent.PluginCaptureState {
	profile, err := ReadPluginProfile()
	if err != nil || !profile.SeenWithin(now, PluginSeenWindow) {
		return agent.PluginCaptureNotSeen
	}
	if inRepo {
		if entry, ok := projectPluginEntry(ctx); ok && entry != nil {
			if *entry {
				return agent.PluginCaptureRecording
			}
			return agent.PluginCaptureOffInProject
		}
	}
	if !PluginEnabledForUser() {
		return agent.PluginCaptureOffForUser
	}
	return agent.PluginCaptureRecording
}

// projectPluginEntry reads the enabledPlugins entry for the Entire plugin
// that wins among the project settings a session launched in the working
// directory loads: a personal settings.local.json outranks the shared file;
// nil when none sets one. ok is false when the repository root cannot be
// resolved.
func projectPluginEntry(ctx context.Context) (entry *bool, ok bool) {
	files, ok := loadedProjectSettingsFiles(ctx, true)
	if !ok {
		return nil, false
	}
	entryLocal := false
	for _, f := range files {
		e := enabledPluginEntry(f.data)
		if e != nil && (entry == nil || f.local || !entryLocal) {
			entry, entryLocal = e, f.local
		}
	}
	return entry, true
}

// ProjectHasEntireHooks reports whether the project settings a session
// launched in the working directory loads carry any Entire hook, for any
// event. Doctor asks it beside ProjectHooksSupersede to tell a project whose
// own hooks record only some events from one with none. False when the
// repository root cannot be resolved.
func ProjectHasEntireHooks(ctx context.Context) bool {
	hooks, ok := projectEntireHookEvents(ctx, true)
	return ok && len(hooks.events) > 0
}
