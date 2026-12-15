package checkpoint

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"weak"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// countingRefStorer counts the ref reads a lookup makes.
type countingRefStorer struct {
	storage.Storer

	reads int
}

func (c *countingRefStorer) Reference(name plumbing.ReferenceName) (*plumbing.Reference, error) {
	c.reads++
	return c.Storer.Reference(name)
}

// shardSpellingRepo is a repository with core.ignorecase set to ignoreCase and
// two commits, the second a child of the first.
func shardSpellingRepo(t *testing.T, ignoreCase string) (dir, earlier, later string) {
	t.Helper()
	dir = t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "config", "core.ignorecase", ignoreCase)
	testutil.RunGit(t, dir, "commit", "--allow-empty", "-m", "earlier")
	earlier = testutil.RunGit(t, dir, "rev-parse", "HEAD")[:40]
	testutil.RunGit(t, dir, "commit", "--allow-empty", "-m", "later")
	later = testutil.RunGit(t, dir, "rev-parse", "HEAD")[:40]
	return dir, earlier, later
}

func openCountingRepo(t *testing.T, dir string) (*git.Repository, *countingRefStorer) {
	t.Helper()
	plain, err := git.PlainOpen(dir)
	require.NoError(t, err)
	counting := &countingRefStorer{Storer: plain.Storer}
	repo, err := git.Open(counting, nil)
	require.NoError(t, err)
	return repo, counting
}

// SpellingTips maps each distinct tip to the spelling that holds it, asked by
// either name. It reads both even where git recorded a case-sensitive
// filesystem: a caller that must not miss a version of the checkpoint cannot
// rely on that setting.
func TestSpellingTips(t *testing.T) {
	t.Parallel()
	canonical := mustRefName(t, foldableULID)
	folded, ok := FoldedRefName(foldableULID)
	require.True(t, ok)

	t.Run("both spellings", func(t *testing.T) {
		t.Parallel()
		dir, earlier, later := shardSpellingRepo(t, "false")
		testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
		testutil.RunGit(t, dir, "pack-refs", "--all")
		testutil.RunGit(t, dir, "update-ref", folded.String(), later)
		testutil.RunGit(t, dir, "pack-refs", "--all")
		repo, err := git.PlainOpen(dir)
		require.NoError(t, err)

		want := map[plumbing.Hash]plumbing.ReferenceName{plumbing.NewHash(earlier): canonical, plumbing.NewHash(later): folded}
		assert.Equal(t, want, SpellingTips(repo, nil, canonical))
		assert.Equal(t, want, SpellingTips(repo, nil, folded))
	})

	t.Run("other spelling only", func(t *testing.T) {
		t.Parallel()
		dir, earlier, _ := shardSpellingRepo(t, "false")
		testutil.RunGit(t, dir, "update-ref", folded.String(), earlier)
		testutil.RunGit(t, dir, "pack-refs", "--all")
		repo, err := git.PlainOpen(dir)
		require.NoError(t, err)

		assert.Equal(t, map[plumbing.Hash]plumbing.ReferenceName{plumbing.NewHash(earlier): folded}, SpellingTips(repo, nil, canonical))
	})

	// On a case-insensitive filesystem both names resolve to one loose ref,
	// reported under the name asked for.
	t.Run("one loose ref", func(t *testing.T) {
		t.Parallel()
		dir, earlier, _ := shardSpellingRepo(t, "false")
		testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
		repo, err := git.PlainOpen(dir)
		require.NoError(t, err)

		assert.Equal(t, map[plumbing.Hash]plumbing.ReferenceName{plumbing.NewHash(earlier): canonical}, SpellingTips(repo, nil, canonical))
	})

	// On a case-insensitive filesystem a lookup of the unlisted spelling opens
	// the listed spelling's loose file. Both names resolving to one tip stands
	// in for that on any filesystem.
	t.Run("listed spelling holds a shared tip", func(t *testing.T) {
		t.Parallel()
		dir, earlier, _ := shardSpellingRepo(t, "true")
		testutil.RunGit(t, dir, "update-ref", folded.String(), earlier)
		testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
		repo, err := git.PlainOpen(dir)
		require.NoError(t, err)
		tip := plumbing.NewHash(earlier)

		got := SpellingTips(repo, map[plumbing.ReferenceName]plumbing.Hash{folded: tip}, canonical)

		assert.Equal(t, map[plumbing.Hash]plumbing.ReferenceName{tip: folded}, got, "the listing names the spelling git shows")
	})

	t.Run("neither spelling", func(t *testing.T) {
		t.Parallel()
		dir, _, _ := shardSpellingRepo(t, "false")
		repo, err := git.PlainOpen(dir)
		require.NoError(t, err)

		assert.Empty(t, SpellingTips(repo, nil, canonical))
	})

	t.Run("listed tips", func(t *testing.T) {
		t.Parallel()
		dir, earlier, _ := shardSpellingRepo(t, "false")
		testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
		testutil.RunGit(t, dir, "pack-refs", "--all")
		repo, err := git.PlainOpen(dir)
		require.NoError(t, err)
		listedTip := plumbing.NewHash("1111111111111111111111111111111111111111")

		got := SpellingTips(repo, map[plumbing.ReferenceName]plumbing.Hash{canonical: listedTip}, canonical)

		assert.Equal(t, map[plumbing.Hash]plumbing.ReferenceName{listedTip: canonical}, got, "a listed tip is used as it is")
	})
}

