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

// sessionRefCmdName is the hidden command a homeless session's turn end and
// session end start, detached, to write its session ref to the personal
// store (strategy.WriteSessionRefFor), then, when a personal repository is
// set, the detached upload.
const sessionRefCmdName = "__session_ref"

// sessionRefTimeout bounds the detached child's work, its wait for an
// earlier run included.
const sessionRefTimeout = 2 * time.Minute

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
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "session-ref"), sessionRefTimeout)
			defer cancel()
			req, err := flags.request()
			if err == nil {
				var wrote bool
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
				logging.Warn(ctx, "session ref not written",
					slog.String("session_id", req.SessionID), slog.String("error", capLogMessage(err.Error())))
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
	sessionID, agent, transcript, startDir, started string
	ended                                           bool
}

// The child's flag names, shared by bind and sessionRefArgs.
const (
	sessionRefFlagSession    = "session"
	sessionRefFlagAgent      = "agent"
	sessionRefFlagTranscript = "transcript"
	sessionRefFlagStartDir   = "start-dir"
	sessionRefFlagStarted    = "started"
	sessionRefFlagEnded      = "ended"
)

func (f *sessionRefFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.sessionID, sessionRefFlagSession, "", "session ID")
	cmd.Flags().StringVar(&f.agent, sessionRefFlagAgent, "", "agent name")
	cmd.Flags().StringVar(&f.transcript, sessionRefFlagTranscript, "", "transcript path")
	cmd.Flags().StringVar(&f.startDir, sessionRefFlagStartDir, "", "directory the session started in")
	cmd.Flags().StringVar(&f.started, sessionRefFlagStarted, "", "session start time (RFC 3339): metadata.json's started_at")
	cmd.Flags().BoolVar(&f.ended, sessionRefFlagEnded, false, "the session ended")
}

func (f *sessionRefFlags) request() (strategy.SessionRefRequest, error) {
	req := strategy.SessionRefRequest{
		SessionID: f.sessionID, Agent: types.AgentName(f.agent), TranscriptPath: f.transcript,
		StartDir: f.startDir, Ended: f.ended,
	}
	if f.transcript == "" || f.startDir == "" {
		return req, errors.New("--transcript and --start-dir are required")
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
		"--" + sessionRefFlagTranscript, req.TranscriptPath, "--" + sessionRefFlagStartDir, req.StartDir,
		"--" + sessionRefFlagStarted, req.StartedAt.UTC().Format(time.RFC3339Nano)}
	if req.Ended {
		args = append(args, "--"+sessionRefFlagEnded)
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
