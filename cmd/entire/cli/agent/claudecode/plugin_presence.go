package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// The plugin presence record is Entire's per-machine note, in its user config
// directory, of where the Entire plugin for Claude Code runs and whether
// Claude Code capture moved to it. It is keyed by Claude Code profile (the
// resolved Claude config directory), since one machine can run several
// profiles and the plugin is installed per profile. Older CLIs never read
// the file; reads are lenient, and writes keep fields this CLI does not know.
const (
	// PluginPresenceFile is the record's name in the user config directory.
	PluginPresenceFile = "claude-plugin.json"
	pluginPresenceLock = "claude-plugin.lock"

	// ClaudeCapturePlugin is the claude_capture value of a profile whose
	// Claude Code capture runs through the plugin rather than user-level
	// hooks.
	ClaudeCapturePlugin = "plugin"

	// PluginSeenRefresh is how old last_seen may get before a plugin hook
	// writes it again; a changed plugin version writes at once.
	PluginSeenRefresh = 24 * time.Hour

	pluginPresenceLockTimeout = 2 * time.Second

	// pluginManifestMaxBytes bounds the read of the plugin's manifest.
	pluginManifestMaxBytes = 64 << 10
)

// Field names inside one profile's record.
const (
	pluginFieldVersion  = "plugin_version"
	pluginFieldLastSeen = "last_seen"
	pluginFieldCapture  = "claude_capture"
	pluginFieldProfiles = "profiles"
)

// PluginProfile is the record for one Claude Code profile.
type PluginProfile struct {
	// PluginVersion is the plugin version its hooks last reported ("" when
	// unknown).
	PluginVersion string
	// LastSeen is when a plugin hook last wrote the record (zero: never).
	LastSeen time.Time
	// ClaudeCapture is ClaudeCapturePlugin when global enable captures this
	// profile's sessions through the plugin; "" otherwise.
	ClaudeCapture string
}

// SeenWithin reports whether a plugin hook wrote the record within d of now.
func (p PluginProfile) SeenWithin(now time.Time, d time.Duration) bool {
	return !p.LastSeen.IsZero() && now.Sub(p.LastSeen) <= d
}

// CapturesThroughPlugin reports whether the profile's capture moved to the
// plugin.
func (p PluginProfile) CapturesThroughPlugin() bool {
	return p.ClaudeCapture == ClaudeCapturePlugin
}

// PluginProfileKey returns the key of the current Claude Code profile in the
// record: the resolved Claude config directory, cleaned, with symlinks
// resolved where it exists.
func PluginProfileKey() (string, error) {
	dir, err := resolveClaudeConfigDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return dir, nil
}

// ReadPluginProfile returns the current profile's record (zero when absent).
func ReadPluginProfile() (PluginProfile, error) {
	key, err := PluginProfileKey()
	if err != nil {
		return PluginProfile{}, err
	}
	profiles, err := ReadPluginProfiles()
	if err != nil {
		return PluginProfile{}, err
	}
	return profiles[key], nil
}

// ReadPluginProfiles returns every profile's record. An absent record is
// empty, as is one that does not parse.
func ReadPluginProfiles() (map[string]PluginProfile, error) {
	root, err := userdirs.ConfigRootForRead()
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]PluginProfile{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open user config directory: %w", err)
	}
	raw, err := readPluginPresence(root)
	if err != nil {
		return nil, err
	}
	out := make(map[string]PluginProfile, len(raw.profiles))
	for key, fields := range raw.profiles {
		out[key] = decodePluginProfile(fields)
	}
	return out, nil
}

// RecordPluginSeen notes that a plugin hook ran for the current profile with
// the given plugin version, writing only when the version changed or the
// last write is older than PluginSeenRefresh. Reports whether it wrote.
func RecordPluginSeen(ctx context.Context, version string, now time.Time) (bool, error) {
	key, err := PluginProfileKey()
	if err != nil {
		return false, err
	}
	if profiles, err := ReadPluginProfiles(); err == nil && !seenNeedsWrite(profiles[key], version, now) {
		return false, nil
	}
	wrote := false
	err = updatePluginPresence(ctx, func(raw *pluginPresence) {
		profile := raw.profile(key)
		if !seenNeedsWrite(decodePluginProfile(profile), version, now) {
			return
		}
		setStringField(profile, pluginFieldVersion, version)
		setStringField(profile, pluginFieldLastSeen, now.UTC().Format(time.RFC3339))
		wrote = true
	})
	return wrote, err
}

// SetClaudeCapture sets the current profile's (PluginProfileKey)
// claude_capture: ClaudeCapturePlugin to capture through the plugin, "" to
// clear it.
func SetClaudeCapture(ctx context.Context, mode string) error {
	key, err := PluginProfileKey()
	if err != nil {
		return err
	}
	return updatePluginPresence(ctx, func(raw *pluginPresence) {
		if mode == "" {
			if fields, ok := raw.profiles[key]; ok {
				delete(fields, pluginFieldCapture)
				if len(fields) == 0 {
					delete(raw.profiles, key)
				}
			}
			return
		}
		setStringField(raw.profile(key), pluginFieldCapture, mode)
	})
}

// CapturesThroughPlugin reports whether the current profile's capture moved
// to the plugin. A record that cannot be read reads as no: the user-level
// hooks stay, and the plugin steps aside for them, so nothing is captured
// twice.
func CapturesThroughPlugin() bool {
	profile, err := ReadPluginProfile()
	return err == nil && profile.CapturesThroughPlugin()
}

