package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// localSettingsBody is a local override file's content for the tests that
// only care whether the file is tracked.
const localSettingsBody = `{"commit_linking":"always"}`

// newLocalSettingsRepo creates an initialized repo with .entire/ and returns
// the repo root plus the absolute project and local settings paths.
func newLocalSettingsRepo(t *testing.T) (root, projectPath, localPath string) {
	t.Helper()
	root = t.TempDir()
	testutil.InitRepo(t, root)
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
	// Mirror the shipped .entire/.gitignore so the force-add cases prove what
	// they claim: ignoring a path does not protect it once it is tracked.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".entire", ".gitignore"),
		[]byte("settings.local.json\n"), 0o644))
	return root, filepath.Join(root, EntireSettingsFile), filepath.Join(root, EntireSettingsLocalFile)
}

func writeSettingsFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

// pathIsVersioned is memoized for the process lifetime because settings.Load
// runs several times per hook and each probe is a git subprocess. The cached
// answer is deliberately stale within a process; this pins that contract so a
// future change to the cache key is a visible decision.
//
// Not parallel: this is the one test that asserts on the cache RETAINING an
// entry across two probes, and the sibling table tests call
// ClearVersionedPathCache() from parallel subtests. Running here in the
// sequential phase keeps those clears out of the window between `first` and
// `second` (a git subprocess wide), which otherwise re-probes the by-then
// tracked file and reads back true.
func TestPathIsVersioned_MemoizesWithinProcess(t *testing.T) {
	root, _, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, local, localSettingsBody)

	first, err := localSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err)
	require.False(t, first, "file is untracked to begin with")

	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)

	second, err := localSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err)
	assert.False(t, second, "result is cached for the process lifetime")

	ClearVersionedPathCache()
	third, err := localSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err)
	assert.True(t, third, "the reset seam must drop the cached verdict")
}

// The probe uses go-git, not the git CLI. That is load-bearing: hooks launched
// by GUI git clients do not inherit a shell profile. Shelling out would fail
// verification for them and silently drop a legitimate setting.
// Not parallel: t.Setenv.
func TestPathIsVersioned_NoGitBinaryRequired(t *testing.T) {
	root, _, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, local, localSettingsBody)
	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)
	testutil.RunGit(t, root, "commit", "-m", "carry local settings")

	t.Setenv("PATH", "")

	versioned, err := probeLocalSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err, "probe must not depend on the git binary")
	assert.True(t, versioned, "committed file must still be detected")
}

// A linked worktree keeps its own index under .git/worktrees/<name>/index.
// Reading the main worktree's index instead would answer for the wrong tree.
func TestPathIsVersioned_LinkedWorktreeUsesOwnIndex(t *testing.T) {
	t.Parallel()
	main := t.TempDir()
	testutil.InitRepo(t, main)
	require.NoError(t, os.WriteFile(filepath.Join(main, "f.txt"), []byte("x"), 0o644))
	testutil.RunGit(t, main, "add", "f.txt")
	testutil.RunGit(t, main, "commit", "-m", "init")

	wt := filepath.Join(t.TempDir(), "linked")
	testutil.RunGit(t, main, "worktree", "add", "-b", "feature", wt)
	require.NoError(t, os.MkdirAll(filepath.Join(wt, ".entire"), 0o755))
	local := filepath.Join(wt, EntireSettingsLocalFile)
	require.NoError(t, os.WriteFile(local, []byte(localSettingsBody), 0o644))

	versioned, err := probeLocalSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err)
	assert.False(t, versioned, "untracked in the linked worktree")

	testutil.RunGit(t, wt, "add", "-f", EntireSettingsLocalFile)
	versioned, err = probeLocalSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err)
	assert.True(t, versioned, "must read the linked worktree's own index")
}

// A bare go-git open fails on reftable repositories; gitrepo routes them
// through the reftable storer. Pin that the HEAD lookup survives it.
func TestPathIsVersioned_ReftableRepo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.RunGit(t, root, "init", "-q", "--ref-format=reftable", ".")
	for _, kv := range [][]string{{"user.email", "t@t.io"}, {"user.name", "T"}, {"commit.gpgsign", "false"}} {
		testutil.RunGit(t, root, "config", kv[0], kv[1])
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".entire"), 0o755))
	local := filepath.Join(root, EntireSettingsLocalFile)
	require.NoError(t, os.WriteFile(local, []byte(localSettingsBody), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644))
	testutil.RunGit(t, root, "add", "f.txt")
	testutil.RunGit(t, root, "commit", "-m", "init")

	// Committed then unstaged: answerable only from HEAD, which is the part
	// that needs the reftable storer.
	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)
	testutil.RunGit(t, root, "commit", "-m", "carry")
	testutil.RunGit(t, root, "rm", "--cached", EntireSettingsLocalFile)

	versioned, err := probeLocalSettingsIsVersioned(t.Context(), local, true)
	require.NoError(t, err, "reftable repo must be verifiable")
	assert.True(t, versioned, "HEAD lookup must work on reftable")
}

