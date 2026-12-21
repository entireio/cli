package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// sessionRefCmdName is the hidden command a homeless session's lifecycle
// hooks start, detached, to write its session ref to the personal
// store (strategy.WriteSessionRefFor), then, when a personal repository is
// set, the detached upload.
const sessionRefCmdName = "__session_ref"

// sessionRefTimeout bounds the detached child's work, its wait for an
// earlier run included (sessionRefBudget).
const sessionRefTimeout = 2 * time.Minute

// sessionRefBudget is the child's whole budget. A session start or end
// waits for the runs queued before it however long they take
// (strategy.WriteSessionRefFor), and each of those is bounded by
// sessionRefTimeout, so it gets that wait on top of its own write.
func sessionRefBudget(event strategy.SessionRefEvent) time.Duration {
	if event == strategy.SessionRefSessionStart || event == strategy.SessionRefSessionEnd {
		return 2 * sessionRefTimeout
	}
	return sessionRefTimeout
}

// sessionRefLogCap caps an error message the child logs.
const sessionRefLogCap = 4 << 10

// newSessionRefCmd is the detached child. It is a separate process so the
// hook makes no git calls and so the redact package can be configured with
// the repository-independent rules only. Errors go to the homeless log, since
// no one reads a detached child's output.
func newSessionRefCmd() *cobra.Command {
	var flags sessionRefFlags
	cmd := &cobra.Command{
		Use:    sessionRefCmdName,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			installLogger(cmd, newHomelessLogger)
			req, err := flags.request()
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "session-ref"), sessionRefBudget(req.Event))
			defer cancel()
			var wrote bool
			if err == nil {
				if wrote, err = strategy.WriteSessionRefFor(ctx, req); wrote && err == nil {
					startPersonalRepoDrainIfSet(ctx, spawnPersonalRepoDrain)
				}
				if err == nil {
					// Every write, or a run a waiting one superseded: each
					// copy child reads the newest personal tip itself.
					strategy.StartSessionCopies(ctx, req.Agent, req.SessionID)
				}
			}
			if err != nil {
				what := "session ref not written"
				if wrote {
					what = "session ref written but not queued for upload"
				}
				logging.Warn(ctx, what, slog.String("session_id", req.SessionID), slog.String("error", capLogMessage(err.Error())))
			}
			return err //nolint:wrapcheck // strategy names the step; logged above
		},
	}
	flags.bind(cmd)
	return cmd
}

// sessionRefFlags is the child's command line: paths and IDs only, never
// transcript or prompt content.
type sessionRefFlags struct {
	sessionID, agent, transcript, startDir, started, event, owner string
	ended                                                         bool
}

// The child's flag names, shared by bind and sessionRefArgs.
const (
	sessionRefFlagSession    = "session"
	sessionRefFlagAgent      = "agent"
	sessionRefFlagTranscript = "transcript"
	sessionRefFlagStartDir   = "start-dir"
	sessionRefFlagStarted    = "started"
	sessionRefFlagEvent      = "event"
	// sessionRefFlagEnded and sessionRefFlagOwner are what binaries before
	// --event passed: a hook of the old binary may start this one during an
	// upgrade. --ended means a session end, else a turn end; --owner is
	// ignored.
	sessionRefFlagEnded = "ended"
	sessionRefFlagOwner = "owner"
)

func (f *sessionRefFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.sessionID, sessionRefFlagSession, "", "session ID")
	cmd.Flags().StringVar(&f.agent, sessionRefFlagAgent, "", "agent name")
	cmd.Flags().StringVar(&f.transcript, sessionRefFlagTranscript, "", "transcript path; without it, the session's file in the agent's store")
	cmd.Flags().StringVar(&f.startDir, sessionRefFlagStartDir, "", "directory the session started in")
	cmd.Flags().StringVar(&f.started, sessionRefFlagStarted, "", "the hook's time (RFC 3339): metadata.json's started_at for a new ref")
	cmd.Flags().StringVar(&f.event, sessionRefFlagEvent, "", "the hook's lifecycle event: session-start, turn-start, turn-end or session-end")
	cmd.Flags().BoolVar(&f.ended, sessionRefFlagEnded, false, "deprecated: the session ended (--event session-end)")
	cmd.Flags().StringVar(&f.owner, sessionRefFlagOwner, "", "deprecated: ignored")
	_ = cmd.Flags().MarkHidden(sessionRefFlagEnded) //nolint:errcheck // the flag is defined above
	_ = cmd.Flags().MarkHidden(sessionRefFlagOwner) //nolint:errcheck // the flag is defined above
}

func (f *sessionRefFlags) request() (strategy.SessionRefRequest, error) {
	req := strategy.SessionRefRequest{
		SessionID: f.sessionID, Agent: types.AgentName(f.agent), TranscriptPath: f.transcript,
		StartDir: f.startDir, Event: strategy.SessionRefEvent(f.event),
	}
	switch {
	case req.Event == "" && f.ended:
		req.Event = strategy.SessionRefSessionEnd
	case req.Event == "":
		req.Event = strategy.SessionRefTurnEnd
	}
	switch req.Event {
	case strategy.SessionRefSessionStart, strategy.SessionRefTurnStart, strategy.SessionRefTurnEnd, strategy.SessionRefSessionEnd:
	default:
		return req, fmt.Errorf("--event: unknown event %q", f.event)
	}
	if f.startDir == "" {
		return req, errors.New("--start-dir is required")
	}
	started, err := time.Parse(time.RFC3339Nano, f.started)
	if err != nil {
		return req, fmt.Errorf("--started: %w", err)
	}
	req.StartedAt = started
	return req, nil
}

// sessionRefArgs is the child's argv for req.
func sessionRefArgs(req strategy.SessionRefRequest) []string {
	args := []string{sessionRefCmdName,
		"--" + sessionRefFlagSession, req.SessionID, "--" + sessionRefFlagAgent, string(req.Agent),
		"--" + sessionRefFlagStartDir, req.StartDir,
		"--" + sessionRefFlagStarted, req.StartedAt.UTC().Format(time.RFC3339Nano),
		"--" + sessionRefFlagEvent, string(req.Event)}
	if req.TranscriptPath != "" {
		args = append(args, "--"+sessionRefFlagTranscript, req.TranscriptPath)
	}
	return args
}

// spawnSessionRef starts the child for req, detached, in the personal
// store's directory and without the hook's repository selectors. Best
// effort: a failure is logged.
func spawnSessionRef(req strategy.SessionRefRequest) {
	dir, err := strategy.PersonalStoreDir()
	if err != nil {
		logging.Debug(context.Background(), "no session ref write started", slog.String("error", err.Error()))
		return
	}
	execx.SpawnDetachedEnv(dir, gitrepo.EnvWithoutRepoOverrides(), sessionRefArgs(req)...)
}
