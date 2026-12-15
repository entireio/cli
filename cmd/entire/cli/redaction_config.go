package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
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
// and user_redaction).
func newRedactionConfigCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:    "redaction-config",
		Short:  "Print resolved redaction configuration",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := buildRedactionConfigOutput(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOut {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				if err := enc.Encode(cfg); err != nil {
					return fmt.Errorf("encode redaction config: %w", err)
				}
				return nil
			}
			writeRedactionConfigSummary(cmd.OutOrStdout(), cfg)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "output as JSON")
	return cmd
}

func writeRedactionConfigSummary(w io.Writer, cfg *redactionConfigOutput) {
	packRules := 0
	for _, p := range cfg.Packs {
		packRules += len(p.Rules)
	}
	fmt.Fprintf(w, "scanners: betterleaks=%t goredact=%t\n", cfg.Scanners.Betterleaks, cfg.Scanners.Goredact)
	fmt.Fprintf(w, "pii: enabled=%t\n", cfg.PII.Enabled)
	fmt.Fprintf(w, "rules: inline=%d packs=%d (%d rules) user=%d (checked=%t)\n",
		len(cfg.Inline), len(cfg.Packs), packRules, len(cfg.UserRules), cfg.UserRulesChecked)
	for _, warn := range cfg.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
}

func buildRedactionConfigOutput(ctx context.Context) (*redactionConfigOutput, error) {
	res := strategy.ResolveRedactionConfig(ctx, nil)
	if res.ScannerErr != nil {
		return nil, fmt.Errorf("load settings: %w", res.ScannerErr)
	}
	if res.RulesUnloadedErr != nil {
		return nil, res.RulesUnloadedErr
	}
	if !res.Scanners.Betterleaks && !res.Scanners.Goredact {
		return nil, fmt.Errorf("%w: at least one scanner (betterleaks or goredact) must be enabled", settings.ErrScannerConfig)
	}

	var warnings []string
	if res.SettingsLoadErr != nil {
		warnings = append(warnings, fmt.Sprintf("failed to load settings (%v); continuing with built-in and pack rules", res.SettingsLoadErr))
	}
	if res.User.Ignored != nil {
		warnings = append(warnings, fmt.Sprintf("user settings ignored (%v); user_redaction rules not applied", res.User.Ignored))
	}
	for _, rej := range res.User.Rejections {
		warnings = append(warnings, "user_redaction: "+rej)
	}
	if !res.Scanners.Betterleaks {
		warnings = append(warnings, "betterleaks scanner is disabled; only goredact entropy/pattern scanning is active")
	}
	if reason := res.Settings.LocalLayerRejection(); reason != "" {
		warnings = append(warnings, fmt.Sprintf("ignoring .entire/settings.local.json (%s); fix with: git rm --cached .entire/settings.local.json", reason))
	}
	if res.Settings.Redaction != nil && res.Settings.Redaction.OpenAIPrivacyFilter != nil && res.Settings.Redaction.OpenAIPrivacyFilter.Enabled { //nolint:staticcheck // OPF is deprecated but still surfaced as a warning
		warnings = append(warnings, "redaction.openai_privacy_filter is enabled in repository settings, but live streaming does not run the external OPF subprocess")
	}

	piiOut, err := convertPIIConfig(res)
	if err != nil {
		return nil, err
	}
	inline, err := validateInlineRules(res.Inline)
	if err != nil {
		return nil, err
	}
	packs, err := convertPackRules(res.Packs)
	if err != nil {
		return nil, err
	}
	userRules, err := convertUserRules(res.UserRules)
	if err != nil {
		return nil, err
	}

	return &redactionConfigOutput{
		Scanners: redactionScannersConfig{
			Betterleaks: res.Scanners.Betterleaks,
			Goredact:    res.Scanners.Goredact,
		},
		PII:              piiOut,
		Inline:           inline,
		Packs:            packs,
		UserRules:        userRules,
		UserRulesChecked: res.User.Ignored == nil,
		Warnings:         warnings,
	}, nil
}

func convertPIIConfig(res *strategy.ResolvedRedaction) (redactionPIIConfig, error) {
	if !res.PIIEnabled {
		return redactionPIIConfig{}, nil
	}
	out := redactionPIIConfig{
		Enabled: true,
		Email:   res.PII.Categories[redact.PIIEmail],
		Phone:   res.PII.Categories[redact.PIIPhone],
		Address: res.PII.Categories[redact.PIIAddress],
		IP:      res.PII.Categories[redact.PIIIP],
	}
	if len(res.PII.CustomPatterns) > 0 {
		out.CustomPatterns = make(map[string]string, len(res.PII.CustomPatterns))
		for label, pat := range res.PII.CustomPatterns {
			if err := redact.ValidatePattern(pat); err != nil {
				return redactionPIIConfig{}, fmt.Errorf("invalid pii.custom_patterns[%q]: %w", label, err)
			}
			out.CustomPatterns[label] = pat
		}
	}
	for _, p := range res.PII.UserPatterns {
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

func validateInlineRules(src map[string]string) (map[string]string, error) {
	if len(src) == 0 {
		return map[string]string{}, nil
	}
	out := make(map[string]string, len(src))
	for label, pat := range src {
		if err := redact.ValidatePattern(pat); err != nil {
			return nil, fmt.Errorf("invalid custom_redactions[%q]: %w", label, err)
		}
		out[label] = pat
	}
	return out, nil
}

func convertPackRules(packs []*redact.Pack) ([]redactionPackConfig, error) {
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

func convertUserRules(rules []redact.LabeledPattern) ([]redactionLabeledPattern, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	out := make([]redactionLabeledPattern, 0, len(rules))
	for _, r := range rules {
		if err := redact.ValidatePattern(r.Pattern); err != nil {
			return nil, fmt.Errorf("invalid user_redaction rule %q: %w", r.Label, err)
		}
		out = append(out, redactionLabeledPattern{
			Label:   r.Label,
			Pattern: r.Pattern,
		})
	}
	return out, nil
}
