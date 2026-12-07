package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// attachForcePush is where a commit attach rewrote with --rewrite-pushed still
// has its old SHA: the user's own branch on its push remote. attach never
// pushes it; it prints the force-push for the user to run.
type attachForcePush struct {
	remote string
	// localRef is the branch attach rewrote, refs/heads/...: the command pushes
	// it by name, so it is right even after the user checks out another branch.
	localRef string
	// ref is the branch on remote, refs/heads/..., which may be named
	// differently from the local branch.
	ref string
	// oldTip is ref's tip when attach checked, the lease for the force-push:
	// if anyone pushed since, git refuses instead of dropping their commits.
	oldTip string
}

// args are the git arguments of the force-push that updates the remote branch
// to the rewritten commits, refusing if the branch moved since attach checked.
func (f attachForcePush) args() []string {
	return []string{"push", "--force-with-lease=" + f.ref + ":" + f.oldTip, f.remote, f.localRef + ":" + f.ref}
}

// command is args as a line to paste into a shell. Ref and remote names may
// hold characters a shell interprets, so those are quoted (shellArg).
func (f attachForcePush) command() string {
	quoted := []string{"git"}
	for _, a := range f.args() {
		quoted = append(quoted, shellArg(a))
	}
	return strings.Join(quoted, " ")
}

// planPushedRewrite is the plan for adding the trailer to target although a
// remote holds it, which the user asked for with --rewrite-pushed. It is
// allowed only when that cannot touch anyone else's work: the only ref holding
// target is the current branch's own push branch, which is not the remote's
// default branch and has nothing this clone lacks, and every rewritten commit
// is the user's. Anything it can't confirm refuses, with the reason. The local
// checks run first, so most refusals cost no network round-trip.
func planPushedRewrite(ctx context.Context, repo *git.Repository, target, head *object.Commit, remotes []string) (attachLinkPlan, error) {
	short := target.Hash.String()[:12]
	refuse := func(why string) (attachLinkPlan, error) {
		return attachLinkPlan{}, fmt.Errorf("--rewrite-pushed: commit %s won't be rewritten: %s. Run attach without --rewrite-pushed to record a link instead", short, why)
	}
	if out, err := exec.CommandContext(ctx, "git", "rev-parse", "--is-shallow-repository").Output(); err != nil || strings.TrimSpace(string(out)) != "false" {
		return refuse("this is a shallow clone, so attach can't see which remote branches hold it")
	}
	localRef, remote, ref, err := currentPushTarget(ctx)
	if err != nil {
		return refuse(err.Error())
	}
	if exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", target.Hash.String(), head.Hash.String()).Run() != nil {
		return refuse("it isn't on the current branch; check out the branch that has it")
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
	name := strings.TrimPrefix(ref, "refs/heads/")
	if others := trackingRefsHolding(ctx, target, remote, name); len(others) > 0 {
		return refuse("it is also on " + strings.Join(others, ", ") + ", so others may have it")
	}

	held, err := remoteRefsHolding(ctx, target, remote, ref, remotes)
	if err != nil {
		return refuse(err.Error())
	}
	switch {
	case held.defaultRef == ref || (held.defaultRef == "" && (name == defaultBaseBranch || name == masterBaseBranch)):
		return refuse(fmt.Sprintf("%s is the default branch of %s", name, remote))
	case len(held.others) > 0:
		return refuse("it is also on " + strings.Join(held.others, ", ") + ", so others may have it")
	case held.own == "":
		return refuse(fmt.Sprintf("it isn't on %s's %s, the branch this one pushes to", remote, name))
	}
	if exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", held.own, head.Hash.String()).Run() != nil {
		return refuse(fmt.Sprintf("%s's %s has commits this branch doesn't; pull them first", remote, name))
	}
	return attachLinkPlan{
		target:         target,
		mode:           attachAddTrailer,
		rewrite:        chain,
		checkedRemotes: remotes,
		forcePush:      &attachForcePush{remote: remote, localRef: localRef, ref: ref, oldTip: held.own},
	}, nil
}

// currentPushTarget returns the checked-out branch (refs/heads/...) and the
// remote and remote branch a plain git push sends it to.
func currentPushTarget(ctx context.Context) (localRef, remote, ref string, err error) {
	branch, err := exec.CommandContext(ctx, "git", "symbolic-ref", "-q", "HEAD").Output()
	if err != nil {
		return "", "", "", errors.New("HEAD is not on a branch")
	}
	localRef = strings.TrimSpace(string(branch))
	remote, ref, err = branchPushTarget(ctx, localRef)
	return localRef, remote, ref, err
}

