package strategy

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/trailers"
)

// isAmend reports whether prepare-commit-msg handles the commit as an amend:
// git's source says so ("commit"), or a `-m`/`-F` message keeps the amended
// commit's own trailer (amendsHeadKeepingItsTrailer).
func isAmend(ctx context.Context, commitMsgFile, source string) bool {
	return source == "commit" || amendsHeadKeepingItsTrailer(ctx, commitMsgFile, source)
}

// amendsHeadKeepingItsTrailer reports whether a `-m`/`-F` commit is an amend of
// HEAD whose message still carries HEAD's own checkpoint trailer. git reports
// such an amend with source "message", like an ordinary `commit -m`; an agent
// rewording its commit (to add a Co-Authored-By line, say) passes the old
// message back, trailer included. By then post-commit has consumed the stamp
// record, so ordinary stamping reads the trailer as a link and adds a second.
//
// Two signs together tell the amend: the draft's final trailer block names a
// checkpoint HEAD's final trailer block names, and the author git exported to
// the hook is HEAD's. git takes an amend's author, date included, from the
// amended commit, while a new commit's date is the current time. Neither sign
// is enough alone: a follow-up commit may name HEAD's checkpoint, and a new
// commit by the same author can land in HEAD's second. `--amend
// --reset-author` carries a new date and is stamped like a new commit.
//
// HEAD must also be the committing user's own commit (its author email is the
// committer's): the trailer of someone else's commit being amended is a link
// to their checkpoint, and work added to it is stamped like a new commit's.
func amendsHeadKeepingItsTrailer(ctx context.Context, commitMsgFile, source string) bool {
	authorDate := os.Getenv("GIT_AUTHOR_DATE")
	if source != commitSourceMessage || authorDate == "" {
		return false
	}
	content, err := os.ReadFile(commitMsgFile) //nolint:gosec // commitMsgFile is provided by git hook
	if err != nil {
		return false
	}
	message := string(content)
	// Every final-block trailer is also a mention, so a message without one
	// skips reading the comment prefix from git config.
	if len(trailers.ParseAllCheckpoints(message)) == 0 {
		return false
	}
	kept := withoutDeletedCheckpoints(ctx, preparedFinalTrailers(message, messageCommentRules(ctx, message)))
	if len(kept) == 0 {
		return false
	}
	repo, err := OpenRepository(ctx)
	if err != nil {
		return false
	}
	defer repo.Close()
	head, err := repo.Head()
	if err != nil {
		return false
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil || !isHookAuthor(commit.Author, os.Getenv("GIT_AUTHOR_NAME"), os.Getenv("GIT_AUTHOR_EMAIL"), authorDate) {
		return false
	}
	own := checkpointSet(LinkedCheckpoints(ctx, commit.Message))
	if !slices.ContainsFunc(kept, func(cpID id.CheckpointID) bool { return own[cpID] }) {
		return false
	}
	// Last: the only check that costs a subprocess.
	committer := CommitterEmail(ctx)
	return committer != "" && strings.EqualFold(committer, commit.Author.Email)
}

// CommitterEmail returns the email git commits as for the user, resolved by
// git itself so GIT_COMMITTER_EMAIL, committer.email and included config
// count. Empty when git cannot tell.
func CommitterEmail(ctx context.Context) string {
	// The caller's environment is kept: in a hook it carries the identity git
	// commits with.
	out, err := exec.CommandContext(ctx, "git", "var", "GIT_COMMITTER_IDENT").Output()
	if err != nil {
		return ""
	}
	return identEmail(string(out))
}

// identEmail returns the email of a git ident line, `Name <email> <date>`.
func identEmail(ident string) string {
	start := strings.LastIndex(ident, "<")
	end := strings.LastIndex(ident, ">")
	if start < 0 || end < start {
		return ""
	}
	return ident[start+1 : end]
}

// isHookAuthor reports whether author is the identity git exported to a commit
// hook as GIT_AUTHOR_NAME, GIT_AUTHOR_EMAIL and GIT_AUTHOR_DATE. git writes the
// date as `@<unix seconds> <+hhmm>`; any other form matches nothing.
func isHookAuthor(author object.Signature, name, email, date string) bool {
	if author.Name != name || author.Email != email {
		return false
	}
	seconds, zone, ok := strings.Cut(strings.TrimSpace(date), " ")
	if !ok || !strings.HasPrefix(seconds, "@") {
		return false
	}
	unix, err := strconv.ParseInt(seconds[1:], 10, 64)
	if err != nil || unix != author.When.Unix() {
		return false
	}
	parsed, err := time.Parse("-0700", strings.TrimSpace(zone))
	if err != nil {
		return false
	}
	_, want := author.When.Zone()
	_, got := parsed.Zone()
	return got == want
}
