// Package grok implements the Agent interface for xAI's Grok Build CLI.
//
// See AGENT.md in this directory for the researched hook and transcript
// contract, including captured payloads.
package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	transcriptlib "github.com/entireio/cli/transcript"
)

//nolint:gochecknoinits // Agent self-registration is the intended pattern
func init() {
	agent.Register(agent.AgentNameGrok, NewGrokAgent)
}

// GrokAgent implements the Agent interface for Grok Build.
//
//nolint:revive // GrokAgent is clearer than Agent in this context
type GrokAgent struct{}

// NewGrokAgent creates a new Grok agent instance.
func NewGrokAgent() agent.Agent { return &GrokAgent{} }

// Compile-time interface assertions.
var (
	_ agent.Agent                       = (*GrokAgent)(nil)
	_ agent.HookSupport                 = (*GrokAgent)(nil)
	_ agent.HookFreshness               = (*GrokAgent)(nil)
	_ agent.HookConfigLocator           = (*GrokAgent)(nil)
	_ agent.TranscriptAnalyzer          = (*GrokAgent)(nil)
	_ agent.TokenCalculator             = (*GrokAgent)(nil)
	_ agent.ModelExtractor              = (*GrokAgent)(nil)
	_ agent.PromptExtractor             = (*GrokAgent)(nil)
	_ agent.TranscriptPromptExtractor   = (*GrokAgent)(nil)
	_ agent.SessionBaseDirProvider      = (*GrokAgent)(nil)
	_ agent.HomeLayoutProvider          = (*GrokAgent)(nil)
	_ agent.RestoredSessionPathResolver = (*GrokAgent)(nil)
	_ agent.UsageCounterSource          = (*GrokAgent)(nil)
	_ agent.LateUsageWriter             = (*GrokAgent)(nil)
	_ agent.UserHookInstaller           = (*GrokAgent)(nil)

	_ agent.SessionFileCandidatesProvider = (*GrokAgent)(nil)
)

func (g *GrokAgent) Name() types.AgentName { return agent.AgentNameGrok }
func (g *GrokAgent) Type() types.AgentType { return agent.AgentTypeGrok }

func (g *GrokAgent) Description() string {
	return "Grok Build - xAI's terminal coding agent"
}

// ProtectedDirs returns directories Grok uses for repo-local config/state.
func (g *GrokAgent) ProtectedDirs() []string { return []string{".grok"} }

// DetectPresence reports whether Grok is configured in this repository.
func (g *GrokAgent) DetectPresence(ctx context.Context) (bool, error) {
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		repoRoot = "."
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".grok")); err == nil {
		return true, nil
	}
	return false, nil
}

// GetSessionID extracts the session ID from hook input.
func (g *GrokAgent) GetSessionID(input *agent.HookInput) string { return input.SessionID }

// grokHome returns Grok's home, $GROK_HOME or ~/.grok.
func grokHome() (string, error) {
	return agent.ResolveHome("GROK_HOME", ".grok") //nolint:wrapcheck // names the variable or the home lookup
}

// SessionHome implements agent.HomeLayoutProvider.
func (g *GrokAgent) SessionHome() (string, error) { return grokHome() }

// HomeLayout implements agent.HomeLayoutProvider.
func (g *GrokAgent) HomeLayout() agent.HomeLayout {
	return agent.HomeLayout{Stores: []string{sessionsDirName, agentHostProjectsStore}}
}

const (
	sessionsDirName = "sessions"

	// maxGroupNameLen is the longest encoded path Grok names a group with.
	maxGroupNameLen = 255
	// groupPathFile records, in a group with a shortened name, the working
	// directory it is for.
	groupPathFile = ".cwd"
)

// GetSessionDir returns the directory holding the sessions started in repoPath.
//
// Grok groups sessions by working directory, naming the group with the
// URL-encoded absolute path ("/a/b" is "%2Fa%2Fb"). Past 255 bytes it uses a
// slug and a hash instead and records the path in a .cwd file, so that group is
// found by reading those.
func (g *GrokAgent) GetSessionDir(repoPath string) (string, error) {
	base, err := g.GetSessionBaseDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", repoPath, err)
	}
	// Grok names the group after the resolved path (/private/var, not /var).
	abs = resolveLinks(abs)
	name := encodeCWD(abs)
	if len(name) > maxGroupNameLen {
		if group, ok := g.shortenedGroup(base, abs); ok {
			name = group
		}
	}
	return filepath.Join(base, name), nil
}

