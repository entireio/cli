package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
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

func remoteTip(t *testing.T, remote, ref string) string {
	t.Helper()
	return strings.TrimSpace(testutil.RunGit(t, remote, "rev-parse", ref))
}

// runPrintedForcePush checks attach printed the force-push of the feature
// branch to remote with lease oldTip, and runs it.
func runPrintedForcePush(t *testing.T, out, remote, oldTip string) {
	t.Helper()
	f := attachForcePush{remote: remote, localRef: "refs/heads/feature", ref: "refs/heads/feature", oldTip: oldTip}
	if !strings.Contains(out, f.command()) {
		t.Fatalf("output doesn't give the force-push %q:\n%s", f.command(), out)
	}
	testutil.RunGit(t, mustGetwd(t), f.args()...)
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
	if got := remoteTip(t, remote, "refs/heads/feature"); got != oldHead {
		t.Fatalf("attach pushed: remote feature = %s, want it left at %s", got, oldHead)
	}
	// The printed command is right even after checking out another branch.
	testutil.RunGit(t, mustGetwd(t), "checkout", "-q", "main")
	runPrintedForcePush(t, out, "origin", oldHead)
	if got := remoteTip(t, remote, "refs/heads/feature"); got != head.Hash.String() {
		t.Fatalf("remote feature = %s after the force-push, want %s", got, head.Hash)
	}
}

// --commit can name an older commit of the branch; the commits after it are
// replayed too.
func TestAttachRewritePushed_OlderCommit(t *testing.T) {
	setupAttachTestRepo(t)
	pushFeatureBranch(t)
	commitAt(t, "more.txt")
	testutil.RunGit(t, mustGetwd(t), "push", "-q", "origin", "feature")
	target := commitByHash(t, headCommitOf(t).ParentHashes[0])

	out, err := attachHeadless(t, "attach-rewrite-older", attachOptions{RewritePushed: true, Commit: "HEAD~1"})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	parent := commitByHash(t, headCommitOf(t).ParentHashes[0])
	if _, ok := trailers.ParseCheckpoint(parent.Message); !ok || parent.Hash == target.Hash {
		t.Fatalf("HEAD~1 was not rewritten with a trailer:\n%s", out)
	}
}

// A fork: the branch pushes to "fork" while its upstream is origin's main.
// git's push.default=simple then pushes it under its own name to fork.
func TestAttachRewritePushed_TriangularFork(t *testing.T) {
	setupAttachTestRepo(t)
	commitAt(t, "base.txt")
	pushToOrigin(t)
	dir := mustGetwd(t)
	fork := t.TempDir()
	testutil.RunGit(t, fork, "init", "--bare", "-q")
	testutil.RunGit(t, dir, "remote", "add", "fork", fork)
	testutil.RunGit(t, dir, "config", "remote.pushDefault", "fork")
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "feature", "--track", "origin/main")
	commitAt(t, "work.txt")
	oldHead := headCommitOf(t).Hash.String()
	testutil.RunGit(t, dir, "push", "-q", "fork", "feature")
	testutil.RunGit(t, dir, "fetch", "-q", "fork")

	out, err := attachHeadless(t, "attach-rewrite-fork", attachOptions{RewritePushed: true})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	runPrintedForcePush(t, out, "fork", oldHead)
	if got := remoteTip(t, fork, "refs/heads/feature"); got != headCommitOf(t).Hash.String() {
		t.Fatalf("fork feature = %s after the force-push, want the rewritten HEAD", got)
	}
}

// A branch pushed without -u still has a push target: origin, by name.
func TestAttachRewritePushed_PushedWithoutUpstream(t *testing.T) {
	setupAttachTestRepo(t)
	commitAt(t, "base.txt")
	pushToOrigin(t)
	dir := mustGetwd(t)
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "feature")
	commitAt(t, "work.txt")
	oldHead := headCommitOf(t).Hash.String()
	testutil.RunGit(t, dir, "push", "-q", "origin", "feature")

	out, err := attachHeadless(t, "attach-rewrite-no-upstream", attachOptions{RewritePushed: true})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	runPrintedForcePush(t, out, "origin", oldHead)
}

