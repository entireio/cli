package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// newCloneSource builds a repository with a default branch, a second branch, a
// tag and an orphan checkpoints branch, and returns its path and the
// checkpoints tip.
func newCloneSource(t *testing.T) (string, string) {
	t.Helper()
	src := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		return testutil.RunGit(t, src, append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	}
	git("init", "--quiet", "--initial-branch=main")
	git("commit", "--quiet", "--allow-empty", "-m", "first")
	git("branch", "feature")
	git("tag", "v1")
	git("checkout", "--quiet", "--orphan", paths.MetadataBranchName)
	testutil.WriteFile(t, src, "checkpoint.json", "{}")
	git("add", "checkpoint.json")
	git("commit", "--quiet", "-m", "checkpoint")
	tip := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("checkout", "--quiet", "main")
	return src, tip
}

func newGitCloneIOCmd() (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{}
	var stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&stderr)
	return cmd, &stderr
}

func gitQuery(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	c := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

func TestRunGitClone_LeavesOutCheckpointsBranch(t *testing.T) {
	t.Parallel()
	src, checkpointTip := newCloneSource(t)
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, stderr := newGitCloneIOCmd()

	require.NoError(t, runGitClone(t.Context(), cmd, src, dst))
	assert.NotContains(t, stderr.String(), "[new branch]", "a clone does not list each fetched ref")

	refs, err := gitQuery(t, dst, "for-each-ref", "--format=%(refname)")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"refs/heads/main",
		"refs/remotes/origin/HEAD",
		"refs/remotes/origin/main",
		"refs/remotes/origin/feature",
		"refs/tags/v1",
	}, strings.Split(refs, "\n"))

	_, err = gitQuery(t, dst, "cat-file", "-e", checkpointTip)
	require.Error(t, err, "the checkpoints branch's objects must not be fetched")

	head, err := gitQuery(t, dst, "symbolic-ref", "--short", "HEAD")
	require.NoError(t, err)
	assert.Equal(t, "main", head)
	merge, err := gitQuery(t, dst, "config", "branch.main.merge")
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/main", merge)

	fetchSpecs, err := gitQuery(t, dst, "config", "--get-all", "remote.origin.fetch")
	require.NoError(t, err)
	assert.Contains(t, strings.Split(fetchSpecs, "\n"), "^refs/heads/"+paths.MetadataBranchName)

	// Entire's own checkpoint fetch names the branch explicitly, which the
	// negative refspec must not block.
	testutil.RunGit(t, dst, "fetch", "--quiet", "--no-write-fetch-head", "origin",
		"+refs/heads/"+paths.MetadataBranchName+":refs/remotes/origin/"+paths.MetadataBranchName)
	_, err = gitQuery(t, dst, "cat-file", "-e", checkpointTip)
	require.NoError(t, err)
}

func TestRunGitClone_EmptyRemoteAdoptsUnbornBranch(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	testutil.RunGit(t, src, "init", "--quiet", "--initial-branch=trunk")
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, stderr := newGitCloneIOCmd()

	require.NoError(t, runGitClone(t.Context(), cmd, src, dst))
	assert.Contains(t, stderr.String(), "You appear to have cloned an empty repository")

	head, err := gitQuery(t, dst, "symbolic-ref", "HEAD")
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/trunk", head)
	merge, err := gitQuery(t, dst, "config", "branch.trunk.merge")
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/trunk", merge)
	fetchSpecs, err := gitQuery(t, dst, "config", "--get-all", "remote.origin.fetch")
	require.NoError(t, err)
	assert.Contains(t, strings.Split(fetchSpecs, "\n"), cloneExcludedRefspec)
}

func TestRunGitClone_RemoteWithOnlyCheckpointsBranch(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		return testutil.RunGit(t, src, append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	}
	git("init", "--quiet", "--initial-branch="+paths.MetadataBranchName)
	git("commit", "--quiet", "--allow-empty", "-m", "checkpoint")
	checkpointTip := strings.TrimSpace(git("rev-parse", "HEAD"))
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, stderr := newGitCloneIOCmd()

	require.NoError(t, runGitClone(t.Context(), cmd, src, dst))
	assert.Contains(t, stderr.String(), "nothing was checked out")

	_, err := gitQuery(t, dst, "cat-file", "-e", checkpointTip)
	require.Error(t, err, "the checkpoints branch must not be fetched")
	refs, err := gitQuery(t, dst, "for-each-ref", "--format=%(refname)")
	require.NoError(t, err)
	assert.Empty(t, refs)
	fetchSpecs, err := gitQuery(t, dst, "config", "--get-all", "remote.origin.fetch")
	require.NoError(t, err)
	assert.Contains(t, strings.Split(fetchSpecs, "\n"), cloneExcludedRefspec)
}