// Splits only form on a case-insensitive filesystem, where git sets
// core.ignorecase. Elsewhere a lookup whose canonical name resolves reads one
// ref, not two.
func TestStoredRef_CaseSensitiveRepoReadsOneSpelling(t *testing.T) {
	t.Parallel()
	dir, earlier, later := shardSpellingRepo(t, "false")
	canonical := mustRefName(t, foldableULID)
	folded, ok := FoldedRefName(foldableULID)
	require.True(t, ok)
	// Packed in between, so each spelling is its own entry on any filesystem.
	testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
	testutil.RunGit(t, dir, "pack-refs", "--all")
	testutil.RunGit(t, dir, "update-ref", folded.String(), later)
	testutil.RunGit(t, dir, "pack-refs", "--all")
	repo, counting := openCountingRepo(t, dir)
	counting.reads = 0 // opening the repository reads refs of its own

	name, tip, err := StoredRef(repo, nil, canonical)
	require.NoError(t, err)

	assert.Equal(t, canonical, name)
	assert.Equal(t, plumbing.NewHash(earlier), tip)
	assert.Equal(t, 1, counting.reads, "a case-sensitive repository reads the canonical name only")
}

// A ref stored only under the other spelling still resolves in a
// case-sensitive repository, for one copied from a case-insensitive one.
func TestStoredRef_CaseSensitiveRepoFindsTheOtherSpellingAlone(t *testing.T) {
	t.Parallel()
	dir, earlier, _ := shardSpellingRepo(t, "false")
	canonical := mustRefName(t, foldableULID)
	folded, ok := FoldedRefName(foldableULID)
	require.True(t, ok)
	testutil.RunGit(t, dir, "update-ref", folded.String(), earlier)
	testutil.RunGit(t, dir, "pack-refs", "--all")
	repo, _ := openCountingRepo(t, dir)

	name, tip, err := StoredRef(repo, nil, canonical)
	require.NoError(t, err)

	assert.Equal(t, folded, name)
	assert.Equal(t, plumbing.NewHash(earlier), tip)
}

// Where splits form, both spellings are still read and the later version wins.
func TestStoredRef_CaseInsensitiveRepoUsesTheLaterVersion(t *testing.T) {
	t.Parallel()
	dir, earlier, later := shardSpellingRepo(t, "true")
	canonical := mustRefName(t, foldableULID)
	folded, ok := FoldedRefName(foldableULID)
	require.True(t, ok)
	testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
	testutil.RunGit(t, dir, "pack-refs", "--all")
	testutil.RunGit(t, dir, "update-ref", folded.String(), later)
	testutil.RunGit(t, dir, "pack-refs", "--all")
	repo, _ := openCountingRepo(t, dir)

	name, tip, err := StoredRef(repo, nil, canonical)
	require.NoError(t, err)

	assert.Equal(t, folded, name)
	assert.Equal(t, plumbing.NewHash(later), tip)
}

