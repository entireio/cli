package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// isolatePresence points the record and the Claude profile at fresh dirs.
func isolatePresence(t *testing.T) (entireDir, claudeDir string) {
	t.Helper()
	entireDir, claudeDir = t.TempDir(), t.TempDir()
	t.Setenv("ENTIRE_CONFIG_DIR", entireDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	return entireDir, claudeDir
}

// The record is written when the plugin version changes or the last write is
// older than a day, and otherwise left alone.
func TestRecordPluginSeen_RateLimit(t *testing.T) {
	entireDir, _ := isolatePresence(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	steps := []struct {
		name    string
		version string
		at      time.Time
		want    bool
	}{
		{"first sighting", "0.2.0", now, true},
		{"same version an hour later", "0.2.0", now.Add(time.Hour), false},
		{"new version", "0.2.1", now.Add(2 * time.Hour), true},
		{"same version a day later", "0.2.1", now.Add(2*time.Hour + PluginSeenRefresh + time.Minute), true},
		{"clock went back", "0.2.1", now, true},
	}
	for _, s := range steps {
		wrote, err := RecordPluginSeen(ctx, s.version, s.at)
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if wrote != s.want {
			t.Errorf("%s: wrote = %v, want %v", s.name, wrote, s.want)
		}
	}
	profile, err := ReadPluginProfile()
	if err != nil {
		t.Fatal(err)
	}
	if profile.PluginVersion != "0.2.1" || !profile.LastSeen.Equal(now) {
		t.Errorf("profile = %+v", profile)
	}
	if _, err := os.Stat(filepath.Join(entireDir, PluginPresenceFile)); err != nil {
		t.Errorf("record not in the Entire config dir: %v", err)
	}
}

// claude_capture is set and cleared per profile, and a write keeps fields
// and profiles this CLI does not know about.
func TestSetClaudeCapture_KeepsOtherFieldsAndProfiles(t *testing.T) {
	entireDir, claudeDir := isolatePresence(t)
	ctx := context.Background()
	key, err := PluginProfileKey()
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(claudeDir); err != nil || key != resolved {
		t.Fatalf("key = %q, want the resolved Claude config dir %q", key, resolved)
	}
	seed := map[string]any{
		"future": "kept",
		"profiles": map[string]any{
			"/other/profile": map[string]any{"plugin_version": "0.1.0", "claude_capture": "plugin"},
			key:              map[string]any{"plugin_version": "0.2.0", "extra": 7},
		},
	}
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, PluginPresenceFile), data, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := SetClaudeCapture(ctx, ClaudeCapturePlugin); err != nil {
		t.Fatal(err)
	}
	profiles, err := ReadPluginProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if !profiles[key].CapturesThroughPlugin() || profiles[key].PluginVersion != "0.2.0" {
		t.Errorf("current profile = %+v", profiles[key])
	}
	if !profiles["/other/profile"].CapturesThroughPlugin() {
		t.Errorf("other profile changed: %+v", profiles["/other/profile"])
	}

	if err := SetClaudeCapture(ctx, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(entireDir, PluginPresenceFile))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Future   string                                `json:"future"`
		Profiles map[string]map[string]json.RawMessage `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Future != "kept" {
		t.Errorf("unknown top-level field lost: %s", raw)
	}
	if _, ok := got.Profiles[key]["claude_capture"]; ok {
		t.Errorf("claude_capture not cleared: %s", raw)
	}
	if string(got.Profiles[key]["extra"]) != "7" {
		t.Errorf("unknown profile field lost: %s", raw)
	}
	if string(got.Profiles["/other/profile"]["claude_capture"]) != `"plugin"` {
		t.Errorf("other profile's capture lost: %s", raw)
	}
}

// A record that does not parse reads as empty and is replaced on write; an
// absent config directory reads as empty without being created.
func TestPluginPresence_LenientReads(t *testing.T) {
	entireDir, _ := isolatePresence(t)
	if err := os.WriteFile(filepath.Join(entireDir, PluginPresenceFile), []byte(`{"profiles": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	profile, err := ReadPluginProfile()
	if err != nil || profile != (PluginProfile{}) {
		t.Fatalf("corrupt record read as %+v, %v", profile, err)
	}
	if wrote, err := RecordPluginSeen(context.Background(), "0.2.0", time.Now()); err != nil || !wrote {
		t.Fatalf("RecordPluginSeen over a corrupt record = %v, %v", wrote, err)
	}
	if profile, err := ReadPluginProfile(); err != nil || profile.PluginVersion != "0.2.0" {
		t.Errorf("after rewrite = %+v, %v", profile, err)
	}

	missing := filepath.Join(t.TempDir(), "absent")
	t.Setenv("ENTIRE_CONFIG_DIR", missing)
	if profiles, err := ReadPluginProfiles(); err != nil || len(profiles) != 0 {
		t.Errorf("absent dir read as %v, %v", profiles, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("a read created the config dir: %v", err)
	}
}

func TestPluginManifestVersion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if got := PluginManifestVersion(root); got != "" {
		t.Errorf("missing manifest = %q", got)
	}
	writeRaw(t, filepath.Join(root, ".claude-plugin", "plugin.json"), []byte(`{"name":"entire","version":"0.2.0"}`))
	if got := PluginManifestVersion(root); got != "0.2.0" {
		t.Errorf("version = %q", got)
	}
	if got := PluginManifestVersion(""); got != "" {
		t.Errorf("unset root = %q", got)
	}
	if got := PluginManifestVersion("relative"); got != "" {
		t.Errorf("relative root = %q", got)
	}
}

func TestPluginProfile_SeenWithin(t *testing.T) {
	t.Parallel()
	now := time.Now()
	if (PluginProfile{}).SeenWithin(now, time.Hour) {
		t.Error("never seen counts as seen")
	}
	if !(PluginProfile{LastSeen: now.Add(-time.Minute)}).SeenWithin(now, time.Hour) {
		t.Error("recent sighting not within")
	}
	if (PluginProfile{LastSeen: now.Add(-2 * time.Hour)}).SeenWithin(now, time.Hour) {
		t.Error("old sighting within")
	}
}
