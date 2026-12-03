package osroot_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// rootOpeners cover both package-level os.OpenRoot and Root.OpenRoot, plus the
// memoizing registry used by long-lived anchors. The leading dot deliberately
// matches both os.OpenRoot and parent.OpenRoot.
//
// osroot.SharedChild and osroot.OpenChild are deliberately absent. Both take an
// already-open *os.Root as their base, so their base is trusted by construction:
// it can only have come from a file this list already vets. Adding them would
// flag every caller of the very helpers that exist so a call site does not have
// to choose a base at all.
var rootOpeners = []string{".OpenRoot(", "osroot.Shared("}

// allowedRootBases lists every non-test file permitted to open a root, with the
// reason its base is a trusted path.
//
// A root is only as trustworthy as the directory it is opened on. The failure
// this guards against is subtle because it looks like the fix: opening a root at
// filepath.Dir of the file you are about to read puts every component the
// caller resolved ABOVE the root, so the containment covers only the final name
// and enforces nothing that the join did not already decide. Anchoring instead
// on a directory a resolver produced — the worktree root, the git common dir,
// $ENTIRE_CONFIG_DIR — makes the components in between names inside the root,
// which is what os.Root can actually refuse.
//
// Adding an entry here is a deliberate act. Prefer an existing anchor
// (entiredir, gitdir, worktreedir, userdirs, agent.SessionStore) over a new
// root; those exist so a call site does not have to decide what its base is.
var allowedRootBases = map[string]string{
	"cmd/entire/cli/agent/codex/codex.go":   "configured Codex session and archive roots, resolved independently of hook-supplied transcript paths",
	"cmd/entire/cli/global_enable_repos.go": "the user's home directory (os.UserHomeDir), listed read-only to find repositories",
	// The anchors themselves. Each opens exactly one directory, resolved
	// independently of anything it is later asked to read.
	"cmd/entire/cli/osroot/osroot.go":            "the registry",
	"cmd/entire/cli/entiredir/entiredir.go":      "worktree root, then .entire as a checked child",
	"cmd/entire/cli/gitdir/gitdir.go":            "git rev-parse --git-common-dir",
	"cmd/entire/cli/worktreedir/worktreedir.go":  "paths.WorktreeRoot",
	"internal/entireclient/userdirs/userdirs.go": "$ENTIRE_CONFIG_DIR / $XDG_CACHE_HOME",

	// Trees with their own resolver, anchored at the boundary between what
	// Entire owns and what it does not.
	"cmd/entire/cli/agent/antigravity/statusline.go":    "$ENTIRE_ANTIGRAVITY_STATUS_DIR, an operator override held to RequireAbsoluteOverride like userdirs' own; the default store is a name inside userdirs.CacheRoot",
	"cmd/entire/cli/agent/antigravity/title_install.go": "agy's own config dir (~/.gemini/antigravity-cli, or the absolute $ENTIRE_ANTIGRAVITY_CONFIG_DIR override); settings.json is a name inside it",
	"cmd/entire/cli/agent/session_store.go":             "the agent's own GetSessionDir (opened per operation, not memoized)",
	"cmd/entire/cli/agent/vouched_dirs.go":              "worktree root, or a symlinked agent directory the user vouched for in settings.local.json, resolved",
	"cmd/entire/cli/strategy/hooks.go":                  "git rev-parse --git-path hooks; core.hooksPath can name a directory no other anchor covers",
	"cmd/entire/cli/plugin_store.go":                    "pluginParentDir()",
	"cmd/entire/cli/plugin_index.go":                    "the per-index cache dir, opened at the clone it contains",
	"cmd/entire/cli/plugin_install_remote.go":           "a staging dir this process just created",
	"cmd/entire/cli/plugin_fetch.go":                    "the staging dir its caller created",
	"internal/entireclient/contexts/contexts.go":        "the caller's config dir, not the contexts file's parent",
	"internal/entireclient/discovery/cache.go":          "the caller's cache dir, not the cache file's parent",

	// The two deliberate exceptions, both on a path the CALLER named, where
	// the file's parent IS the caller's choice and no other base exists. Each
	// carries the reasoning at the call site.
	"internal/entireclient/tokenstore/file.go": "$ENTIRE_TOKEN_STORE_PATH's own directory",
	"cmd/entire/cli/settings/settings.go":      "an explicitly-named settings file's own directory",
}