// On a case-insensitive disk a loose ref answers a lookup under either
// spelling, so a packed entry under the other spelling is never read by name,
// even when it is the later version. StoredRef resolves what git resolves,
// with or without a listing of the refs: git compares and swaps a ref update
// against the loose ref, so picking the hidden packed entry would make every
// write to the checkpoint conflict.
//
// Named for the Windows CI job, which runs on a case-insensitive disk; on a
// case-sensitive one the loose ref hides nothing and the test skips.
func TestStoredRef_LooseRefHidesAPackedLaterVersionOnWindowsAndMacOS(t *testing.T) {
	t.Parallel()
	dir, earlier, later := shardSpellingRepo(t, "true")
	canonical := mustRefName(t, foldableULID)
	folded, ok := FoldedRefName(foldableULID)
	require.True(t, ok)
	testutil.RunGit(t, dir, "update-ref", canonical.String(), later)
	testutil.RunGit(t, dir, "pack-refs", "--all")
	testutil.RunGit(t, dir, "update-ref", folded.String(), earlier)
	// for-each-ref, not rev-parse: it lists the packed entry the loose ref hides.
	listed := testutil.RunGit(t, dir, "for-each-ref", "--format=%(objectname) %(refname)", CheckpointRefPrefix)
	require.Contains(t, listed, later+" "+canonical.String(), "the packed later version must survive")
	if !strings.HasPrefix(testutil.RunGit(t, dir, "rev-parse", canonical.String()), earlier) {
		t.Skip("the filesystem does not fold case, so the loose ref hides nothing")
	}
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)

	// A listing names the loose ref and the packed entry it hides separately.
	refs, err := repo.References()
	require.NoError(t, err)
	walked := map[plumbing.ReferenceName]plumbing.Hash{}
	require.NoError(t, refs.ForEach(func(ref *plumbing.Reference) error {
		if strings.HasPrefix(ref.Name().String(), CheckpointRefPrefix) {
			walked[ref.Name()] = ref.Hash()
		}
		return nil
	}))
	require.Len(t, walked, 2, "precondition: the listing holds both spellings")

	for _, listing := range []map[plumbing.ReferenceName]plumbing.Hash{nil, walked} {
		for _, asked := range []plumbing.ReferenceName{canonical, folded} {
			name, tip, err := StoredRef(repo, listing, asked)
			require.NoError(t, err)

			assert.Equal(t, asked, name, "listed %t", listing != nil)
			assert.Equal(t, plumbing.NewHash(earlier), tip, "asked as %s, listed %t", asked, listing != nil)
		}
	}

	// Normalizing lists refs with git, so it sees the packed entry and keeps the
	// later version under the lowercase spelling.
	result, err := NormalizeShardSpelling(t.Context(), repo)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Renamed)
	assert.Equal(t, folded.String()+" "+later+"\n",
		testutil.RunGit(t, dir, "for-each-ref", "--format=%(refname) %(objectname)", CheckpointRefPrefix))
	for _, asked := range []plumbing.ReferenceName{canonical, folded} {
		_, tip, err := StoredRef(repo, nil, asked)
		require.NoError(t, err)
		assert.Equal(t, plumbing.NewHash(later), tip, "asked as %s after normalizing", asked)
	}
}

// configCountingStorer counts config reads on a filesystem storage.
type configCountingStorer struct {
	*filesystem.Storage

	configReads int
}

func (c *configCountingStorer) Config() (*config.Config, error) {
	c.configReads++
	return c.Storage.Config()
}

func openConfigCountingRepo(t *testing.T, dir string) (*git.Repository, *configCountingStorer) {
	t.Helper()
	plain, err := git.PlainOpen(dir)
	require.NoError(t, err)
	fsStorage, ok := plain.Storer.(*filesystem.Storage)
	require.True(t, ok)
	counting := &configCountingStorer{Storage: fsStorage}
	repo, err := git.Open(counting, nil)
	require.NoError(t, err)
	return repo, counting
}

// The setting is read once per repository directory, not once per opened
// repository: commands open the same repository many times.
func TestFoldsCase_ReadsTheConfigOncePerRepository(t *testing.T) {
	t.Parallel()
	dir, _, _ := shardSpellingRepo(t, "true")
	first, _ := openConfigCountingRepo(t, dir)
	second, counting := openConfigCountingRepo(t, dir)
	counting.configReads = 0 // opening the repository reads its config

	assert.True(t, foldsCase(first))
	assert.True(t, foldsCase(second))
	assert.Zero(t, counting.configReads, "a second opening of the same repository reuses the setting")
}

// A changed setting is read again rather than served from the cache.
func TestFoldsCase_RereadsAChangedSetting(t *testing.T) {
	t.Parallel()
	dir, _, _ := shardSpellingRepo(t, "false")
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	require.False(t, foldsCase(repo))

	testutil.RunGit(t, dir, "config", "core.ignorecase", "true")

	assert.True(t, foldsCase(repo))
}

// With the worktreeConfig extension and a config.worktree file, go-git merges
// the two configs into one without its raw sections. The setting must still be
// read from the repository config rather than crash or be guessed.
func TestFoldsCase_ReadsTheSettingWithAWorktreeConfig(t *testing.T) {
	t.Parallel()
	for _, ignoreCase := range []string{"true", "false"} {
		t.Run(ignoreCase, func(t *testing.T) {
			t.Parallel()
			dir, _, _ := shardSpellingRepo(t, ignoreCase)
			testutil.RunGit(t, dir, "config", "extensions.worktreeConfig", "true")
			testutil.RunGit(t, dir, "config", "--worktree", "core.sparseCheckout", "true")
			repo, err := git.PlainOpen(dir)
			require.NoError(t, err)

			assert.Equal(t, ignoreCase == "true", foldsCase(repo))
		})
	}
}