func TestRunGitClone_SHA256Remote(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		testutil.RunGit(t, src, append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	}
	git("init", "--quiet", "--object-format=sha256", "--initial-branch=main")
	git("commit", "--quiet", "--allow-empty", "-m", "first")
	git("branch", paths.MetadataBranchName)
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, _ := newGitCloneIOCmd()

	require.NoError(t, runGitClone(t.Context(), cmd, src, dst))

	format, err := gitQuery(t, dst, "rev-parse", "--show-object-format")
	require.NoError(t, err)
	assert.Equal(t, "sha256", format)
	refs, err := gitQuery(t, dst, "for-each-ref", "--format=%(refname)")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"refs/heads/main", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"}, strings.Split(refs, "\n"))
}

func TestRunGitClone_EmptySHA256RemoteMatchesGitClone(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	testutil.RunGit(t, src, "init", "--quiet", "--bare", "--object-format=sha256", "--initial-branch=trunk")
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, _ := newGitCloneIOCmd()

	require.NoError(t, runGitClone(t.Context(), cmd, src, dst))

	native := filepath.Join(t.TempDir(), "native")
	testutil.RunGit(t, t.TempDir(), "clone", "--quiet", "--", src, native)
	for _, args := range [][]string{
		{"rev-parse", "--show-object-format"},
		{"symbolic-ref", "--short", "HEAD"},
	} {
		want, err := gitQuery(t, native, args...)
		require.NoError(t, err)
		got, err := gitQuery(t, dst, args...)
		require.NoError(t, err)
		assert.Equal(t, want, got, "git %s differs from a native git clone", strings.Join(args, " "))
	}
}

func TestRunGitClone_RemoteDefaultIsCheckpointsBranch(t *testing.T) {
	t.Parallel()
	src, _ := newCloneSource(t)
	testutil.RunGit(t, src, "symbolic-ref", "HEAD", "refs/heads/"+paths.MetadataBranchName)
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, stderr := newGitCloneIOCmd()

	require.NoError(t, runGitClone(t.Context(), cmd, src, dst))

	assert.Contains(t, stderr.String(), "default branch is "+paths.MetadataBranchName)
	refs, err := gitQuery(t, dst, "for-each-ref", "--format=%(refname)")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"refs/remotes/origin/main", "refs/remotes/origin/feature", "refs/tags/v1"}, strings.Split(refs, "\n"))
	_, err = gitQuery(t, dst, "rev-parse", "--verify", "-q", "HEAD")
	require.Error(t, err, "nothing is checked out")
}

func TestDefaultBranchOf(t *testing.T) {
	t.Parallel()
	oid := strings.Repeat("a", 40)
	tests := map[string]struct {
		listing string
		want    string
	}{
		"symref":        {"ref: refs/heads/trunk\tHEAD\n" + oid + "\tHEAD", "trunk"},
		"nested branch": {"ref: refs/heads/" + paths.MetadataBranchName + "\tHEAD", paths.MetadataBranchName},
		"no symref":     {oid + "\tHEAD", ""},
		"detached":      {"ref: " + oid + "\tHEAD", ""},
		"other symref":  {"ref: refs/heads/main\trefs/remotes/x/HEAD", ""},
		"empty listing": {"", ""},
		"not a symref":  {"refs/heads/main\tHEAD", ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, defaultBranchOf(tt.listing))
		})
	}
}

func TestCloneGit_CheckoutLateCommitReportsGitFailures(t *testing.T) {
	t.Parallel()
	cmd, _ := newGitCloneIOCmd()
	g := cloneGit{ctx: t.Context(), cmd: cmd, dir: filepath.Join(t.TempDir(), "missing")}

	require.ErrorContains(t, g.checkoutLateCommit(), "could not read its HEAD")
}

