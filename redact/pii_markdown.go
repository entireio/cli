package redact

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Markdown emphasis with underscores (_10.0.0.5_, __jane@example.com__).
//
// The built-in PII rules count _ as part of a word, so snake_case names
// (file_10.0.0.5, Via Roma 12_old) are not matched. That also hid every value
// written in underscore emphasis, which agents use in markdown.
// detectPII runs the built-in rules over unemphasize(s) instead, where those
// underscores are spaces.

// maxOpenRuns bounds the open runs unemphasize keeps on a line, so a closing
// run is checked against at most this many and a line full of unclosed runs
// (one JSONL entry can be megabytes) stays linear. Emphasis is never nested
// this deep; when the limit is reached the oldest run is dropped.
const maxOpenRuns = 16

// unemphasize returns s with the underscore runs that delimit markdown
// emphasis replaced by spaces, byte for byte, so an offset into the result is
// the same offset into s and the underscores stay in the redacted output
// (_[REDACTED_IP]_). It returns s itself when nothing changes.
//
// A run opens emphasis when it follows the start of the text, a space or an
// opening mark and comes before a non-space; it closes emphasis when it
// follows a non-space and comes before the end, a space or closing
// punctuation. A closing run pairs with the nearest open run of the same
// length on the same line, among the latest maxOpenRuns. Runs inside a word (snake_case) are neither, and
// an @ does not close one, so __init__@example.com stays one address.
func unemphasize(s string) string {
	if strings.IndexByte(s, '_') < 0 {
		return s
	}
	var out []byte
	var open []region
	for i := 0; i < len(s); {
		switch s[i] {
		case '\n':
			open = open[:0]
			i++
			continue
		case '_':
		default:
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '_' {
			j++
		}
		if k := matchingOpenRun(open, j-i); k >= 0 && closesEmphasis(s, i, j) {
			if out == nil {
				out = []byte(s)
			}
			for _, r := range []region{open[k], {i, j}} {
				for b := r.start; b < r.end; b++ {
					out[b] = ' '
				}
			}
			open = open[:k]
		} else if opensEmphasis(s, i, j) {
			if len(open) == maxOpenRuns {
				open = append(open[:0], open[1:]...)
			}
			open = append(open, region{i, j})
		}
		i = j
	}
	if out == nil {
		return s
	}
	return string(out)
}

// matchingOpenRun returns the index of the latest open run of length n, or -1.
func matchingOpenRun(open []region, n int) int {
	for k := len(open) - 1; k >= 0; k-- {
		if open[k].end-open[k].start == n {
			return k
		}
	}
	return -1
}

// opensEmphasis reports whether the underscore run s[i:j] can open emphasis.
// A letter of an escape left in the text (\n_Via Roma 12_) counts as a space.
func opensEmphasis(s string, i, j int) bool {
	if j == len(s) {
		return false
	}
	if next, _ := utf8.DecodeRuneInString(s[j:]); unicode.IsSpace(next) {
		return false
	}
	if i == 0 || followsEscape(s, i) {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:i])
	return unicode.IsSpace(prev) || strings.ContainsRune(`([{"'*>|`, prev)
}

// closesEmphasis reports whether the underscore run s[i:j] can close emphasis.
// A run inside an email's local part does not (_john_.smith@corp.com), so the
// address is matched whole.
func closesEmphasis(s string, i, j int) bool {
	if i == 0 {
		return false
	}
	if prev, _ := utf8.DecodeLastRuneInString(s[:i]); unicode.IsSpace(prev) {
		return false
	}
	if j == len(s) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(s[j:])
	if !unicode.IsSpace(next) && !strings.ContainsRune(`.,;:!?)]}"'*|\`, next) {
		return false
	}
	return !continuesEmailLocalPart(s, j)
}

// maxEmailLocalPart is the longest local part an address may have (RFC 5321).
const maxEmailLocalPart = 64

// continuesEmailLocalPart reports whether s[j:] starts with the rest of an
// email's local part: the characters emailRegex allows there, then an @. It
// looks at most maxEmailLocalPart bytes ahead, so each run costs the same.
func continuesEmailLocalPart(s string, j int) bool {
	for i := j; i < len(s) && i-j <= maxEmailLocalPart; i++ {
		switch c := s[i]; {
		case c == '@':
			return true
		case !isEmailLocalByte(c):
			return false
		}
	}
	return false
}

func isEmailLocalByte(c byte) bool {
	return isDigit(c) || isLetterByte(c) || strings.IndexByte("._%+-", c) >= 0
}