// ClearAllClaudeCapture clears claude_capture for every profile, keeping the
// "seen" fields, for `entire disable --global`, while wanted (when not nil)
// still holds under the record's lock: disable passes "global enable is still
// off", so an `entire enable --global --claude-capture=plugin` that turned it
// back on meanwhile keeps its choice. Writes only when a profile has one, so
// a machine that never switched gets no file. Reports whether it cleared any.
func ClearAllClaudeCapture(ctx context.Context, wanted func(context.Context) bool) (bool, error) {
	profiles, err := ReadPluginProfiles()
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(profiles)), PluginProfile.CapturesThroughPlugin) {
		return false, nil
	}
	cleared := false
	err = updatePluginPresence(ctx, func(raw *pluginPresence) {
		if wanted != nil && !wanted(ctx) {
			return
		}
		for key, fields := range raw.profiles {
			if _, ok := fields[pluginFieldCapture]; !ok {
				continue
			}
			delete(fields, pluginFieldCapture)
			cleared = true
			if len(fields) == 0 {
				delete(raw.profiles, key)
			}
		}
	})
	return cleared, err
}

// PluginManifestVersion returns the version in the plugin's
// .claude-plugin/plugin.json under pluginRoot ($CLAUDE_PLUGIN_ROOT), or ""
// when it cannot be read.
func PluginManifestVersion(pluginRoot string) string {
	if pluginRoot == "" || !filepath.IsAbs(pluginRoot) {
		return ""
	}
	// Read-only, bounded, and the path is Claude Code's own: the plugin
	// directory it runs the hook from.
	f, err := os.Open(filepath.Join(pluginRoot, ".claude-plugin", "plugin.json")) //nolint:gosec // $CLAUDE_PLUGIN_ROOT names the plugin's own directory
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, pluginManifestMaxBytes))
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return ""
	}
	return manifest.Version
}

func seenNeedsWrite(p PluginProfile, version string, now time.Time) bool {
	return p.PluginVersion != version || !p.SeenWithin(now, PluginSeenRefresh) || p.LastSeen.After(now)
}

// pluginPresence is the record as read, keeping every field: top-level keys
// other than profiles, and each profile's fields, so a write by this CLI
// keeps what a newer one added.
type pluginPresence struct {
	other    map[string]json.RawMessage
	profiles map[string]map[string]json.RawMessage
}

func (p *pluginPresence) profile(key string) map[string]json.RawMessage {
	fields, ok := p.profiles[key]
	if !ok || fields == nil {
		fields = map[string]json.RawMessage{}
		p.profiles[key] = fields
	}
	return fields
}

func readPluginPresence(root *os.Root) (pluginPresence, error) {
	out := pluginPresence{other: map[string]json.RawMessage{}, profiles: map[string]map[string]json.RawMessage{}}
	data, err := osroot.ReadFileNoFollow(root, PluginPresenceFile)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("read %s: %w", PluginPresenceFile, err)
	}
	if err := json.Unmarshal(data, &out.other); err != nil {
		out.other = map[string]json.RawMessage{}
		return out, nil //nolint:nilerr // a record that does not parse reads as empty; the next write replaces it
	}
	if raw, ok := out.other[pluginFieldProfiles]; ok {
		delete(out.other, pluginFieldProfiles)
		var profiles map[string]map[string]json.RawMessage
		if json.Unmarshal(raw, &profiles) == nil {
			for key, fields := range profiles {
				if fields != nil {
					out.profiles[key] = fields
				}
			}
		}
	}
	return out, nil
}

func (p *pluginPresence) marshal() ([]byte, error) {
	top := make(map[string]any, len(p.other)+1)
	for k, v := range p.other {
		top[k] = v
	}
	if len(p.profiles) > 0 {
		top[pluginFieldProfiles] = p.profiles
	}
	data, err := jsonutil.MarshalIndentWithNewline(top, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", PluginPresenceFile, err)
	}
	return data, nil
}

// updatePluginPresence applies fn to the record under its lock and writes
// the result atomically.
func updatePluginPresence(ctx context.Context, fn func(*pluginPresence)) error {
	root, err := userdirs.ConfigRoot()
	if err != nil {
		return fmt.Errorf("open user config directory: %w", err)
	}
	lockCtx, cancel := context.WithTimeout(ctx, pluginPresenceLockTimeout)
	defer cancel()
	release, err := flock.AcquireContextIn(lockCtx, root, pluginPresenceLock)
	if err != nil {
		return fmt.Errorf("lock %s: %w", pluginPresenceLock, err)
	}
	defer release()
	raw, err := readPluginPresence(root)
	if err != nil {
		return err
	}
	fn(&raw)
	data, err := raw.marshal()
	if err != nil {
		return err
	}
	if err := jsonutil.WriteFileAtomicIn(root, PluginPresenceFile, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", PluginPresenceFile, err)
	}
	return nil
}

func decodePluginProfile(fields map[string]json.RawMessage) PluginProfile {
	var p PluginProfile
	p.PluginVersion = stringField(fields, pluginFieldVersion)
	p.ClaudeCapture = stringField(fields, pluginFieldCapture)
	if seen, err := time.Parse(time.RFC3339, stringField(fields, pluginFieldLastSeen)); err == nil {
		p.LastSeen = seen
	}
	return p
}

func stringField(fields map[string]json.RawMessage, name string) string {
	var s string
	if raw, ok := fields[name]; ok && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func setStringField(fields map[string]json.RawMessage, name, value string) {
	if value == "" {
		delete(fields, name)
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	fields[name] = data
}
