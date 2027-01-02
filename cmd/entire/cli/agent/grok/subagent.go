package grok

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

var (
	_ agent.SubagentSessionResolver   = (*GrokAgent)(nil)
	_ agent.ParentCountsSubagentUsage = (*GrokAgent)(nil)
)

const (
	// subagentsDirName is the directory in a session holding
	// <child session ID>/meta.json for each subagent it started.
	subagentsDirName    = "subagents"
	subagentMetaName    = "meta.json"
	subagentSessionKind = "subagent"
)

// ParentCountsSubagentUsage implements agent.ParentCountsSubagentUsage: the
// usage Grok reports for a turn includes the subagents the turn waited for. One
// that outlives the turn is not counted anywhere yet in Grok 1, which writes its
// usage only after its last hook.
func (g *GrokAgent) ParentCountsSubagentUsage() bool { return true }

// ResolveSubagentSession finds the session that started the one behind
// sessionRef. Grok runs a subagent as a session of its own with its own hooks,
// and says so in the child's summary.json, but only the parent's
// subagents/<child>/meta.json names both. The parent is usually in the child's
// group; one whose subagent runs in another worktree is in a different group.
func (g *GrokAgent) ResolveSubagentSession(sessionRef string) (agent.SubagentSessionLink, bool) {
	if agentHostDir(sessionRef) != "" {
		return agentHostParent(sessionRef)
	}
	base, err := g.GetSessionBaseDir()
	if err != nil || sessionRef == "" {
		return agent.SubagentSessionLink{}, false
	}
	store, err := agent.OpenSessionStoreAt(g, resolveLinks(base))
	if err != nil {
		return agent.SubagentSessionLink{}, false
	}
	childDir, err := store.Name(resolveLinks(filepath.Dir(sessionRef)))
	if err != nil {
		return agent.SubagentSessionLink{}, false
	}
	group, childID := filepath.Split(childDir)
	group = filepath.Clean(group)
	if group == "." || strings.ContainsRune(group, filepath.Separator) {
		return agent.SubagentSessionLink{}, false // not <group>/<session>
	}
	var summary struct {
		SessionKind string `json:"session_kind"`
	}
	if !readJSON(store, filepath.Join(childDir, summaryFileName), &summary) || summary.SessionKind != subagentSessionKind {
		return agent.SubagentSessionLink{}, false
	}
	if link, ok := parentInGroup(store, group, childID); ok {
		return link, true
	}
	groups, err := store.ReadDir(".")
	if err != nil {
		return agent.SubagentSessionLink{}, false
	}
	for _, other := range groups {
		if !other.IsDir() || other.Name() == group {
			continue
		}
		if link, ok := parentInGroup(store, other.Name(), childID); ok {
			return link, true
		}
	}
	return agent.SubagentSessionLink{}, false
}

// parentInGroup looks for childID's parent among a group's sessions.
func parentInGroup(store *agent.SessionStore, group, childID string) (agent.SubagentSessionLink, bool) {
	sessions, err := store.ReadDir(group)
	if err != nil {
		return agent.SubagentSessionLink{}, false
	}
	for _, session := range sessions {
		if !session.IsDir() {
			continue
		}
		parentID := session.Name()
		var meta struct {
			SubagentID      string `json:"subagent_id"`
			ParentSessionID string `json:"parent_session_id"`
			ChildSessionID  string `json:"child_session_id"`
			SubagentType    string `json:"subagent_type"`
			Description     string `json:"description"`
		}
		name := filepath.Join(group, parentID, subagentsDirName, childID, subagentMetaName)
		if !readJSON(store, name, &meta) || meta.ChildSessionID != childID || meta.ParentSessionID != parentID {
			continue
		}
		toolUseID := meta.SubagentID
		if toolUseID == "" {
			toolUseID = childID
		}
		return agent.SubagentSessionLink{
			ParentSessionID:      parentID,
			ToolUseID:            toolUseID,
			SubagentType:         meta.SubagentType,
			TaskDescription:      meta.Description,
			ParentTranscriptPath: filepath.Join(store.Dir(), group, parentID, transcriptFileName),
		}, true
	}
	return agent.SubagentSessionLink{}, false
}

func readJSON(store *agent.SessionStore, name string, v any) bool {
	data, err := store.ReadFile(name)
	return err == nil && json.Unmarshal(data, v) == nil
}

// resolveLinks resolves symlinks in path, or returns it as is.
func resolveLinks(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}
