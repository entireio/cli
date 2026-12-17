package redact

import (
	"strings"
	"testing"
)

func TestUnemphasize(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, input, want string }{
		{"no underscore", "10.0.0.5", "10.0.0.5"},
		{"single", "_10.0.0.5_", " 10.0.0.5 "},
		{"double", "__10.0.0.5__", "  10.0.0.5  "},
		{"in a sentence", "host is _10.0.0.5_.", "host is  10.0.0.5 ."},
		{"after a colon and space", "address: _Calle Mayor 5_", "address:  Calle Mayor 5 "},
		{"inside parentheses", "(_10.0.0.5_)", "( 10.0.0.5 )"},
		{"inside bold", "**_10.0.0.5_**", "** 10.0.0.5 **"},
		{"two on a line", "_a_ and _b_", " a  and  b "},
		{"nested", "__a _b_ c__", "  a  b  c  "},
		{"after an escape left in the text", `x\n_10.0.0.5_`, `x\n 10.0.0.5 `},
		{"before an escape left in the text", `_10.0.0.5_\n`, ` 10.0.0.5 \n`},
		{"multibyte text", "_Hauptstraße 12_", " Hauptstraße 12 "},
		{"snake_case", "file_10.0.0.5", "file_10.0.0.5"},
		{"snake_case on both sides", "a_10.0.0.5_b", "a_10.0.0.5_b"},
		{"dunder name reads as strong emphasis, as in markdown", "x = __init__", "x =   init  "},
		{"dunder before an at sign", "__init__@example.com", "__init__@example.com"},
		{"inside an email local part", "_john_.smith@corp.com", "_john_.smith@corp.com"},
		{"before a period and an address in the next sentence", "_x_. a@corp.com", " x . a@corp.com"},
		{"opening run only", "_private value", "_private value"},
		{"closing run only", "value_ here", "value_ here"},
		{"runs of different lengths", "__a_ b", "__a_ b"},
		{"space after the opening run", "_ a_", "_ a_"},
		{"space before the closing run", "_a _", "_a _"},
		{"across a line break", "_a\nb_", "_a\nb_"},
		{"lone underscores", "_ _", "_ _"},
		{"opening run past the limit", "__x " + strings.Repeat("_a ", maxOpenRuns) + "y__", "__x " + strings.Repeat("_a ", maxOpenRuns) + "y__"},
		{"opening run within the limit", "__x " + strings.Repeat("_a ", maxOpenRuns-1) + "y__", "  x " + strings.Repeat("_a ", maxOpenRuns-1) + "y  "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := unemphasize(tt.input)
			if got != tt.want {
				t.Errorf("unemphasize(%q) = %q, want %q", tt.input, got, tt.want)
			}
			if len(got) != len(tt.input) {
				t.Errorf("unemphasize(%q) changed the length: %d, want %d", tt.input, len(got), len(tt.input))
			}
		})
	}
}

