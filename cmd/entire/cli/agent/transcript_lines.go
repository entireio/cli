package agent

import (
	"bytes"
	"errors"
	"io"
)

// transcriptLineChunk is how much CountTranscriptLines reads at a time.
const transcriptLineChunk = 64 * 1024

// CountTranscriptLines returns the number of lines in a JSONL transcript: one
// per newline, plus a final line that has no trailing newline. An empty
// reader has none.
//
// GetTranscriptPosition calls this on every prompt, over the whole
// transcript, so it reads fixed-size chunks and counts newlines in place
// rather than reading line by line: the cost does not depend on how long the
// lines are, and nothing is allocated per line.
func CountTranscriptLines(r io.Reader) (int, error) {
	buf := make([]byte, transcriptLineChunk)
	lines := 0
	last := byte('\n')
	for {
		n, err := r.Read(buf)
		if read := buf[:n]; len(read) > 0 {
			lines += bytes.Count(read, []byte{'\n'})
			last = read[len(read)-1]
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err //nolint:wrapcheck // callers add the transcript context
		}
	}
	if last != '\n' {
		lines++
	}
	return lines, nil
}
