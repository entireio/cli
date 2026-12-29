package codex

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"sort"
	"strings"
)

// CloudHistoryOrigin identifies partial rollouts from the opt-in history bridge.
const CloudHistoryOrigin = "entire-codex-cloud-history-v1"

// AttachmentFiles reads only completed native patch events in this checkpoint
// window. Commands may mention files they never edited. Cloud paths must never
// be resolved against the importing machine's filesystem.
func (*CodexAgent) AttachmentFiles(data []byte, start int, sessionID string) []string {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ID         string `json:"id"`
			Originator string `json:"originator"`
		} `json:"payload"`
	}
	if json.Unmarshal(first, &meta) != nil || meta.Type != "session_meta" || meta.Payload.Originator != CloudHistoryOrigin || meta.Payload.ID != sessionID || sessionID == "" {
		return nil
	}
	seen := map[string]bool{}
	var files []string
	for line := range bytes.Lines(data) {
		if start > 0 {
			start--
			continue
		}
		var entry rolloutLine
		if json.Unmarshal(line, &entry) != nil || entry.Type != rolloutLineTypeEventMsg {
			continue
		}
		for _, name := range extractFilesFromParsedLine(entry) {
			if ValidCloudPath(name) && !seen[name] {
				files = append(files, name)
				seen[name] = true
			}
		}
	}
	sort.Strings(files)
	return files
}

// ValidCloudPath accepts portable repository-relative Cloud paths only.
func ValidCloudPath(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00\r\n")
}
