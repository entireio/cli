package agent

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestCountTranscriptLines(t *testing.T) {
	t.Parallel()

	chunk := transcriptLineChunk
	cases := []struct {
		name string
		data string
		want int
	}{
		{"empty", "", 0},
		{"one line without newline", `{"a":1}`, 1},
		{"one line with newline", "{\"a\":1}\n", 1},
		{"final line without newline", "{\"a\":1}\n{\"b\":2}", 2},
		{"blank lines count", "\n\n", 2},
		{"blank line in the middle", "a\n\nb\n", 3},
		{"newline ends the first chunk", strings.Repeat("x", chunk-1) + "\n", 1},
		{"newline starts the second chunk", strings.Repeat("x", chunk) + "\ny", 2},
		{"line longer than several chunks", strings.Repeat("x", 3*chunk+7) + "\n" + "y", 2},
		{"many short lines across chunks", strings.Repeat("ab\n", chunk), chunk},
	}
	readers := []struct {
		name string
		wrap func(io.Reader) io.Reader
	}{
		{"plain", func(r io.Reader) io.Reader { return r }},
		{"one byte at a time", iotest.OneByteReader},
		{"half reads", iotest.HalfReader},
		{"EOF with the last data", iotest.DataErrReader},
	}
	for _, tc := range cases {
		for _, rd := range readers {
			t.Run(tc.name+"/"+rd.name, func(t *testing.T) {
				t.Parallel()
				got, err := CountTranscriptLines(rd.wrap(strings.NewReader(tc.data)))
				if err != nil {
					t.Fatalf("CountTranscriptLines: %v", err)
				}
				if got != tc.want {
					t.Errorf("CountTranscriptLines = %d, want %d", got, tc.want)
				}
			})
		}
	}
}

func TestCountTranscriptLines_ReadError(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("boom")
	r := io.MultiReader(strings.NewReader("a\nb\n"), iotest.ErrReader(errBoom))
	got, err := CountTranscriptLines(r)
	if !errors.Is(err, errBoom) {
		t.Fatalf("CountTranscriptLines error = %v, want %v", err, errBoom)
	}
	if got != 0 {
		t.Errorf("CountTranscriptLines = %d on error, want 0", got)
	}
}

// emptyReads returns (0, nil) its first n reads, then reads from r.
type emptyReads struct {
	n int
	r io.Reader
}

func (e *emptyReads) Read(p []byte) (int, error) {
	if e.n > 0 {
		e.n--
		return 0, nil
	}
	return e.r.Read(p)
}

func TestCountTranscriptLines_EmptyReads(t *testing.T) {
	t.Parallel()

	got, err := CountTranscriptLines(&emptyReads{n: transcriptMaxEmptyReads - 1, r: strings.NewReader("a\nb\n")})
	if err != nil || got != 2 {
		t.Errorf("after %d empty reads: CountTranscriptLines = %d, %v; want 2, nil", transcriptMaxEmptyReads-1, got, err)
	}

	got, err = CountTranscriptLines(&emptyReads{n: transcriptMaxEmptyReads, r: strings.NewReader("a\n")})
	if !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("after %d empty reads: CountTranscriptLines error = %v, want %v", transcriptMaxEmptyReads, err, io.ErrNoProgress)
	}
	if got != 0 {
		t.Errorf("CountTranscriptLines = %d on error, want 0", got)
	}
}
