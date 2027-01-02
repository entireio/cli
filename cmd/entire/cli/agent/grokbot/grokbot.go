// Package grokbot records Grok Bot, xAI's desktop chat app.
//
// The app runs no agent hooks, so nothing here implements HookSupport. The Bot
// runs `entire session attach` after a commit, and the messages behind that
// commit are read from the app's own chat files (see chat.go). Only commands
// the Bot runs on the user's Mac see those files; its cloud computer and cloud
// coding agents are not recorded.
package grokbot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
)

const (
	// chatIDEnvVar holds the chat's ID. Cursor's shell tool sets it too.
	chatIDEnvVar = "CURSOR_CONVERSATION_ID"
	// requestIDEnvVar holds the ID of the message being worked on.
	requestIDEnvVar = "CURSOR_REQUEST_ID"
	// helperIDPrefix starts the ID of a helper the Bot handed its work to. The
	// app doesn't say which chat the helper works for.
	helperIDPrefix = "sand-subagent-"
)

var errNoTranscriptFile = errors.New("a Grok Bot chat has no transcript file; Entire keeps only the messages behind a commit")

//nolint:gochecknoinits // Agent self-registration is the intended pattern
func init() {
	agent.Register(agent.AgentNameGrokBot, New)
}

// Agent implements agent.Agent for Grok Bot.
type Agent struct{}

// New returns a Grok Bot agent.
func New() agent.Agent { return &Agent{} }

var (
	_ agent.CommitExcerpter         = (*Agent)(nil)
	_ agent.CallerSessionIdentifier = (*Agent)(nil)
)

// Supported reports whether the app's chats can be read on this OS. Tests write
// their own chats, so they run on Linux too, where CI is.
func Supported() bool {
	return runtime.GOOS == "darwin" || (testing.Testing() && runtime.GOOS != "windows")
}

func (*Agent) Name() types.AgentName   { return agent.AgentNameGrokBot }
func (*Agent) Type() types.AgentType   { return agent.AgentTypeGrokBot }
func (*Agent) Description() string     { return "Grok Bot - xAI's desktop app" }
func (*Agent) ProtectedDirs() []string { return nil }

// DetectPresence reports false: the app leaves nothing in a repository.
func (*Agent) DetectPresence(context.Context) (bool, error) { return false, nil }

// CallerSessionEnvVar names the chat ID variable, which only identifies a Grok
// Bot chat when the app set it.
func (*Agent) CallerSessionEnvVar() string {
	if !agent.InGrokBot() {
		return ""
	}
	return chatIDEnvVar
}

func (*Agent) ReadTranscript(string) ([]byte, error) { return nil, errNoTranscriptFile }

// ChunkTranscript splits the stored JSONL excerpt at line boundaries.
func (*Agent) ChunkTranscript(_ context.Context, content []byte, maxSize int) ([][]byte, error) {
	chunks, err := agent.ChunkJSONL(content, maxSize)
	if err != nil {
		return nil, fmt.Errorf("chunk Grok Bot excerpt: %w", err)
	}
	return chunks, nil
}

func (*Agent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	return agent.ReassembleJSONL(chunks), nil
}

func (*Agent) GetSessionID(input *agent.HookInput) string {
	if input == nil {
		return ""
	}
	return input.SessionID
}

// GetSessionDir returns the app's chat directory. Its file names are hashes, so
// ResolveSessionFile never finds a chat there and generic lookups skip it.
func (*Agent) GetSessionDir(string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, "Library", "Application Support", "Grok Bot", "sand-client-persistence"), nil
}

func (*Agent) ResolveSessionFile(sessionDir, agentSessionID string) string {
	return filepath.Join(sessionDir, agentSessionID+".jsonl")
}

func (*Agent) ReadSession(*agent.HookInput) (*agent.AgentSession, error) {
	return nil, errNoTranscriptFile
}

// WriteSession refuses: the app owns its chats, and an excerpt can't restore one.
func (*Agent) WriteSession(context.Context, *agent.AgentSession) error {
	return errors.New("a Grok Bot chat can't be restored from a checkpoint; open it in the app")
}

func (*Agent) FormatResumeCommand(string) string { return "Open the chat in the Grok Bot app" }

// ExcerptForCommit implements agent.CommitExcerpter.
func (a *Agent) ExcerptForCommit(ctx context.Context, req agent.CommitExcerptRequest) (agent.CommitExcerpt, error) {
	if !Supported() {
		return agent.CommitExcerpt{}, errors.New("recording Grok Bot works only on a Mac")
	}
	// Checked first: the Bot may have given its helper the chat's ID.
	if agent.InGrokBot() && strings.HasPrefix(os.Getenv(chatIDEnvVar), helperIDPrefix) {
		return agent.CommitExcerpt{}, fmt.Errorf("a Grok Bot helper can't link a commit, only the Bot itself can. Don't push; finish, and have the Bot run this in %s, then push: entire session attach \"$%s\" --agent %s",
			req.RepoRoot, chatIDEnvVar, agent.AgentNameGrokBot)
	}
	if !agent.InGrokBot() || os.Getenv(chatIDEnvVar) != req.SessionID {
		return agent.CommitExcerpt{}, errors.New("a Grok Bot chat can only be attached by the Bot itself, from that chat")
	}
	requestID := os.Getenv(requestIDEnvVar)
	if requestID == "" {
		return agent.CommitExcerpt{}, errors.New("the Grok Bot app didn't say which message this commit is for")
	}
	dir, err := a.GetSessionDir(req.RepoRoot)
	if err != nil {
		return agent.CommitExcerpt{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return agent.CommitExcerpt{}, fmt.Errorf("find home directory: %w", err)
	}
	return excerptFrom(ctx, dir, home, requestID, req)
}
