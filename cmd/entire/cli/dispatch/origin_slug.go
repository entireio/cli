package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
)

// ErrUnsupportedOrigin identifies a valid remote on a forge dispatch cannot use.
var ErrUnsupportedOrigin = errors.New("origin remote is not a GitHub or Entire-native repository")

// ResolveOriginRepoSlug derives a forge-qualified dispatch slug from a configured
// remote, resolving SSH aliases in the target worktree. Transport URLs stay intact.
func ResolveOriginRepoSlug(ctx context.Context, dir string, env []string, remoteURL string) (string, error) {
	info, err := gitremote.ResolveInfo(ctx, dir, env, remoteURL)
	if err != nil {
		return "", fmt.Errorf("resolve origin identity: %w", err)
	}
	return originInfoSlug(info, remoteURL)
}

func originInfoSlug(info *gitremote.Info, remoteURL string) (string, error) {
	if !gitremote.IsForgePathToken(info.Forge) {
		return "", fmt.Errorf("%w (host: %s); expected %s", ErrUnsupportedOrigin, info.CanonicalHost(), RepoSlugShapes)
	}
	if strings.Contains(info.Repo, "/") {
		return "", fmt.Errorf("remote path has extra segments beyond owner/repo: %s", gitremote.RedactURL(remoteURL))
	}
	return info.Forge + "/" + info.Owner + "/" + info.Repo, nil
}
