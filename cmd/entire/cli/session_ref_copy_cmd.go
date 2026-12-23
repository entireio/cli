package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/strategy"

	"github.com/spf13/cobra"
)

// sessionCopyTimeout bounds the push worker and the redact child (the copy
// child has strategy.SessionCopyChildTimeout).
const sessionCopyTimeout = 5 * time.Minute

// newSessionRefCopyCmd is the detached child that writes a homeless session's
// copy into the repository it runs in (strategy.WriteSessionRefCopy). It is a
// separate process because the redact package holds one configuration per
// process, and each linked repository's rules differ. Its argv holds IDs
// only; the repository must be listed as the session's target.
func newSessionRefCopyCmd() *cobra.Command {
	var agentName, sessionID, commonDir string
	cmd := &cobra.Command{
		Use:    strategy.SessionCopyCmdName,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "session-copy"), strategy.SessionCopyChildTimeout)
			defer cancel()
			_, err := strategy.WriteSessionRefCopy(ctx, strategy.SessionCopyRequest{
				Agent: types.AgentName(agentName), SessionID: sessionID, CommonDir: commonDir,
			})
			if err != nil {
				logging.Warn(ctx, "session copy not written",
					slog.String("session_id", sessionID), slog.String("error", capLogMessage(err.Error())))
			}
			return err //nolint:wrapcheck // strategy names the step; logged above
		},
	}
	cmd.Flags().StringVar(&agentName, "agent", "", "agent name")
	cmd.Flags().StringVar(&sessionID, "session", "", "session ID")
	cmd.Flags().StringVar(&commonDir, "common-dir", "", "the target repository's git common directory")
	return cmd
}

// newSessionRefPushCmd is the detached worker pre-push starts to push the
// repository's queued session copies (strategy.DrainSessionCopies). It takes
// a configured remote's name, never a URL.
func newSessionRefPushCmd() *cobra.Command {
	var remoteName string
	cmd := &cobra.Command{
		Use:    strategy.SessionCopyPushCmdName,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "session-copy"), sessionCopyTimeout)
			defer cancel()
			res, err := strategy.DrainSessionCopies(ctx, remoteName)
			if err != nil {
				logging.Warn(ctx, "session copies not pushed", slog.String("error", capLogMessage(err.Error())))
				return err //nolint:wrapcheck // strategy names the step; logged above
			}
			logging.Info(ctx, "session copies pushed",
				slog.Int("pushed", res.Pushed), slog.Int("failed", res.Failed), slog.String("held", res.Held))
			return nil
		},
	}
	cmd.Flags().StringVar(&remoteName, "remote", "", "configured git remote name")
	return cmd
}

// capLogMessage caps an error message a detached child logs.
func capLogMessage(msg string) string {
	if len(msg) > sessionRefLogCap {
		return msg[:sessionRefLogCap] + "…(truncated)"
	}
	return msg
}

// maxSessionRedactInput bounds what the redaction child reads.
const maxSessionRedactInput = 512 << 20

// newSessionRefRedactCmd redacts a session copy's lines from another
// repository's turns with the rules of the repository it runs in
// (strategy.RedactWithThisRepository), for the copy child of a different
// repository. It reads JSONL on stdin and writes it redacted on stdout, or
// fails and writes nothing. Its first line is the fingerprint of the rules
// it applied.
func newSessionRefRedactCmd() *cobra.Command {
	return &cobra.Command{
		Use:    strategy.SessionCopyRedactCmdName,
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(logging.WithComponent(cmd.Context(), "session-copy"), sessionCopyTimeout)
			defer cancel()
			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxSessionRedactInput+1))
			if err != nil {
				return fmt.Errorf("read the lines to redact: %w", err)
			}
			if len(data) > maxSessionRedactInput {
				return errors.New("too much input to redact")
			}
			out, ruleset, err := strategy.RedactWithThisRepository(ctx, data)
			if err != nil {
				return err //nolint:wrapcheck // strategy names the step
			}
			// The rule set's fingerprint comes first, on a line of its own.
			_, err = cmd.OutOrStdout().Write(append([]byte(ruleset+"\n"), out...))
			return err //nolint:wrapcheck // stdout of a child
		},
	}
}
