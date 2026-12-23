package agent

import (
	"bytes"
	"errors"
	"io"
)

// transcriptLineChunk is how much CountTranscriptLines reads at a time.
const transcriptLineChunk = 64 * 1024

// transcriptMaxEmptyReads is how many reads in a row may return no data and
// no error before CountTranscriptLines gives up with io.ErrNoProgress. It is
// bufio's own limit, which the ReadBytes loops this replaced relied on.
const transcriptMaxEmptyReads = 100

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
	empty := 0
	for {
		n, err := r.Read(buf)
		if read := buf[:n]; len(read) > 0 {
			lines += bytes.Count(read, []byte{'\n'})
			last = read[len(read)-1]
			empty = 0
		} else if err == nil {
			empty++
			if empty >= transcriptMaxEmptyReads {
				return 0, io.ErrNoProgress
			}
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