// TestRootBasesAreTrusted fails the build when a new file opens an os.Root
// without being listed above.
//
// It is a source-level guard rather than a comment because the wrong version of
// this code reads as correct: `osroot.Shared(filepath.Dir(abs))` looks like
// containment and compiles to almost none. Three call sites shipped that shape
// before anyone noticed, and one of them (settings.clonePreferencesRoot) had a
// containment CHECK that could never fire because the base was derived from the
// path being checked.
func TestRootBasesAreTrusted(t *testing.T) {
	t.Parallel()

	repoRoot, ok := testutil.GitGrepGuardRepoRoot(t)
	if !ok {
		return
	}

	var checked int
	for _, opener := range rootOpeners {
		// testutil.GitGrepGuard owns --untracked, --no-color and the repo-selector
		// scrubbing, and explains why each is load-bearing for a guard like this.
		out := testutil.GitGrepGuard(t, repoRoot, "-n", "--fixed-strings", "--", opener, "--", ":(glob)**/*.go")
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			if line == "" {
				continue
			}
			file, rest, ok := strings.Cut(line, ":")
			// The pathspec admits only *.go, so a first field that is not a
			// .go path means the output is not `path:line:content` at all --
			// a parse failure, which must not be mistaken for "found nothing".
			if !ok || !strings.HasSuffix(file, ".go") {
				t.Fatalf("cannot parse git grep output; expected `path:line:content`, got:\n  %s\n"+
					"The filename field is unusable, so this test can prove nothing. "+
					"Check whether git is colorizing into a pipe (color.ui or "+
					"color.grep set to `always`).", line)
			}
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			// The rule is about opening a root, not about naming one: doc
			// comments quote both spellings freely.
			if strings.Contains(rest, "//") && !strings.Contains(strings.SplitN(rest, "//", 2)[0], opener) {
				continue
			}
			checked++
			if _, allowed := allowedRootBases[file]; allowed {
				continue
			}
			t.Errorf("%s opens an os.Root but is not in allowedRootBases:\n  %s\n"+
				"An os.Root's base directory must be a trusted path — one a resolver "+
				"produced — never filepath.Dir of the file being opened and never a "+
				"path that arrived as data. Prefer an existing anchor (entiredir, "+
				"gitdir, worktreedir, userdirs, agent.SessionStore); if this really "+
				"needs its own root, add it to allowedRootBases with the reason its "+
				"base is trusted. See docs/development/filesystem-safety.md#the-root-anchors.", file, line)
		}
	}

	// If a refactor moves every open behind a helper this pattern no longer
	// recognises, the guard would silently pass forever.
	if checked == 0 {
		t.Error("guard matched no root opens at all; the detection pattern has gone " +
			"stale and must be re-pointed (rootOpeners)")
	}

	for file := range allowedRootBases {
		if !fileStillOpensARoot(t, repoRoot, file) {
			t.Errorf("%s is in allowedRootBases but no longer opens a root; remove the entry", file)
		}
	}
}

// fileStillOpensARoot keeps allowedRootBases from accumulating entries for code
// that has moved on. An allowlist nobody prunes is how an exemption outlives its
// reason.
func fileStillOpensARoot(t *testing.T, repoRoot, file string) bool {
	t.Helper()
	for _, opener := range rootOpeners {
		// -q, so this one cannot use GitGrepGuard: a miss is the expected answer
		// here, not a stale pattern. The flags still have to match it, which is
		// what makes the shared helper's doc comment the place they are explained.
		grep := exec.Command("git", "grep", "-q", "--untracked", "--no-color", "--fixed-strings", "--", opener, "--", file) //nolint:noctx // guard test, no cancellation needed
		grep.Dir = repoRoot
		grep.Env = testutil.GuardGitEnv()
		if grep.Run() == nil {
			return true
		}
	}
	return false
}