// The won't-link warning suggests a rerun with --rewrite-pushed after a plain
// attach recorded a link. The rerun must link that same checkpoint, which
// holds the session, rather than start an empty second one.
func TestAttachRewritePushed_RerunAfterRecordedLinkReusesTheCheckpoint(t *testing.T) {
	setupAttachTestRepo(t)
	_, oldHead := pushFeatureBranch(t)

	out, err := attachHeadless(t, "attach-rewrite-rerun", attachOptions{})
	if err != nil {
		t.Fatalf("first attach: %v\n%s", err, out)
	}
	state, err := loadAttachState(t, "attach-rewrite-rerun")
	if err != nil || state == nil {
		t.Fatalf("load state: %v, %v", state, err)
	}
	recorded := state.LastCheckpointID

	out, err = attachHeadless(t, "attach-rewrite-rerun", attachOptions{RewritePushed: true})
	if err != nil {
		t.Fatalf("rerun: %v\n%s", err, out)
	}
	cpID, ok := trailers.ParseCheckpoint(headCommitOf(t).Message)
	if !ok || cpID != recorded {
		t.Fatalf("trailer = %v (ok %v), want the recorded-link checkpoint %s:\n%s", cpID, ok, recorded, out)
	}
	runPrintedForcePush(t, out, "origin", oldHead)
}

// A rerun after the rewrite but before the force-push says again how to push.
func TestAttachRewritePushed_RerunBeforeThePushRepeatsTheCommand(t *testing.T) {
	setupAttachTestRepo(t)
	_, oldHead := pushFeatureBranch(t)
	if out, err := attachHeadless(t, "attach-rewrite-repeat", attachOptions{RewritePushed: true}); err != nil {
		t.Fatalf("first attach: %v\n%s", err, out)
	}

	out, err := attachHeadless(t, "attach-rewrite-repeat", attachOptions{RewritePushed: true})
	if err != nil {
		t.Fatalf("rerun: %v\n%s", err, out)
	}
	runPrintedForcePush(t, out, "origin", oldHead)
}

// The remote branch moves while the confirmation is open: nothing is
// rewritten. Not parallel: sets ENTIRE_TEST_TTY and the confirmation seam.
func TestAttachRewritePushed_RemoteMovedDuringThePrompt(t *testing.T) {
	setupAttachTestRepo(t)
	remote, oldHead := pushFeatureBranch(t)
	setupClaudeTranscript(t, "attach-rewrite-moved", attachCommitTranscript)
	t.Setenv(interactive.EnvTestTTY, "1")
	old := askAttachConfirmation
	t.Cleanup(func() { askAttachConfirmation = old })
	askAttachConfirmation = func() (bool, error) {
		other := t.TempDir()
		testutil.RunGit(t, other, "clone", "-q", "-b", "feature", remote, ".")
		testutil.RunGit(t, other, "-c", "user.name=T", "-c", "user.email=teammate@example.com", "commit", "-q", "--allow-empty", "-m", "theirs")
		testutil.RunGit(t, other, "push", "-q", "origin", "feature")
		return true, nil
	}

	var out bytes.Buffer
	err := runAttach(context.Background(), &out, &out, "attach-rewrite-moved", agent.AgentNameClaudeCode, attachOptions{RewritePushed: true})
	if err == nil || !strings.Contains(err.Error(), "while attach was waiting") {
		t.Fatalf("err = %v, want a refusal because the remote moved\n%s", err, out.String())
	}
	if got := headCommitOf(t).Hash.String(); got != oldHead {
		t.Fatalf("HEAD was rewritten to %s after the remote moved", got)
	}
}

func TestAttachRewritePushed_Refuses(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T, remote string)
		commit string
		want   string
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
			want: "also on origin",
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
			},
			// The user's own commit below the teammate's, so the teammate's
			// is in the rewrite.
			commit: "HEAD~1",
			want:   "committed by teammate@example.com",
		},
		{
			name: "detached HEAD",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				testutil.RunGit(t, mustGetwd(t), "checkout", "-q", "--detach")
			},
			want: "not on a branch",
		},
		{
			name: "shallow clone",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				dir := mustGetwd(t)
				base := strings.TrimSpace(testutil.RunGit(t, dir, "rev-parse", "HEAD~1"))
				testutil.WriteFile(t, dir, ".git/shallow", base+"\n")
			},
			want: "shallow clone",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupAttachTestRepo(t)
			remote, _ := pushFeatureBranch(t)
			tt.setup(t, remote)
			before := headCommitOf(t).Hash

			out, err := attachHeadless(t, "attach-rewrite-refused", attachOptions{RewritePushed: true, Commit: tt.commit})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to say %q\n%s", err, tt.want, out)
			}
			if got := headCommitOf(t).Hash; got != before {
				t.Fatalf("HEAD moved to %s on a refused rewrite", got)
			}
		})
	}
}

func TestAttachForcePush_CommandQuotesShellCharacters(t *testing.T) {
	t.Parallel()
	f := attachForcePush{remote: "origin", localRef: "refs/heads/x$(touch pwned)", ref: "refs/heads/x$(touch pwned)", oldTip: "abc"}
	if cmd := f.command(); !strings.Contains(cmd, "'refs/heads/x$(touch pwned):refs/heads/x$(touch pwned)'") {
		t.Fatalf("command doesn't quote the ref: %s", cmd)
	}
}

