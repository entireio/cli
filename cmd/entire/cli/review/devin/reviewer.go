// Package devin runs Cognition's Devin CLI as an `entire review` reviewer.
//
// Devin is an external agent: its sessions are captured by the
// entire-agent-devin plugin, which registers the name AgentName. Only the
// review runner is built in, because external agents have no way to provide one.
//
// The behavior relied on here comes from Devin's documentation and changelog.
// It has been tested with a stand-in for devin, not with Devin itself.
package devin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/review"
	reviewtypes "github.com/entireio/cli/cmd/entire/cli/review/types"
)

// AgentName is the name entire-agent-devin registers.
const AgentName = "devin"

// MinVersion is the first Devin release whose print mode reads the prompt from
// stdin. Print mode denies a tool call that needs approval and goes on, rather
// than stopping, since an earlier release.
const MinVersion = "3000.16.11"

const versionTimeout = 10 * time.Second

// NewReviewer returns the AgentReviewer for Devin.
//
// Argv shape: devin --permission-mode normal [--model <model>] -p
// The prompt is piped via stdin, since argv is readable by other local users
// (ps, /proc/<pid>/cmdline). Devin has no flag for extra system prompt text, so
// the guardrail opens the prompt.
//
// Normal mode is named so that a more permissive default in the user's own
// configuration does not apply to a review. In it Devin reads files freely, and
// print mode denies commands and edits that no rule of the user's allows. That
// includes git, so the prompt carries the diff.
//
// Devin refuses print mode in a directory the user has not trusted in Devin.
// That check is left on: the review fails with Devin's own message.
func NewReviewer() *reviewtypes.ReviewerTemplate {
	return &reviewtypes.ReviewerTemplate{
		AgentName: AgentName,
		BuildCmd:  buildReviewCmd,
		Parser:    parseOutput,
		Prepare:   prepareReview,
		Preflight: func(ctx context.Context) error {
			return checkVersion(ctx, devinVersion)
		},
	}
}

// prepareReview adds the diff to the prompt and runs Devin from the top of the
// checkout: Devin also loads hooks from every directory between its working
// directory and there, and the trust gate inspects only the top.
func prepareReview(ctx context.Context, cfg reviewtypes.RunConfig) (reviewtypes.RunConfig, func(), error) {
	if err := review.ValidateAgentConfig(AgentName, cfg.AgentConfig); err != nil {
		return cfg, nil, fmt.Errorf("review profile config: %w", err)
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return cfg, nil, fmt.Errorf("resolve worktree root: %w", err)
	}
	cfg.WorkDir = root
	if cfg.ScopeBaseRef != "" {
		if cfg.ScopeDiff, err = review.ScopeDiff(ctx, root, cfg.ScopeBaseRef); err != nil {
			return cfg, nil, err //nolint:wrapcheck // already names the step
		}
	}
	return cfg, nil, nil
}

func buildReviewCmd(ctx context.Context, cfg reviewtypes.RunConfig) *exec.Cmd {
	args := review.AppendModelFlag([]string{"--permission-mode", "normal"}, cfg.Model)
	// Last, because -p takes an optional value.
	args = append(args, "-p")
	cmd := exec.CommandContext(ctx, "devin", args...)
	cmd.Dir = cfg.WorkDir
	cmd.Stdin = strings.NewReader(review.ReviewerGuardrail + "\n\n" + review.ComposeReviewPrompt(cfg))
	// The environment gets the prompt without the diff: Linux refuses to start
	// a process with a variable over 128 KB.
	cfg.ScopeDiff = ""
	cmd.Env = review.AppendReviewEnv(os.Environ(), AgentName, cfg, review.ComposeReviewPrompt(cfg))
	return cmd
}

// parseOutput streams what Devin prints. Print mode writes the answer as plain
// text, without tool calls or token counts.
func parseOutput(r io.Reader) <-chan reviewtypes.Event {
	out := make(chan reviewtypes.Event, 32)
	go func() {
		defer close(out)
		out <- reviewtypes.Started{}
		reader := bufio.NewReader(r)
		started, answered := false, false
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				out <- reviewtypes.AssistantText{Text: strings.ToValidUTF8(line, "\uFFFD"), Delta: started}
				started = true
				answered = answered || strings.TrimSpace(line) != ""
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				out <- reviewtypes.RunError{Err: fmt.Errorf("read stdout: %w", err)}
				out <- reviewtypes.Finished{Success: false}
				return
			}
		}
		if !answered {
			out <- reviewtypes.RunError{Err: errors.New("devin printed no answer")}
		}
		out <- reviewtypes.Finished{Success: answered}
	}()
	return out
}

// devinVersion returns what `devin --version` prints, e.g.
// "devin 3000.18.13 (ff4183aacc5a)".
func devinVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "devin", "--version")
	cmd.Env = agent.AppendWindowsPathOnlyLookupEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("devin --version: %w", err)
	}
	return string(out), nil
}

// checkVersion refuses a Devin too old to read the prompt from stdin. A version
// it cannot run or read is let through, and the review then succeeds or fails
// on its own.
func checkVersion(ctx context.Context, version func(context.Context) (string, error)) error {
	raw, err := version(ctx)
	if err != nil {
		return nil //nolint:nilerr // best-effort probe; a missing devin fails at Start with its own error
	}
	for _, field := range strings.Fields(raw) {
		v := "v" + strings.TrimPrefix(field, "v")
		if semver.Canonical(v) != v {
			continue
		}
		if semver.Compare(v, "v"+MinVersion) < 0 {
			return fmt.Errorf("version %s is too old for review: it needs devin >= %s to read the prompt from stdin; update devin and retry", v[1:], MinVersion)
		}
		return nil
	}
	return nil
}