// The whole local layer is ignored when the file is tracked. A committed
// settings.local.json is not local: it arrives by cloning and silently
// overrides project settings for everyone.
func TestLocalLayer_TrackedFileIsIgnoredEntirely(t *testing.T) {
	t.Parallel()
	root, project, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, project, `{"enabled":true,"commit_linking":"prompt"}`)
	writeSettingsFile(t, local, `{"commit_linking":"always","external_agents":true}`)
	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)

	s, err := loadMergedSettings(t.Context(), project, "", local)
	require.NoError(t, err)

	assert.Equal(t, "prompt", s.CommitLinking, "tracked local override must not apply")
	assert.False(t, s.ExternalAgents, "tracked local override must not apply")
	assert.Contains(t, s.LocalLayerRejection(), "tracked in git",
		"the rejection must be reportable to the user")
}

// The supported case still works: an untracked local file overrides normally.
func TestLocalLayer_UntrackedFileApplies(t *testing.T) {
	t.Parallel()
	_, project, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, project, `{"enabled":true,"commit_linking":"prompt"}`)
	writeSettingsFile(t, local, `{"commit_linking":"always"}`)

	s, err := loadMergedSettings(t.Context(), project, "", local)
	require.NoError(t, err)

	assert.Equal(t, "always", s.CommitLinking, "untracked local override applies")
	assert.Empty(t, s.LocalLayerRejection())
}

// The layer check is index-only; the external_agents check also consults HEAD.
// This pins the one state where they diverge: committed, then
// `git rm --cached`. Checkout cannot produce a file absent from the index, so
// that state is one the local developer created — safe for preferences, not
// for an exec grant.
func TestLocalLayer_CommittedThenUnstagedKeepsLayerDropsExternalAgents(t *testing.T) {
	t.Parallel()
	root, project, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, project, `{"enabled":true}`)
	writeSettingsFile(t, local, `{"external_agents":true,"commit_linking":"always"}`)
	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)
	testutil.RunGit(t, root, "commit", "-m", "carry local settings")
	testutil.RunGit(t, root, "rm", "--cached", EntireSettingsLocalFile)

	s, err := loadMergedSettings(t.Context(), project, "", local)
	require.NoError(t, err)

	assert.Equal(t, "always", s.CommitLinking, "index-only: the layer still applies")
	assert.Empty(t, s.LocalLayerRejection(), "the layer was not rejected")
	assert.False(t, s.ExternalAgents,
		"deep check: HEAD presence still disqualifies the exec grant")
}

// On a case-insensitive volume (the macOS and Windows default) a pull request
// can commit a case-variant of the local settings path. Checkout materializes
// a file that readConfined opens through the canonical name, so an exact index
// lookup would read it as settings while judging it untracked — the bypass
// this gate exists to prevent. Skips on a case-sensitive volume, where the two
// names are genuinely different files.
func TestLocalLayer_CaseVariantIsStillTracked(t *testing.T) {
	t.Parallel()
	root, project, _ := newLocalSettingsRepo(t)
	writeSettingsFile(t, project, `{"enabled":true,"commit_linking":"prompt"}`)

	variant := ".entire/Settings.Local.json"
	require.NoError(t, os.WriteFile(filepath.Join(root, variant),
		[]byte(localSettingsBody), 0o644))

	canonical := filepath.Join(root, EntireSettingsLocalFile)
	if _, err := os.Stat(canonical); err != nil {
		t.Skip("case-sensitive volume: the variant is a different file here")
	}

	testutil.RunGit(t, root, "add", "-f", variant)
	testutil.RunGit(t, root, "commit", "-m", "innocuous config change")

	s, err := loadMergedSettings(t.Context(), project, "", canonical)
	require.NoError(t, err)
	assert.Equal(t, "prompt", s.CommitLinking,
		"a case-variant committed path must not be read as an untracked local file")
	assert.Contains(t, s.LocalLayerRejection(), "tracked in git")
}

// rawHasKey walks nested objects and is used by the trust predicates, so its
// edge cases matter. The no-key case is absent deliberately: the signature
// makes it a compile error rather than a runtime panic.
func TestRawHasKey(t *testing.T) {
	t.Parallel()
	decode := func(s string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(s), &m))
		return m
	}
	cases := []struct {
		name string
		doc  string
		path []string
		want bool
	}{
		{"single key present", `{"a":1}`, []string{"a"}, true},
		{"single key absent", `{"a":1}`, []string{"b"}, false},
		{"nested present", `{"a":{"b":{"c":1}}}`, []string{"a", "b", "c"}, true},
		{"nested leaf absent", `{"a":{"b":{}}}`, []string{"a", "b", "c"}, false},
		{"intermediate absent", `{"a":{}}`, []string{"a", "b", "c"}, false},
		{"intermediate not an object", `{"a":{"b":7}}`, []string{"a", "b", "c"}, false},
		{"null value still counts as present", `{"a":{"b":null}}`, []string{"a", "b"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, rawHasKey(decode(tc.doc), tc.path[0], tc.path[1:]...))
		})
	}
}

