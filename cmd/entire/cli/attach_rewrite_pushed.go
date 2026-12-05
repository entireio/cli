package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// attachForcePush is where a commit attach rewrote with --rewrite-pushed still
// has its old SHA: the user's own branch on its push remote. attach never
// pushes it; it prints the force-push for the user to run.
type attachForcePush struct {
	remote string
	// ref is the branch on remote, refs/heads/..., which may be named
	// differently from the local branch.
	ref string
	// oldTip is ref's tip when attach checked, the lease for the force-push:
	// if anyone pushed since, git refuses instead of dropping their commits.
	oldTip string
}

// command is the force-push that updates the remote branch to the rewritten
// commits, refusing if the branch moved since attach checked it.
func (f attachForcePush) command() string {
	return fmt.Sprintf("git push --force-with-lease=%s:%s %s HEAD:%s", f.ref, f.oldTip, f.remote, f.ref)
}

// planPushedRewrite is the plan for adding the trailer to target although a
// remote holds it, which the user asked for with --rewrite-pushed. It is
// allowed only when that cannot touch anyone else's work: the only remote ref
// holding target is the current branch's own push branch, which is not the
// remote's default branch and has nothing this clone lacks, and every rewritten
// commit is the user's. Anything it can't confirm refuses, with the reason.
func planPushedRewrite(ctx context.Context, repo *git.Repository, target, head *object.Commit) (attachLinkPlan, error) {
	short := target.Hash.String()[:12]
	refuse := func(why string) (attachLinkPlan, error) {
		return attachLinkPlan{}, fmt.Errorf("--rewrite-pushed: commit %s won't be rewritten: %s. Run attach without --rewrite-pushed to record a link instead", short, why)
	}
	branch, err := exec.CommandContext(ctx, "git", "symbolic-ref", "-q", "HEAD").Output()
	if err != nil {
		return refuse("HEAD is not on a branch")
	}
	localRef := strings.TrimSpace(string(branch))
	remote, ref, err := branchPushTarget(ctx, localRef)
	if err != nil {
		return refuse(err.Error())
	}
	if isRemoteDefaultBranch(ctx, remote, ref) {
		return refuse(fmt.Sprintf("%s is the default branch of %s", strings.TrimPrefix(ref, "refs/heads/"), remote))
	}

	own, others, err := remoteRefsHolding(ctx, target, remote, ref)
	if err != nil {
		return refuse(err.Error())
	}
	if len(others) > 0 {
		return refuse("it is also on " + strings.Join(others, ", ") + ", so others may have it")
	}
	if own == "" {
		return refuse(fmt.Sprintf("it isn't on %s's %s, the branch this one pushes to", remote, strings.TrimPrefix(ref, "refs/heads/")))
	}
	if exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", own, head.Hash.String()).Run() != nil {
		return refuse(fmt.Sprintf("%s's %s has commits this branch doesn't; pull them first", remote, strings.TrimPrefix(ref, "refs/heads/")))
	}

	chain, err := attachRewriteChain(ctx, repo, target, head)
	if err != nil {
		return attachLinkPlan{}, err
	}
	yourEmail := yourGitEmail(ctx)
	for _, c := range chain {
		if !committedBy(c, yourEmail) {
			return refuse(fmt.Sprintf("commit %s was committed by %s, not you", describeCommit(c), c.Committer.Email))
		}
	}
	return attachLinkPlan{
		target:    target,
		mode:      attachAddTrailer,
		rewrite:   chain,
		forcePush: &attachForcePush{remote: remote, ref: ref, oldTip: own},
	}, nil
}

// branchPushTarget returns the remote and remote branch (refs/heads/...) that
// git push sends localRef to. git leaves %(push:remoteref) empty under the
// default push.default=simple; there the push goes to the upstream, when the
// upstream is what %(push) resolves to.
func branchPushTarget(ctx context.Context, localRef string) (remote, ref string, err error) {
	out, err := exec.CommandContext(ctx, "git", "for-each-ref",
		"--format=%(push:remotename)%00%(push:remoteref)%00%(push)%00%(upstream:remotename)%00%(upstream:remoteref)%00%(upstream)", localRef).Output()
	if err != nil {
		return "", "", fmt.Errorf("couldn't read where %s pushes to", localRef)
	}
	f := strings.Split(strings.TrimRight(string(out), "\n"), "\x00")
	if len(f) != 6 || f[0] == "" {
		return "", "", errors.New("the current branch has no push remote")
	}
	remote, ref = f[0], f[1]
	if ref == "" && f[2] != "" && f[2] == f[5] && f[3] == remote {
		ref = f[4]
	}
	if !strings.HasPrefix(ref, "refs/heads/") {
		return "", "", errors.New("couldn't tell which branch on " + remote + " the current branch pushes to")
	}
	return remote, ref, nil
}

