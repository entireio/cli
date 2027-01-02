package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
)

// A profile whose capture moved to the plugin gets no user-level hooks: the
// install declines with ErrUserHooksViaPlugin and writes nothing, and the
// report says the hooks are absent on purpose. Clearing the record lets the
// install add them again.
func TestEnsureUserHooks_SkipsAProfileCapturedByThePlugin(t *testing.T) {
	_, claudeDir := isolatePresence(t)
	ctx := context.Background()
	ag := &ClaudeCodeAgent{}
	settingsPath := filepath.Join(claudeDir, ClaudeSettingsFileName)

	if err := SetClaudeCapture(ctx, ClaudeCapturePlugin); err != nil {
		t.Fatal(err)
	}
	install, err := ag.EnsureUserHooks(ctx, nil)
	if !errors.Is(err, agent.ErrUserHooksViaPlugin) {
		t.Fatalf("EnsureUserHooks() error = %v, want ErrUserHooksViaPlugin", err)
	}
	if install.Path != settingsPath || install.Changed != 0 {
		t.Errorf("EnsureUserHooks() = %+v, want the path and no change", install)
	}
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Errorf("user-level settings written (stat err = %v)", err)
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksViaPlugin {
		t.Errorf("InspectUserHooks().State = %v, want UserHooksViaPlugin", state)
	}

	if err := SetClaudeCapture(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatalf("EnsureUserHooks() after clearing: %v", err)
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksCurrent {
		t.Errorf("InspectUserHooks().State = %v, want UserHooksCurrent", state)
	}
}

// The record is checked again under the lock: a switch to the plugin that
// lands after the install read the record, but before it took the lock, is
// not undone by that install.
func TestEnsureUserHooks_RechecksThePluginRecordUnderTheLock(t *testing.T) {
	_, claudeDir := isolatePresence(t)
	ctx := context.Background()
	wanted := func(ctx context.Context) bool {
		if err := SetClaudeCapture(ctx, ClaudeCapturePlugin); err != nil {
			t.Fatal(err)
		}
		return true
	}
	install, err := (&ClaudeCodeAgent{}).EnsureUserHooks(ctx, wanted)
	if err != nil {
		t.Fatalf("EnsureUserHooks() error = %v", err)
	}
	if install.Changed != 0 {
		t.Errorf("EnsureUserHooks().Changed = %d, want 0", install.Changed)
	}
	if _, err := os.Stat(filepath.Join(claudeDir, ClaudeSettingsFileName)); !os.IsNotExist(err) {
		t.Errorf("user-level settings written after the switch (stat err = %v)", err)
	}
}

// Hooks an older entire put back next to the plugin record still report as
// installed: they run, and the plugin steps aside for them.
func TestInspectUserHooks_HooksBesideThePluginRecordStayInstalled(t *testing.T) {
	isolatePresence(t)
	ctx := context.Background()
	ag := &ClaudeCodeAgent{}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := SetClaudeCapture(ctx, ClaudeCapturePlugin); err != nil {
		t.Fatal(err)
	}
	if state := ag.InspectUserHooks(ctx).State; state != agent.UserHooksCurrent {
		t.Errorf("InspectUserHooks().State = %v, want UserHooksCurrent", state)
	}
}

// Hooks left in the user settings after the switch to the plugin (a failed
// removal) make the install decline with ErrUserHooksLeftBesidePlugin, not
// ErrUserHooksViaPlugin, so reports can say they still record, and leave the
// file alone.
func TestEnsureUserHooks_HooksLeftBesideThePlugin(t *testing.T) {
	_, claudeDir := isolatePresence(t)
	ctx := context.Background()
	ag := &ClaudeCodeAgent{}
	if _, err := ag.EnsureUserHooks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claudeDir, ClaudeSettingsFileName)
	before, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetClaudeCapture(ctx, ClaudeCapturePlugin); err != nil {
		t.Fatal(err)
	}
	install, err := ag.EnsureUserHooks(ctx, nil)
	if !errors.Is(err, agent.ErrUserHooksLeftBesidePlugin) {
		t.Fatalf("EnsureUserHooks() error = %v, want ErrUserHooksLeftBesidePlugin", err)
	}
	if errors.Is(err, agent.ErrUserHooksViaPlugin) {
		t.Error("the error must not read as hooks absent on purpose")
	}
	if install.Path != settingsPath || install.Changed != 0 {
		t.Errorf("EnsureUserHooks() = %+v, want the path and no change", install)
	}
	after, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("user settings rewritten:\n%s", after)
	}

	if _, _, removeErr := ag.RemoveUserHooks(ctx); removeErr != nil {
		t.Fatal(removeErr)
	}
	if _, err := ag.EnsureUserHooks(ctx, nil); !errors.Is(err, agent.ErrUserHooksViaPlugin) {
		t.Errorf("EnsureUserHooks() once removed: error = %v, want ErrUserHooksViaPlugin", err)
	}
}

