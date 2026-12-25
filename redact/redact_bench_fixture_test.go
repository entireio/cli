package redact

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
)

// TestPIIDenseFixture_ReachesEveryPIIPath keeps BenchmarkRedactJSONLBytes_PIIDense
// honest: every PII sentence in its fixture must still be redacted and every
// near miss left alone. A template that stops matching would otherwise turn
// the benchmark into a measurement of text the PII layer skips.
//
// Not parallel: ConfigurePII sets process-global state.
func TestPIIDenseFixture_ReachesEveryPIIPath(t *testing.T) {
	ConfigurePII(PIIConfig{
		Enabled:    true,
		Categories: map[PIICategory]bool{PIIEmail: true, PIIPhone: true, PIIIP: true, PIIAddress: true},
	})
	t.Cleanup(resetPIIConfig)

	// One entry per piiDenseTemplates sentence, in order, as redaction must
	// leave it. The last two are near misses and stay as written.
	want := []string{
		"Ship the replacement to [REDACTED_ADDRESS] by Friday.",
		"Billing contact is [REDACTED_EMAIL], phone [REDACTED_PHONE].",
		"The office moved to [REDACTED_ADDRESS].",
		"Mail it to [REDACTED_ADDRESS] and cc [REDACTED_EMAIL].",
		"UK returns go to [REDACTED_ADDRESS] before the audit.",
		"The server at [REDACTED_IP] and [REDACTED_IP] answered; the client was [REDACTED_IP].",
		"| venue | _[REDACTED_ADDRESS]_ |",
		"Berlin office: [REDACTED_ADDRESS], 10115 Berlin; Madrid office: [REDACTED_ADDRESS], 28013 Madrid.",
		"Shipping label: [REDACTED_ADDRESS] (Suite 200 on the dock).",
		"Deliver to [REDACTED_ADDRESS] by noon.",
		piiDenseTemplates[10](10),
		piiDenseTemplates[11](11),
	}
	if len(want) != len(piiDenseTemplates) {
		t.Fatalf("want has %d entries, piiDenseTemplates has %d", len(want), len(piiDenseTemplates))
	}

	redacted, err := JSONLBytes(generatePIIDenseJSONL(t, len(piiDenseTemplates)))
	if err != nil {
		t.Fatalf("redact JSONL: %v", err)
	}
	got := contentsOf(t, redacted.Bytes())
	if len(got) != len(want) {
		t.Fatalf("got %d redacted lines, want %d", len(got), len(want))
	}
	for i := range want {
		if wantLine := piiDensePrefix + want[i] + piiDenseSuffix; got[i] != wantLine {
			t.Errorf("line %d:\n got %q\nwant %q", i, got[i], wantLine)
		}
	}
}

func contentsOf(t *testing.T, jsonl []byte) []string {
	t.Helper()
	var contents []string
	scanner := bufio.NewScanner(bytes.NewReader(jsonl))
	for scanner.Scan() {
		var entry struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			t.Fatalf("parse line %q: %v", scanner.Text(), err)
		}
		contents = append(contents, entry.Message.Content)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan JSONL: %v", err)
	}
	return contents
}