// Git before 2.48 does not record origin/HEAD during a fetch, so the clone
// asks the remote for it. Removing the ref forces that path on any git.
func TestCloneGit_CheckoutWithoutRecordedRemoteHead(t *testing.T) {
	t.Parallel()
	src, _ := newCloneSource(t)
	dst := filepath.Join(t.TempDir(), "dst")
	cmd, _ := newGitCloneIOCmd()
	g := cloneGit{ctx: t.Context(), cmd: cmd, dir: dst}

	require.NoError(t, g.initAndFetch(src, ""))
	testutil.RunGit(t, dst, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	require.NoError(t, g.checkoutDefaultBranch())

	head, err := gitQuery(t, dst, "symbolic-ref", "--short", "HEAD")
	require.NoError(t, err)
	assert.Equal(t, "main", head)
}

func TestRunGitClone_RedactsCredentials(t *testing.T) {
	t.Parallel()
	cmd, stderr := newGitCloneIOCmd()
	cloneURL := "file://user:s3cr3t@localhost" + filepath.ToSlash(filepath.Join(t.TempDir(), "missing"))

	err := runGitClone(t.Context(), cmd, cloneURL, filepath.Join(t.TempDir(), "dst"))
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "Cloning file://localhost")
	assert.NotContains(t, stderr.String(), "s3cr3t")
	assert.NotContains(t, err.Error(), "s3cr3t")

	_, err = cloneTargetDir("entire://user:s3cr3t@host/et/a/%zz")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr3t")
}

func TestCheckCloneGitVersion(t *testing.T) {
	t.Parallel()
	for version, wantErr := range map[string]bool{
		"2.39.0":                 false,
		"2.39.3 (Apple Git-146)": false,
		"2.56.1":                 false,
		"3.0.0":                  false,
		"2.38.5":                 true,
		"2.34.1":                 true,
		"1.9.9":                  true,
		"":                       false,
		"not a version":          false,
	} {
		err := checkCloneGitVersion(version)
		if wantErr {
			assert.Errorf(t, err, "version %q", version)
		} else {
			assert.NoErrorf(t, err, "version %q", version)
		}
	}
}

func TestRefUpdateFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		chunks []string
		want   string
	}{
		{
			name: "drops the ref-update summary",
			chunks: []string{
				"From entire://host/et/a/b\n",
				" * [new branch]      main       -> origin/main\n",
				" * [new tag]         v1         -> v1\n",
			},
			want: "",
		},
		{
			name:   "keeps progress redraws",
			chunks: []string{"Receiving objects:  50% (1/2)\r", "Receiving objects: 100% (2/2), done.\n"},
			want:   "Receiving objects:  50% (1/2)\rReceiving objects: 100% (2/2), done.\n",
		},
		{
			name:   "keeps errors and remote messages",
			chunks: []string{"remote: beep boop\n", "fatal: could not read\n"},
			want:   "remote: beep boop\nfatal: could not read\n",
		},
		{
			name:   "decides across write boundaries",
			chunks: []string{" ", "*", " [new branch] main -> origin/main\nFro", "zen\n"},
			want:   "Frozen\n",
		},
		{
			name:   "forwards an unterminated prompt once it diverges",
			chunks: []string{"Open https://example.com/device and enter the code: "},
			want:   "Open https://example.com/device and enter the code: ",
		},
		{
			name:   "keeps a line that only starts like the header",
			chunks: []string{"Fro\n", " *x\n"},
			want:   "Fro\n *x\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			f := &refUpdateFilter{dst: &out}
			for _, chunk := range tt.chunks {
				n, err := f.Write([]byte(chunk))
				require.NoError(t, err)
				require.Equal(t, len(chunk), n)
			}
			require.NoError(t, f.Flush())
			assert.Equal(t, tt.want, out.String())
		})
	}
}

func TestRefUpdateFilter_FlushReleasesHeldBytes(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	f := &refUpdateFilter{dst: &out}
	_, err := f.Write([]byte("Fr"))
	require.NoError(t, err)
	assert.Empty(t, out.String())
	require.NoError(t, f.Flush())
	assert.Equal(t, "Fr", out.String())
}

