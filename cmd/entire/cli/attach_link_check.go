package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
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
// warning and delivery depend on: the checkpoint push policy and Entire's
// verdict on a recorded link.
func readAttachPolicies(ctx, logCtx context.Context, plan attachLinkPlan, opts attachOptions) attachLinkPlan {
	plan.heldForManualPush, plan.policyErr = strategy.CheckpointsHeldForManualPush(ctx)
	plan.linkReason = askAttachLinkCheck(logCtx, opts.linkCheck, plan)
	plan.asksConfirmation = !opts.Force && interactive.CanPromptInteractively()
	return plan
}

// askAttachLinkCheck returns Entire's verdict on a recorded link, or "" when
// there is nothing to ask or no answer. Only a recorded link goes through the
// server's author check, and only when the local git email is the commit's
// author: otherwise attachWarning already says the link won't count.
func askAttachLinkCheck(ctx context.Context, check attachLinkChecker, plan attachLinkPlan) string {
	if check == nil || plan.mode != attachRecordLink || plan.holder == "" {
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
	if err := api.CheckResponse(resp); err != nil {
		return "", fmt.Errorf("link check: %w", err)
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := api.DecodeJSON(resp, &body); err != nil {
		return "", fmt.Errorf("link check: %w", err)
	}
	return body.Reason, nil
}
