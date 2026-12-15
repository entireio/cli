package strategy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/redact"
)

// ResolvedRedaction holds the merged repository and user_redaction
// configuration for the current directory. Both EnsureRedactionConfigured and
// `entire redaction-config` use this single resolver so checkpoints and live
// streams never drift.
type ResolvedRedaction struct {
	Settings         *settings.EntireSettings
	User             *settings.UserRedaction
	Scanners         redact.ScannersConfig
	PIIEnabled       bool
	PII              redact.PIIConfig
	Inline           map[string]string
	Packs            []*redact.Pack
	UserRules        []redact.LabeledPattern
	SettingsLoadErr  error
	ScannerErr       error
	RulesUnloadedErr error
	PackLoadErr      error
	PackOpenErr      error
}

// ResolveRedactionConfig loads and merges repository settings, untracked local
// settings, .entire/redactors packs, and user_redaction rules for the current
// directory without mutating process-wide redact state.
func ResolveRedactionConfig(ctx context.Context, logger *slog.Logger) *ResolvedRedaction {
	// A canceled ctx (Ctrl-C mid-hook) would fail the settings read and leave
	// custom rules unconfigured — fail-open. Keep ctx values, not cancellation.
	ctx = context.WithoutCancel(ctx)

	res := &ResolvedRedaction{}
	s, err := settings.Load(ctx)
	if err != nil {
		if errors.Is(err, settings.ErrScannerConfig) {
			res.ScannerErr = err
			res.Settings = &settings.EntireSettings{}
			return res
		}
		res.SettingsLoadErr = err
		// Only a settings file that declares redaction can hold inline rules
		// or PII that now will not apply. Anything else (an unknown key from a
		// newer CLI, an unrelated invalid field) leaves built-ins and packs.
		if settings.DeclaresRedaction(ctx) {
			res.RulesUnloadedErr = fmt.Errorf("load settings: %w", err)
		}
		s = &settings.EntireSettings{}
	}
	res.Settings = s

	user := settings.LoadUserRedactionHere(ctx)
	res.User = user
	if user.Unloaded != nil && res.RulesUnloadedErr == nil {
		res.RulesUnloadedErr = fmt.Errorf("user_redaction: %w", user.Unloaded)
	}

	res.Scanners = redact.ScannersConfig{
		Betterleaks: s.BetterleaksEnabled() || user.EnablesBetterleaks(),
		Goredact:    s.GoredactEnabled() || user.EnablesGoredact(),
	}

	res.PIIEnabled = (s.Redaction != nil && s.Redaction.PII != nil && s.Redaction.PII.Enabled) || user.PIIEnabled()
	if res.PIIEnabled {
		res.PII = mergedPIIConfig(s, user, logger)
	}

	if s.Redaction != nil {
		res.Inline = s.Redaction.CustomRedactions
	}

	if root, rerr := entiredir.OpenForRead(ctx); rerr == nil {
		// root is a shared *os.Root owned by osroot.SharedChild; never close it.
		packs, skipped, lerr := redact.LoadPacksCountingSkipped(root.FS(), redact.RedactorsDirName, logger)
		res.Packs = packs
		if skipped > 0 && res.RulesUnloadedErr == nil {
			res.RulesUnloadedErr = fmt.Errorf("%d redactor pack file(s) skipped as unreadable or invalid", skipped)
		}
		if lerr != nil {
			res.PackLoadErr = lerr
			res.RulesUnloadedErr = fmt.Errorf("load redactor packs: %w", lerr)
		}
	} else if !errors.Is(rerr, fs.ErrNotExist) && !errors.Is(rerr, paths.ErrNotARepository) {
		res.PackOpenErr = rerr
		res.RulesUnloadedErr = fmt.Errorf("open .entire for redactor packs: %w", rerr)
	}

	res.UserRules = userCustomRules(user)
	return res
}