// branchPushTarget returns the remote and remote branch (refs/heads/...) that
// a plain git push sends localRef to. git resolves the remote
// (%(push:remotename): pushRemote, pushDefault, the upstream's remote) and,
// with a push refspec, the branch; otherwise the branch follows push.default.
// With nothing configured git pushes to origin.
func branchPushTarget(ctx context.Context, localRef string) (remote, ref string, err error) {
	out, err := exec.CommandContext(ctx, "git", "for-each-ref",
		"--format=%(push:remotename)%00%(push:remoteref)%00%(upstream:remotename)%00%(upstream:remoteref)", "--", localRef).Output()
	f := strings.Split(strings.TrimRight(string(out), "\n"), "\x00")
	if err != nil || len(f) != 4 {
		return "", "", fmt.Errorf("couldn't read where %s pushes to", strings.TrimPrefix(localRef, "refs/heads/"))
	}
	remote, ref, upstreamRemote, merge := f[0], f[1], f[2], f[3]
	if remote == "" && slices.Contains(attachRemotes(ctx), gitDefaultRemote) {
		remote = gitDefaultRemote
	}
	if remote == "" || remote == "." {
		return "", "", errors.New("the current branch has no push remote")
	}
	if ref == "" {
		switch cmp.Or(getGitConfigValue(ctx, "push.default"), "simple") {
		case "nothing":
			return "", "", errors.New("push.default is nothing, so the current branch doesn't push anywhere")
		case "upstream", "tracking":
			if remote == upstreamRemote {
				ref = merge
			}
		case "simple":
			// Pushing to its own upstream, simple requires the same name;
			// pushing elsewhere (a fork), it acts like current.
			if remote != upstreamRemote || merge == localRef {
				ref = localRef
			}
		default: // current, matching
			ref = localRef
		}
	}
	if !strings.HasPrefix(ref, "refs/heads/") {
		return "", "", errors.New("couldn't tell which branch on " + remote + " the current branch pushes to")
	}
	return remote, ref, nil
}

// gitDefaultRemote is the remote git pushes to when nothing configures one.
const gitDefaultRemote = "origin"

// recheckPushedRewrite confirms, after the prompt, that the remote branch is
// where attach found it and still the only ref holding the commit.
func recheckPushedRewrite(ctx context.Context, plan attachLinkPlan) error {
	f := plan.forcePush
	held, err := remoteRefsHolding(ctx, plan.target, f.remote, f.ref, plan.checkedRemotes)
	switch {
	case err != nil:
		return fmt.Errorf("couldn't check %s again while attach was waiting, so commit %s won't be rewritten; nothing was changed: %w", f.remote, plan.target.Hash.String()[:12], err)
	case len(held.others) > 0 || held.own != f.oldTip:
		return fmt.Errorf("%s changed while attach was waiting, so commit %s won't be rewritten; nothing was changed, run attach again", f.remote, plan.target.Hash.String()[:12])
	}
	return nil
}

// pendingForcePush is the force-push still owed after an earlier
// --rewrite-pushed: the push branch's tip isn't in HEAD, and every commit it has
// that HEAD lacks is one the user committed and HEAD holds a rewritten copy of
// (git cherry: same patch). Anything else there, like a teammate's push, means
// a force-push would drop it, so nil; nil too when it can't be told.
func pendingForcePush(ctx context.Context) *attachForcePush {
	localRef, remote, ref, err := currentPushTarget(ctx)
	if err != nil {
		return nil
	}
	lsCtx, cancel := context.WithTimeout(ctx, attachFetchTimeout)
	defer cancel()
	out, err := attachGitCommand(lsCtx, "ls-remote", "--", remote, ref).Output()
	if err != nil {
		return nil
	}
	tip, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	if tip == "" || exec.CommandContext(ctx, "git", "cat-file", "-e", tip+"^{commit}").Run() != nil ||
		exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", tip, "HEAD").Run() == nil ||
		!onlyRewrittenCopies(ctx, tip) {
		return nil
	}
	return &attachForcePush{remote: remote, localRef: localRef, ref: ref, oldTip: tip}
}

// onlyRewrittenCopies reports whether every commit tip has and HEAD lacks was
// committed by the user and has a patch-equivalent copy in HEAD.
func onlyRewrittenCopies(ctx context.Context, tip string) bool {
	cherry, err := exec.CommandContext(ctx, "git", "cherry", "HEAD", tip).Output()
	if err != nil {
		return false
	}
	yourEmail := yourGitEmail(ctx)
	lines := strings.Fields(strings.ReplaceAll(string(cherry), "\n", " "))
	if len(lines) == 0 {
		return false
	}
	for i := 0; i+1 < len(lines); i += 2 {
		if lines[i] != "-" {
			return false
		}
		email, err := exec.CommandContext(ctx, "git", "show", "-s", "--format=%ce", lines[i+1]).Output()
		if err != nil || !strings.EqualFold(strings.TrimSpace(string(email)), yourEmail) || yourEmail == "" {
			return false
		}
	}
	return true
}

// trackingRefsHolding lists, without asking any remote, the remote-tracking
// branches other than remote/name that contain target. Any remote's tracking
// ref counts as proof the commit is shared, as in remoteHoldingCommit.
func trackingRefsHolding(ctx context.Context, target *object.Commit, remote, name string) []string {
	out, err := exec.CommandContext(ctx, "git", "for-each-ref", "--contains", target.Hash.String(), "--format=%(refname)", "refs/remotes").Output()
	if err != nil {
		return []string{"a remote-tracking branch attach couldn't list"}
	}
	var others []string
	for _, r := range strings.Fields(string(out)) {
		short := strings.TrimPrefix(r, "refs/remotes/")
		if short == remote+"/"+name || strings.HasSuffix(short, "/HEAD") {
			continue
		}
		others = append(others, short)
	}
	return others
}

