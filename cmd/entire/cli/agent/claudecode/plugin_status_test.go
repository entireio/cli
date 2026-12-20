package claudecode

import (
	"context"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// PluginCaptureStatus does not take the claude_capture setting as proof: the
// plugin must have run lately and be on for the user, and in a repository the
// project's enabledPlugins entry decides, unless the project's own Entire
// hooks record anyway.
func TestPluginCaptureStatus(t *testing.T) {
	userOn := map[string]any{"enabledPlugins": map[string]any{PluginID: true}}
	projectOff := map[string]any{"enabledPlugins": map[string]any{PluginID: false}}
	for name, tc := range map[string]struct {
		setup  func(t *testing.T, e pluginEnv)
		inRepo bool
		want   agent.PluginCaptureState
	}{
		"never seen": {
			setup:  func(t *testing.T, e pluginEnv) { t.Helper(); writePluginTestSettings(t, e.userFile(), userOn) },
			inRepo: true, want: agent.PluginCaptureNotSeen,
		},
		"seen too long ago": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.userFile(), userOn)
				seePlugin(t, time.Now().Add(-PluginSeenWindow-time.Hour))
			},
			inRepo: true, want: agent.PluginCaptureNotSeen,
		},
		"seen, off for the user": {
			setup:  func(t *testing.T, _ pluginEnv) { t.Helper(); seePlugin(t, time.Now()) },
			inRepo: false, want: agent.PluginCaptureOffForUser,
		},
		"seen, on for the user": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
			},
			inRepo: true, want: agent.PluginCaptureRecording,
		},
		"turned off in the project": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
				writePluginTestSettings(t, e.projectFile(false), projectOff)
			},
			inRepo: true, want: agent.PluginCaptureOffInProject,
		},
		"turned off in the project, judged for every project": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
				writePluginTestSettings(t, e.projectFile(false), projectOff)
			},
			inRepo: false, want: agent.PluginCaptureRecording,
		},
		"turned off in the project, whose own hooks record": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
				writePluginTestSettings(t, e.projectFile(false), projectOff, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
			inRepo: true, want: agent.PluginCaptureRecording,
		},
		"off for the user, turned on by the project": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.projectFile(false), userOn)
			},
			inRepo: true, want: agent.PluginCaptureRecording,
		},
		"local settings outrank the shared file": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
				writePluginTestSettings(t, e.projectFile(false), userOn)
				writePluginTestSettings(t, e.projectFile(true), projectOff)
			},
			inRepo: true, want: agent.PluginCaptureOffInProject,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPluginEnv(t)
			// A status command runs outside any session.
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			tc.setup(t, e)
			if got := PluginCaptureStatus(context.Background(), time.Now(), tc.inRepo); got != tc.want {
				t.Errorf("PluginCaptureStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

func seePlugin(t *testing.T, at time.Time) {
	t.Helper()
	if _, err := RecordPluginSeen(context.Background(), "0.2.0", at); err != nil {
		t.Fatal(err)
	}
}
