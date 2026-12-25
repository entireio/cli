package redact

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var benchmarkOpenSSHPrivateKey = makeFakeOpenSSHPrivateKey(`b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW
QyNTUxOQAAACB7ZlJ8tkWCKdRJRGF1BngP3bkNbz8bMF6Yl5xLJp9m1QAAAJj2M3UO9jN1
DgAAAAtzc2gtZWQyNTUxOQAAACB7ZlJ8tkWCKdRJRGF1BngP3bkNbz8bMF6Yl5xLJp9m1QA
AAEAGZmFrZS1rZXktZm9yLXJlZGFjdGlvbi1iZW5jaG1hcmstb25seQECAwQF`)

// Repeated credentials can occur in captured tool output, such as request logs.
// Each matching scanner finding must not trigger another whole-input scan for
// all copies of the same secret within one String call. Parsed JSONL is redacted
// per string field, so repeated values in separate fields or lines are not deduped.
// Compare benchmark results manually against a base ref; CI does not enforce
// a performance baseline.
func BenchmarkRedactStringRepeatedSecret(b *testing.B) {
	for _, repeats := range []int{1, 10, 100, 1000} {
		b.Run(fmt.Sprintf("Occurrences%d", repeats), func(b *testing.B) {
			input := strings.Repeat("request key="+awsKeyFixture+" completed\n", repeats)
			want := strings.Repeat("request key=REDACTED completed\n", repeats)
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			for b.Loop() {
				if got := String(input); got != want {
					b.Fatal("redacted output did not match expected request log")
				}
			}
		})
	}
}

// BenchmarkJSONLContent_WideObject pins duplicate-key scanning across object
// widths. Wide objects occur in tool results such as npm ls output, coverage
// reports, and flattened configuration dumps. Null values deliberately isolate
// key scanning from the per-string regex layers; the existing JSONL benchmarks
// cover realistic string-heavy redaction throughput.
func BenchmarkJSONLContent_WideObject(b *testing.B) {
	for _, keys := range []int{200, 2_000, 8_000} {
		b.Run(fmt.Sprintf("Keys%d", keys), func(b *testing.B) {
			input := generateBenchmarkWideObject(keys)
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			for b.Loop() {
				got, err := JSONLContent(input)
				if err != nil {
					b.Fatal(err)
				}
				if got != input {
					b.Fatal("redaction changed secret-free input")
				}
			}
		})
	}
}

