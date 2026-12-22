package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/cloudsession"
	"github.com/entireio/cli/cmd/entire/cli/logging"
)

// ErrInvalidCheckpointsConfig is returned when a present "checkpoints" settings
// block is malformed (e.g. a backend with no type).
var ErrInvalidCheckpointsConfig = errors.New("invalid checkpoints config")

// Environment overrides for checkpoint backend selection. When EnvCheckpointsPrimary
// is set, it (and the optional comma-separated EnvCheckpointsMirrors) fully
// replaces any checkpoints block in settings — env wins over file, matching the
// other ENTIRE_* overrides (ENTIRE_LOG_LEVEL, ENTIRE_TOKEN, …). Primarily for
// driving e2e/CI and rollout against a specific backend without editing settings.
const (
	EnvCheckpointsPrimary = "ENTIRE_CHECKPOINTS_PRIMARY"
	EnvCheckpointsMirrors = "ENTIRE_CHECKPOINTS_MIRRORS"
)

// CheckpointsConfig selects checkpoint storage backends: one primary (source of
// truth, serves all reads and writes) and zero or more mirrors (independent
// backends that receive best-effort write fan-out). When absent, the checkpoint
// layer defaults to the built-in git-branch backend with no mirrors.
type CheckpointsConfig struct {
	Primary BackendConfig   `json:"primary"`
	Mirrors []BackendConfig `json:"mirrors,omitempty"`
}

// BackendConfig is a discriminated backend selector: Type names the registered
// backend and Config carries the backend-specific options block (opaque here,
// decoded by the backend factory).
type BackendConfig struct {
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config,omitempty"`
}

// checkpointsEnvelope extracts only the "checkpoints" key, leaving every other
// settings field untouched so unrelated malformed/unknown settings cannot break
// checkpoint backend resolution.
type checkpointsEnvelope struct {
	Checkpoints json.RawMessage `json:"checkpoints"`
}

// LoadCheckpointsConfig reads the checkpoint backend selection from settings
// without the strict whole-settings validation that Load performs. It is
// deliberately fail-soft: a missing settings file, a whole-file JSON syntax
// error, or unrelated invalid fields all resolve to "no checkpoints config"
// (nil), so checkpoint construction falls back to the default git backend. It
// errors only when a "checkpoints" block is present but itself invalid.
//
// Precedence mirrors Load: a "checkpoints" block in settings.local.json
// replaces the one in settings.json wholesale (this is a selection config, not
// a deep-merged document). Clone preferences carry no checkpoint config and are
// not consulted.
func LoadCheckpointsConfig(ctx context.Context) (*CheckpointsConfig, error) {
	cfg, _, err := LoadCheckpointsConfigWithSource(ctx)
	return cfg, err
}

// LoadCheckpointsConfigWithSource is LoadCheckpointsConfig plus where the
// selection came from. Precedence, highest first:
//
//	ENTIRE_CHECKPOINTS_PRIMARY → settings.local.json → settings.json
//	(a git-refs block read as git-branch in a Claude Code cloud session, see
//	claudeCloudCheckpointsConfig) →
//	then, with neither settings file: preferences.checkpoints in the user
//	settings file → the per-clone decision (recorded, else made from local
//	refs); with a settings file but no checkpoints block: the recorded
//	per-clone decision → the legacy git-branch default
//
// preferences.checkpoints applies only to a repository with neither settings
// file, and the backend it selects is recorded as the clone's decision when
// Entire prepares a checkpoint. The auto decision is made only for a
// repository with neither settings file that the user settings file sets up
// (global enable, or a repos entry setting enabled): it is git-branch where
// the clone already has the legacy branch locally or as a remote-tracking ref
// and git-refs otherwise (see autoCheckpointBackend). The recorded decision
// is what a later settings file without a checkpoints block falls back to,
// and in a repository on only through global enable it is recorded before
// the first settings file is written (ensureDecidedBeforeFirstSettingsFile),
// so such a file never moves that clone off the backend it was using. A
// repository with a settings file, no checkpoints block and no recorded
// decision keeps the legacy git-branch default it was set up with.
func LoadCheckpointsConfigWithSource(ctx context.Context) (*CheckpointsConfig, CheckpointsSource, error) {
	// Env override wins over any settings file (precedence like ENTIRE_LOG_LEVEL).
	if cfg, ok := checkpointsConfigFromEnv(); ok {
		if err := cfg.validate(); err != nil {
			return nil, "", err
		}
		return cfg, CheckpointsSourceEnv, nil
	}

	base, local, err := checkpointsSettingsPaths(ctx)
	if err != nil {
		return nil, "", err
	}

	// "local replaces base wholesale": prefer a checkpoints block from local
	// settings; fall back to base only when local has none. We extract the raw
	// blocks fail-soft, then decode/validate just the one that wins — so a
	// malformed block in the overridden file never blocks the file that wins.
	raw, localExists := rawCheckpointsBlock(ctx, local)
	src, source := local, CheckpointsSourceLocal
	if raw == nil {
		var baseExists bool
		raw, baseExists = rawCheckpointsBlock(ctx, base)
		src, source = base, CheckpointsSourceProject
		if raw == nil {
			return checkpointsConfigBelowFiles(ctx, base, localExists || baseExists)
		}
	}

	var cfg CheckpointsConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	// DisallowUnknownFields surfaces typos (e.g. "primry") instead of silently
	// ignoring them. The trade-off is that this CLI is not forward-compatible
	// with checkpoints fields added by a newer CLI: an unknown field errors here.
	// Adding a field is therefore a coordinated rollout — ship the reader before
	// any writer emits the field. The error below points users at that cause.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, "", fmt.Errorf("%w in %s: %w; an unrecognized field can also mean this file was written by a newer CLI — confirm you are on the latest version", ErrInvalidCheckpointsConfig, src, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, "", err
	}
	if cloud, ok := claudeCloudCheckpointsConfig(ctx, &cfg, base); ok {
		return cloud, CheckpointsSourceClaudeCloud, nil
	}
	return &cfg, source, nil
}

