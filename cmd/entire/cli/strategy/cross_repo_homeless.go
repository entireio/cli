package strategy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	cpkg "github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/proclive"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// RecordHomelessSession files the pointer of a session whose agent runs
// outside any repository, from that agent's own hooks: the only writer of a
// homeless pointer, so commit hooks only read it. ended marks the session
// over. Only with global enable on, and only when the agent process can be
// identified (proclive); on platforms it cannot introspect, such as Windows,
// nothing is recorded. A transcript outside the agent's session store is
// dropped. Best effort.
func RecordHomelessSession(ctx context.Context, agentType types.AgentType, sessionID, transcript string, ended bool) {
	if sessionID == "" || !settings.UserTierEnablesEverywhere(ctx) {
		return
	}
	owner, ok := proclive.ResolveOwner()
	if !ok {
		return
	}
	logCtx := logging.WithComponent(ctx, "cross-repo")
	if transcript != "" && !transcriptInAgentStore(agentType, transcript) {
		logging.Warn(logCtx, "ignoring a transcript outside the agent's session store",
			slog.String("session_id", sessionID), slog.String("agent", string(agentType)))
		transcript = ""
	}
	p := crossRepoPointer{SessionID: sessionID, AgentType: agentType, Owner: owner, TurnStart: time.Now().UTC(), Transcript: transcript, Ended: ended}
	// Keep a transcript an earlier event of this session reported when this
	// one names none (some agents send it only at turn end).
	if p.Transcript == "" {
		for _, old := range readCrossRepoPointers() {
			if old.Owner == owner && old.SessionID == sessionID && old.Worktree == "" {
				p.Transcript = old.Transcript
			}
		}
	}
	if err := writeCrossRepoPointer(p); err != nil {
		logging.Debug(logCtx, "could not record a session started outside a repository",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
	}
	gcCrossRepoPointers()
}

// transcriptInAgentStore reports whether transcript lies in one of the
// session stores of its agent's active home and is not a symbolic link, so a
// pointer, which lives in user config, can never make another repository's
// checkpoint read an arbitrary file.
func transcriptInAgentStore(agentType types.AgentType, transcript string) bool {
	if !filepath.IsAbs(transcript) {
		return false
	}
	ag, err := agent.GetByAgentType(agentType)
	if err != nil {
		return false
	}
	provider, ok := agent.AsHomeLayoutProvider(ag)
	if !ok {
		return false
	}
	if _, held, err := agent.ActiveHomeHolding(provider, transcript); err != nil || !held {
		return false
	}
	info, err := os.Lstat(transcript)
	return err == nil && info.Mode().IsRegular()
}

// errHomelessTranscript: the pointer's transcript is missing or not where its
// agent keeps sessions.
var errHomelessTranscript = errors.New("the session's transcript is not in its agent's session store")

// writeHomelessCheckpoint stores a normal checkpoint for commit, made by the
// agent of a session that started outside any repository: its transcript so
// far, sanitized and redacted like any condensation, the commit's files, and
// a cross-repo marker with no home. The session has no state of its own; a
// transient one stands in for this write and is discarded, so nothing about
// it is kept here and no token usage is stored (see condenseOpts.homeless).
func (s *ManualCommitStrategy) writeHomelessCheckpoint(ctx context.Context, repo *git.Repository, cpID id.CheckpointID, p crossRepoPointer, commit *object.Commit, worktreePath string) error {
	// Checked again at read: the pointer could have been edited since.
	if p.Transcript == "" || !transcriptInAgentStore(p.AgentType, p.Transcript) {
		return errHomelessTranscript
	}
	headTree, parentTree := commitAndParentTrees(commit)
	committed := filesChangedInCommit(ctx, worktreePath, commit, headTree, parentTree)
	state := &SessionState{
		SessionID: p.SessionID, AgentType: p.AgentType, TranscriptPath: p.Transcript,
		StartedAt: p.TurnStart, Phase: session.PhaseActive,
	}
	marker := &cpkg.CrossRepoMarker{
		CommitSHA: commit.Hash.String(), Repo: publicRepoKey(ctx, worktreePath),
		SessionID: p.SessionID, Agent: p.AgentType,
	}
	result, err := s.CondenseSession(ctx, repo, cpID, state, committed, condenseOpts{repoDir: worktreePath, homeless: marker})
	if err != nil {
		return fmt.Errorf("write the checkpoint: %w", err)
	}
	if result != nil && result.Skipped {
		return errors.New("nothing to store for the session")
	}
	logging.Info(logging.WithComponent(ctx, "cross-repo"), "stored a checkpoint for a session started outside a repository",
		slog.String("session_id", p.SessionID), slog.String("checkpoint_id", cpID.String()))
	return nil
}