// BenchmarkRedactJSONLBytes gives us a stable redaction performance baseline.
//
// To compare against a base ref:
//
//	BENCH_PKG=./redact BENCH_PATTERN='BenchmarkRedactJSONLBytes' BASE_REF=main mise run bench:alternate
func BenchmarkRedactJSONLBytes(b *testing.B) {
	cases := []struct {
		name string
		data []byte
	}{
		{
			name: "Fixture/ClaudeFull2",
			data: readBenchmarkFixture(b, "../transcript/testdata/claude_full2.jsonl"),
		},
		{
			name: "Synthetic/CheckpointLog",
			data: generateBenchmarkJSONL(b, 2500),
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			for b.Loop() {
				redacted, err := JSONLBytes(tc.data)
				if err != nil {
					b.Fatalf("redact JSONL: %v", err)
				}
				if redacted.Len() == 0 {
					b.Fatal("redacted output was empty")
				}
			}
		})

		b.Run(tc.name+"/goredact-only", func(b *testing.B) {
			if err := ConfigureScanners(ScannersConfig{Goredact: true}); err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				// b.Errorf, not b.Fatal: this runs during cleanup, possibly
				// after the loop body already called Fatal/Goexit, so a
				// second Goexit here would be a Goexit-inside-Goexit.
				if err := ConfigureScanners(ScannersConfig{Betterleaks: true}); err != nil {
					b.Errorf("restore default scanners: %v", err)
				}
			})
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			for b.Loop() {
				if _, err := JSONLBytes(tc.data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func generateBenchmarkWideObject(keys int) string {
	var out strings.Builder
	out.Grow(keys * 20)
	out.WriteByte('{')
	for i := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(`"key_`)
		out.WriteString(strconv.Itoa(i))
		out.WriteString(`":null`)
	}
	out.WriteByte('}')
	return out.String()
}

func readBenchmarkFixture(b *testing.B, path string) []byte {
	b.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		b.Fatalf("read benchmark fixture %s: %v", path, err)
	}
	return data
}

func generateBenchmarkJSONL(b *testing.B, lines int) []byte {
	b.Helper()

	var out strings.Builder
	for i := range lines {
		content := benchmarkLineContent(i)
		entry := map[string]any{
			"type":       "text",
			"session_id": fmt.Sprintf("bench-session-%06d", i),
			"message": map[string]any{
				"role":    roleForBenchmarkLine(i),
				"content": content,
			},
			"metadata": map[string]any{
				"cwd":       "/tmp/entire-redact-benchmark/repo",
				"tool_id":   fmt.Sprintf("toolu_%06d", i),
				"file_path": fmt.Sprintf("src/generated/file_%04d.go", i%200),
			},
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			b.Fatalf("marshal benchmark line: %v", err)
		}
		out.Write(encoded)
		out.WriteByte('\n')
	}
	return []byte(out.String())
}

func benchmarkLineContent(i int) string {
	switch {
	case i%997 == 0:
		return "Configure DATABASE_URL=postgres://app:pwd123@db.example.com:5432/app and keep going."
	case i%991 == 0:
		return "SSH key material follows:\n" + benchmarkOpenSSHPrivateKey
	case i%137 == 0:
		return "Use api_key=" + highEntropySecret + " when testing redaction throughput."
	default:
		return fmt.Sprintf(
			"Line %04d: agent inspected files, summarized diffs, and wrote a long but ordinary transcript chunk %s.",
			i,
			strings.Repeat("with repeated neutral prose ", 12),
		)
	}
}

func roleForBenchmarkLine(i int) string {
	if i%3 == 0 {
		return "user"
	}
	return "assistant"
}

// BenchmarkRedactJSONLBytes_PII measures the PII layer on a real transcript,
// with and without the ip category, which scans every colon run for IPv6
// candidates, and with every category, including the address patterns.
func BenchmarkRedactJSONLBytes_PII(b *testing.B) {
	data := readBenchmarkFixture(b, "../transcript/testdata/claude_full2.jsonl")
	for _, tc := range []struct {
		name       string
		categories map[PIICategory]bool
	}{
		{"email-phone", map[PIICategory]bool{PIIEmail: true, PIIPhone: true}},
		{"email-phone-ip", map[PIICategory]bool{PIIEmail: true, PIIPhone: true, PIIIP: true}},
		{"all", map[PIICategory]bool{PIIEmail: true, PIIPhone: true, PIIIP: true, PIIAddress: true}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ConfigurePII(PIIConfig{Enabled: true, Categories: tc.categories})
			b.Cleanup(resetPIIConfig)
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				if _, err := JSONLBytes(data); err != nil {
					b.Fatalf("redact JSONL: %v", err)
				}
			}
		})
	}
}

// BenchmarkRedactJSONLBytes_PIIDense measures the PII layer on a synthetic
// transcript where every line carries PII: street addresses with their
// locality (city, state and ZIP, UK postcode, unit designators, markdown
// emphasis), European street lines, emails, phone numbers and IP addresses,
// plus lines that look like the start of an address but are not one.
// claude_full2.jsonl has almost no PII, so BenchmarkRedactJSONLBytes_PII does
// not reach the match and extension paths this one runs on every line.
// "off" redacts the same data with the PII layer disabled, so the PII cost is
// the difference between it and the others.
func BenchmarkRedactJSONLBytes_PIIDense(b *testing.B) {
	data := generatePIIDenseJSONL(b, 2500)
	for _, tc := range []struct {
		name       string
		categories map[PIICategory]bool
	}{
		{"off", nil},
		{"email-phone", map[PIICategory]bool{PIIEmail: true, PIIPhone: true}},
		{"address", map[PIICategory]bool{PIIAddress: true}},
		{"all", map[PIICategory]bool{PIIEmail: true, PIIPhone: true, PIIIP: true, PIIAddress: true}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if tc.categories == nil {
				resetPIIConfig()
			} else {
				ConfigurePII(PIIConfig{Enabled: true, Categories: tc.categories})
			}
			b.Cleanup(resetPIIConfig)
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				if _, err := JSONLBytes(data); err != nil {
					b.Fatalf("redact JSONL: %v", err)
				}
			}
		})
	}
}

