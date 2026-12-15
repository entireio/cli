package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// Friendly aliases for the two selectable checkpoint backends. Users type these
// on --checkpoint-backend; they map to the canonical backend types stored in
// settings (checkpoint.BackendTypeGitBranch / checkpoint.BackendTypeGitRefs).
const (
	checkpointBackendBranchAlias = "branch"
	checkpointBackendRefsAlias   = "refs"
)

// checkpointBackendFlagUsage is the shared --checkpoint-backend help text. Both
// `enable` and `configure` register the flag, so it lives here rather than being
// spelled twice: the two commands drifting would advertise two different stories
// about which backend a repo gets.
//
// It names refs as the default rather than merely "recommended", because that is
// what a first-time `entire enable` writes, with no prompt (see
// enableCheckpointBackend). branch is labelled legacy: it is an explicit
// escape hatch for interoperating with older clients, not a co-equal choice.
const checkpointBackendFlagUsage = "Checkpoint storage backend: " +
	checkpointBackendRefsAlias + " (default; one git ref per checkpoint) or " +
	checkpointBackendBranchAlias + " (legacy shared entire/checkpoints/v1 branch)"

// resolveCheckpointBackendType maps a user-facing backend name to the canonical
// settings backend type and validates it may serve as the primary. It accepts
// the friendly aliases "branch"/"refs" and the canonical "git-branch"/"git-refs"
// (case-insensitive). An unknown or non-git-backed value is rejected via the
// checkpoint registry, so the error text stays in sync with the backend list.
func resolveCheckpointBackendType(name string) (string, error) {
	typ := strings.ToLower(strings.TrimSpace(name))
	switch typ {
	case checkpointBackendBranchAlias:
		typ = checkpoint.BackendTypeGitBranch
	case checkpointBackendRefsAlias:
		typ = checkpoint.BackendTypeGitRefs
	}
	if err := checkpoint.ValidatePrimaryBackend(typ); err != nil {
		return "", fmt.Errorf("invalid --%s: %w", flagCheckpointBackend, err)
	}
	return typ, nil
}

// primaryBackendIsRefsAfter reports whether the primary checkpoint backend is
// git-refs once this configure run applies flagValue, its --checkpoint-backend
// (empty when not given).
func primaryBackendIsRefsAfter(ctx context.Context, flagValue string) (bool, error) {
	if flagValue != "" {
		typ, err := resolveCheckpointBackendType(flagValue)
		if err != nil {
			return false, err
		}
		return typ == checkpoint.BackendTypeGitRefs, nil
	}
	cfg, err := settings.LoadCheckpointsConfig(ctx)
	if err != nil {
		return false, fmt.Errorf("read checkpoint backend: %w", err)
	}
	return checkpoint.PrimaryIsRefs(cfg), nil
}

// applyCheckpointBackend sets the primary checkpoint backend on settings,
// preserving any existing mirrors except one whose type would collide with the
// new primary (the one-of-each-type topology rule enforced in checkpoint.Open).
// Switching the primary on an existing repo is safe: new checkpoints use the new
// backend while read routing keeps prior checkpoints readable in their original
// format.
func applyCheckpointBackend(s *EntireSettings, typ string) {
	cfg := s.Checkpoints
	if cfg == nil {
		cfg = &settings.CheckpointsConfig{}
	}
	cfg.Primary = settings.BackendConfig{Type: typ}
	cfg.Mirrors = slices.DeleteFunc(cfg.Mirrors, func(m settings.BackendConfig) bool {
		return m.Type == typ
	})
	s.Checkpoints = cfg
}

// applyCheckpointBackendFlag resolves and applies a --checkpoint-backend value to
// settings when it is non-empty; a no-op otherwise. Used by the fresh-repo enable
// paths (interactive setup and --agent), which mutate an in-memory settings
// object before their own save. Existing-repo enable and configure use
// updateCheckpointBackend instead.
func applyCheckpointBackendFlag(s *EntireSettings, backend string) error {
	if backend == "" {
		return nil
	}
	typ, err := resolveCheckpointBackendType(backend)
	if err != nil {
		return err
	}
	applyCheckpointBackend(s, typ)
	return nil
}

// updateCheckpointBackend persists opts.CheckpointBackend to the target settings
// file. Used by `entire configure` and by `entire enable` on repos that are
// already set up (both operate on an on-disk file rather than the in-memory
// settings the fresh-setup flow builds).
func updateCheckpointBackend(ctx context.Context, w io.Writer, opts EnableOptions) error {
	typ, err := resolveCheckpointBackendType(opts.CheckpointBackend)
	if err != nil {
		return err
	}

	targetFile, configDisplay := settingsTargetFile(ctx, opts.UseLocalSettings, opts.UseProjectSettings)
	targetFileAbs, err := paths.AbsPath(ctx, targetFile)
	if err != nil {
		targetFileAbs = targetFile
	}

	s, err := settings.LoadFromFile(targetFileAbs)
	if err != nil {
		return fmt.Errorf("failed to load settings: %w", err)
	}

	// Entire checkpoint repositories take git-refs only: refuse to move a
	// clone that pushes to one onto the v1 branch.
	if merged, err := settings.Load(ctx); err == nil {
		if cr := merged.GetCheckpointRemote(); cr != nil && strings.EqualFold(strings.TrimSpace(cr.Provider), checkpointProviderEntire) {
			// The configured repo as is: a malformed one is still an Entire
			// store, and must not slip past this check by failing to parse.
			if err := entireStoreBackendError(ctx, strings.TrimSpace(cr.Repo), typ); err != nil {
				return err
			}
		}
	}

	applyCheckpointBackend(s, typ)

	if err := settings.SaveOptionsToFile(ctx, s, targetFile); err != nil {
		return fmt.Errorf("failed to save settings: %w", err)
	}

	fmt.Fprintf(w, "✓ Checkpoint backend set to %s (%s)\n", typ, configDisplay)
	return nil
}

// checkpointBackendInEffect is the primary backend checkpoints are written to
// and where that choice came from, for `entire status`. ok is false when the
// checkpoints config is invalid; that error surfaces through checkpoint.Open.
func checkpointBackendInEffect(ctx context.Context) (backend string, source settings.CheckpointsSource, ok bool) {
	cfg, source, err := settings.LoadCheckpointsConfigWithSource(ctx)
	if err != nil {
		return "", "", false
	}
	backend = checkpoint.BackendTypeGitBranch
	if cfg != nil && cfg.Primary.Type != "" {
		backend = cfg.Primary.Type
	}
	return backend, source, true
}

// checkpointBackendSourceText describes a CheckpointsSource for status text.
func checkpointBackendSourceText(source settings.CheckpointsSource) string {
	switch source {
	case settings.CheckpointsSourceEnv:
		return settings.EnvCheckpointsPrimary
	case settings.CheckpointsSourceLocal:
		return settings.EntireSettingsLocalFile
	case settings.CheckpointsSourceProject:
		return settings.EntireSettingsFile
	case settings.CheckpointsSourceUser:
		return "your user settings"
	case settings.CheckpointsSourceAuto:
		return "decided for this clone"
	case settings.CheckpointsSourceAutoV1Branch:
		return "this clone has the legacy branch"
	case settings.CheckpointsSourceAutoUndecided:
		return "no legacy branch found; recorded before the first checkpoint"
	case settings.CheckpointsSourceAutoUnresolved:
		return "legacy branch lookup failed; deciding again before the next checkpoint"
	case settings.CheckpointsSourceDefault:
		return "default"
	default:
		return string(source)
	}
}