// shortenedGroup finds the group whose .cwd file names cwd.
func (g *GrokAgent) shortenedGroup(base, cwd string) (string, bool) {
	store, err := agent.OpenSessionStoreAt(g, base)
	if err != nil {
		return "", false
	}
	entries, err := store.ReadDir(".")
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		data, err := store.ReadFile(filepath.Join(entry.Name(), groupPathFile))
		if err == nil && strings.TrimSpace(string(data)) == cwd {
			return entry.Name(), true
		}
	}
	return "", false
}

// GetSessionBaseDir returns the directory containing all per-project session
// groups.
func (g *GrokAgent) GetSessionBaseDir() (string, error) {
	home, err := grokHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, sessionsDirName), nil
}

// encodeCWD percent-encodes a path the way Grok names a session group:
// everything outside the RFC 3986 unreserved set is escaped, separators
// included, and a space becomes %20 rather than "+".
//
// This is written out rather than layered on net/url because neither helper
// has the right unreserved set. url.PathEscape leaves the sub-delims
// "@ $ & + = :" alone, so /home/a@corp would encode to %2Fhome%2Fa@corp and
// miss the directory Grok actually created; url.QueryEscape renders a space
// as "+". Both look correct on a plain path and are wrong on a real one.
func encodeCWD(path string) string {
	const upperhex = "0123456789ABCDEF"
	out := make([]byte, 0, len(path))
	for i := range len(path) {
		c := path[i]
		if isUnreservedByte(c) {
			out = append(out, c)
			continue
		}
		out = append(out, '%', upperhex[c>>4], upperhex[c&0x0F])
	}
	return string(out)
}

// isUnreservedByte reports whether c is RFC 3986 unreserved (ALPHA / DIGIT /
// "-" / "." / "_" / "~"), the only bytes left literal in a group name.
func isUnreservedByte(c byte) bool {
	switch {
	case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		return true
	case c == '-', c == '.', c == '_', c == '~':
		return true
	default:
		return false
	}
}

// ResolveSessionFile returns the transcript path for a session.
// Grok 1 stores it as <sessionDir>/<session-id>/updates.jsonl; for Grok 2, whose
// project directories only a search passes here, see agentHostTranscript.
func (g *GrokAgent) ResolveSessionFile(sessionDir, agentSessionID string) string {
	return sessionFile(sessionDir, agentSessionID)
}

func sessionFile(sessionDir, agentSessionID string) string {
	if agentHostDir(filepath.Join(sessionDir, agentSessionID)) == filepath.Dir(filepath.Dir(sessionDir)) {
		return agentHostTranscript(sessionDir, agentSessionID)
	}
	return filepath.Join(sessionDir, agentSessionID, transcriptFileName)
}

// ResolveSessionFileCandidates implements agent.SessionFileCandidatesProvider:
// a session is also looked for among Grok 2's.
func (g *GrokAgent) ResolveSessionFileCandidates(sessionDir, agentSessionID string) []string {
	candidates := []string{sessionFile(sessionDir, agentSessionID)}
	base := filepath.Dir(sessionDir)
	if filepath.Base(base) == sessionsDirName {
		if path := g.findAgentHostTranscript(filepath.Dir(base), agentSessionID); path != "" {
			candidates = append(candidates, path)
		}
	}
	return candidates
}

const (
	// transcriptFileName is the log Grok documents as authoritative and replays
	// on resume, and the only one with token usage.
	transcriptFileName = "updates.jsonl"
	// historyFileName is the file the external entire-agent-grok plugin stored.
	historyFileName = "chat_history.jsonl"
	summaryFileName = "summary.json"
)

// ResolveRestoredSessionFile implements agent.RestoredSessionPathResolver: a
// checkpoint the external plugin wrote holds chat_history.jsonl content, which
// must not be restored into updates.jsonl.
func (g *GrokAgent) ResolveRestoredSessionFile(sessionDir, agentSessionID string, content []byte) (string, error) {
	if err := validation.ValidateAgentSessionID(agentSessionID); err != nil {
		return "", fmt.Errorf("validate agent session ID: %w", err)
	}
	name := transcriptFileName
	if transcriptlib.IsGrokHistory(content) {
		name = historyFileName
	}
	return filepath.Join(sessionDir, agentSessionID, name), nil
}