func TestDetectPII_MarkdownUnderscoreEmphasis(t *testing.T) {
	t.Parallel()
	cfg := &PIIConfig{
		Enabled: true,
		Categories: map[PIICategory]bool{
			PIIEmail: true, PIIPhone: true, PIIAddress: true, PIIIP: true,
		},
	}
	redacted := []struct{ name, input, want string }{
		{"email", "mail _jane.doe@example.com_", "mail _[REDACTED_EMAIL]_"},
		{"email in strong emphasis", "__jane.doe@example.com__", "__[REDACTED_EMAIL]__"},
		{"email before a period", "write to _jane.doe@example.com_.", "write to _[REDACTED_EMAIL]_."},
		{"North American phone", "_555-123-4567_", "_[REDACTED_PHONE]_"},
		{"North American phone in strong emphasis", "__555-123-4567__", "__[REDACTED_PHONE]__"},
		{"international phone", "_+44 20 7946 0958_", "_[REDACTED_PHONE]_"},
		{"international phone in strong emphasis", "__+49 (0) 30 / 2312 5678__", "__[REDACTED_PHONE]__"},
		{"IPv4", "host _10.0.0.5_", "host _[REDACTED_IP]_"},
		{"IPv4 in strong emphasis", "__10.0.0.5__", "__[REDACTED_IP]__"},
		{"IPv6", "_fe80::1_", "_[REDACTED_IP]_"},
		{"US address", "_123 Main St_", "_[REDACTED_ADDRESS]_"},
		{"US address in strong emphasis", "__123 Main Street__", "__[REDACTED_ADDRESS]__"},
		{"US address and city", "_123 Main St, Springfield_", "_[REDACTED_ADDRESS]_"},
		{"US address with state and ZIP", "_5 Main St, Springfield, IL 62701_", "_[REDACTED_ADDRESS]_"},
		{"US address with region only", "_5 Main St, OR 97477_", "_[REDACTED_ADDRESS]_"},
		{"UK postcode in strong emphasis", "__221 Baker Street, London NW1 6XE__", "__[REDACTED_ADDRESS]__"},
		{"French street line", "_12 rue de la Paix_", "_[REDACTED_ADDRESS]_"},
		{"Italian street line in strong emphasis", "__Via Roma 12__", "__[REDACTED_ADDRESS]__"},
		{"German street line", "_Hauptstraße 12_", "_[REDACTED_ADDRESS]_"},
		{"Spanish street line after a label", "address: _Calle Mayor 5_", "address: _[REDACTED_ADDRESS]_"},
		{"emphasis inside bold", "**_10.0.0.5_**", "**_[REDACTED_IP]_**"},
		{"two values on a line", "_10.0.0.5_ and _jane.doe@example.com_", "_[REDACTED_IP]_ and _[REDACTED_EMAIL]_"},
		{"after an escape left in the text", `ok\n_10.0.0.5_`, `ok\n_[REDACTED_IP]_`},
		{"dunder local part stays one address", "__init__@example.com", "[REDACTED_EMAIL]"},
		{"emphasis-shaped local part stays one address", "mail _john_.smith@corp.com", "mail [REDACTED_EMAIL]"},
		// Emphasis around part of a value: the match runs on across the
		// closing run, which goes with it. Main left these unredacted.
		{"only the house number emphasized", "see _12_ Main Street now", "see _[REDACTED_ADDRESS] now"},
		{"only the street type emphasized", "_Via_ Roma 12", "_[REDACTED_ADDRESS]"},
		{"only the country code emphasized", "_+44_ 20 7946 0958", "_[REDACTED_PHONE]"},
	}
	for _, tt := range redacted {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := redactPIIOnly(cfg, tt.input); got != tt.want {
				t.Errorf("redactPIIOnly(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}

	kept := []struct{ name, input string }{
		{"IPv4 after an identifier", "file_10.0.0.5"},
		{"IPv4 before an identifier", "10.0.0.5_backup"},
		{"IPv4 inside an identifier", "a_10.0.0.5_b"},
		{"phone after an identifier", "id_555-123-4567"},
		{"US address after an identifier", "file_123 Main St"},
		{"European street line after an identifier", "file_Hauptstraße 12"},
		{"European street line before an identifier", "Via Roma 12_old"},
		{"opening run without a closing one", "_10.0.0.5 is a version_tag"},
	}
	for _, tt := range kept {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := redactPIIOnly(cfg, tt.input); got != tt.input {
				t.Errorf("redactPIIOnly(%q) = %q, want unchanged", tt.input, got)
			}
		})
	}
}

// A custom pattern sees the underscores as written, so one that names them
// still matches.
//
// Not parallel: sets the package-global PII config.
func TestPIIIntegration_CustomPatternSeesEmphasisUnderscores(t *testing.T) {
	ConfigurePII(PIIConfig{
		Enabled:        true,
		CustomPatterns: map[string]string{"ticket": `_T-\d{4}_`},
	})
	t.Cleanup(resetPIIConfig)
	in := "see _T-1234_ now"
	want := "see [REDACTED_TICKET] now"
	if got := String(in); got != want {
		t.Errorf("String(%q) = %q, want %q", in, got, want)
	}
}

// The JSONL path splices the redacted value back in place: the underscores
// and the rest of the line keep their layout.
//
// Not parallel: sets the package-global PII config.
func TestPIIIntegration_EmphasisInJSONL(t *testing.T) {
	ConfigurePII(PIIConfig{
		Enabled:    true,
		Categories: map[PIICategory]bool{PIIEmail: true, PIIIP: true},
	})
	t.Cleanup(resetPIIConfig)
	in := `{"type":"text","text":"Mail _jane.doe@example.com_, host __10.0.0.5__."}`
	want := `{"type":"text","text":"Mail _[REDACTED_EMAIL]_, host __[REDACTED_IP]__."}`
	got, err := JSONLContent(in)
	if err != nil {
		t.Fatalf("JSONLContent(%s): %v", in, err)
	}
	if got != want {
		t.Errorf("JSONLContent(%s) = %s, want %s", in, got, want)
	}
}
