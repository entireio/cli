package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/redact"
	"github.com/spf13/cobra"
)

// redactionConfigOutput is the JSON schema emitted by `entire redaction-config --json`.
// External plugins (such as entire-stream) consume it to apply the repository's
// and the user's redaction rules without importing cmd/entire/cli/settings.
type redactionConfigOutput struct {
	Scanners         redactionScannersConfig   `json:"scanners"`
	PII              redactionPIIConfig        `json:"pii"`
	Inline           map[string]string         `json:"inline,omitempty"`
	Packs            []redactionPackConfig     `json:"packs,omitempty"`
	UserRules        []redactionLabeledPattern `json:"user_rules,omitempty"`
	UserRulesChecked bool                      `json:"user_rules_checked"`
	Warnings         []string                  `json:"warnings,omitempty"`
}

type redactionScannersConfig struct {
	Betterleaks bool `json:"betterleaks"`
	Goredact    bool `json:"goredact"`
}

type redactionPIIConfig struct {
	Enabled        bool                      `json:"enabled"`
	Email          bool                      `json:"email,omitempty"`
	Phone          bool                      `json:"phone,omitempty"`
	Address        bool                      `json:"address,omitempty"`
	IP             bool                      `json:"ip,omitempty"`
	CustomPatterns map[string]string         `json:"custom_patterns,omitempty"`
	UserPatterns   []redactionLabeledPattern `json:"user_patterns,omitempty"`
}

type redactionPackConfig struct {
	Name    string                    `json:"name"`
	Version string                    `json:"version,omitempty"`
	Rules   []redactionPackRuleConfig `json:"rules,omitempty"`
}

type redactionPackRuleConfig struct {
	ID    string `json:"id"`
	Regex string `json:"regex"`
}

type redactionLabeledPattern struct {
	Label   string `json:"label"`
	Pattern string `json:"pattern"`
}

