package redact

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// resetCustomRulesForTest clears the package-level config so tests don't leak
// state into each other. Tests cannot run in parallel against the global, so
// the helper is invoked at top-of-test in a t.Cleanup pattern.
func resetCustomRulesForTest(t *testing.T) {
	t.Helper()
	customConfigMu.Lock()
	customConfig = nil
	customConfigMu.Unlock()
	t.Cleanup(func() {
		customConfigMu.Lock()
		customConfig = nil
		customConfigMu.Unlock()
	})
}

// captureSlogForTest installs a slog handler that writes JSON lines to buf.
// Returns a restore function the caller defers. Tests use this to assert
// that ConfigureCustomRules emits the right warnings for failing samples.
func captureSlogForTest(buf *bytes.Buffer) func() {
	prev := slog.Default()
	h := slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})
	slog.SetDefault(slog.New(h))
	return func() { slog.SetDefault(prev) }
}

func TestConfigureCustomRules_SkipsInvalidRegexAndContinues(t *testing.T) {
	resetCustomRulesForTest(t)

	ConfigureCustomRules(CustomRulesConfig{
		Inline: map[string]string{
			"valid":   `[A-Z]{8}`,
			"invalid": `[unterminated`,
		},
	})

	cfg := getCustomRulesConfig()
	if cfg == nil {
		t.Fatal("expected config")
	}
	if got := len(cfg.rules); got != 1 {
		t.Fatalf("rules: want 1 (invalid dropped), have %d", got)
	}
	if cfg.rules[0].label != "valid" {
		t.Errorf("label: want valid, have %q", cfg.rules[0].label)
	}
}

// The configured count is what the user wrote; the active count is what
// scans. The gap between them is the rules that never run, and it is the only
// way a reader can tell an inert configuration from "no custom rules".
func TestCustomRulesStatus_ConfiguredVersusActive(t *testing.T) {
	resetCustomRulesForTest(t)

	configured, active := CustomRulesStatus()
	if configured != 0 || active != 0 {
		t.Fatalf("unconfigured: want (0, 0), have (%d, %d)", configured, active)
	}

	ConfigureCustomRules(CustomRulesConfig{
		Inline: map[string]string{
			"valid":   `[A-Z]{8}`,
			"invalid": `[unterminated`,
			"empty":   `x*`,
		},
	})

	configured, active = CustomRulesStatus()
	if configured != 3 {
		t.Errorf("configured: want 3, have %d", configured)
	}
	if active != 1 {
		t.Errorf("active: want 1, have %d", active)
	}
}

// A pack's rules count as configured even when none of them compiles.
func TestCustomRulesStatus_CountsPackRules(t *testing.T) {
	resetCustomRulesForTest(t)

	ConfigureCustomRules(CustomRulesConfig{
		Packs: []*Pack{{
			Name: "acme",
			Rules: []Rule{
				{ID: "token", Regex: `ACME_[0-9]{4}`},
				{ID: "broken", Regex: `[unterminated`},
			},
		}},
	})

	configured, active := CustomRulesStatus()
	if configured != 2 {
		t.Errorf("configured: want 2, have %d", configured)
	}
	if active != 1 {
		t.Errorf("active: want 1, have %d", active)
	}
}

func TestConfigureCustomRules_ConcurrentReadsAndWrites(t *testing.T) {
	resetCustomRulesForTest(t)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			ConfigureCustomRules(CustomRulesConfig{Inline: map[string]string{"x": `[a-z]+`}})
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			_ = getCustomRulesConfig()
		}
	}()
	wg.Wait()
}

func TestString_CustomRuleEndToEnd(t *testing.T) {
	resetCustomRulesForTest(t)
	ConfigureCustomRules(CustomRulesConfig{
		Inline: map[string]string{
			"acme_token": `ACME_TOKEN_[A-Za-z0-9]{20,}`,
		},
	})

	in := "first=ACME_TOKEN_abc123def456ghi789jkl second=ACME_TOKEN_zyx987wvu654tsr321qpo"
	out := String(in)

	if got := strings.Count(out, "REDACTED"); got != 2 {
		t.Errorf("REDACTED count: want 2, have %d in %q", got, out)
	}
	if contains(t, out, "ACME_TOKEN_") {
		t.Errorf("raw token leaked into output: %q", out)
	}
	if contains(t, out, "[REDACTED_") {
		t.Errorf("custom rule used PII-style token: %q", out)
	}
}

func TestString_CustomRuleNotConfiguredIsNoop(t *testing.T) {
	resetCustomRulesForTest(t)

	in := "T_aaaaaa T_bbbbbb"
	if got := String(in); got != in {
		t.Errorf("expected unchanged %q, got %q", in, got)
	}
}