// refsHeld is what remoteRefsHolding found.
type refsHeld struct {
	// own is the push branch's tip when it holds the commit.
	own string
	// others names every other remote ref that holds it.
	others []string
	// defaultRef is the push remote's default branch, "" when unknown.
	defaultRef string
}

// remoteRefsHolding asks remotes (and ownRemote) directly which of their
// branches and tags hold target. A remote that can't be reached, or a history
// walk that fails, is an error: absence there proves nothing. Branch tips
// missing locally are fetched; tags whose tips are missing are skipped: a
// force-push can't drop a tagged commit, and fetching every tag of a big
// remote is what a --no-tags clone avoids.
func remoteRefsHolding(ctx context.Context, target *object.Commit, ownRemote, ownRef string, remotes []string) (refsHeld, error) {
	var held refsHeld
	if !slices.Contains(remotes, ownRemote) {
		remotes = append(slices.Clone(remotes), ownRemote)
	}
	for _, remote := range remotes {
		names, tips, defaultRef, err := remoteRefTips(ctx, remote, true)
		if err != nil {
			return held, fmt.Errorf("couldn't reach %s", remote)
		}
		if remote == ownRemote {
			held.defaultRef = defaultRef
		}
		names, tips, err = withLocalTips(ctx, remote, names, tips)
		if err != nil {
			return held, err
		}
		var otherNames, otherTips []string
		for i, name := range names {
			if remote != ownRemote || name != ownRef {
				otherNames, otherTips = append(otherNames, name), append(otherTips, tips[i])
				continue
			}
			holds, err := reachableFromAny(ctx, target, tips[i:i+1])
			if err != nil {
				return held, errors.New("couldn't walk the remote's history")
			}
			if holds {
				held.own = tips[i]
			}
		}
		others, err := refsHolding(ctx, target, remote, otherNames, otherTips)
		if err != nil {
			return held, err
		}
		held.others = append(held.others, others...)
	}
	return held, nil
}

// withLocalTips fetches the objects of remote's branches whose tips aren't
// local, and drops the tags whose tips aren't (see remoteRefsHolding).
func withLocalTips(ctx context.Context, remote string, names, tips []string) ([]string, []string, error) {
	missing := branchesWithMissingTips(ctx, names, tips)
	var fetch []string
	for _, name := range missing {
		if strings.HasPrefix(name, "refs/heads/") {
			fetch = append(fetch, name)
		}
	}
	if len(fetch) > 0 {
		if err := fetchRefsObjectsOnly(ctx, remote, fetch); err != nil {
			return nil, nil, fmt.Errorf("couldn't fetch from %s", remote)
		}
	}
	var keptNames, keptTips []string
	for i, name := range names {
		if strings.HasPrefix(name, "refs/tags/") && slices.Contains(missing, name) {
			continue
		}
		keptNames, keptTips = append(keptNames, name), append(keptTips, tips[i])
	}
	return keptNames, keptTips, nil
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

// pushedRewriteWarning describes a --rewrite-pushed attach, for confirmAttach.
func pushedRewriteWarning(ctx context.Context, plan attachLinkPlan, sessionID string, checkpointID fmt.Stringer, joins bool) []string {
	lines := rewriteWarning(ctx, plan.rewrite, nil)
	lines = append(lines,
		fmt.Sprintf("It is already on %s's %s, and on no other branch or tag. attach doesn't push: afterwards, update that branch (and any open pull request from it) with:", plan.forcePush.remote, strings.TrimPrefix(plan.forcePush.ref, "refs/heads/")),
		"  "+plan.forcePush.command())
	if joins {
		return append(lines, fmt.Sprintf("Session %s goes into checkpoint %s, which already records a link to the commit; the trailer links it instead.", sessionID, checkpointID))
	}
	return append(lines, fmt.Sprintf("Session %s goes into a new checkpoint linked by that trailer.", sessionID))
}

// finishPushedRewriteOnly adds the trailer of checkpointID, which already
// holds the session through a recorded link, to the commit --rewrite-pushed
// names: the rerun the won't-link warning suggests after a plain attach.
func finishPushedRewriteOnly(ctx context.Context, w, errW io.Writer, plan attachLinkPlan, sessionID string, checkpointID id.CheckpointID, opts attachOptions) error {
	if err := confirmAttach(w, errW, pushedRewriteWarning(ctx, plan, sessionID, checkpointID, true), opts.Force); err != nil {
		if errors.Is(err, errAttachDeclined) {
			return nil
		}
		return err
	}
	if err := recheckPushedRewrite(ctx, plan); err != nil {
		return err
	}
	return finishAttachLink(ctx, w, errW, plan, checkpointID, true)
}