// newRedactionConfigCmd creates the hidden plumbing command that resolves and
// validates the effective redaction configuration for the current directory
// (repository settings, untracked local overrides, .entire/redactors packs,
// and user_redaction) and writes it as JSON to stdout.
func newRedactionConfigCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:    "redaction-config",
		Short:  "Print resolved redaction configuration as JSON",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_ = jsonOut // Always JSON; flag kept explicit for callers.
			cfg, err := resolveRedactionConfig(cmd.Context())
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			if err := enc.Encode(cfg); err != nil {
				return fmt.Errorf("encode redaction config: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "output as JSON")
	return cmd
}

func resolveRedactionConfig(ctx context.Context) (*redactionConfigOutput, error) {
	var warnings []string

	s, err := settings.Load(ctx)
	if err != nil {
		if errors.Is(err, settings.ErrScannerConfig) {
			return nil, fmt.Errorf("load settings: %w", err)
		}
		if settings.DeclaresRedaction(ctx) {
			return nil, fmt.Errorf("load settings: %w", err)
		}
		warnings = append(warnings, fmt.Sprintf("failed to load settings (%v); continuing with built-in and pack rules", err))
		s = &settings.EntireSettings{}
	}

	user := settings.LoadUserRedactionHere(ctx)
	if user.Unloaded != nil {
		return nil, fmt.Errorf("user_redaction: %w", user.Unloaded)
	}
	if user.Ignored != nil {
		warnings = append(warnings, fmt.Sprintf("user settings ignored (%v); user_redaction rules not applied", user.Ignored))
	}
	for _, rej := range user.Rejections {
		warnings = append(warnings, "user_redaction: "+rej)
	}

	betterleaks := s.BetterleaksEnabled() || user.EnablesBetterleaks()
	goredact := s.GoredactEnabled() || user.EnablesGoredact()
	if !betterleaks && !goredact {
		return nil, fmt.Errorf("%w: at least one scanner (betterleaks or goredact) must be enabled", settings.ErrScannerConfig)
	}
	if !betterleaks {
		warnings = append(warnings, "betterleaks scanner is disabled; only goredact entropy/pattern scanning is active")
	}

	if reason := s.LocalLayerRejection(); reason != "" {
		warnings = append(warnings, fmt.Sprintf("ignoring .entire/settings.local.json (%s); fix with: git rm --cached .entire/settings.local.json", reason))
	}

	piiOut, err := resolvePIIConfig(s, user)
	if err != nil {
		return nil, err
	}

	inline, err := resolveInlineRules(s)
	if err != nil {
		return nil, err
	}

	packs, err := resolvePackRules(ctx)
	if err != nil {
		return nil, err
	}

	userRules, err := resolveUserCustomRules(user)
	if err != nil {
		return nil, err
	}

	if s.Redaction != nil && s.Redaction.OpenAIPrivacyFilter != nil && s.Redaction.OpenAIPrivacyFilter.Enabled { //nolint:staticcheck // OPF is deprecated but still surfaced as a warning
		warnings = append(warnings, "redaction.openai_privacy_filter is enabled in repository settings, but live streaming does not run the external OPF subprocess")
	}

	return &redactionConfigOutput{
		Scanners: redactionScannersConfig{
			Betterleaks: betterleaks,
			Goredact:    goredact,
		},
		PII:              piiOut,
		Inline:           inline,
		Packs:            packs,
		UserRules:        userRules,
		UserRulesChecked: user.Ignored == nil,
		Warnings:         warnings,
	}, nil
}

func resolvePIIConfig(s *settings.EntireSettings, user *settings.UserRedaction) (redactionPIIConfig, error) {
	repoPII := s.Redaction != nil && s.Redaction.PII != nil && s.Redaction.PII.Enabled
	if !repoPII && !user.PIIEnabled() {
		return redactionPIIConfig{}, nil
	}

	out := redactionPIIConfig{Enabled: true}
	if repoPII {
		out.Email, out.Phone, out.Address, out.IP = s.Redaction.PII.Categories()
		if len(s.Redaction.PII.CustomPatterns) > 0 {
			out.CustomPatterns = make(map[string]string, len(s.Redaction.PII.CustomPatterns))
			for label, pat := range s.Redaction.PII.CustomPatterns {
				if err := redact.ValidatePattern(pat); err != nil {
					return redactionPIIConfig{}, fmt.Errorf("invalid pii.custom_patterns[%q]: %w", label, err)
				}
				out.CustomPatterns[label] = pat
			}
		}
	}

	uEmail, uPhone, uAddress, uIP := user.PIICategories()
	out.Email = out.Email || uEmail
	out.Phone = out.Phone || uPhone
	out.Address = out.Address || uAddress
	out.IP = out.IP || uIP
	for _, p := range user.PIIPatterns() {
		if err := redact.ValidatePattern(p.Pattern); err != nil {
			return redactionPIIConfig{}, fmt.Errorf("invalid user_redaction pii pattern %q: %w", p.Label, err)
		}
		out.UserPatterns = append(out.UserPatterns, redactionLabeledPattern{
			Label:   p.Label,
			Pattern: p.Pattern,
		})
	}
	return out, nil
}

func resolveInlineRules(s *settings.EntireSettings) (map[string]string, error) {
	if s.Redaction == nil || len(s.Redaction.CustomRedactions) == 0 {
		return map[string]string{}, nil
	}
	inline := make(map[string]string, len(s.Redaction.CustomRedactions))
	for label, pat := range s.Redaction.CustomRedactions {
		if err := redact.ValidatePattern(pat); err != nil {
			return nil, fmt.Errorf("invalid custom_redactions[%q]: %w", label, err)
		}
		inline[label] = pat
	}
	return inline, nil
}

func resolvePackRules(ctx context.Context) ([]redactionPackConfig, error) {
	root, rerr := entiredir.OpenForRead(ctx)
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) || errors.Is(rerr, paths.ErrNotARepository) {
			return nil, nil
		}
		return nil, fmt.Errorf("open .entire for redactor packs: %w", rerr)
	}
	// root is a shared *os.Root owned by osroot.SharedChild; never close it.
	packs, skipped, err := redact.LoadPacksCountingSkipped(root.FS(), redact.RedactorsDirName, nil)
	if err != nil {
		return nil, fmt.Errorf("load redactor packs: %w", err)
	}
	if skipped > 0 {
		return nil, fmt.Errorf("%d redactor pack file(s) skipped as unreadable or invalid", skipped)
	}
	if len(packs) == 0 {
		return nil, nil
	}
	out := make([]redactionPackConfig, 0, len(packs))
	for _, p := range packs {
		po := redactionPackConfig{
			Name:    p.Name,
			Version: p.Version,
			Rules:   make([]redactionPackRuleConfig, 0, len(p.Rules)),
		}
		for _, r := range p.Rules {
			if err := redact.ValidatePattern(r.Regex); err != nil {
				return nil, fmt.Errorf("invalid redactor pack %q rule %q: %w", p.Name, r.ID, err)
			}
			po.Rules = append(po.Rules, redactionPackRuleConfig{
				ID:    r.ID,
				Regex: r.Regex,
			})
		}
		out = append(out, po)
	}
	return out, nil
}

func resolveUserCustomRules(user *settings.UserRedaction) ([]redactionLabeledPattern, error) {
	patterns := user.CustomRedactions()
	if len(patterns) == 0 {
		return nil, nil
	}
	rules := make([]redactionLabeledPattern, 0, len(patterns))
	for _, p := range patterns {
		label := p.Source + "/" + p.Label
		if err := redact.ValidatePattern(p.Pattern); err != nil {
			return nil, fmt.Errorf("invalid user_redaction rule %q: %w", label, err)
		}
		rules = append(rules, redactionLabeledPattern{
			Label:   label,
			Pattern: p.Pattern,
		})
	}
	return rules, nil
}
