package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const (
	pluginRecord  = "codex-plugin.json"
	CapturePlugin = "plugin"
	CaptureHooks  = "hooks"
)

// PluginProfile is local to one Codex home. Seeing a hook is not proof of
// approval for every event, or that a particular session was recorded.
type PluginProfile struct {
	Mode     string    `json:"mode,omitempty"`
	LastSeen time.Time `json:"last_seen,omitempty"`
}

func profileKey() (string, error) {
	home, err := resolveCodexHome()
	if err != nil {
		return "", err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(home); resolveErr == nil {
		return resolved, nil
	}
	return filepath.Clean(home), nil
}

type profiles map[string]PluginProfile

func readProfiles(root *os.Root) (profiles, error) {
	data, err := osroot.ReadFileNoFollow(root, pluginRecord)
	if errors.Is(err, fs.ErrNotExist) {
		return profiles{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", pluginRecord, err)
	}
	var saved profiles
	if json.Unmarshal(data, &saved) != nil || saved == nil {
		return nil, fmt.Errorf("invalid %s", pluginRecord)
	}
	return saved, nil
}

func ReadPluginProfile() (PluginProfile, error) {
	key, err := profileKey()
	if err != nil {
		return PluginProfile{}, err
	}
	root, err := userdirs.ConfigRootForRead()
	if errors.Is(err, fs.ErrNotExist) {
		return PluginProfile{}, nil
	}
	if err != nil {
		return PluginProfile{}, fmt.Errorf("read Codex capture preference: %w", err)
	}
	saved, err := readProfiles(root)
	return saved[key], err
}

func updateProfile(ctx context.Context, change func(*PluginProfile)) error {
	key, err := profileKey()
	if err != nil {
		return err
	}
	root, release, err := agent.LockPluginCapture(ctx, "codex-plugin.lock")
	if err != nil {
		return fmt.Errorf("update Codex profile: %w", err)
	}
	defer release()
	saved, err := readProfiles(root)
	if err != nil {
		return err
	}
	p := saved[key]
	change(&p)
	saved[key] = p
	data, err := jsonutil.MarshalIndentWithNewline(saved, "", "  ")
	if err == nil {
		err = jsonutil.WriteFileAtomicIn(root, pluginRecord, data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("save Codex capture preference: %w", err)
	}
	return nil
}

// SwitchCapture leaves committed project hooks untouched. Serialize switches
// separately from presence updates so a concurrent restore cannot race removal.
func (*CodexAgent) SwitchCapture(ctx context.Context, mode string) error {
	if mode != CapturePlugin && mode != CaptureHooks {
		return errors.New("--codex-capture must be plugin or hooks")
	}
	_, release, err := agent.LockPluginCapture(ctx, "codex-switch.lock")
	if err != nil {
		return fmt.Errorf("switch Codex capture: %w", err)
	}
	defer release()
	if err := updateProfile(ctx, func(p *PluginProfile) { p.Mode = mode }); err != nil {
		return err
	}
	if mode == CapturePlugin {
		_, _, err = (&CodexAgent{}).RemoveUserHooks(ctx)
		if err != nil {
			return fmt.Errorf("could not remove Codex user hooks, retry the switch: %w", err)
		}
	}
	return nil
}

func (*CodexAgent) NotePluginRun(ctx context.Context) {
	now := time.Now().UTC()
	p, err := ReadPluginProfile()
	if err != nil || (!p.LastSeen.After(now) && now.Sub(p.LastSeen) < 24*time.Hour) {
		return
	}
	// Health bookkeeping must never prevent dispatch.
	_ = updateProfile(ctx, func(p *PluginProfile) { p.LastSeen = now }) //nolint:errcheck // advisory only
}

// PluginDisabled reports only an explicit user setting. Absence can also
// mean that an installation came from a different marketplace or scope.
func PluginDisabled() bool {
	file, err := os.Open(codexConfigPath())
	if err != nil {
		return false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxHooksFileBytes+1))
	if err != nil || len(data) > maxHooksFileBytes {
		return false
	}
	var config struct {
		Plugins map[string]struct {
			Enabled *bool `toml:"enabled"`
		} `toml:"plugins"`
	}
	if toml.Unmarshal(data, &config) != nil {
		return false
	}
	enabled := config.Plugins["entire-cli@entire-cli"].Enabled
	return enabled != nil && !*enabled
}

// PluginCaptureReport distinguishes selection from observed coverage.
func (ag *CodexAgent) PluginCaptureReport(ctx context.Context, project bool) agent.PluginCaptureHealth {
	profile, err := ReadPluginProfile()
	if err != nil {
		return agent.PluginCaptureHealth{Message: "Codex capture preference unavailable. Check codex-plugin.json and run entire doctor."}
	}
	if profile.Mode != CapturePlugin {
		return agent.PluginCaptureHealth{}
	}

	if project && ag.ProjectHooksSupersede(ctx) {
		return agent.PluginCaptureHealth{Message: "Codex project hooks take precedence over the plugin."}
	}
	if ag.InspectUserHooks(ctx).State != agent.UserHooksAbsent {
		return agent.PluginCaptureHealth{Message: "Codex plugin selected. Check user hooks and retry entire enable --global --codex-capture=plugin."}
	}
	if PluginDisabled() {
		return agent.PluginCaptureHealth{Message: "Codex plugin selected but disabled in user settings. Enable Entire CLI and review /hooks, or run entire enable --global --codex-capture=hooks."}
	}
	health, recent := codexPluginHealth(profile, time.Now())
	return agent.PluginCaptureHealth{Message: "Codex plugin selected. " + health, Recent: recent, OwnsCapture: true}
}

func codexPluginHealth(profile PluginProfile, now time.Time) (message string, recent bool) {
	const remedy = " Review the Entire CLI plugin in /hooks or restore hooks with entire enable --global --codex-capture=hooks."
	switch {
	case profile.LastSeen.IsZero():
		return "No plugin hook seen yet." + remedy, false
	case profile.LastSeen.After(now) || now.Sub(profile.LastSeen) >= 14*24*time.Hour:
		return "No recent plugin hook confirmed in the past 14 days." + remedy, false
	default:
		return "Last hook seen " + profile.LastSeen.UTC().Format(time.RFC3339) + ". Check /hooks for event coverage.", true
	}
}
