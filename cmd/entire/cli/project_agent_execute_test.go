package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	"github.com/entireio/cli/cmd/entire/cli/internal/responsesreview"
	"github.com/stretchr/testify/require"
)

func projectAgentGitKind(args []string) string {
	for _, arg := range args {
		switch arg {
		case "clone", "cat-file", "fetch", "checkout":
			return arg
		case "diff-tree":
			if slices.Contains(args, "--patch") {
				return "diff"
			}
			return "stat"
		}
	}
	return "claude"
}

func TestProjectAgentExecuteStages(t *testing.T) {
	// The executor uses the per-user cache root; isolate it for this test.
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, stage := range []string{"success", "clone", "checkout", "diff", "claude"} {
		t.Run(stage, func(t *testing.T) {
			var calls []string
			e := projectAgentExecutor{git: "/trusted/git"}
			e.run = func(_ context.Context, binary, _ string, _, args []string, _ string) ([]byte, error) {
				kind := projectAgentGitKind(args)
				calls = append(calls, kind)
				if kind == stage {
					return nil, errors.New("mock failure")
				}
				require.Equal(t, e.git, binary)
				require.Contains(t, args, "core.symlinks=false")
				require.Contains(t, args, "protocol.allow=never")
				if kind == "diff" {
					require.Contains(t, args, "--no-ext-diff")
					require.Contains(t, args, "--no-textconv")
				}
				return []byte("diff"), nil
			}
			e.reviewer = claudeProjectReviewer(func(_ context.Context, cfg claudecode.RestrictedReview) (json.RawMessage, error) {
				calls = append(calls, "claude")
				if stage == "claude" {
					return nil, errors.New("mock failure")
				}
				require.Equal(t, "repo", filepath.Base(cfg.Directory))
				require.Equal(t, "review", filepath.Base(cfg.ReadDir))
				require.Contains(t, cfg.Prompt, "change.diff")
				require.JSONEq(t, string(agentServeClaim().OutputSchema), string(cfg.OutputSchema))
				return json.RawMessage(`{"findings":[]}`), nil
			})
			result, err := e.execute(t.Context(), agentServeClaim())
			if stage == "success" {
				require.NoError(t, err)
				require.JSONEq(t, `{"findings":[]}`, string(result))
				require.Equal(t, []string{"clone", "cat-file", "cat-file", "checkout", "diff", "claude"}, calls)
			} else {
				require.Error(t, err)
				require.Equal(t, stage, calls[len(calls)-1])
				require.Nil(t, result)
			}
		})
	}
}

func TestProjectAgentExecuteFetchesMissingCommits(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	claim := agentServeClaim()
	var fetched []string
	e := projectAgentExecutor{git: "/trusted/git"}
	e.run = func(_ context.Context, _, _ string, _, args []string, _ string) ([]byte, error) {
		switch projectAgentGitKind(args) {
		case "cat-file":
			if slices.Contains(args, claim.HeadSHA+"^{commit}") {
				return nil, errors.New("missing")
			}
		case "fetch":
			fetched = args[slices.Index(args, "origin")+1:]
		}
		return []byte("diff"), nil
	}
	e.reviewer = claudeProjectReviewer(func(context.Context, claudecode.RestrictedReview) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	_, err := e.execute(t.Context(), claim)
	require.NoError(t, err)
	require.Equal(t, []string{claim.HeadSHA}, fetched)
}

func TestProjectAgentExecuteLargeDiffFallsBackToStat(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var prompt string
	e := projectAgentExecutor{git: "/trusted/git"}
	e.run = func(_ context.Context, _, _ string, _, args []string, _ string) ([]byte, error) {
		if projectAgentGitKind(args) == "diff" {
			return nil, fmt.Errorf("subprocess failed: %w", errProjectAgentOutputLimit)
		}
		return []byte("stat"), nil
	}
	e.reviewer = claudeProjectReviewer(func(_ context.Context, cfg claudecode.RestrictedReview) (json.RawMessage, error) {
		prompt = cfg.Prompt
		return json.RawMessage(`{}`), nil
	})
	_, err := e.execute(t.Context(), agentServeClaim())
	require.NoError(t, err)
	require.Contains(t, prompt, "exceeds 8 MiB")
}

func TestProjectAgentExecuteCredentialBoundary(t *testing.T) {
	t.Setenv("LC_ALL", "ignored-locale")
	t.Setenv("ENTIRE_TOKEN", "runner-secret")
	t.Setenv("OTHER_SECRET", "other-secret")
	t.Setenv("NODE_OPTIONS", "--require malicious")
	t.Setenv("GIT_DIR", "/bad/repo")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_0", "/bad/hooks")
	t.Setenv("CLAUDECODE", "inherited-session")
	t.Setenv("ANTHROPIC_API_KEY", "model-key")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "claude-oauth")
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	t.Setenv("CODEX_API_KEY", "codex-secret")
	git := strings.Join(projectAgentGitEnv(), "\n")
	require.Contains(t, git, "ENTIRE_TOKEN=runner-secret")
	require.Contains(t, git, "LC_ALL=C")
	require.NotContains(t, git, "ignored-locale")
	for _, value := range []string{"model-key", "claude-oauth", "openai-secret", "codex-secret"} {
		require.NotContains(t, git, value)
	}
	for _, key := range []string{"GIT_DIR=", "GIT_CONFIG_COUNT=", "GIT_CONFIG_KEY_0=", "GIT_CONFIG_VALUE_0="} {
		require.NotContains(t, git, key)
	}
}

