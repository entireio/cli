package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

var _ agent.UserHookApprover = (*CodexAgent)(nil)

// entireApprovalMarker tags the `[hooks.state]` tables Entire writes when the
// user lets it approve its hooks, so that after rewriting its own hooks Entire
// re-approves only what it approved itself, never a user's own approvals.
const entireApprovalMarker = "# approved by entire"

// trustRecord is one `[hooks.state.<key>]` table: the approval Codex records
// for one handler.
type trustRecord struct {
	key  string
	hash string
}

// entireHookApprovals returns the approval record Codex keeps for each Entire
// handler in the hooks file at hooksPath, hashed as Codex hashes it. A handler
// whose hash cannot be reproduced exactly is left out (Codex will ask for it).
func entireHookApprovals(hooksPath string, document *hooksDocument) []trustRecord {
	var records []trustRecord
	for _, h := range managedHooks {
		data, present := document.rawHooks[h.event]
		if !present {
			continue
		}
		var groups []codexRawMatcherGroup
		if json.Unmarshal(data, &groups) != nil {
			continue
		}
		for gi, group := range groups {
			for hi, raw := range group.Hooks {
				var entry HookEntry
				if json.Unmarshal(raw, &entry) != nil || !isEntireHook(entry.Command) {
					continue
				}
				hash, ok := codexHookDeclarationHash(h.event, h.label, group.Matcher, raw)
				if !ok {
					continue
				}
				records = append(records, trustRecord{key: fmt.Sprintf("%s:%s:%d:%d", hooksPath, h.label, gi, hi), hash: hash})
			}
		}
	}
	return records
}

