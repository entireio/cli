package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"slices"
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

// ProjectHooksComplete wants every hook `entire enable` installs, by event,
// matcher and verb; ProjectHooksSupersede (precedence) wants only some Entire
// hook on every event, so a match-all session-intent hook stands in for the
// Agent and Skill post-task hooks there but not here.
func TestProjectHooksComplete(t *testing.T) {
	for name, tc := range map[string]struct {
		setup                       func(t *testing.T, e pluginEnv)
		wantComplete, wantSupersede bool
	}{
		"no project settings": {setup: func(*testing.T, pluginEnv) {}},
		"a project Stop hook only": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				writePluginTestSettings(t, e.projectFile(false), nil, testHook{"Stop", "", projectCmd(HookNameStop)})
			},
		},
		"a full project install": {setup: installProjectHooksWithPluginOff, wantComplete: true, wantSupersede: true},
		"a full install in settings.local.json": {
			setup: func(t *testing.T, e pluginEnv) {
				t.Helper()
				installProjectHooksWithPluginOff(t, e)
				if err := os.Rename(e.projectFile(false), e.projectFile(true)); err != nil {
					t.Fatal(err)
				}
			},
			wantComplete: true, wantSupersede: true,
		},
		"without the Agent post-task hook": {
			setup:         withoutProjectHook(postToolUseEvent, subagentToolMatcher),
			wantSupersede: true,
		},
		"without the Skill post-task hook": {
			setup:         withoutProjectHook(postToolUseEvent, skillToolMatcher),
			wantSupersede: true,
		},
		"without both post-task hooks": {
			setup:         withoutProjectHook(postToolUseEvent, subagentToolMatcher, skillToolMatcher),
			wantSupersede: true,
		},
		"without the Agent pre-task hook": {setup: withoutProjectHook(preToolUseEvent, subagentToolMatcher)},
		"with session-intent narrowed to Bash": {
			setup: narrowedProjectHook(postToolUseEvent, sessionIntentToolMatcher, "Bash"),
		},
		"with SessionStart narrowed to startup": {
			setup:         narrowedProjectHook(sessionStartEvent, "", "startup"),
			wantSupersede: true,
		},
		"with Stop under a matcher Claude Code ignores": {
			setup:        narrowedProjectHook("Stop", "", "anything"),
			wantComplete: true, wantSupersede: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPluginEnv(t)
			// Doctor and status run outside any session.
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			tc.setup(t, e)
			ctx := context.Background()
			ag := &ClaudeCodeAgent{}
			if got := ag.ProjectHooksComplete(ctx); got != tc.wantComplete {
				t.Errorf("ProjectHooksComplete() = %v, want %v", got, tc.wantComplete)
			}
			if got := ag.ProjectHooksSupersede(ctx); got != tc.wantSupersede {
				t.Errorf("ProjectHooksSupersede() = %v, want %v", got, tc.wantSupersede)
			}
		})
	}
}

// narrowedProjectHook installs the project hooks with the plugin off
// (installProjectHooksWithPluginOff), then gives event's entry under from the
// matcher to instead.
func narrowedProjectHook(event, from, to string) func(t *testing.T, e pluginEnv) {
	return editProjectHooks(event, func(t *testing.T, entries []any) []any {
		t.Helper()
		changed := 0
		for _, entry := range entries {
			if obj := hookEntry(t, entry); entryMatcher(obj) == from {
				obj["matcher"] = to
				changed++
			}
		}
		if changed != 1 {
			t.Fatalf("changed %d %s entries under %q, want 1", changed, event, from)
		}
		return entries
	})
}

// withoutProjectHook installs the project hooks with the plugin off
// (installProjectHooksWithPluginOff), then drops event's entries whose
// matcher is one of matchers.
func withoutProjectHook(event string, matchers ...string) func(t *testing.T, e pluginEnv) {
	return editProjectHooks(event, func(t *testing.T, entries []any) []any {
		t.Helper()
		kept := make([]any, 0, len(entries))
		for _, entry := range entries {
			if !slices.Contains(matchers, entryMatcher(hookEntry(t, entry))) {
				kept = append(kept, entry)
			}
		}
		if len(kept) != len(entries)-len(matchers) {
			t.Fatalf("dropped %d %s entries, want %d", len(entries)-len(kept), event, len(matchers))
		}
		return kept
	})
}

// hookEntry is one matcher entry of a settings file's hooks, as an object.
func hookEntry(t *testing.T, entry any) map[string]any {
	t.Helper()
	obj, ok := entry.(map[string]any)
	if !ok {
		t.Fatalf("hook entry %v is not an object", entry)
	}
	return obj
}

// entryMatcher is a matcher entry's matcher, "" when it has none.
func entryMatcher(obj map[string]any) string {
	if matcher, ok := obj["matcher"].(string); ok {
		return matcher
	}
	return ""
}

// editProjectHooks installs the project hooks with the plugin off
// (installProjectHooksWithPluginOff), then replaces event's entries with what
// edit returns for them.
func editProjectHooks(event string, edit func(t *testing.T, entries []any) []any) func(t *testing.T, e pluginEnv) {
	return func(t *testing.T, e pluginEnv) {
		t.Helper()
		installProjectHooksWithPluginOff(t, e)
		path := e.projectFile(false)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		doc := map[string]any{}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		hooks, ok := doc["hooks"].(map[string]any)
		if !ok {
			t.Fatalf("no hooks in %s", path)
		}
		entries, ok := hooks[event].([]any)
		if !ok {
			t.Fatalf("no %s hooks in %s", event, path)
		}
		hooks[event] = edit(t, entries)
		if data, err = json.Marshal(doc); err != nil {
			t.Fatal(err)
		}
		writeRaw(t, path, data)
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