// claudeCloudCheckpointsConfig returns the git-branch backend in place of a
// git-refs block from a settings file when this process runs in a Claude Code
// cloud session. That environment's GitHub proxy rejects pushes to
// refs/entire/*, so per-checkpoint refs would never leave the VM, while the
// entire/checkpoints/v1 branch pushes like any other branch. Every reader
// resolves a hex checkpoint on that branch in a git-refs repository.
//
// It is scoped so that a stray or forged CLAUDE_CODE_REMOTE does little:
//
//   - Only an explicit block in settings.json or settings.local.json is
//     replaced. The env override wins before this runs, and a user preference
//     or per-clone decision is left alone: a v1 branch pushed from the cloud
//     would otherwise move every later auto decision to git-branch for good.
//   - A clone holding checkpoints for manual upload keeps git-refs. The manual
//     policy does not apply to the v1 branch, so switching would upload what
//     the user chose to hold. An unreadable policy counts as manual.
//   - Nothing is recorded or written, so the switch lasts as long as the
//     process env does.
//
// The git-refs primary's config block is dropped (it does not apply to
// git-branch), and so is a git-branch mirror, which the primary now is.
func claudeCloudCheckpointsConfig(ctx context.Context, cfg *CheckpointsConfig, settingsFile string) (*CheckpointsConfig, bool) {
	if cfg.Primary.Type != autoBackendGitRefs || !cloudsession.IsClaudeCloud() {
		return nil, false
	}
	if clonePushPolicyHoldsCheckpoints(ctx, worktreeRootOfSettingsFile(settingsFile)) {
		logging.Info(ctx, "Claude Code cloud session: keeping git-refs, this clone uploads checkpoints manually")
		return nil, false
	}
	cloud := &CheckpointsConfig{Primary: BackendConfig{Type: autoBackendGitBranch}}
	for _, m := range cfg.Mirrors {
		if m.Type != autoBackendGitBranch {
			cloud.Mirrors = append(cloud.Mirrors, m)
		}
	}
	return cloud, true
}

// clonePushPolicyHoldsCheckpoints reports whether the clone at worktreeRoot
// uploads checkpoints only on request, failing closed when the policy cannot
// be read.
func clonePushPolicyHoldsCheckpoints(ctx context.Context, worktreeRoot string) bool {
	commonDir, err := cachedCommonDir(ctx, worktreeRoot)
	if err != nil {
		logging.Debug(ctx, "checkpoint push policy: git common dir unresolved", slog.String("error", err.Error()))
		return true
	}
	policy, err := LoadCheckpointPushPolicyAt(commonDir)
	if err != nil {
		logging.Debug(ctx, "checkpoint push policy unreadable", slog.String("error", err.Error()))
		return true
	}
	return policy == CheckpointPushPolicyManual
}