func TestRunGitClone_RefusesNonEmptyTarget(t *testing.T) {
	t.Parallel()
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "keep"), []byte("x"), 0o600))
	cmd, stderr := newGitCloneIOCmd()

	err := runGitClone(t.Context(), cmd, filepath.Join(t.TempDir(), "missing"), dst)
	require.ErrorContains(t, err, "already exists and is not an empty directory")
	assert.NotContains(t, stderr.String(), "Cloning")
	entries, err := os.ReadDir(dst)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestClaimCloneTarget_RacingClaimsOnlyOneWins(t *testing.T) {
	t.Parallel()
	for name, existing := range map[string]bool{"missing target": false, "empty target": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dst := filepath.Join(t.TempDir(), "nested", "dst")
			if existing {
				require.NoError(t, os.MkdirAll(dst, 0o750))
			}

			created, err := prepareCloneTarget(dst)
			require.NoError(t, err)
			assert.Equal(t, !existing, created)
			created, err = prepareCloneTarget(dst)
			require.NoError(t, err, "both clones see the target free before either claims it")
			assert.False(t, created)

			require.NoError(t, claimGitDir(dst))
			err = claimGitDir(dst)
			require.ErrorIs(t, err, errCloneTargetTaken)
			require.ErrorContains(t, err, "already exists and is not an empty directory")
			assert.DirExists(t, filepath.Join(dst, gitDirName))
		})
	}
}

func TestCloneGit_EmptyRemoteThatGainedACommitIsCheckedOut(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	testutil.InitRepo(t, src)
	testutil.WriteFile(t, src, "tracked.txt", "content")
	testutil.GitAdd(t, src, "tracked.txt")
	testutil.GitCommit(t, src, "first")
	dst := filepath.Join(t.TempDir(), "dst")
	created, err := claimCloneTarget(dst)
	require.NoError(t, err)
	cmd, _ := newGitCloneIOCmd()

	require.NoError(t, cloneGit{ctx: t.Context(), cmd: cmd, dir: dst}.cloneEmpty(src, created))

	data, err := os.ReadFile(filepath.Join(dst, "tracked.txt"))
	require.NoError(t, err)
	assert.Equal(t, "content", string(data))
	status, err := gitQuery(t, dst, "--no-optional-locks", "status", "--porcelain")
	require.NoError(t, err)
	assert.Empty(t, status)
	assert.NoDirExists(t, filepath.Join(dst, gitDirName, "entire-clone"))
}

func TestRunGitClone_FailedFetchCleansUp(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing")

	t.Run("created directory is removed", func(t *testing.T) {
		t.Parallel()
		dst := filepath.Join(t.TempDir(), "dst")
		cmd, _ := newGitCloneIOCmd()
		require.Error(t, runGitClone(t.Context(), cmd, missing, dst))
		_, err := os.Stat(dst)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("existing empty directory is kept empty", func(t *testing.T) {
		t.Parallel()
		dst := t.TempDir()
		cmd, _ := newGitCloneIOCmd()
		require.Error(t, runGitClone(t.Context(), cmd, missing, dst))
		entries, err := os.ReadDir(dst)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
}

func TestCloneTargetDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		url     string
		want    string
		wantErr bool
	}{
		{url: "entire://aws-us-east-2.entire.io/et/acme/web", want: "web"},
		{url: "entire://aws-us-east-2.entire.io/gh/entirehq/entire-api.git", want: "entire-api"},
		{url: "entire://aws-us-east-2.entire.io/gh/entirehq/entire-api/", want: "entire-api"},
		{url: "entire://aws-us-east-2.entire.io/gh/entirehq/entire-api/.git", want: "entire-api"},
		{url: "entire://aws-us-east-2.entire.io/et/acme/trails.el", want: "trails.el"},
		{url: "entire://aws-us-east-2.entire.io", wantErr: true},
		{url: "entire://aws-us-east-2.entire.io/", wantErr: true},
		{url: "entire://aws-us-east-2.entire.io/et/acme/..", wantErr: true},
		{url: "entire://aws-us-east-2.entire.io/et/acme/.git", want: "acme"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			t.Parallel()
			got, err := cloneTargetDir(tt.url)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