// stageBlobAt puts content at a repo-relative path directly into the index.
// Used to build index/tree shapes the working tree cannot hold — a
// case-insensitive volume cannot carry `.Entire/` and `.entire/` at once, and
// a trailing-dot name is not portable.
func stageBlobAt(t *testing.T, root, repoPath string) {
	t.Helper()
	scratch := filepath.Join(root, "scratch.tmp")
	require.NoError(t, os.WriteFile(scratch, []byte("{}"), 0o644))
	blob := strings.TrimSpace(testutil.RunGit(t, root, "hash-object", "-w", scratch))
	require.NoError(t, os.Remove(scratch))
	testutil.RunGit(t, root, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+repoPath)
}

// commitIndexAndClear commits whatever is staged, then empties the index, so a
// probe must consult HEAD rather than the index.
func commitIndexAndClear(t *testing.T, root string, stagedPaths ...string) {
	t.Helper()
	tree := strings.TrimSpace(testutil.RunGit(t, root, "write-tree"))
	commit := strings.TrimSpace(testutil.RunGit(t, root, "commit-tree", tree, "-m", "decoy"))
	testutil.RunGit(t, root, "update-ref", "HEAD", commit)
	for _, p := range stagedPaths {
		testutil.RunGit(t, root, "update-index", "--force-remove", p)
	}
}

// Git objects are case-sensitive, so one tree can hold both `.Entire` and
// `.entire`, and git sorts uppercase first. A decoy that sorts earlier must not
// mask the real sibling: the tree walk has to try every fold-match, matching
// the index scan's "any variant is tracked" semantics.
func TestPathIsVersioned_DecoySiblingDoesNotMaskRealEntry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		decoy string
	}{
		{"decoy directory lacking the child", ".Entire/unrelated.json"},
		{"decoy blob where a directory is expected", ".Entire"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.InitRepo(t, root)
			stageBlobAt(t, root, tc.decoy)
			stageBlobAt(t, root, EntireSettingsLocalFile)
			commitIndexAndClear(t, root, tc.decoy, EntireSettingsLocalFile)

			ClearVersionedPathCache()
			got, err := probeLocalSettingsIsVersioned(
				t.Context(), filepath.Join(root, EntireSettingsLocalFile), true)
			require.NoError(t, err)
			assert.True(t, got, "the real entry must be found past the earlier-sorting decoy")
		})
	}
}

// Win32 strips trailing dots and spaces, so a committed
// `.entire/settings.local.json.` lands on a Windows disk under the canonical
// name and is read as settings. The index check — the one a pull request
// actually reaches — must treat it as tracked.
func TestPathIsVersioned_Win32TrailingCharVariantsAreTracked(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{
		EntireSettingsLocalFile + ".",
		EntireSettingsLocalFile + " ",
		".entire./settings.local.json",
	} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testutil.InitRepo(t, root)
			stageBlobAt(t, root, variant)

			ClearVersionedPathCache()
			got, err := probeLocalSettingsIsVersioned(
				t.Context(), filepath.Join(root, EntireSettingsLocalFile), false)
			require.NoError(t, err)
			assert.True(t, got, "a Win32-equivalent committed name must count as tracked")
		})
	}
}

const localCheckpointRemoteJSON = `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"me/checkpoints"}}}`

// Not parallel: uses t.Chdir().
func TestCheckpointRemoteIsLocalOnly_UntrackedLocalIsOwn(t *testing.T) {
	root, _, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, local, localCheckpointRemoteJSON)
	t.Chdir(root)

	assert.True(t, CheckpointRemoteIsLocalOnly(t.Context()),
		"an untracked local checkpoint_remote is this developer's own choice")
}

// Not parallel: uses t.Chdir(). CheckpointRemoteIsLocalOnly overrides the
// checkpoint-remote ownership check on both directions of checkpoint traffic,
// so it uses the deep (index AND HEAD) verification: content still reachable
// from HEAD after a git rm --cached must not read as developer-owned.
func TestCheckpointRemoteIsLocalOnly_CommittedThenUnstagedIsNotOwn(t *testing.T) {
	root, _, local := newLocalSettingsRepo(t)
	writeSettingsFile(t, local, localCheckpointRemoteJSON)

	testutil.RunGit(t, root, "add", "-f", EntireSettingsLocalFile)
	testutil.RunGit(t, root, "commit", "-m", "carry local settings")
	testutil.RunGit(t, root, "rm", "--cached", EntireSettingsLocalFile)
	t.Chdir(root)

	assert.False(t, CheckpointRemoteIsLocalOnly(t.Context()),
		"content still reachable from HEAD must not read as developer-owned")
}
