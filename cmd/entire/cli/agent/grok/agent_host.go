package grok

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

// Grok 2 is built on Cursor's agent host and keeps its sessions apart from
// Grok 1's, under $GROK_HOME/agent-host:
//
//	projects/<project>/agent-transcripts/<id>/<id>.jsonl
//	projects/<project>/agent-transcripts/<id>/subagents/<child>/<child>.jsonl
//	sessions/<id>/usage.json
//
// The transcripts are in Cursor's format and hold no usage or model.
const (
	agentHostDirName       = "agent-host"
	agentTranscriptsName   = "agent-transcripts"
	agentHostUsageName     = "usage.json"
	agentHostModelName     = "grok-session-model"
	agentHostProjectsStore = agentHostDirName + "/projects"

	// agentHostEnv is set to 1 in the environment of Grok 2's hooks.
	agentHostEnv = "GROK_AGENT_HOST_BACKEND"

	// subagentTurnPrefix starts the ID of a usage.json turn that is a
	// subagent's: "usage:<child session ID>:...".
	subagentTurnPrefix = "usage:"
)

var nonAlphanumeric = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// runsAgentHost reports whether the hook being handled was started by Grok 2.
func runsAgentHost() bool { return os.Getenv(agentHostEnv) == "1" }

// agentHostDir returns the agent-host directory path lies in, or "".
func agentHostDir(path string) string {
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "projects" && filepath.Base(filepath.Dir(dir)) == agentHostDirName {
			return filepath.Dir(dir)
		}
	}
	return ""
}

// agentHostTranscript returns the transcript of session id in a project's
// directory.
func agentHostTranscript(projectDir, id string) string {
	return filepath.Join(projectDir, agentTranscriptsName, id, id+".jsonl")
}

// findAgentHostTranscript finds the transcript of a session that is not a
// subagent's, whichever directory it was started in, or returns "".
func (g *GrokAgent) findAgentHostTranscript(home, id string) string {
	if validation.ValidateAgentSessionID(id) != nil {
		return ""
	}
	store, err := agent.OpenSessionStoreAt(g, filepath.Join(home, filepath.FromSlash(agentHostProjectsStore)))
	if err != nil {
		return ""
	}
	projects, err := store.ReadDir(".")
	if err != nil {
		return ""
	}
	for _, project := range projects {
		if name := agentHostTranscript(project.Name(), id); project.IsDir() && store.Exists(name) {
			return filepath.Join(store.Dir(), name)
		}
	}
	return ""
}

// agentHostSessionRef returns the transcript of a Grok 2 session whose hook
// payload names none: the existing one, else where Grok should write it. Grok
// can shorten a long project name with a hash, so a later hook's path replaces a
// wrong guess (agent.TranscriptMover). A
// subagent's lies under its parent, which the payload does not name, so it is
// unknown ("") until a later hook reports it.
func (g *GrokAgent) agentHostSessionRef(cwd, id string, subagent bool) string {
	home, err := grokHome()
	if err != nil || subagent || validation.ValidateAgentSessionID(id) != nil {
		return ""
	}
	if path := g.findAgentHostTranscript(home, id); path != "" {
		return path
	}
	project := strings.Trim(nonAlphanumeric.ReplaceAllString(resolveLinks(cwd), "-"), "-")
	return agentHostTranscript(filepath.Join(home, filepath.FromSlash(agentHostProjectsStore), project), id)
}

// agentHostModel returns the model a Grok 2 session uses, or "".
func (g *GrokAgent) agentHostModel(id string) string {
	home, err := grokHome()
	if err != nil || !runsAgentHost() || validation.ValidateAgentSessionID(id) != nil {
		return ""
	}
	store, err := agent.OpenSessionStoreAt(g, filepath.Join(home, agentHostDirName, sessionsDirName))
	if err != nil {
		return ""
	}
	data, err := store.ReadFile(filepath.Join(id, agentHostModelName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// agentHostUsagePath returns the usage.json of the session transcript belongs
// to, or "" for a Grok 1 transcript.
func agentHostUsagePath(transcript string) string {
	host := agentHostDir(transcript)
	if host == "" {
		return ""
	}
	id := strings.TrimSuffix(filepath.Base(transcript), filepath.Ext(transcript))
	return filepath.Join(host, sessionsDirName, id, agentHostUsageName)
}

// agentHostParent returns the session that started the subagent transcript
// belongs to. The transcript's path is what links them.
func agentHostParent(transcript string) (agent.SubagentSessionLink, bool) {
	childDir := filepath.Dir(transcript)
	subagents := filepath.Dir(childDir)
	parentDir := filepath.Dir(subagents)
	childID, parentID := filepath.Base(childDir), filepath.Base(parentDir)
	if filepath.Base(subagents) != subagentsDirName || filepath.Base(transcript) != childID+".jsonl" ||
		validation.ValidateAgentSessionID(childID) != nil || validation.ValidateAgentSessionID(parentID) != nil {
		return agent.SubagentSessionLink{}, false
	}
	return agent.SubagentSessionLink{
		ParentSessionID:      parentID,
		ToolUseID:            childID,
		ParentTranscriptPath: filepath.Join(parentDir, parentID+".jsonl"),
	}, true
}

// agentHostUsage reads a usage.json: the session's own usage, and that of each
// subagent, which the session's total includes.
func agentHostUsage(data []byte) (own *agent.TokenUsage, children map[string]*agent.TokenUsage) {
	var file struct {
		Session *turnUsage `json:"session"`
		Turns   []struct {
			turnUsage

			ID string `json:"turnId"`
		} `json:"turns"`
	}
	if json.Unmarshal(data, &file) != nil || file.Session == nil {
		return nil, nil
	}
	own = file.Session.tokens()
	for _, turn := range file.Turns {
		rest, ok := strings.CutPrefix(turn.ID, subagentTurnPrefix)
		if !ok {
			continue
		}
		child, _, _ := strings.Cut(rest, ":")
		usage := turn.tokens()
		if children == nil {
			children = make(map[string]*agent.TokenUsage)
		}
		children[child] = types.AddTokenUsage(children[child], usage)
		own.InputTokens = max(own.InputTokens-usage.InputTokens, 0)
		own.CacheReadTokens = max(own.CacheReadTokens-usage.CacheReadTokens, 0)
		own.CacheCreationTokens = max(own.CacheCreationTokens-usage.CacheCreationTokens, 0)
		own.OutputTokens = max(own.OutputTokens-usage.OutputTokens, 0)
		own.APICallCount = max(own.APICallCount-usage.APICallCount, 0)
	}
	return own, children
}
