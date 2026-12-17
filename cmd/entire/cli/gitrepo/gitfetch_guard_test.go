package gitrepo_test

import (
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// safeGitFetchLines are "fetch" literals that either are not a git fetch into
// the user's repository or need FETCH_HEAD written.
var safeGitFetchLines = []safeGitCall{
	{
		path:     "cmd/entire/cli/checkpoint/remote/util.go",
		fragment: `logFallback(ctx, "fetch"`,
		reason:   "a log label naming the operation, not a Git invocation",
	},
	{
		path:     "internal/remotehelper/gitproto/gitproto.go",
		fragment: `[]byte("fetch")`,
		reason:   "the remote-helper protocol's capability name, not a Git invocation",
	},
	{
		path:     "cmd/entire/cli/plugin_index.go",
		fragment: `"fetch", "--depth", "1"`,
		reason:   "fetches into Entire's own plugin index clone, and the reset --hard FETCH_HEAD that follows reads it",
	},
}

// TestGitFetchCallSitesDoNotWriteFetchHead fails on a git fetch that omits
// --no-write-fetch-head. git pull fetches, then reads FETCH_HEAD to find what
// to merge; Entire fetches concurrently from hooks and from programs polling
// explain, and one that rewrites FETCH_HEAD in between makes the user's pull
// fail with "no such ref was fetched" or try to merge a checkpoint branch
// (#3399).
//
// The check is per-line, like the git status guard: an argv that gofmt wraps
// away from "fetch" reads as a violation, which is loud and safe.
func TestGitFetchCallSitesDoNotWriteFetchHead(t *testing.T) {
	t.Parallel()

	root, found := testutil.GitGrepGuardRepoRoot(t)
	if !found {
		return
	}
	out := testutil.GitGrepGuard(t, root, "-n", "--", `"fetch"`,
		"--", ":(glob)cmd/**/*.go", ":(glob)internal/**/*.go")

	seen := make([]bool, len(safeGitFetchLines))
	var checked int
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		path, rest, ok := strings.Cut(line, ":")
		if !ok || !strings.HasSuffix(path, ".go") {
			t.Fatalf("cannot parse git grep output; expected `path:line:content`, got:\n  %s\n"+
				"Check whether git is colorizing into a pipe (color.ui or color.grep set to `always`).", line)
		}
		if strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/testutil/") || strings.Contains(path, "/integration_test/") {
			continue
		}
		if _, content, ok := strings.Cut(rest, ":"); ok && strings.HasPrefix(strings.TrimSpace(content), "//") {
			continue
		}
		allowed := false
		for i, safe := range safeGitFetchLines {
			if path == safe.path && strings.Contains(rest, safe.fragment) {
				seen[i] = true
				allowed = true
			}
		}
		if allowed {
			continue
		}
		checked++
		if !strings.Contains(rest, `"--no-write-fetch-head"`) {
			t.Errorf("git fetch without --no-write-fetch-head:\n  %s\n"+
				"It rewrites the user's FETCH_HEAD and breaks a concurrent git pull (#3399). Add "+
				`"--no-write-fetch-head" on the same line as "fetch", or go through remote.Fetch, `+
				"or add a justified allowlist entry if this line is not such a fetch.", line)
		}
	}
	for i, safe := range safeGitFetchLines {
		if !seen[i] {
			t.Errorf("git fetch allowlist entry is stale: %s containing %q (%s)", safe.path, safe.fragment, safe.reason)
		}
	}
	if checked == 0 {
		t.Error("guard matched no git fetch invocations at all; the detection pattern has gone stale")
	}
}