func contains(t *testing.T, s, sub string) bool {
	t.Helper()
	return strings.Contains(s, sub)
}

func TestConfigureCustomRules_SamplesPassEmitNoWarn(t *testing.T) {
	resetCustomRulesForTest(t)

	var buf bytes.Buffer
	restore := captureSlogForTest(&buf)
	defer restore()

	pack := &Pack{
		Name:    "ok",
		Version: "1.0.0",
		Rules: []Rule{
			{
				ID:    "match",
				Regex: `T_[a-z]{6}`,
				Samples: []Sample{
					{Input: "T_abcdef", Redacted: true},
					{Input: "T_short", Redacted: false},
				},
			},
		},
		sourcePath: "ok.yaml",
	}

	ConfigureCustomRules(CustomRulesConfig{Packs: []*Pack{pack}})

	if strings.Contains(buf.String(), `"sample"`) {
		t.Errorf("expected no sample warnings, got logs: %s", buf.String())
	}
}

func TestConfigureCustomRules_SamplesFailEmitWarnButKeepRule(t *testing.T) {
	resetCustomRulesForTest(t)

	var buf bytes.Buffer
	restore := captureSlogForTest(&buf)
	defer restore()

	pack := &Pack{
		Name:    "bad-sample",
		Version: "1.0.0",
		Rules: []Rule{
			{
				ID:    "match",
				Regex: `T_[a-z]{6}`,
				Samples: []Sample{
					{Input: "no_match", Redacted: true},
				},
			},
		},
		sourcePath: "bad-sample.yaml",
	}

	ConfigureCustomRules(CustomRulesConfig{Packs: []*Pack{pack}})

	logs := buf.String()
	if !strings.Contains(logs, `bad-sample.yaml`) {
		t.Errorf("warn missing pack path: %s", logs)
	}
	if !strings.Contains(logs, `"rule":"match"`) {
		t.Errorf("warn missing rule id: %s", logs)
	}

	cfg := getCustomRulesConfig()
	if cfg == nil || len(cfg.rules) != 1 {
		t.Fatalf("rule should remain active despite failing sample, have %v", cfg)
	}
}

// TestConfigureCustomRules_CompileErrorDoesNotLogPattern pins the privacy
// contract for compile-failure warnings: regexp error strings quote the
// pattern verbatim, and these warnings persist to .entire/logs/ and ship in
// doctor bundles — a pasted-literal-secret-as-pattern must not leak there.
func TestConfigureCustomRules_CompileErrorDoesNotLogPattern(t *testing.T) {
	resetCustomRulesForTest(t)

	var buf bytes.Buffer
	restore := captureSlogForTest(&buf)
	defer restore()

	// Trailing "(" specifically: Go's missing-closing-paren error quotes the
	// FULL pattern ("missing closing ): `SECRET_LITERAL_hunter2(`"), unlike
	// the missing-bracket error, which quotes only the offending "[" — a
	// bracket fixture would pass even against unsanitized err.Error() logging.
	const leakyPattern = `SECRET_LITERAL_hunter2(`
	ConfigureCustomRules(CustomRulesConfig{
		Inline: map[string]string{"oops": leakyPattern},
	})

	logs := buf.String()
	if !strings.Contains(logs, "skipping invalid custom_redactions pattern") {
		t.Fatalf("expected a compile warning, got logs: %s", logs)
	}
	if strings.Contains(logs, "SECRET_LITERAL_hunter2") {
		t.Errorf("compile warning leaked the raw pattern: %s", logs)
	}
	if !strings.Contains(logs, `"label":"oops"`) {
		t.Errorf("warning must still identify the failing rule by label: %s", logs)
	}
}

func TestConfigureCustomRules_SampleMismatchWarnDoesNotLogRawInput(t *testing.T) {
	resetCustomRulesForTest(t)

	var buf bytes.Buffer
	restore := captureSlogForTest(&buf)
	defer restore()

	const sample = "ACME_TOKEN_should_not_appear_in_logs_1234567890"
	pack := &Pack{
		Name:    "safe-logs",
		Version: "1.0.0",
		Rules: []Rule{
			{
				ID:      "sample",
				Regex:   `NEVER_MATCHES`,
				Samples: []Sample{{Input: sample, Redacted: true}},
			},
		},
		sourcePath: "safe-logs.yaml",
	}

	ConfigureCustomRules(CustomRulesConfig{Packs: []*Pack{pack}})

	logs := buf.String()
	if strings.Contains(logs, sample) {
		t.Fatalf("sample mismatch log leaked raw sample: %s", logs)
	}
	if !strings.Contains(logs, `"sample_index":0`) {
		t.Errorf("warn missing sample index: %s", logs)
	}
	if !strings.Contains(logs, `"sample_length":`) {
		t.Errorf("warn missing sample length: %s", logs)
	}
}