// A linked worktree with its own config.worktree, opened as commands open it,
// reads the setting from the shared config of the main repository.
func TestFoldsCase_ReadsTheSettingInALinkedWorktree(t *testing.T) {
	t.Parallel()
	for _, ignoreCase := range []string{"true", "false"} {
		t.Run(ignoreCase, func(t *testing.T) {
			t.Parallel()
			dir, _, _ := shardSpellingRepo(t, ignoreCase)
			testutil.RunGit(t, dir, "config", "extensions.worktreeConfig", "true")
			linked := filepath.Join(t.TempDir(), "linked")
			testutil.RunGit(t, dir, "worktree", "add", "-b", "linked", linked)
			testutil.RunGit(t, linked, "config", "--worktree", "core.sparseCheckout", "true")
			repo, err := gitrepo.OpenPath(linked)
			require.NoError(t, err)
			t.Cleanup(func() { _ = repo.Close() })

			assert.Equal(t, ignoreCase == "true", foldsCase(repo))
		})
	}
}

// A storer without a filesystem can only read the merged config, which has no
// raw sections in a worktreeConfig repository. The setting is then unknown, so
// both spellings are read even though the repository does not fold case.
func TestStoredRef_WorktreeConfigWithoutFilesystemReadsBothSpellings(t *testing.T) {
	t.Parallel()
	dir, earlier, _ := shardSpellingRepo(t, "false")
	testutil.RunGit(t, dir, "config", "extensions.worktreeConfig", "true")
	testutil.RunGit(t, dir, "config", "--worktree", "core.sparseCheckout", "true")
	canonical := mustRefName(t, foldableULID)
	testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
	repo, counting := openCountingRepo(t, dir)
	counting.reads = 0 // opening the repository reads refs of its own

	name, tip, err := StoredRef(repo, nil, canonical)
	require.NoError(t, err)

	assert.Equal(t, canonical, name)
	assert.Equal(t, plumbing.NewHash(earlier), tip)
	assert.Equal(t, 2, counting.reads, "an unknown setting reads both spellings")
}

// Looking up a checkpoint must not keep its repository in memory.
func TestStoredRef_DoesNotKeepTheRepositoryAlive(t *testing.T) {
	t.Parallel()
	dir, earlier, _ := shardSpellingRepo(t, "false")
	canonical := mustRefName(t, foldableULID)
	testutil.RunGit(t, dir, "update-ref", canonical.String(), earlier)
	repo, err := git.PlainOpen(dir)
	require.NoError(t, err)
	_, _, err = StoredRef(repo, nil, canonical)
	require.NoError(t, err)
	collected := weak.Make(repo)

	repo = nil //nolint:ineffassign,wastedassign // drops the last strong reference
	runtime.GC()
	runtime.GC()

	assert.Nil(t, collected.Value(), "the repository must be collectable after a lookup")
}

// A write from a linked worktree whose repository uses per-worktree config,
// the layout bare-clone workflows create, picks its shard spelling from the
// common config's core.ignorecase.
func TestRefsWrite_LinkedWorktreeWithWorktreeConfigUsesTheCommonSetting(t *testing.T) {
	t.Parallel()
	for _, ignoreCase := range []string{"true", "false"} {
		t.Run("ignorecase="+ignoreCase, func(t *testing.T) {
			t.Parallel()
			main := t.TempDir()
			testutil.InitRepo(t, main)
			testutil.RunGit(t, main, "commit", "--allow-empty", "-m", "init")
			testutil.RunGit(t, main, "config", "core.ignorecase", ignoreCase)
			testutil.RunGit(t, main, "config", "extensions.worktreeConfig", "true")
			linked := filepath.Join(t.TempDir(), "linked")
			testutil.RunGit(t, main, "worktree", "add", "-q", "-b", "linked", linked)
			testutil.RunGit(t, linked, "config", "--worktree", "user.name", "Worktree User")

			repo, err := gitrepo.OpenPath(linked)
			require.NoError(t, err)
			defer repo.Close()

			assert.Equal(t, ignoreCase == "true", foldsCase(repo))
			store := newGitRefsStore(repo)
			refsWrite(t, store, foldableULID, "sess-1", "transcript")
			want := mustRefName(t, foldableULID).String()
			if ignoreCase == "true" {
				want = "refs/entire/checkpoints/6b/" + foldableULID.String()
			}
			assert.Equal(t, want+"\n", testutil.RunGit(t, linked, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix))
		})
	}
}

// Reftable stores refs in tables under their exact names, never as files, so
// nothing folds even where git recorded a case-insensitive filesystem, and refs
// keep their canonical names.
func TestFoldsCase_ReftableRepositoryNeverFolds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.RunGit(t, dir, "init", "-q", "--ref-format=reftable")
	testutil.RunGit(t, dir, "config", "core.ignorecase", "true")

	repo, err := gitrepo.OpenPath(dir)
	require.NoError(t, err)
	defer repo.Close()

	assert.False(t, foldsCase(repo))
}
