package cli

import (
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
)

// Tests here chdir into their repository (setupAttachTestRepo), so none run
// in parallel.

// pushFeatureBranch publishes main to a bare origin, then commits on a new
// branch "feature" pushed with upstream origin/feature, so HEAD is only on
// the user's own pushed branch. It returns the remote and the pushed HEAD.
func pushFeatureBranch(t *testing.T) (remote, head string) {
	t.Helper()
	commitAt(t, "base.txt")
	remote = pushToOrigin(t)
	dir := mustGetwd(t)
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "feature")
	commitAt(t, "work.txt")
	testutil.RunGit(t, dir, "push", "-q", "-u", "origin", "feature")
	return remote, headCommitOf(t).Hash.String()
}

func TestAttachRewritePushed_AddsTheTrailerAndPrintsTheForcePush(t *testing.T) {
	setupAttachTestRepo(t)
	remote, oldHead := pushFeatureBranch(t)

	out, err := attachHeadless(t, "attach-rewrite-pushed", attachOptions{RewritePushed: true})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	head := headCommitOf(t)
	cpID, ok := trailers.ParseCheckpoint(head.Message)
	if !ok || head.Hash.String() == oldHead {
		t.Fatalf("HEAD was not rewritten with a trailer:\n%s", out)
	}
	if summary := readSummary(t, cpID.String()); len(summary.LinkedCommits) != 0 {
		t.Errorf("LinkedCommits = %v: a trailer-linked checkpoint needs no recorded link", summary.LinkedCommits)
	}
	want := "git push --force-with-lease=refs/heads/feature:" + oldHead + " origin HEAD:refs/heads/feature"
	if !strings.Contains(out, want) {
		t.Fatalf("output doesn't give the force-push %q:\n%s", want, out)
	}
	if got := strings.TrimSpace(testutil.RunGit(t, remote, "rev-parse", "refs/heads/feature")); got != oldHead {
		t.Fatalf("attach pushed: remote feature = %s, want it left at %s", got, oldHead)
	}
	// The printed command is the one that works.
	args := strings.Fields(strings.TrimPrefix(want, "git "))
	testutil.RunGit(t, mustGetwd(t), args...)
	if got := strings.TrimSpace(testutil.RunGit(t, remote, "rev-parse", "refs/heads/feature")); got != head.Hash.String() {
		t.Fatalf("remote feature = %s after the force-push, want %s", got, head.Hash)
	}
}

func TestAttachRewritePushed_Refuses(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, remote string)
		want  string
	}{
		{
			name: "default branch",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				dir := mustGetwd(t)
				testutil.RunGit(t, dir, "checkout", "-q", "main")
				commitAt(t, "on-main.txt")
				testutil.RunGit(t, dir, "push", "-q", "-u", "origin", "main")
			},
			want: "default branch",
		},
		{
			name: "another remote branch has it",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				testutil.RunGit(t, mustGetwd(t), "push", "-q", "origin", "HEAD:refs/heads/teammate")
			},
			want: "also on origin teammate",
		},
		{
			name: "a remote tag has it",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				dir := mustGetwd(t)
				testutil.RunGit(t, dir, "tag", "-a", "-m", "release", "v1")
				testutil.RunGit(t, dir, "push", "-q", "origin", "v1")
			},
			want: "also on origin tags/v1",
		},
		{
			name: "remote branch has commits this clone lacks",
			setup: func(t *testing.T, remote string) {
				t.Helper()
				other := t.TempDir()
				testutil.RunGit(t, other, "clone", "-q", "-b", "feature", remote, ".")
				testutil.RunGit(t, other, "-c", "user.name=T", "-c", "user.email=teammate@example.com", "commit", "-q", "--allow-empty", "-m", "theirs")
				testutil.RunGit(t, other, "push", "-q", "origin", "feature")
			},
			want: "pull them first",
		},
		{
			name: "a rewritten commit is someone else's",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				dir := mustGetwd(t)
				testutil.RunGit(t, dir, "-c", "user.name=T", "-c", "user.email=teammate@example.com", "commit", "-q", "--allow-empty", "-m", "theirs")
				testutil.RunGit(t, dir, "push", "-q", "origin", "feature")
				testutil.RunGit(t, dir, "reset", "-q", "--soft", "HEAD")
			},
			want: "committed by teammate@example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupAttachTestRepo(t)
			remote, _ := pushFeatureBranch(t)
			tt.setup(t, remote)
			before := headCommitOf(t).Hash

			opts := attachOptions{RewritePushed: true}
			if tt.name == "a rewritten commit is someone else's" {
				// Target the user's own commit below the teammate's, so the
				// teammate's is in the rewrite.
				opts.Commit = "HEAD~1"
			}
			out, err := attachHeadless(t, "attach-rewrite-refused", opts)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to say %q\n%s", err, tt.want, out)
			}
			if got := headCommitOf(t).Hash; got != before {
				t.Fatalf("HEAD moved to %s on a refused rewrite", got)
			}
		})
	}
}

func TestAttachWontLinkLine_SuggestsRewritePushed(t *testing.T) {
	setupAttachTestRepo(t)
	plan := attachLinkPlan{target: commitAt(t, "work.txt"), linkReason: linkCheckNotAuthor}
	if line := attachWontLinkLine(plan); !strings.Contains(line, "--rewrite-pushed") {
		t.Fatalf("line doesn't suggest --rewrite-pushed: %q", line)
	}
}