// ReadTranscript reads the raw JSONL transcript bytes for a session.
func (g *GrokAgent) ReadTranscript(sessionRef string) ([]byte, error) {
	data, err := agent.ReadTranscriptFile(sessionRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read transcript: %w", err)
	}
	return data, nil
}

// ChunkTranscript splits the JSONL transcript at line boundaries.
func (g *GrokAgent) ChunkTranscript(_ context.Context, content []byte, maxSize int) ([][]byte, error) {
	chunks, err := agent.ChunkJSONL(content, maxSize)
	if err != nil {
		return nil, fmt.Errorf("failed to chunk JSONL transcript: %w", err)
	}
	return chunks, nil
}

// ReassembleTranscript concatenates JSONL chunks.
func (g *GrokAgent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	return agent.ReassembleJSONL(chunks), nil
}

// ReadSession reads a session from Grok's storage.
func (g *GrokAgent) ReadSession(input *agent.HookInput) (*agent.AgentSession, error) {
	if input.SessionRef == "" {
		return nil, errors.New("session reference (transcript path) is required")
	}
	data, err := g.ReadTranscript(input.SessionRef)
	if err != nil {
		return nil, err
	}
	files, _ := modifiedFilesFrom(data, 0)
	return &agent.AgentSession{
		SessionID:     input.SessionID,
		AgentName:     g.Name(),
		SessionRef:    input.SessionRef,
		StartTime:     time.Now(),
		NativeData:    data,
		ModifiedFiles: files,
	}, nil
}

// WriteSession writes a session back to Grok's storage for resumption. Grok
// ignores a session directory without a summary.json, so one is added when the
// session is not there already.
func (g *GrokAgent) WriteSession(_ context.Context, session *agent.AgentSession) error {
	if session == nil {
		return errors.New("session is nil")
	}
	if session.AgentName != "" && session.AgentName != g.Name() {
		return fmt.Errorf("session belongs to agent %q, not %q", session.AgentName, g.Name())
	}
	if len(session.NativeData) == 0 {
		return errors.New("session has no native data to write")
	}
	if transcriptlib.IsGrokAgentHost(session.NativeData) {
		return g.checkAgentHostSession(session.SessionID)
	}
	if err := agent.WriteSessionFile(g, session, session.NativeData, 0o600); err != nil {
		return err //nolint:wrapcheck // already describes the write
	}

	summaryRef := filepath.Join(filepath.Dir(session.SessionRef), summaryFileName)
	if _, err := os.Lstat(summaryRef); err == nil {
		return nil
	}
	summary, err := g.restoredSummary(session)
	if err != nil {
		return err
	}
	summarySession := *session
	summarySession.SessionRef = summaryRef
	return agent.WriteSessionFile(g, &summarySession, summary, 0o600) //nolint:wrapcheck // already describes the write
}

// checkAgentHostSession reports whether Grok 2 can resume a session. It does so
// from a database Entire does not store, so only one still on this machine, for
// which there is nothing to write, can be resumed.
func (g *GrokAgent) checkAgentHostSession(id string) error {
	home, err := grokHome()
	if err != nil {
		return err
	}
	if g.findAgentHostTranscript(home, id) == "" {
		return fmt.Errorf("Grok Build 2 can only resume a session on the machine that ran it, and %s is not on this one", id) //nolint:staticcheck // starts with the product's name
	}
	return nil
}

// restoredSummary is the part of summary.json Grok needs to load a session.
func (g *GrokAgent) restoredSummary(session *agent.AgentSession) ([]byte, error) {
	model, err := g.ExtractModel(session.NativeData)
	if err != nil {
		return nil, err
	}
	cwd := resolveLinks(session.RepoPath)
	home, err := grokHome()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	title := "Restored by Entire"
	lines := bytes.Count(session.NativeData, []byte{'\n'})
	data, err := json.Marshal(map[string]any{
		"info":                map[string]string{"id": session.SessionID, "cwd": cwd},
		"session_summary":     title,
		"generated_title":     title,
		"current_model_id":    model,
		"created_at":          now,
		"updated_at":          now,
		"last_active_at":      now,
		"num_messages":        lines,
		"num_chat_messages":   lines,
		"chat_format_version": 1,
		"git_root_dir":        cwd,
		"grok_home":           home,
	})
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", summaryFileName, err)
	}
	return data, nil
}

// FormatResumeCommand returns the command to resume a Grok session.
func (g *GrokAgent) FormatResumeCommand(sessionID string) string {
	return "grok --resume " + sessionID
}