// TestConfigureCustomRules_SkipsEmptyMatchingPatterns covers patterns that can
// match zero characters. Applied, each zero-length match inserts a REDACTED
// token, shredding every string including JSON "type" values; the
// alternation case also never matches its real branch.
func TestConfigureCustomRules_SkipsEmptyMatchingPatterns(t *testing.T) {
	const jsonl = `{"type":"user","message":"hello world"}` + "\n"
	tests := []struct {
		name    string
		pattern string
	}{
		{"empty", ``},
		{"star", `x*`},
		{"trailing pipe", `ACME-[0-9]{8}|`},
		{"optional group", `(EMP-\d{6})?`},
		{"word boundary alternative", `\b|ACME-[0-9]{8}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetCustomRulesForTest(t)
			var buf bytes.Buffer

			ConfigureCustomRules(CustomRulesConfig{
				Inline: map[string]string{"codename": tt.pattern},
				Logger: slog.New(slog.NewJSONHandler(&buf, nil)),
			})

			if got := ActiveCustomRules(); got != 0 {
				t.Errorf("ActiveCustomRules: want 0, have %d", got)
			}
			for range 3 {
				if got := String("hello world"); got != "hello world" {
					t.Fatalf("String changed plain text: %q", got)
				}
			}
			got, err := JSONLContent(jsonl)
			if err != nil {
				t.Fatalf("JSONLContent: %v", err)
			}
			if got != jsonl {
				t.Errorf("JSONLContent changed transcript: %q", got)
			}

			logs := buf.String()
			if n := strings.Count(logs, "skipping invalid custom_redactions pattern"); n != 1 {
				t.Errorf("want exactly one warning, have %d: %s", n, logs)
			}
			for _, want := range []string{`"label":"codename"`, `"error":"pattern can match the empty string"`} {
				if !strings.Contains(logs, want) {
					t.Errorf("warning missing %s: %s", want, logs)
				}
			}
			if strings.Contains(logs, "ACME") || strings.Contains(logs, "EMP") {
				t.Errorf("warning leaked the pattern text: %s", logs)
			}
		})
	}
}

func TestConfigureCustomRules_EmptyMatchingRuleLeavesOthersActive(t *testing.T) {
	resetCustomRulesForTest(t)

	ConfigureCustomRules(CustomRulesConfig{
		Inline: map[string]string{
			"codename": "",
			"acme":     `ACME-[0-9]{8}`,
		},
		Logger: slog.New(slog.DiscardHandler),
	})

	if got := ActiveCustomRules(); got != 1 {
		t.Errorf("ActiveCustomRules: want 1, have %d", got)
	}
	if got, want := String("deploy ACME-12345678 to prod"), "deploy REDACTED to prod"; got != want {
		t.Errorf("String: want %q, have %q", want, got)
	}
}

// TestConfigureCustomRules_PackSkipsOnlyEmptyMatchingRule pins that one bad
// rule costs only itself: the rest of its pack stays active.
func TestConfigureCustomRules_PackSkipsOnlyEmptyMatchingRule(t *testing.T) {
	resetCustomRulesForTest(t)
	var buf bytes.Buffer

	pack, err := ParsePack([]byte(`name: acme
version: 1.0.0
rules:
  - id: loose
    regex: 'ACME-[0-9]{8}|'
  - id: session
    regex: 'asess_[a-f0-9]{8}'
`), "acme.yaml")
	if err != nil {
		t.Fatalf("ParsePack: %v", err)
	}
	ConfigureCustomRules(CustomRulesConfig{
		Packs:  []*Pack{pack},
		Logger: slog.New(slog.NewJSONHandler(&buf, nil)),
	})

	if got := ActiveCustomRules(); got != 1 {
		t.Errorf("ActiveCustomRules: want 1, have %d", got)
	}
	in := "token ACME-12345678 session asess_deadbeef"
	if got, want := String(in), "token ACME-12345678 session REDACTED"; got != want {
		t.Errorf("String: want %q, have %q", want, got)
	}
	logs := buf.String()
	for _, want := range []string{
		"skipping invalid pack rule",
		`"pack":"acme.yaml"`,
		`"rule":"loose"`,
		`"error":"pattern can match the empty string"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("warning missing %s: %s", want, logs)
		}
	}
}
