package codex

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"slices"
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
	if id, cloud := cloudSession(first); !cloud || id != sessionID || sessionID == "" {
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
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		for _, name := range cloudFiles(entry) {
			if !seen[name] {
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

func cloudSession(first []byte) (string, bool) {
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ID         string `json:"id"`
			Originator string `json:"originator"`
		} `json:"payload"`
	}
	if json.Unmarshal(first, &meta) != nil || meta.Type != rolloutLineTypeSessionMeta {
		return "", false
	}
	return meta.Payload.ID, meta.Payload.Originator == CloudHistoryOrigin
}

// Only native completed changes are evidence of a Cloud edit. Apply the same
// validation at attachment and on every subsequent incremental Stop.
func cloudFiles(entry rolloutLine) []string {
	if entry.Type != rolloutLineTypeEventMsg {
		return nil
	}
	return slices.DeleteFunc(extractFilesFromParsedLine(entry), func(path string) bool { return !ValidCloudPath(path) })
}

func rolloutFiles(first []byte) func(rolloutLine) []string {
	if _, cloud := cloudSession(first); cloud {
		return cloudFiles
	}
	return extractFilesFromParsedLine
}

// RemoteHistory identifies the explicit Cloud origin before local status
// can contribute unrelated changes to an imported transcript.
func (*CodexAgent) RemoteHistory(data []byte) bool {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	_, cloud := cloudSession(first)
	return cloud
}
