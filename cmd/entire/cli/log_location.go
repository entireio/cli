package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// unclaimedLogDir is, for a repository a broad rule (global enable, the org
// rule or a folder rule) decides, on or off, and the developer never claimed,
// its log directory's name in the per-user cache: the user never ran `entire
// enable` there, so Entire's operational log must not appear in their working
// tree. The same holds for a repository its own `repos` entry turns off (what
// `entire disable` writes under global enable) with no local file outranking
// it. It is keyed by the worktree's path, readable by its folder name. When
// the merged settings do not load, a local claim keeps the log in the worktree
// and otherwise the user settings file alone decides.
// "" means the repository keeps its log in .entire/logs.
func unclaimedLogDir(ctx context.Context, worktreeRoot string) string {
	var rule settings.RepoRule
	if s, err := LoadEntireSettings(ctx); err == nil {
		rule = s.RepoRule()
	} else {
		if settings.LocalClaimsSetUp(ctx, worktreeRoot) {
			return ""
		}
		rule = settings.UserTierRepoRule(ctx, worktreeRoot)
	}
	if !rule.UnclaimedBroadRule() && !rule.ExactOff() {
		return ""
	}
	sum := sha256.Sum256([]byte(worktreeRoot))
	return path.Join(logging.LogsName, filepath.Base(worktreeRoot)+"-"+hex.EncodeToString(sum[:6]))
}

// openLogForRead opens the root holding the repository's log and returns the
// log file's name within it and its full path for display.
func openLogForRead(ctx context.Context, worktreeRoot string) (*os.Root, string, string, error) {
	if dir := unclaimedLogDir(ctx, worktreeRoot); dir != "" {
		root, err := userdirs.CacheRoot()
		if err != nil {
			return nil, "", "", err //nolint:wrapcheck // userdirs names the directory
		}
		name := path.Join(dir, logging.LogFileName)
		return root, name, filepath.Join(root.Name(), filepath.FromSlash(name)), nil
	}
	root, err := entiredir.OpenAtForRead(worktreeRoot)
	return root, logging.LogName, filepath.Join(worktreeRoot, logging.LogsDir, logging.LogFileName), err
}
