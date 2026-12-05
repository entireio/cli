package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

// linkCheckNotAuthor is entire-api's link-check reason for a commit whose
// author email doesn't resolve to the caller's account: Entire drops a recorded
// link to it, so the session would never show on the commit's trail.
const linkCheckNotAuthor = "not_author"

// attachLinkCheckTimeout bounds the whole check (cell resolution, token, and
// request). It runs before the confirmation, so a slow answer is no answer.
const attachLinkCheckTimeout = 5 * time.Second

// attachLinkChecker asks Entire whether a checkpoint the caller pushes, naming
// sha in linked_commits, would be linked to that commit in the repository
// behind remote. It returns entire-api's reason; any error means no answer.
type attachLinkChecker func(ctx context.Context, remote, sha string) (string, error)

// readAttachPolicies reads, once and before the confirmation, what the plan's
// warning and delivery depend on: the checkpoint push policy and whether attach
// will ask before acting.
func readAttachPolicies(ctx context.Context, plan attachLinkPlan, opts attachOptions) attachLinkPlan {
	plan.heldForManualPush, plan.policyErr = strategy.CheckpointsHeldForManualPush(ctx)
	plan.asksConfirmation = !opts.Force && interactive.CanPromptInteractively()
	return plan
}

// askAttachLinkCheck returns Entire's verdict on a recorded link, or "" when
// there is nothing to ask or no answer. Only a recorded link goes through the
// server's author check, and only when the local git email is the commit's
// author: otherwise attachWarning already says the link won't count. Joining
// a checkpoint another attach linked isn't asked about: Entire judged that
// link when the checkpoint was first pushed, and this attach doesn't change
// it. A rerun whose session the checkpoint already holds is asked, since that
// is where a dropped link shows up.
func askAttachLinkCheck(ctx context.Context, check attachLinkChecker, plan attachLinkPlan, cp attachCheckpoint) string {
	if check == nil || plan.mode != attachRecordLink || plan.holder == "" || (cp.existing && !cp.holdsSession) {
		return ""
	}
	author, err := GetGitAuthor(ctx)
	if err != nil || !strings.EqualFold(author.Email, plan.target.Author.Email) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, attachLinkCheckTimeout)
	defer cancel()
	reason, err := check(ctx, plan.holder, plan.target.Hash.String())
	if err != nil {
		logging.Debug(ctx, "attach link check unavailable", slog.String("error", err.Error()))
		return ""
	}
	return reason
}

// entireAttachLinkCheck is the attachLinkChecker the command uses: it resolves
// remote to its repository and cell, then asks that cell's link-check route. A
// remote that isn't an Entire forge, a missing login, or an older server is an
// error, which attach treats as no answer.
func entireAttachLinkCheck(ctx context.Context, remote, sha string) (string, error) {
	forge, owner, repo, err := gitremote.ResolveRemoteRepo(ctx, remote)
	if err != nil {
		return "", fmt.Errorf("resolve remote %s: %w", remote, err)
	}
	if forge == "" || owner == "" || repo == "" {
		return "", errors.New("remote is not an Entire repository")
	}
	client, repoID, err := newTrailRepoClientOpener(false)(ctx, forge, owner, repo)
	if err != nil {
		return "", err
	}
	return requestAttachLinkCheck(ctx, client, repoID, sha)
}

// requestAttachLinkCheck asks one cell's link-check route about sha in repoID
// and returns its reason.
func requestAttachLinkCheck(ctx context.Context, client *api.Client, repoID, sha string) (string, error) {
	path := fmt.Sprintf("/api/v1/repos/%s/commits/%s/link-check",
		url.PathEscape(repoID), url.PathEscape(strings.ToLower(sha)))
	resp, err := client.Get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("link check: %w", err)
	}
	defer resp.Body.Close()
	// Status only: the body of an error response is never logged.
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("link check: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := api.DecodeJSON(resp, &body); err != nil {
		return "", fmt.Errorf("link check: %w", err)
	}
	return body.Reason, nil
}

// rewritePushedHint is the way to link a pushed commit whose recorded link
// won't count: a trailer in the commit needs no author check.
const rewritePushedHint = "If only your own branch has the commit, rerun with --rewrite-pushed to add the trailer to it instead; you then force-push that branch."

// attachWontLinkLine says Entire won't link the session to plan's commit, or
// is "" when it hasn't said so.
func attachWontLinkLine(plan attachLinkPlan) string {
	if plan.linkReason != linkCheckNotAuthor {
		return ""
	}
	return fmt.Sprintf("Entire won't link this session to commit %s: its author email isn't verified on your Entire account. %s", describeCommit(plan.target), rewritePushedHint)
}

// reportAlreadyAttached says the checkpoint already holds the session and, when
// Entire won't link it, why: the usual reason to rerun attach is a session
// missing from the trail.
func reportAlreadyAttached(w, errW io.Writer, plan attachLinkPlan, sessionID string, checkpointID id.CheckpointID) {
	fmt.Fprintf(w, "Session %s is already in checkpoint %s on commit %s.\n", sessionID, checkpointID, plan.target.Hash.String()[:12])
	if line := attachWontLinkLine(plan); line != "" {
		fmt.Fprintln(errW, "Note: "+line)
	}
}