// HookTrustTOML renders the `[hooks.state]` tables that approve every Entire
// handler in the hooks file at hooksPath ("" when there is none). Tests that
// drive a real Codex use it to pre-approve Entire's hooks.
func HookTrustTOML(hooksPath string) (string, error) {
	document, err := readHooksDocument(hooksPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return renderTrustTables(entireHookApprovals(hooksPath, document), ""), nil
}

func renderTrustTables(records []trustRecord, marker string) string {
	var sb strings.Builder
	for _, r := range records {
		fmt.Fprintf(&sb, "[hooks.state.%s]\n", tomlQuotedKey(r.key))
		if marker != "" {
			sb.WriteString(marker + "\n")
		}
		fmt.Fprintf(&sb, "trusted_hash = %q\n\n", r.hash)
	}
	return sb.String()
}

// tomlQuotedKey quotes key the way Codex's writer does: a literal string when
// it holds a backslash (every Windows path), else a basic string.
func tomlQuotedKey(key string) string {
	if strings.Contains(key, `\`) && !strings.Contains(key, "'") {
		return "'" + key + "'"
	}
	return strconv.Quote(key)
}

// UserHooksAwaitApproval implements agent.UserHookApprover: whether Codex
// has yet to approve the current definition of any Entire user-level hook.
func (c *CodexAgent) UserHooksAwaitApproval(context.Context) bool {
	path, err := userHooksPath()
	if err != nil {
		return false
	}
	document, err := readUserHooksDocument(path)
	if err != nil {
		return false
	}
	if len(entireHookLabels(document)) == 0 {
		return false
	}
	// Unknown approval state (no config.toml yet) counts as awaiting.
	trust, _ := inspectEntireHookApprovals(path, document)
	return !trust.Known || len(trust.Gaps) > 0
}

// ApproveUserHooks implements agent.UserHookApprover: it records Codex's
// approval of every Entire user-level hook in the user's config.toml, as
// approving them in /hooks would, replacing earlier records for those hooks
// and keeping everything else. It returns the config file it wrote.
func (c *CodexAgent) ApproveUserHooks(ctx context.Context) (string, error) {
	file, err := userHooksFile(ctx)
	if err != nil {
		return "", err
	}
	var configPath string
	err = file.Locked(ctx, func() error {
		var approveErr error
		configPath, approveErr = approveHooksIn(file.Path)
		return approveErr
	})
	return configPath, err //nolint:wrapcheck // names the file or its lock
}

// approveHooksIn writes the approvals for the Entire hooks in the user-level
// hooks file at path. The caller holds the user-hooks lock.
func approveHooksIn(path string) (string, error) {
	document, err := readUserHooksDocument(path)
	if err != nil {
		return "", err
	}
	records := entireHookApprovals(path, document)
	if len(records) == 0 {
		return "", fmt.Errorf("%s has no Entire hooks to approve", path)
	}
	configPath := codexConfigPath()
	if configPath == "" {
		return "", errors.New("cannot resolve the Codex home")
	}
	keys := make(map[string]bool, len(records))
	for _, r := range records {
		keys[r.key] = true
	}
	return configPath, rewriteCodexConfig(configPath, func(text string) string {
		text = strings.TrimRight(dropTrustTables(text, func(key, _ string) bool { return keys[key] }), "\n")
		if text != "" {
			text += "\n\n"
		}
		return text + renderTrustTables(records, entireApprovalMarker)
	})
}

// rewriteCodexConfig applies edit to the user's config.toml (empty when
// absent) and writes the result back when it changed.
func rewriteCodexConfig(configPath string, edit func(string) string) error {
	file := agent.UserConfigFile{Path: configPath}
	data, err := file.Read()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", configPath, err)
	}
	if len(data) > maxHooksFileBytes {
		return fmt.Errorf("%s exceeds %d bytes", configPath, maxHooksFileBytes)
	}
	text := edit(string(data))
	if text == string(data) {
		return nil
	}
	return file.Write([]byte(text), 0o600) //nolint:wrapcheck // names the file
}

// dropEntireApprovals removes the approvals Entire wrote for the user-level
// hooks file at hooksPath, so `entire disable --global` leaves none behind
// and a later enable asks again. The caller holds the user-hooks lock.
func dropEntireApprovals(hooksPath string) error {
	configPath := codexConfigPath()
	if configPath == "" {
		return nil
	}
	return rewriteCodexConfig(configPath, func(text string) string {
		return dropTrustTables(text, func(key, body string) bool {
			return strings.HasPrefix(key, hooksPath+":") && strings.Contains(body, entireApprovalMarker)
		})
	})
}

// readUserHooksDocument reads the user-level hooks file, which lives in the
// Codex home rather than a project's .codex directory.
func readUserHooksDocument(path string) (*hooksDocument, error) {
	data, err := agent.UserConfigFile{Path: path}.Read()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return decodeHooksDocument(path, data)
}

// userHooksApprovedByEntire reports whether Entire wrote an approval for any
// handler in the user-level hooks file at hooksPath.
func userHooksApprovedByEntire(hooksPath string) bool {
	configPath := codexConfigPath()
	if configPath == "" {
		return false
	}
	data, err := agent.UserConfigFile{Path: configPath}.Read()
	if err != nil {
		return false
	}
	found := false
	dropTrustTables(string(data), func(key, body string) bool {
		if strings.HasPrefix(key, hooksPath+":") && strings.Contains(body, entireApprovalMarker) {
			found = true
		}
		return false
	})
	return found
}

// tomlTableHeaderRegex finds the next table or array-of-tables header, which
// TOML allows to be indented.
var tomlTableHeaderRegex = regexp.MustCompile(`(?m)^[ \t]*\[`)

// dropTrustTables returns text without the `[hooks.state]` tables for which
// drop(key, body) holds. A table runs from its header to the next header.
func dropTrustTables(text string, drop func(key, body string) bool) string {
	type span struct{ start, end int }
	var cut []span
	for _, m := range codexTrustStateHeaderRegex.FindAllStringSubmatchIndex(text, -1) {
		var key string
		if m[2] < 0 {
			key = text[m[4]:m[5]]
		} else {
			decoded, ok := unescapeTOMLBasicString(text[m[2]:m[3]])
			if !ok {
				continue
			}
			key = decoded
		}
		end := len(text)
		if next := tomlTableHeaderRegex.FindStringIndex(text[m[1]:]); next != nil {
			end = m[1] + next[0]
		}
		if drop(key, text[m[1]:end]) {
			cut = append(cut, span{m[0], end})
		}
	}
	sort.Slice(cut, func(i, j int) bool { return cut[i].start > cut[j].start })
	for _, s := range cut {
		text = text[:s.start] + text[s.end:]
	}
	return text
}