// checkpointsConfigBelowFiles resolves the layers under the two settings
// files. Existing setups are never switched:
//
//   - With a settings file (but no checkpoints block), only a decision this
//     clone already recorded applies; otherwise the repository keeps the legacy
//     git-branch default an older CLI set it up with. So a settings file that
//     appears later (`entire configure --local`, `entire enable --agent`) does
//     not move a clone decided as git-refs back to git-branch.
//   - With neither file, preferences.checkpoints applies, then the auto
//     decision, which is only made for a repository the user settings file
//     sets up.
//
// Every layer fails soft to the legacy default, like the file layers: backend
// selection must never block checkpoint construction.
//
// A settings file counts as present when it exists, even unreadable or
// malformed: such a repository was set up by an older CLI.
func checkpointsConfigBelowFiles(ctx context.Context, base string, settingsFilePresent bool) (*CheckpointsConfig, CheckpointsSource, error) {
	root := worktreeRootOfSettingsFile(base)
	if settingsFilePresent {
		if recorded := RecordedCheckpointBackend(ctx, root); recorded != "" {
			return &CheckpointsConfig{Primary: BackendConfig{Type: recorded}}, CheckpointsSourceAuto, nil
		}
		return nil, CheckpointsSourceDefault, nil
	}
	if prefs := loadUserOverlay(ctx).preferences; prefs != nil && prefs.Checkpoints != nil {
		if err := prefs.Checkpoints.validate(); err != nil {
			logging.Debug(ctx, "user checkpoints preference invalid; ignoring",
				slog.String("error", err.Error()))
		} else {
			return prefs.Checkpoints, CheckpointsSourceUser, nil
		}
	}
	if !UserTierConfiguresRepo(ctx, root) {
		return nil, CheckpointsSourceDefault, nil
	}
	answer, err := autoCheckpointBackend(ctx, root)
	if err != nil {
		// Never fall back to the legacy branch on a failed lookup: that would
		// create entire/checkpoints/v1 in a repository that may not want it.
		// Nothing is recorded, so the next write decides again. Warn: a clone
		// that does have the v1 branch would strand this write in git-refs.
		logging.Warn(ctx, "auto checkpoint backend unresolved; using git-refs for now",
			slog.String("error", err.Error()))
		return &CheckpointsConfig{Primary: BackendConfig{Type: autoBackendGitRefs}}, CheckpointsSourceAutoUnresolved, nil
	}
	return &CheckpointsConfig{Primary: BackendConfig{Type: answer.primary}}, answer.source, nil
}

// rawCheckpointsBlock returns the raw "checkpoints" JSON block from filePath, or
// nil when the file is absent/unreadable, has a whole-file syntax error, or has
// no checkpoints block, and whether the file exists (anything but ENOENT
// counts as existing). It never errors: unrelated breakage in a settings file
// must not block checkpoint construction (the strict Load path surfaces it for
// normal commands).
func rawCheckpointsBlock(ctx context.Context, filePath string) (json.RawMessage, bool) {
	data, err := readConfined(filePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			// A non-ENOENT read error (bad perms, settings.json is a directory or
			// an escaping symlink, etc.) is a broken/untrusted setup; stay
			// fail-soft so checkpoint construction defaults to git rather than
			// newly failing resume/explain/hooks.
			logging.Debug(ctx, "checkpoints config unreadable; defaulting to git backend",
				slog.String("path", filePath), slog.String("error", err.Error()))
			return nil, true
		}
		return nil, false
	}

	var env checkpointsEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		// Whole-file parse failure is unrelated breakage; stay fail-soft.
		return nil, true
	}
	if len(env.Checkpoints) == 0 {
		return nil, true
	}
	return env.Checkpoints, true
}

// checkpointsConfigFromEnv builds a CheckpointsConfig from the environment when
// EnvCheckpointsPrimary is set. Mirrors are taken from EnvCheckpointsMirrors as a
// comma-separated list of backend types (no per-backend config blocks — the env
// override is for backend selection only). Returns ok=false when no primary is
// set, leaving file-based resolution in charge.
func checkpointsConfigFromEnv() (*CheckpointsConfig, bool) {
	primary := strings.TrimSpace(os.Getenv(EnvCheckpointsPrimary))
	if primary == "" {
		return nil, false
	}
	cfg := &CheckpointsConfig{Primary: BackendConfig{Type: primary}}
	for _, m := range strings.Split(os.Getenv(EnvCheckpointsMirrors), ",") {
		if t := strings.TrimSpace(m); t != "" {
			cfg.Mirrors = append(cfg.Mirrors, BackendConfig{Type: t})
		}
	}
	return cfg, true
}

func (c *CheckpointsConfig) validate() error {
	if c.Primary.Type == "" {
		return fmt.Errorf("%w: checkpoints.primary.type is required", ErrInvalidCheckpointsConfig)
	}
	for i, m := range c.Mirrors {
		if m.Type == "" {
			return fmt.Errorf("%w: checkpoints.mirrors[%d].type is required", ErrInvalidCheckpointsConfig, i)
		}
	}
	return nil
}

// checkpointsSettingsPaths resolves the base and local settings file paths the
// same way Load does (minus clone preferences, which carry no checkpoint config).
func checkpointsSettingsPaths(ctx context.Context) (base, local string, err error) {
	if worktreeRoot, ok := worktreeRootFromContext(ctx); ok {
		base, local = worktreeSettingsPaths(worktreeRoot)
		return base, local, nil
	}
	return settingsAbsPaths(ctx)
}
