package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/internal/responsesreview"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/google/uuid"
)

const agentOutputLimit = 8 * 1024 * 1024
const nativeCloneScheme = "entire"

var errProjectAgentOutputLimit = errors.New("output exceeds 8 MiB")

var agentCommitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

type projectAgentExecutor struct {
	// workspace is the cache-relative parent of per-run directories.
	workspace string
	git       string
	run       func(context.Context, string, string, []string, []string, string) ([]byte, error)
	reviewer  projectAgentReviewer
}

// A reviewer is bound once by the operator. It owns the input preparation
// policy as well as dispatch; an untrusted claim can select neither.
type projectAgentReviewer interface {
	harness() string
	review(ctx context.Context, claim projectAgentClaim, source projectAgentSource) (json.RawMessage, error)
}

// projectAgentSource is the private, pinned clone before any checkout.
type projectAgentSource struct {
	root *os.Root
	work string
	repo string
	git  func(...string) ([]byte, error)
}

func (s projectAgentSource) diff(c projectAgentClaim, format ...string) ([]byte, error) {
	args := []string{"diff-tree", "--no-commit-id", "-r", "--no-ext-diff", "--no-textconv"}
	args = append(args, format...)
	return s.git(append(args, c.BaseSHA, c.HeadSHA, "--")...)
}

type claudeProjectReviewer func(context.Context, claudecode.RestrictedReview) (json.RawMessage, error)
type codexProjectReviewer func(context.Context, responsesreview.Request) (json.RawMessage, error)

func (claudeProjectReviewer) harness() string { return activityAgentClaude }
func (codexProjectReviewer) harness() string  { return activityAgentCodex }

func newProjectAgentExecutor(ctx context.Context, harness string) (*projectAgentExecutor, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("self-hosted execution currently requires macOS or Linux")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git is required: %w", err)
	}
	if !filepath.IsAbs(git) {
		return nil, errors.New("git must resolve to an absolute executable path")
	}
	e := &projectAgentExecutor{git: git, run: runProjectAgentProcess}
	switch harness {
	case activityAgentClaude:
		reviewer, err := claudecode.NewRestrictedReviewer(ctx, runProjectAgentProcess)
		if err != nil {
			return nil, fmt.Errorf("prepare restricted reviewer: %w", err)
		}
		e.reviewer = claudeProjectReviewer(reviewer.Review)
	case activityAgentCodex:
		reviewer, err := responsesreview.New(ctx, os.Getenv("OPENAI_API_KEY"))
		if err != nil {
			return nil, fmt.Errorf("prepare Codex reviewer (set OPENAI_API_KEY for --harness codex): %w", err)
		}
		e.reviewer = codexProjectReviewer(reviewer.Review)
	default:
		return nil, errors.New("unsupported worker harness")
	}
	return e, nil
}

func projectAgentGitEnv() []string {
	var env []string
	for _, entry := range gitrepo.EnvWithoutRepoOverrides() {
		key, _, _ := strings.Cut(entry, "=")
		// Neither Git nor git-remote-entire needs either provider's credentials.
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "OPENAI_") || strings.HasPrefix(key, "CODEX_") ||
			key == "LC_ALL" || key == "PATH" || key == "ANTHROPIC_API_KEY" || key == "CLAUDE_CODE_OAUTH_TOKEN" {
			continue
		}
		env = append(env, entry)
	}
	// Keep binary patch markers recognizable on localized workers.
	return append(env, "LC_ALL=C", "PATH="+strings.Join(execx.PathScanDirs(), string(os.PathListSeparator)), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1")
}

func validateProjectAgentClaim(c projectAgentClaim, harness string) error {
	if !agentCommitPattern.MatchString(c.HeadSHA) || !agentCommitPattern.MatchString(c.BaseSHA) {
		return errors.New("claim must contain full hexadecimal base and head commit IDs")
	}
	u, err := url.Parse(c.GitRemoteURL)
	if err != nil || u.Scheme != nativeCloneScheme || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("claim must contain a credential-free entire:// clone URL")
	}
	if c.Harness != harness || (harness != activityAgentClaude && harness != activityAgentCodex) || !json.Valid(c.OutputSchema) {
		return errors.New("unsupported harness or invalid result schema")
	}
	return nil
}

func (e *projectAgentExecutor) execute(ctx context.Context, c projectAgentClaim) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("review cancelled: %w", err)
	}
	if err := validateProjectAgentClaim(c, e.reviewer.harness()); err != nil {
		return nil, err
	}
	root, err := userdirs.CacheRoot()
	if err != nil {
		return nil, fmt.Errorf("open workspace cache: %w", err)
	}
	parent := e.workspace
	if parent == "" {
		parent = "agent-work"
	}
	work := parent + "/" + uuid.NewString()
	if err := osroot.MkdirAllNoSymlink(root, work+"/empty", 0o700); err != nil {
		return nil, fmt.Errorf("create empty hooks directory: %w", err)
	}
	defer func() {
		if err := osroot.RemoveAllNoSymlinks(root, work); err != nil {
			logging.Warn(ctx, "remove project agent review workspace", "workspace", work, "error", err)
		}
	}()
	dir := filepath.Join(root.Name(), filepath.FromSlash(work))
	repo := filepath.Join(dir, "repo")
	gitEnv := projectAgentGitEnv()
	gitArgs := []string{"-c", "core.hooksPath=" + filepath.Join(dir, "empty"), "-c", "core.symlinks=false", "-c", "protocol.allow=never", "-c", "protocol.entire.allow=always"}
	clone := append(append([]string{}, gitArgs...), "clone", "--no-checkout", "--template="+filepath.Join(dir, "empty"), "--", c.GitRemoteURL, repo)
	if _, err := e.run(ctx, e.git, dir, gitEnv, clone, ""); err != nil {
		return nil, fmt.Errorf("clone failed: %w", err)
	}
	if err := e.ensureCommits(ctx, repo, gitEnv, gitArgs, c.BaseSHA, c.HeadSHA); err != nil {
		return nil, err
	}
	return e.reviewer.review(ctx, c, projectAgentSource{
		root: root, work: work, repo: repo,
		git: func(args ...string) ([]byte, error) {
			return e.run(ctx, e.git, repo, gitEnv, append(gitArgs, args...), "")
		},
	})
}