// piiDenseTemplates are the sentences generatePIIDenseJSONL rotates through.
// Each takes the line number, so no two lines are identical. The last two
// contain a number followed by capitalized words but no street suffix: they
// reach the address regex without matching it.
var piiDenseTemplates = []func(i int) string{
	func(i int) string {
		return fmt.Sprintf("Ship the replacement to %d Evergreen Terrace, Springfield, OR 97477 by Friday.", i%9000+1)
	},
	func(i int) string {
		return fmt.Sprintf("Billing contact is jane.doe%d@example.com, phone 555-%03d-4567.", i, i%1000)
	},
	func(i int) string {
		return fmt.Sprintf("The office moved to %d Pennsylvania Avenue NW, Washington, DC 20500-0003.", i%9000+1)
	},
	func(i int) string {
		return fmt.Sprintf("Mail it to %d Oak Ave, Apt #4, Springfield, IL 62701 and cc ops%d@example.org.", i%9000+1, i)
	},
	func(i int) string {
		return fmt.Sprintf("UK returns go to %d Baker Street, London NW1 6XE before the audit.", i%900+1)
	},
	func(i int) string {
		return fmt.Sprintf("The server at 10.%d.4.17 and 2a00:1450:4001:81d::%x answered; the client was 192.168.1.%d.", i%256, i, i%256)
	},
	func(i int) string {
		return fmt.Sprintf("| venue | _%d Main St, Portland, OR97201_ |", i%9000+1)
	},
	func(i int) string {
		return fmt.Sprintf("Berlin office: Hauptstraße %d, 10115 Berlin; Madrid office: Calle Mayor 5, 28013 Madrid.", i%900+1)
	},
	func(i int) string {
		return fmt.Sprintf("Shipping label: %d Salt Lake City Rd, Salt Lake City, UT 84101 (Suite 200 on the dock).", i%9000+1)
	},
	func(i int) string {
		return fmt.Sprintf("Deliver to %d Downing Street, London by noon.", i%90+1)
	},
	func(i int) string {
		return fmt.Sprintf("Step %d of 12 finished; Read 400 Files across 3 Packages in Go.", i)
	},
	func(i int) string {
		return fmt.Sprintf("Retried %d Times After 3 Network Errors From The Proxy.", i%50+1)
	},
}

// piiDensePrefix and piiDenseSuffix surround each template sentence with
// ordinary prose.
const (
	piiDensePrefix = "I checked the record. "
	piiDenseSuffix = " Then the agent summarized the diff and moved on to the next file."
)

// generatePIIDenseJSONL builds a transcript of lines in the same shape as
// generateBenchmarkJSONL, each carrying one piiDenseTemplates sentence between
// ordinary prose.
func generatePIIDenseJSONL(tb testing.TB, lines int) []byte {
	tb.Helper()

	var out strings.Builder
	for i := range lines {
		content := piiDensePrefix + piiDenseTemplates[i%len(piiDenseTemplates)](i) + piiDenseSuffix
		entry := map[string]any{
			"type":       "text",
			"session_id": fmt.Sprintf("bench-session-%06d", i),
			"message": map[string]any{
				"role":    roleForBenchmarkLine(i),
				"content": content,
			},
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			tb.Fatalf("marshal benchmark line: %v", err)
		}
		out.Write(encoded)
		out.WriteByte('\n')
	}
	return []byte(out.String())
}