func TestAttachWontLinkLine_SuggestsRewritePushed(t *testing.T) {
	setupAttachTestRepo(t)
	plan := attachLinkPlan{target: commitAt(t, "work.txt"), linkReason: linkCheckNotAuthor}
	if line := attachWontLinkLine(plan); !strings.Contains(line, "--rewrite-pushed") {
		t.Fatalf("line doesn't suggest --rewrite-pushed: %q", line)
	}
}

// push.default=upstream pushes to the upstream branch even when it is named
// differently; nothing refuses.
func TestAttachRewritePushed_PushDefaultModes(t *testing.T) {
	t.Run("upstream with a different name", func(t *testing.T) {
		setupAttachTestRepo(t)
		commitAt(t, "base.txt")
		remote := pushToOrigin(t)
		dir := mustGetwd(t)
		testutil.RunGit(t, dir, "checkout", "-q", "-b", "local-name")
		commitAt(t, "work.txt")
		oldHead := headCommitOf(t).Hash.String()
		testutil.RunGit(t, dir, "push", "-q", "-u", "origin", "local-name:refs/heads/remote-name")
		testutil.RunGit(t, dir, "config", "push.default", "upstream")

		out, err := attachHeadless(t, "attach-rewrite-upstream", attachOptions{RewritePushed: true})
		if err != nil {
			t.Fatalf("runAttach: %v\n%s", err, out)
		}
		f := attachForcePush{remote: "origin", localRef: "refs/heads/local-name", ref: "refs/heads/remote-name", oldTip: oldHead}
		if !strings.Contains(out, f.command()) {
			t.Fatalf("output doesn't give %q:\n%s", f.command(), out)
		}
		testutil.RunGit(t, dir, f.args()...)
		if got := remoteTip(t, remote, "refs/heads/remote-name"); got != headCommitOf(t).Hash.String() {
			t.Fatalf("remote-name = %s after the force-push, want the rewritten HEAD", got)
		}
	})
	t.Run("nothing", func(t *testing.T) {
		setupAttachTestRepo(t)
		pushFeatureBranch(t)
		testutil.RunGit(t, mustGetwd(t), "config", "push.default", "nothing")
		out, err := attachHeadless(t, "attach-rewrite-nothing", attachOptions{RewritePushed: true})
		if err == nil || !strings.Contains(err.Error(), "push.default is nothing") {
			t.Fatalf("err = %v, want a push.default=nothing refusal\n%s", err, out)
		}
	})
}

// A pushed commit on another branch is refused for what it is, not as
// "not pushed".
func TestAttachRewritePushed_CommitOffTheBranch(t *testing.T) {
	setupAttachTestRepo(t)
	pushFeatureBranch(t)
	dir := mustGetwd(t)
	testutil.RunGit(t, dir, "checkout", "-q", "-b", "other", "HEAD~1")
	commitAt(t, "other.txt")
	testutil.RunGit(t, dir, "push", "-q", "-u", "origin", "other")
	testutil.RunGit(t, dir, "checkout", "-q", "feature")

	out, err := attachHeadless(t, "attach-rewrite-off-branch", attachOptions{RewritePushed: true, Commit: "other"})
	if err == nil || !strings.Contains(err.Error(), "isn't on the current branch") || strings.Contains(err.Error(), "not pushed") {
		t.Fatalf("err = %v, want an off-branch refusal\n%s", err, out)
	}
}

// After the rewrite a teammate pushes to the old branch and the user fetches.
// A rerun must not offer a force-push whose lease is the teammate's commit.
func TestAttachRewritePushed_RerunAfterATeammatePushOffersNoForcePush(t *testing.T) {
	setupAttachTestRepo(t)
	remote, _ := pushFeatureBranch(t)
	if out, err := attachHeadless(t, "attach-rewrite-teammate", attachOptions{RewritePushed: true}); err != nil {
		t.Fatalf("first attach: %v\n%s", err, out)
	}
	other := t.TempDir()
	testutil.RunGit(t, other, "clone", "-q", "-b", "feature", remote, ".")
	testutil.RunGit(t, other, "-c", "user.name=T", "-c", "user.email=teammate@example.com", "commit", "-q", "--allow-empty", "-m", "theirs")
	testutil.RunGit(t, other, "push", "-q", "origin", "feature")
	testutil.RunGit(t, mustGetwd(t), "fetch", "-q", "origin")

	out, err := attachHeadless(t, "attach-rewrite-teammate", attachOptions{RewritePushed: true})
	if err != nil {
		t.Fatalf("rerun: %v\n%s", err, out)
	}
	if strings.Contains(out, "--force-with-lease") {
		t.Fatalf("rerun offered a force-push over a teammate's commit:\n%s", out)
	}
}
