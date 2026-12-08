// Package zcode implements the Agent interface for ZCode (zai-org/ZCode).
package zcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

//nolint:gochecknoinits // Agent self-registration is the intended pattern
func init() {
	agent.Register(agent.AgentNameZCode, NewZCodeAgent)
}

// ZCodeAgent implements the Entire Agent contract for ZCode CLI and app-server.
//
//nolint:revive // ZCodeAgent matches sibling agent struct naming across cmd/entire/cli/agent/*
type ZCodeAgent struct{}

var (
	_ agent.ProtectedFilesProvider  = (*ZCodeAgent)(nil)
	_ agent.CallerSessionIdentifier = (*ZCodeAgent)(nil)
	_ agent.HookConfigLocator       = (*ZCodeAgent)(nil)
)

// NewZCodeAgent creates a new ZCode agent instance.
func NewZCodeAgent() agent.Agent {
	return &ZCodeAgent{}
}

// --- Identity ---

func (a *ZCodeAgent) Name() types.AgentName    { return agent.AgentNameZCode }
func (a *ZCodeAgent) Type() types.AgentType    { return agent.AgentTypeZCode }
func (a *ZCodeAgent) Description() string      { return "ZCode - Z.AI's terminal coding agent" }
func (a *ZCodeAgent) ProtectedDirs() []string  { return []string{".zcode"} }
func (a *ZCodeAgent) ProtectedFiles() []string { return []string{"zcode.json"} }

// HookConfigRelPath implements agent.HookConfigLocator: ZCode reads and writes
// project-scoped hooks in .zcode/config.json at the worktree root.
func (a *ZCodeAgent) HookConfigRelPath() string {
	return ".zcode/config.json"
}

// CallerSessionEnvVar implements agent.CallerSessionIdentifier: ZCode exports
// ZCODE_SESSION_ID into both Bash tool subprocesses and hook subprocesses.
func (a *ZCodeAgent) CallerSessionEnvVar() string {
	return "ZCODE_SESSION_ID"
}

// DetectPresence checks whether ZCode is configured in the current repository.
func (a *ZCodeAgent) DetectPresence(ctx context.Context) (bool, error) {
	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		repoRoot = "."
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".zcode")); err == nil {
		return true, nil
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "zcode.json")); err == nil {
		return true, nil
	}
	return false, nil
}

// --- Transcript Storage ---

// ReadTranscript reads a ZCode JSONL transcript snapshot from disk.
func (a *ZCodeAgent) ReadTranscript(sessionRef string) ([]byte, error) {
	if sessionRef == "" {
		return nil, errors.New("zcode: empty session ref")
	}
	data, err := agent.ReadTranscriptFile(sessionRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read zcode transcript: %w", err)
	}
	return data, nil
}

// ChunkTranscript splits a ZCode JSONL transcript at newline boundaries.
func (a *ZCodeAgent) ChunkTranscript(_ context.Context, content []byte, maxSize int) ([][]byte, error) {
	chunks, err := agent.ChunkJSONL(content, maxSize)
	if err != nil {
		return nil, fmt.Errorf("chunk zcode transcript: %w", err)
	}
	return chunks, nil
}

// ReassembleTranscript concatenates ZCode JSONL chunks with newlines.
func (a *ZCodeAgent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	return agent.ReassembleJSONL(chunks), nil
}

// --- Session Management ---

func (a *ZCodeAgent) GetSessionID(input *agent.HookInput) string {
	if input == nil {
		return ""
	}
	return input.SessionID
}

var nonAlphanumericRegex = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// SanitizePathForZCode converts a repository path into a safe directory component.
func SanitizePathForZCode(repoPath string) string {
	cleaned := strings.Trim(nonAlphanumericRegex.ReplaceAllString(repoPath, "-"), "-")
	if cleaned == "" {
		return "default"
	}
	return cleaned
}

// GetSessionDir returns the directory used by Entire's SessionStore fallback for ZCode.
// Native ZCode sessions live in a shared SQLite database (~/.zcode/cli/db/db.sqlite);
// hook runs cache per-session JSONL snapshots under .entire/tmp/zcode/<sessionID>.jsonl.
func (a *ZCodeAgent) GetSessionDir(repoPath string) (string, error) {
	if override := os.Getenv("ENTIRE_TEST_ZCODE_SESSION_DIR"); override != "" {
		return override, nil
	}
	return filepath.Join(os.TempDir(), "entire-zcode", SanitizePathForZCode(repoPath)), nil
}

// ResolveSessionFile returns the JSONL transcript snapshot path inside sessionDir.
func (a *ZCodeAgent) ResolveSessionFile(sessionDir, agentSessionID string) string {
	return filepath.Join(sessionDir, agentSessionID+".jsonl")
}

// ReadSession reads a cached ZCode JSONL transcript snapshot and extracts modified files.
func (a *ZCodeAgent) ReadSession(input *agent.HookInput) (*agent.AgentSession, error) {
	if input == nil || input.SessionRef == "" {
		return nil, errors.New("zcode: no session ref provided")
	}
	data, err := agent.ReadTranscriptFile(input.SessionRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read zcode session: %w", err)
	}
	modifiedFiles, err := ExtractModifiedFiles(data)
	if err != nil {
		logging.Warn(context.Background(), "failed to extract modified files from zcode session",
			slog.String("session_ref", input.SessionRef),
			slog.String("error", err.Error()),
		)
		modifiedFiles = nil
	}
	return &agent.AgentSession{
		AgentName:     a.Name(),
		SessionID:     input.SessionID,
		SessionRef:    input.SessionRef,
		NativeData:    data,
		ModifiedFiles: modifiedFiles,
	}, nil
}

// WriteSession restores a ZCode session snapshot into ZCode's SQLite session store
// when the session is not already present, enabling `zcode --resume <sessionID>`.
func (a *ZCodeAgent) WriteSession(ctx context.Context, session *agent.AgentSession) error {
	if session == nil {
		return errors.New("zcode: nil session")
	}
	if session.AgentName != "" && session.AgentName != a.Name() {
		return fmt.Errorf("zcode: session belongs to agent %q, not %q", session.AgentName, a.Name())
	}
	if len(session.NativeData) == 0 {
		return errors.New("zcode: no session data to write")
	}
	return importSessionIntoSQLite(ctx, session)
}

// FormatResumeCommand returns the ZCode CLI command to resume sessionID.
func (a *ZCodeAgent) FormatResumeCommand(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return "zcode --continue"
	}
	return "zcode --resume " + trimmed
}
