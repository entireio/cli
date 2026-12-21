package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// PluginCaptureStatus does not take the claude_capture setting as proof: the
// plugin must have run lately and be on for the user, and in a repository the
// project's enabledPlugins entry decides. It judges the plugin alone: a
// project that turns the plugin off is off_in_project however many Entire
// hooks of its own record there.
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
		"turned off in the project, with a project Stop hook": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
				writePluginTestSettings(t, e.projectFile(false), projectOff, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
			inRepo: true, want: agent.PluginCaptureOffInProject,
		},
		"turned off in the project, with a full project install": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				seePlugin(t, time.Now())
				writePluginTestSettings(t, e.userFile(), userOn)
				installProjectHooksWithPluginOff(t, e)
			},
			inRepo: true, want: agent.PluginCaptureOffInProject,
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

// ProjectHasEntireHooks reports any project Entire hook, where
// ProjectHooksSupersede wants one for every event: doctor tells a project
// whose own hooks record in part from one with none by the two together.
func TestProjectHasEntireHooks(t *testing.T) {
	for name, tc := range map[string]struct {
		setup            func(t *testing.T, e pluginEnv)
		wantAny, wantAll bool
	}{
		"no project settings": {setup: func(*testing.T, pluginEnv) {}},
		"a project Stop hook only": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
			wantAny: true,
		},
		"a full project install": {
			setup:   installProjectHooksWithPluginOff,
			wantAny: true, wantAll: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPluginEnv(t)
			// Doctor runs outside any session.
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			tc.setup(t, e)
			ctx := context.Background()
			if got := ProjectHasEntireHooks(ctx); got != tc.wantAny {
				t.Errorf("ProjectHasEntireHooks() = %v, want %v", got, tc.wantAny)
			}
			if got := (&ClaudeCodeAgent{}).ProjectHooksSupersede(ctx); got != tc.wantAll {
				t.Errorf("ProjectHooksSupersede() = %v, want %v", got, tc.wantAll)
			}
		})
	}
}

// installProjectHooksWithPluginOff installs Entire's project hooks in e's
// repository, as `entire enable` does, and turns the Entire plugin off in the
// same settings file.
func installProjectHooksWithPluginOff(t *testing.T, e pluginEnv) {
	t.Helper()
	if _, err := (&ClaudeCodeAgent{}).InstallHooks(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	path := e.projectFile(false)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["enabledPlugins"] = map[string]any{PluginID: false}
	if data, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	writeRaw(t, path, data)
}