func TestProjectAgentExecuteRefusesUnsafeClaims(t *testing.T) {
	t.Parallel()
	for _, remote := range []string{"file:///etc", "ext::sh evil", "https://example.com/repo", "entire://user:secret@example.com/repo", "entire://example.com/repo?token=secret"} {
		t.Run(remote, func(t *testing.T) {
			t.Parallel()
			claim := agentServeClaim()
			claim.GitRemoteURL = remote
			require.Error(t, validateProjectAgentClaim(claim, activityAgentClaude))
		})
	}
	c := agentServeClaim()
	c.HeadSHA = "--upload-pack=evil"
	require.Error(t, validateProjectAgentClaim(c, activityAgentClaude))
}

func TestProjectAgentLimitedOutput(t *testing.T) {
	t.Parallel()
	var b projectAgentLimitedBuffer
	_, err := b.Write(make([]byte, agentOutputLimit+1))
	require.ErrorIs(t, err, errProjectAgentOutputLimit)
	require.Zero(t, b.Len())
}

func TestProjectAgentProcess(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-claude")
	// Each rewrite goes through writeExecutableScript: the next step execs the
	// file, and a plain write races parallel forks into ETXTBSY, which surfaces
	// here as "output withheld" instead of the error each step asserts.
	writeExecutableScript(t, path, "#!/bin/sh\nprintf '%s' '{\"structured_output\":{\"findings\":[]}}'\n")
	result, err := runProjectAgentProcess(t.Context(), path, dir, []string{"PATH=/usr/bin:/bin"}, nil, "")
	require.NoError(t, err)
	require.True(t, json.Valid(result))
	writeExecutableScript(t, path, "#!/bin/sh\necho secret >&2\nexit 1\n")
	_, err = runProjectAgentProcess(t.Context(), path, dir, []string{"PATH=/usr/bin:/bin"}, nil, "")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
	writeExecutableScript(t, path, "#!/bin/sh\nhead -c 9000000 /dev/zero\n")
	_, err = runProjectAgentProcess(t.Context(), path, dir, []string{"PATH=/usr/bin:/bin"}, nil, "")
	require.ErrorIs(t, err, errProjectAgentOutputLimit)
	writeExecutableScript(t, path, "#!/bin/sh\nsleep 30\n")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = runProjectAgentProcess(ctx, path, dir, []string{"PATH=/usr/bin:/bin"}, nil, "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestProjectAgentExecuteCancelledBeforeCheckout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e := projectAgentExecutor{run: func(context.Context, string, string, []string, []string, string) ([]byte, error) {
		t.Fatal("must not execute")
		return nil, nil
	}}
	_, err := e.execute(ctx, agentServeClaim())
	require.ErrorIs(t, err, context.Canceled)
}

func TestProjectAgentExecuteCodexPatchOnly(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "sk-test-review")
	claim := agentServeClaim()
	claim.Harness = activityAgentCodex
	claim.Model = "gpt-5.3-codex"
	patch := []byte("diff --git a/file b/file\n+do not execute me")
	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprintf("oversized=%t", oversized), func(t *testing.T) {
			var calls []string
			e := projectAgentExecutor{git: "/trusted/git"}
			e.run = func(_ context.Context, binary, _ string, env, args []string, input string) ([]byte, error) {
				require.Equal(t, e.git, binary)
				require.Empty(t, input)
				require.NotContains(t, strings.Join(env, "\n"), "sk-test-review")
				kind := projectAgentGitKind(args)
				calls = append(calls, kind)
				switch kind {
				case "clone":
					require.Contains(t, args, "--no-checkout")
				case "diff":
					require.Contains(t, args, "--no-ext-diff")
					require.Contains(t, args, "--no-textconv")
					require.NotContains(t, args, "--stat")
					require.Equal(t, []string{claim.BaseSHA, claim.HeadSHA, "--"}, args[len(args)-3:])
					if oversized {
						return nil, errProjectAgentOutputLimit
					}
					return patch, nil
				}
				return nil, nil
			}
			e.reviewer = codexProjectReviewer(func(_ context.Context, cfg responsesreview.Request) (json.RawMessage, error) {
				calls = append(calls, "codex")
				require.Equal(t, responsesreview.Request{Prompt: claim.Prompt, Model: claim.Model, OutputSchema: claim.OutputSchema, Diff: patch}, cfg)
				return json.RawMessage(`{"findings":[]}`), nil
			})
			result, err := e.execute(t.Context(), claim)
			want := []string{"clone", "cat-file", "cat-file", "diff"}
			if oversized {
				require.ErrorIs(t, err, errProjectAgentOutputLimit)
				require.ErrorContains(t, err, "codex requires a full patch")
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.JSONEq(t, `{"findings":[]}`, string(result))
				want = append(want, "codex")
			}
			require.Equal(t, want, calls)
		})
	}
}

func TestProjectAgentExecutorRejectsHarnessSwitchBeforeClone(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{activityAgentClaude, activityAgentCodex} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			claim := agentServeClaim()
			if harness == activityAgentClaude {
				claim.Harness = activityAgentCodex
			}
			var reviewer projectAgentReviewer = claudeProjectReviewer(nil)
			if harness == activityAgentCodex {
				reviewer = codexProjectReviewer(nil)
			}
			e := projectAgentExecutor{reviewer: reviewer, run: func(context.Context, string, string, []string, []string, string) ([]byte, error) {
				t.Fatal("mismatched harness must not start Git")
				return nil, nil
			}}
			result, err := e.execute(t.Context(), claim)
			require.ErrorContains(t, err, "harness")
			require.Nil(t, result)
		})
	}
}
