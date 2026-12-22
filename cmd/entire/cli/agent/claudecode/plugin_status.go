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
// (agent.PluginCaptureReporter.ProjectHooksComplete).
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

// ProjectHooksComplete implements agent.PluginCaptureReporter: every hook
// `entire enable` installs (CommittedHookSpecs) has a counterpart in the
// project settings a session launched in the working directory loads, one
// that runs its verb under its event on everything its matcher matches.
// ProjectHooksSupersede passes a project with a match-all session-intent
// hook but no Agent or Skill post-task hook, since PostToolUse has an Entire
// hook; this does not. False when the repository root cannot be resolved.
func (c *ClaudeCodeAgent) ProjectHooksComplete(ctx context.Context) bool {
	files, ok := loadedProjectSettingsFiles(ctx, true)
	if !ok {
		return false
	}
	hooks := settingsHooks{}
	for _, f := range files {
		hooks.add(f.data)
	}
	for _, spec := range CommittedHookSpecs() {
		if !hooks.coversSpec(spec) {
			return false
		}
	}
	return true
}

// matcherFilteredEvents are the events whose matcher Claude Code applies
// (payloadMatchTarget); it ignores the matcher of every other event.
var matcherFilteredEvents = map[string]bool{
	preToolUseEvent:   true,
	postToolUseEvent:  true,
	sessionStartEvent: true,
	"SubagentStart":   true,
	"SubagentStop":    true,
}

// coversSpec reports whether h has a hook running spec's verb under spec's
// event wherever spec's own hook runs. A named matcher is covered as the
// plugin's dedupe covers it (settingsHooks.cover); a match-all one, on an
// event whose matcher filters, only by a match-all entry ("" or "*"), since
// cover would also take a narrower entry (session-intent under "Bash", say)
// for it.
func (h settingsHooks) coversSpec(spec HookSpec) bool {
	if spec.Matcher != "" || !matcherFilteredEvents[spec.Event] {
		return len(h.cover(pluginHookTarget{verb: spec.Verb, event: spec.Event, matchOn: spec.Matcher})) > 0
	}
	for _, matcher := range h[spec.Event] {
		if matcher.Matcher != "" && matcher.Matcher != "*" {
			continue
		}
		for _, hook := range matcher.Hooks {
			if hookRunsVerb(hook, spec.Verb) {
				return true
			}
		}
	}
	return false
}

// ProjectHasEntireHooks reports whether the project settings a session
// launched in the working directory loads carry any Entire hook, for any
// event. Doctor asks it beside ProjectHooksComplete to tell a project whose
// own hooks record only part of what the plugin would from one with none. False when the
// repository root cannot be resolved.
func ProjectHasEntireHooks(ctx context.Context) bool {
	hooks, ok := projectEntireHookEvents(ctx, true)
	return ok && len(hooks.events) > 0
}
