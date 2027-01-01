package strategy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

func TestInstallGitHook_TrackedHookStaysInPlace(t *testing.T) {
	for _, newline := range []struct{ name, value string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(newline.name, func(t *testing.T) {
			repo, hook := initTrackedHooksTestRepo(t)
			shebang := "#!/bin/sh" + newline.value
			project := "echo project hook" + newline.value
			original := shebang + project
			const mode = 0o751
			require.NoError(t, os.WriteFile(hook, []byte(original), mode))
			require.NoError(t, os.Chmod(hook, mode))
			commitTrackedHooks(t, repo, prePushHook)

			_, err := InstallGitHook(t.Context(), true, false)
			require.NoError(t, err)
			require.NoFileExists(t, hook+backupSuffix)
			installed, err := os.ReadFile(hook)
			require.NoError(t, err)
			body := strings.TrimPrefix(string(installed), shebang)
			require.NotEqual(t, string(installed), body)
			require.Contains(t, body, "entire hooks git pre-push")
			require.True(t, strings.HasSuffix(body, project))
			if newline.value == "\r\n" {
				require.NotContains(t, strings.ReplaceAll(body, "\r\n", ""), "\n")
			}
			if runtime.GOOS != "windows" {
				info, err := os.Stat(hook)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(mode), info.Mode().Perm())
			}

			count, err := InstallGitHook(t.Context(), true, false)
			require.NoError(t, err)
			require.Zero(t, count)

			firstEdit := "# comment added before the block" + newline.value
			lastEdit := "# comment added after the block" + newline.value
			require.NoError(t, os.WriteFile(hook, []byte(shebang+firstEdit+body+lastEdit), mode))
			_, err = RemoveGitHook(t.Context())
			require.NoError(t, err)
			removed, err := os.ReadFile(hook)
			require.NoError(t, err)
			require.Equal(t, shebang+firstEdit+project+lastEdit, string(removed))
		})
	}
}

func TestInstallGitHook_TrackedUnsupportedHookIsUntouched(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		name := "non-shell"
		if symlink {
			name = "symlink"
		}
		t.Run(name, func(t *testing.T) {
			if symlink {
				testutil.SkipWithoutSymlinks(t)
			}
			repo, hook := initTrackedHooksTestRepo(t)
			original := "#!/usr/bin/env python3\nprint('project')\n"
			target := hook
			if symlink {
				target += ".target"
				original = "#!/bin/sh\necho project\n"
				require.NoError(t, os.Symlink(filepath.Base(target), hook))
			}
			require.NoError(t, os.WriteFile(target, []byte(original), 0o755))
			commitTrackedHooks(t, repo, prePushHook)

			_, err := InstallGitHook(t.Context(), true, false)
			require.NoError(t, err)
			require.NoFileExists(t, hook+backupSuffix)
			if symlink {
				link, err := os.Readlink(hook)
				require.NoError(t, err)
				require.Equal(t, filepath.Base(target), link)
			}
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, original, string(data))
		})
	}
}

func TestInstallGitHook_GitignoredHookStillChains(t *testing.T) {
	repo, hook := initTrackedHooksTestRepo(t)
	testutil.WriteFile(t, repo, ".gitignore", "/githooks/\n")
	testutil.RunGit(t, repo, "config", "core.hooksPath", "githooks")
	original := "#!/bin/sh\necho project\n"
	require.NoError(t, os.WriteFile(hook, []byte(original), 0o755))
	_, err := InstallGitHook(t.Context(), true, false)
	require.NoError(t, err)
	backup, err := os.ReadFile(hook + backupSuffix)
	require.NoError(t, err)
	require.Equal(t, original, string(backup))
	wrapper, err := os.ReadFile(hook)
	require.NoError(t, err)
	require.Contains(t, string(wrapper), chainComment)
}

func TestInstallGitHook_TrackedHooksRunInClone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a Unix PATH with standard shell tools")
	}
	repo, hook := initTrackedHooksTestRepo(t)
	project := "#!/bin/sh\nprintf 'project %s\\n' \"$1\"\ncat\n"
	require.NoError(t, os.WriteFile(hook, []byte(project), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(hook), postRewriteHook), []byte(project), 0o755))
	commitTrackedHooks(t, repo, prePushHook, postRewriteHook)
	_, err := InstallGitHook(t.Context(), true, false)
	require.NoError(t, err)
	commitTrackedHooks(t, repo, prePushHook, postRewriteHook)

	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, repo, "clone", "--local", repo, clone)
	binDir := t.TempDir()
	stub := "#!/bin/sh\nprintf 'entire %s\\n' \"$4\"\ncat\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "entire"), []byte(stub), 0o755))
	for _, name := range []string{prePushHook, postRewriteHook} {
		cmd := execx.NonInteractive(t.Context(), requireShell(t), filepath.Join(clone, "githooks", name), "test-arg")
		cmd.Dir = clone
		cmd.Env = envWithPath(binDir + ":/usr/bin:/bin")
		cmd.Stdin = strings.NewReader("refs\n")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Equal(t, "entire test-arg\nrefs\nproject test-arg\nrefs\n", string(out), name)
	}
}

func initTrackedHooksTestRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	testutil.RunGit(t, repo, "config", "core.autocrlf", "false")
	clearGlobalHooksPath(t, repo)
	hooks := filepath.Join(repo, "githooks")
	require.NoError(t, os.Mkdir(hooks, 0o755))
	return repo, filepath.Join(hooks, prePushHook)
}

func commitTrackedHooks(t *testing.T, repo string, hooks ...string) {
	t.Helper()
	args := []string{"add", "--"}
	for _, name := range hooks {
		args = append(args, "githooks/"+name)
	}
	testutil.RunGit(t, repo, args...)
	testutil.RunGit(t, repo, "-c", "core.hooksPath=.git/hooks", "commit", "-m", "Update project hooks")
	testutil.RunGit(t, repo, "config", "core.hooksPath", "githooks")
}
