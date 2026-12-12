package checkpoint

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/gitrepo"

	"github.com/go-git/go-git/v6"
	gitfilesystem "github.com/go-git/go-git/v6/storage/filesystem"
)

// repositoryRoot is the directory git commands for repo run in: the worktree
// root, or the git directory itself for a bare repository (the personal
// checkpoint store, see OpenRefsStoreAt).
func repositoryRoot(repo *git.Repository) (string, error) {
	root, _, err := repositoryRootAndBare(repo)
	return root, err
}

func repositoryRootAndBare(repo *git.Repository) (root string, bare bool, err error) {
	worktree, err := repo.Worktree()
	if errors.Is(err, git.ErrIsBareRepository) {
		dir, dirErr := bareRepositoryDir(repo)
		return dir, true, dirErr
	}
	if err != nil {
		return "", false, fmt.Errorf("open worktree: %w", err)
	}
	worktreeRoot := worktree.Filesystem().Root()
	if worktreeRoot == "" {
		return "", false, errors.New("repository worktree filesystem has no root path")
	}
	return worktreeRoot, false, nil
}

// bareRepositoryDir is a bare repository's git directory, from its storage.
func bareRepositoryDir(repo *git.Repository) (string, error) {
	storage, ok := repo.Storer.(*gitfilesystem.Storage)
	if !ok {
		return "", errors.New("bare repository has no filesystem storage")
	}
	dir := storage.Filesystem().Root()
	if dir == "" {
		return "", errors.New("bare repository storage has no root path")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve bare repository directory: %w", err)
	}
	return abs, nil
}

func repositoryDirs(repo *git.Repository) (worktreeRoot, commonDir string, err error) {
	worktreeRoot, bare, err := repositoryRootAndBare(repo)
	if err != nil {
		return "", "", err
	}
	if bare {
		// A bare repository is its own common directory.
		return worktreeRoot, worktreeRoot, nil
	}
	metadata, err := gitrepo.ResolveWorktreeMetadata(worktreeRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve repository metadata: %w", err)
	}
	return worktreeRoot, metadata.CommonDir, nil
}

// RepositoryRoot returns the directory git commands for repo run in: the
// worktree root, or the git directory itself for a bare repository.
func RepositoryRoot(repo *git.Repository) (string, error) {
	return repositoryRoot(repo)
}

// RepositoryCommonDir returns repo's git common dir, shared by every worktree
// of the clone.
func RepositoryCommonDir(repo *git.Repository) (string, error) {
	_, commonDir, err := repositoryDirs(repo)
	return commonDir, err
}
