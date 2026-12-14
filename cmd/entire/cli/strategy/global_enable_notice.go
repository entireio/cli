package strategy

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
)

// globalEnablePushNoticeName marks, in the git common dir, that this clone has
// shown the global-enable push notice. The common dir, so it is once per clone
// rather than once per worktree.
const globalEnablePushNoticeName = "entire-global-enable-push-notice"

// trackedHooksNoticeName marks, like globalEnablePushNoticeName, that this
// clone has shown the notice that global enable left its git hooks
// uninstalled in a tracked hooks folder.
const trackedHooksNoticeName = "entire-global-enable-tracked-hooks-notice"

// noticeGlobalEnablePush tells the developer, the first time a push from this
// clone is about to upload session checkpoints from a repository on only
// through global enable, where they are going and how to stop it. Callers
// invoke it just before the upload starts, so it is read before data leaves.
// It is a notice, not a gate: it asks nothing, blocks nothing, and never fails
// the push.
func noticeGlobalEnablePush(ctx context.Context, ps pushSettings) {
	if !ps.globalOnly || !claimGlobalEnablePushNotice(ctx) {
		return
	}
	fmt.Fprintf(stderrWriter,
		"[entire] Entire is pushing session checkpoints to %s. This repository is on through global enable, not `entire enable`; run `entire disable` here to stop.\n",
		globalEnablePushDestination(ps))
	logging.Info(ctx, "global enable: first checkpoint push from this clone")
}

func claimGlobalEnablePushNotice(ctx context.Context) bool {
	return claimOnceNotice(ctx, globalEnablePushNoticeName)
}

// ClaimTrackedHooksNotice reports whether this clone has not yet shown the
// tracked-hooks-folder notice, and marks it shown.
func ClaimTrackedHooksNotice(ctx context.Context) bool {
	return claimOnceNotice(ctx, trackedHooksNoticeName)
}

// claimOnceNotice creates the named marker in the git common dir, reporting
// whether this call created it. A marker it cannot create for any reason but
// "already there" still lets the notice print: repeating it is better than
// never showing it.
func claimOnceNotice(ctx context.Context, name string) bool {
	root, err := gitdir.Open(ctx)
	if err != nil {
		logging.Debug(ctx, "global enable: cannot open git dir for a notice marker",
			slog.String("marker", name), slog.String("error", err.Error()))
		return true
	}
	claimed, err := osroot.ClaimOnceMarker(root, name, "")
	if err != nil {
		logging.Debug(ctx, "global enable: cannot create a notice marker",
			slog.String("marker", name), slog.String("error", err.Error()))
		return true
	}
	return claimed
}

// globalEnablePushDestination names where checkpoints went without ever
// printing a URL, which can carry credentials: a remote name or the
// checkpoint store's owner/name is shown, a URL or path pushed to directly is
// not. The store is named rather than called "yours": in a repository on only
// through global enable it usually comes from the committed settings.
func globalEnablePushDestination(ps pushSettings) string {
	if ps.hasCheckpointURL() {
		if ps.checkpointRepo == "" {
			return "the checkpoint remote"
		}
		return "the checkpoint remote " + strconv.Quote(tuiutil.SanitizeDisplayText(ps.checkpointRepo))
	}
	if remote.IsURL(ps.remote) || strings.ContainsAny(ps.remote, `:/\`) {
		return "this push's remote"
	}
	return strconv.Quote(tuiutil.SanitizeDisplayText(ps.remote))
}