// recheckPushedRewrite confirms, after the prompt, that the remote branch is
// where attach found it and still the only ref holding the commit.
func recheckPushedRewrite(ctx context.Context, plan attachLinkPlan) error {
	f := plan.forcePush
	own, others, err := remoteRefsHolding(ctx, plan.target, f.remote, f.ref)
	switch {
	case err != nil:
		return fmt.Errorf("couldn't check %s again while attach was waiting, so commit %s won't be rewritten; nothing was changed: %w", f.remote, plan.target.Hash.String()[:12], err)
	case len(others) > 0 || own != f.oldTip:
		return fmt.Errorf("%s changed while attach was waiting, so commit %s won't be rewritten; nothing was changed, run attach again", f.remote, plan.target.Hash.String()[:12])
	}
	return nil
}

// isRemoteDefaultBranch reports whether ref is remote's default branch, from
// the remote's own HEAD (asked directly), else the local refs/remotes/<r>/HEAD.
// An unknown default counts as default only when ref is main or master.
func isRemoteDefaultBranch(ctx context.Context, remote, ref string) bool {
	lsCtx, cancel := context.WithTimeout(ctx, attachFetchTimeout)
	defer cancel()
	if out, err := attachGitCommand(lsCtx, "ls-remote", "--symref", "--", remote, "HEAD").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if rest, ok := strings.CutPrefix(line, "ref: "); ok {
				head, _, _ := strings.Cut(rest, "\t")
				return strings.TrimSpace(head) == ref
			}
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "symbolic-ref", "-q", "refs/remotes/"+remote+"/HEAD").Output(); err == nil {
		return strings.TrimSpace(string(out)) == "refs/remotes/"+remote+"/"+strings.TrimPrefix(ref, "refs/heads/")
	}
	return ref == "refs/heads/main" || ref == "refs/heads/master"
}

// remoteRefsHolding asks every remote directly which of its branches and tags
// hold target. own is ownRef's tip on ownRemote when that ref holds target;
// others names every other ref that does. A remote that can't be reached, or a
// history walk that fails, is an error: absence there proves nothing.
func remoteRefsHolding(ctx context.Context, target *object.Commit, ownRemote, ownRef string) (own string, others []string, err error) {
	for _, remote := range attachRemotes(ctx) {
		names, tips, err := remoteRefTips(ctx, remote)
		if err != nil {
			return "", nil, fmt.Errorf("couldn't reach %s", remote)
		}
		if missing := branchesWithMissingTips(ctx, names, tips); len(missing) > 0 {
			if err := fetchRefsObjectsOnly(ctx, remote, missing); err != nil {
				return "", nil, fmt.Errorf("couldn't fetch from %s", remote)
			}
		}
		var otherNames, otherTips []string
		for i, name := range names {
			if remote != ownRemote || name != ownRef {
				otherNames, otherTips = append(otherNames, name), append(otherTips, tips[i])
				continue
			}
			holds, err := reachableFromAny(ctx, target, tips[i:i+1])
			if err != nil {
				return "", nil, errors.New("couldn't walk the remote's history")
			}
			if holds {
				own = tips[i]
			}
		}
		held, err := refsHolding(ctx, target, remote, otherNames, otherTips)
		if err != nil {
			return "", nil, err
		}
		others = append(others, held...)
	}
	return own, others, nil
}

// refsHolding names the refs of remote (names, at tips) that hold target. One
// walk answers whether any does; naming them only matters on the refusal path.
func refsHolding(ctx context.Context, target *object.Commit, remote string, names, tips []string) ([]string, error) {
	held, err := reachableFromAny(ctx, target, tips)
	if err != nil {
		return nil, errors.New("couldn't walk the remote's history")
	}
	if !held {
		return nil, nil
	}
	var out []string
	for i, name := range names {
		if holds, err := reachableFromAny(ctx, target, tips[i:i+1]); err == nil && holds {
			out = append(out, remote+" "+strings.TrimPrefix(strings.TrimPrefix(name, "refs/heads/"), "refs/"))
		}
	}
	if len(out) == 0 {
		out = append(out, remote)
	}
	return out, nil
}

// remoteRefTips lists remote's branches and tags with the commit each points
// at (an annotated tag's peeled commit).
func remoteRefTips(ctx context.Context, remote string) (names, tips []string, err error) {
	lsCtx, cancel := context.WithTimeout(ctx, attachFetchTimeout)
	defer cancel()
	out, err := attachGitCommand(lsCtx, "ls-remote", "--heads", "--tags", "--", remote).Output()
	if err != nil {
		return nil, nil, fmt.Errorf("ls-remote %s: %w", remote, err)
	}
	index := map[string]int{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		sha, name := fields[0], fields[1]
		peeled := strings.HasSuffix(name, "^{}")
		name = strings.TrimSuffix(name, "^{}")
		if !isRemoteBranchName(name) && !isRemoteTagName(name) {
			continue
		}
		if i, seen := index[name]; seen {
			if peeled {
				tips[i] = sha
			}
			continue
		}
		index[name] = len(names)
		names = append(names, name)
		tips = append(tips, sha)
	}
	return names, tips, nil
}

// isRemoteTagName is isRemoteBranchName for tags.
func isRemoteTagName(name string) bool {
	return strings.HasPrefix(name, "refs/tags/") && plumbing.ReferenceName(name).Validate() == nil
}