// disable --global's clear drops claude_capture from every profile, keeps
// what the plugin hooks recorded, and writes nothing when no profile has it.
func TestClearAllClaudeCapture(t *testing.T) {
	entireDir, _ := isolatePresence(t)
	ctx := context.Background()
	recordPath := filepath.Join(entireDir, PluginPresenceFile)

	cleared, err := ClearAllClaudeCapture(ctx, nil)
	if err != nil || cleared {
		t.Fatalf("ClearAllClaudeCapture() on no record = %v, %v; want false, nil", cleared, err)
	}
	if _, err := os.Stat(recordPath); !os.IsNotExist(err) {
		t.Fatalf("record created with nothing to clear (stat err = %v)", err)
	}

	record := `{"profiles": {
		"/a": {"plugin_version": "0.2.0", "last_seen": "2026-12-19T10:00:00Z", "claude_capture": "plugin"},
		"/b": {"claude_capture": "plugin"},
		"/c": {"plugin_version": "0.2.0"}
	}, "future": 1}`
	if err := os.WriteFile(recordPath, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	cleared, err = ClearAllClaudeCapture(ctx, nil)
	if err != nil || !cleared {
		t.Fatalf("ClearAllClaudeCapture() = %v, %v; want true, nil", cleared, err)
	}
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "claude_capture") {
		t.Errorf("claude_capture kept:\n%s", data)
	}
	var got struct {
		Profiles map[string]map[string]any `json:"profiles"`
		Future   int                       `json:"future"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Future != 1 {
		t.Errorf("unknown top-level field dropped:\n%s", data)
	}
	if _, ok := got.Profiles["/b"]; ok {
		t.Errorf("a profile left empty was kept:\n%s", data)
	}
	if got.Profiles["/a"]["last_seen"] != "2026-12-19T10:00:00Z" || got.Profiles["/c"]["plugin_version"] != "0.2.0" {
		t.Errorf("seen fields not kept:\n%s", data)
	}
	if CapturesThroughPlugin() {
		t.Error("CapturesThroughPlugin() = true after clearing")
	}
}

// CapturesThroughPlugin follows the current profile only.
func TestCapturesThroughPlugin_FollowsTheCurrentProfile(t *testing.T) {
	isolatePresence(t)
	ctx := context.Background()
	if CapturesThroughPlugin() {
		t.Fatal("CapturesThroughPlugin() = true with no record")
	}
	if _, err := RecordPluginSeen(ctx, "0.2.0", time.Now()); err != nil {
		t.Fatal(err)
	}
	if CapturesThroughPlugin() {
		t.Fatal("CapturesThroughPlugin() = true for a profile only seen")
	}
	if err := SetClaudeCapture(ctx, ClaudeCapturePlugin); err != nil {
		t.Fatal(err)
	}
	if !CapturesThroughPlugin() {
		t.Fatal("CapturesThroughPlugin() = false after the switch")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if CapturesThroughPlugin() {
		t.Error("CapturesThroughPlugin() = true for another profile")
	}
}

// disable --global's clear re-checks, under the record's lock, that global
// enable is still off: an enable --global --claude-capture=plugin that turned
// it back on in the meantime keeps its choice.
func TestClearAllClaudeCapture_KeepsChoiceWhenWantedNoLongerHolds(t *testing.T) {
	entireDir, _ := isolatePresence(t)
	ctx := context.Background()
	recordPath := filepath.Join(entireDir, PluginPresenceFile)
	if err := os.WriteFile(recordPath, []byte(`{"profiles": {"/a": {"plugin_version": "0.2.0", "claude_capture": "plugin"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(entireDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	called := false
	cleared, err := ClearAllClaudeCapture(ctx, func(ctx context.Context) bool {
		called = true
		probeCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if release, err := flock.AcquireContextIn(probeCtx, root, pluginPresenceLock); err == nil {
			release()
			t.Error("wanted ran without the record's lock held")
		}
		return false
	})
	if err != nil || cleared || !called {
		t.Fatalf("ClearAllClaudeCapture() = %v, %v (wanted called: %v); want false, nil, called", cleared, err, called)
	}
	if data, err := os.ReadFile(recordPath); err != nil || !strings.Contains(string(data), `"claude_capture"`) {
		t.Fatalf("claude_capture cleared although wanted no longer held (err=%v):\n%s", err, data)
	}

	cleared, err = ClearAllClaudeCapture(ctx, func(context.Context) bool { return true })
	if err != nil || !cleared {
		t.Fatalf("ClearAllClaudeCapture() while wanted holds = %v, %v; want true, nil", cleared, err)
	}
	if data, err := os.ReadFile(recordPath); err != nil || strings.Contains(string(data), "claude_capture") {
		t.Fatalf("claude_capture kept while wanted holds (err=%v):\n%s", err, data)
	}
}
