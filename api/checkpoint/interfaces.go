package checkpoint

import (
	"context"
	"fmt"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
)

// CheckpointReader provides read access to checkpoint-level persistent data.
//
//nolint:revive // CheckpointReader stutter is accepted — the name marks the checkpoint (vs session) read tier.
type CheckpointReader interface {
	Read(ctx context.Context, checkpointID id.CheckpointID) (*CheckpointSummary, error)
	List(ctx context.Context) ([]CheckpointInfo, error)
}

// SessionReader provides read access to session-level data within a checkpoint.
type SessionReader interface {
	ReadSessionContent(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*SessionContent, error)
	ReadSessionMetadata(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*Metadata, error)
	ReadSessionPrompts(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (string, error)
	ReadSessionMetadataAndPrompts(ctx context.Context, checkpointID id.CheckpointID, sessionIndex int) (*Metadata, string, error)
}

// SessionsMetadataReader reads every session's metadata in sessions[] order in
// one pass over the checkpoint, rather than one ReadSessionMetadata call per
// session.
type SessionsMetadataReader interface {
	ReadSessionsMetadata(ctx context.Context, checkpointID id.CheckpointID) ([]SessionMetadataResult, error)
}

// SessionMetadataResult is one session's metadata from ReadSessionsMetadata,
// or the error that kept it from being read. One unreadable session does not
// fail the others.
type SessionMetadataResult struct {
	Metadata *Metadata
	Err      error
}

// TaskReader provides read access to the subagent task records a checkpoint
// carries at tasks/<tool_use_id>/ (task.json plus an optional
// agent-<agent_id>.jsonl transcript).
type TaskReader interface {
	// ListTasks returns every task record in the checkpoint, ordered by
	// StartedAt then ToolUseID. A checkpoint without task records yields an
	// empty list. A record that cannot be read is reported in its entry's Err
	// rather than failing the list. Returns ErrCheckpointNotFound when the
	// checkpoint does not exist.
	ListTasks(ctx context.Context, checkpointID id.CheckpointID) ([]TaskEntry, error)

	// ReadTaskTranscript returns the stored subagent transcript for
	// toolUseID. Returns ErrTaskNotFound when the checkpoint has no such
	// record, and an ErrNoTranscript-wrapped error naming the recorded reason
	// when the record exists without a transcript.
	ReadTaskTranscript(ctx context.Context, checkpointID id.CheckpointID, toolUseID string) ([]byte, error)
}

// PersistentStore provides the production persistent checkpoint storage surface:
// checkpoint-level reads, session-level reads, subagent task reads, and the
// unified Write. Writes go through Writer.Write(ctx, WriteRequest); the
// concrete per-operation methods live on the git implementation as the methods
// Write dispatches to.
type PersistentStore interface {
	CheckpointReader
	SessionReader
	SessionsMetadataReader
	TaskReader
	Writer
}

// WriteRequest is a single persistent-store write command. The set is closed to
// other packages: only types in this package can implement it, sealed via the
// unexported isWriteRequest marker. A store dispatches on the concrete type; a
// mirror/fan-out store forwards the same value to each backend's Write.
//
// Four requests are session-level (Session, ReservedSession,
// SessionTranscript, SessionSummary); Tasks and CommitLinks are
// checkpoint-level.
// Adding a write operation is a new request type plus one dispatch case in every
// backend. The Store interface stays unchanged, so seam tests must exercise the
// full union because Go does not exhaustively check type switches.
type WriteRequest interface {
	isWriteRequest()
}

// Session creates or replaces a session document within a checkpoint,
// materializing the checkpoint on its first session. (session-level)
type Session WriteOptions

// ReservedSession creates or replaces a session using an ID that was persisted
// before the write began. Its ID kind identifies the backend that minted it, so
// retries remain readable even if the configured primary changed meanwhile.
type ReservedSession WriteOptions

// SessionTranscript replaces a session's transcript, prompts, and skill events
// at stop time without clobbering sibling fields. (session-level)
type SessionTranscript UpdateOptions

// SessionSummary rewrites only the summary of the checkpoint's latest session.
// (session-level)
type SessionSummary struct {
	CheckpointID id.CheckpointID
	Summary      *Summary
}

// Tasks adds subagent task records to an existing checkpoint without
// touching its sessions, replacing any stored task with the same tool use ID.
// A foreground subagent that commits its own work finishes after that commit's
// checkpoint was written, so its record can only be added afterwards. Never
// creates a checkpoint: an absent one is ErrCheckpointNotFound.
// (checkpoint-level)
type Tasks struct {
	CheckpointID id.CheckpointID
	Tasks        []TaskPayload
}

// CommitLinks adds trailer-less commit links (LinkedCommits) to an existing
// checkpoint without touching its sessions, keeping the links it already has.
// A commit whose sessions' work another commit's checkpoint took while their
// hooks overlapped records itself there, since its own trailer then names a
// checkpoint nothing was written into. Never creates a checkpoint: an absent
// one is ErrCheckpointNotFound. (checkpoint-level)
type CommitLinks struct {
	CheckpointID  id.CheckpointID
	LinkedCommits []LinkedCommit
}

func (Session) isWriteRequest()           {}
func (ReservedSession) isWriteRequest()   {}
func (SessionTranscript) isWriteRequest() {}
func (SessionSummary) isWriteRequest()    {}
func (Tasks) isWriteRequest()             {}
func (CommitLinks) isWriteRequest()       {}

// Writer is the persistent-store write surface: a single Write that accepts any
// WriteRequest. It is the natural type for mirror fan-out.
type Writer interface {
	Write(ctx context.Context, req WriteRequest) error
}

// ReadCheckpoint reads a checkpoint summary and normalizes a nil store response
// into ErrCheckpointNotFound.
func ReadCheckpoint(ctx context.Context, reader CheckpointReader, checkpointID id.CheckpointID) (*CheckpointSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err //nolint:wrapcheck // Propagating context cancellation
	}

	summary, err := reader.Read(ctx, checkpointID)
	if err != nil {
		return nil, fmt.Errorf("read persistent checkpoint: %w", err)
	}
	if summary == nil {
		return nil, ErrCheckpointNotFound
	}
	return summary, nil
}

// ReadLatestSessionContent reads the latest session from an already-resolved
// session reader and summary.
func ReadLatestSessionContent(ctx context.Context, reader SessionReader, checkpointID id.CheckpointID, summary *CheckpointSummary) (*SessionContent, error) {
	if summary == nil || len(summary.Sessions) == 0 {
		return nil, ErrCheckpointNotFound
	}
	latestIndex := len(summary.Sessions) - 1
	content, err := reader.ReadSessionContent(ctx, checkpointID, latestIndex)
	if err != nil {
		return nil, fmt.Errorf("read session %d content: %w", latestIndex, err)
	}
	return content, nil
}

// ReadRawSessionLogForCheckpoint reads a checkpoint's latest-session transcript;
// it needs both reader tiers (resolve the checkpoint, then its latest session).
func ReadRawSessionLogForCheckpoint(ctx context.Context, reader interface {
	CheckpointReader
	SessionReader
}, checkpointID id.CheckpointID) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err //nolint:wrapcheck // Propagating context cancellation
	}

	summary, err := ReadCheckpoint(ctx, reader, checkpointID)
	if err != nil {
		return nil, "", err
	}

	content, err := ReadLatestSessionContent(ctx, reader, checkpointID, summary)
	if err != nil {
		return nil, "", err
	}
	return content.Transcript, content.Metadata.SessionID, nil
}