// A patch-only review never checks out files or falls back to a summary.
func (review codexProjectReviewer) review(ctx context.Context, c projectAgentClaim, s projectAgentSource) (json.RawMessage, error) {
	diff, err := s.diff(c, "--patch")
	if errors.Is(err, errProjectAgentOutputLimit) {
		return nil, fmt.Errorf("codex requires a full patch; partial reviews are not supported: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("diff failed: %w", err)
	}
	result, err := review(ctx, responsesreview.Request{
		Prompt: c.Prompt, Model: c.Model, OutputSchema: c.OutputSchema, Diff: diff,
	})
	if err != nil {
		return nil, fmt.Errorf("restricted Codex review: %w", err)
	}
	return result, nil
}

func (review claudeProjectReviewer) review(ctx context.Context, c projectAgentClaim, s projectAgentSource) (json.RawMessage, error) {
	if _, err := s.git("checkout", "--detach", c.HeadSHA, "--"); err != nil {
		return nil, fmt.Errorf("checkout failed: %w", err)
	}
	diff, err := s.diff(c, "--stat", "--patch")
	var diffNote string
	if errors.Is(err, errProjectAgentOutputLimit) {
		diff, err = s.diff(c, "--stat")
		diffNote = " The full patch exceeds 8 MiB, so the diff file only lists changed files; read them in the checkout."
	}
	if err != nil {
		return nil, fmt.Errorf("diff failed: %w", err)
	}
	if err := osroot.MkdirAllNoSymlink(s.root, s.work+"/review", 0o700); err != nil {
		return nil, fmt.Errorf("create review directory: %w", err)
	}
	if err := osroot.WriteFile(s.root, s.work+"/review/change.diff", diff, 0o600); err != nil {
		return nil, fmt.Errorf("write review diff: %w", err)
	}
	reviewDir := filepath.Join(s.root.Name(), filepath.FromSlash(s.work), "review")
	prompt := c.Prompt + "\nThe diff is in " + filepath.Join(reviewDir, "change.diff") + "." + diffNote + " You cannot run commands."
	result, err := review(ctx, claudecode.RestrictedReview{
		Directory: s.repo, ReadDir: reviewDir, Prompt: prompt, Model: c.Model, OutputSchema: c.OutputSchema,
	})
	if err != nil {
		return nil, fmt.Errorf("restricted review: %w", err)
	}
	return result, nil
}

// ensureCommits fetches pinned commits the clone refspec missed (e.g. fork heads).
func (e *projectAgentExecutor) ensureCommits(ctx context.Context, repo string, env, gitArgs []string, shas ...string) error {
	var missing []string
	for _, sha := range shas {
		probe := append(append([]string{}, gitArgs...), "cat-file", "-e", sha+"^{commit}")
		if _, err := e.run(ctx, e.git, repo, env, probe, ""); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("fetch pinned commits: %w", ctx.Err())
			}
			missing = append(missing, sha)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	fetch := append(append(append([]string{}, gitArgs...), "fetch", "--no-tags", "--no-write-fetch-head", "origin"), missing...)
	if _, err := e.run(ctx, e.git, repo, env, fetch, ""); err != nil {
		return fmt.Errorf("fetch pinned commits: %w", err)
	}
	return nil
}

// Bound output in memory and never surface raw subprocess diagnostics: clone and
// harness errors can include secrets or source code. The stage identifies failure.
func runProjectAgentProcess(ctx context.Context, binary, dir string, env, args []string, input string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	execx.TerminateOnCancel(cmd)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(input)
	cmd.Stderr = io.Discard
	var out projectAgentLimitedBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("review process cancelled: %w", ctx.Err())
		}
		if out.exceeded {
			return nil, fmt.Errorf("subprocess failed: %w", errProjectAgentOutputLimit)
		}
		return nil, errors.New("subprocess failed (output withheld)")
	}
	return out.Bytes(), nil
}

// Not embedded: a promoted ReadFrom would let io.Copy bypass Write's bound.
type projectAgentLimitedBuffer struct {
	buf      bytes.Buffer
	exceeded bool
}

func (b *projectAgentLimitedBuffer) Write(p []byte) (int, error) {
	if len(p) > agentOutputLimit-b.buf.Len() {
		b.exceeded = true
		return 0, errProjectAgentOutputLimit
	}
	n, _ := b.buf.Write(p) // bytes.Buffer.Write always succeeds.
	return n, nil
}

func (b *projectAgentLimitedBuffer) Bytes() []byte { return b.buf.Bytes() }

func (b *projectAgentLimitedBuffer) Len() int { return b.buf.Len() }
