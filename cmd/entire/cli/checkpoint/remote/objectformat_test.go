package remote

import (
	"errors"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProbeObjectFormat(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			bare := t.TempDir()
			testutil.RunGit(t, bare, "init", "--bare", "--object-format="+format)

			got, err := probeObjectFormat(t.Context(), bare)
			require.NoError(t, err)
			assert.Equal(t, format, got)
		})
	}
}

// Not parallel: uses t.Chdir().
func TestDestinationObjectFormatAsksGitHub(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			work := t.TempDir()
			testutil.RunGit(t, work, "init")
			bare := t.TempDir()
			testutil.RunGit(t, bare, "init", "--bare", "--object-format="+format)
			const url = "https://github.com/org/checkpoints.git"
			testutil.RunGit(t, work, "config", "url."+bare+".insteadOf", url)
			t.Chdir(work)

			got, err := DestinationObjectFormat(t.Context(), url)
			require.NoError(t, err)
			assert.Equal(t, format, got)
		})
	}
}

// Not parallel: uses t.Chdir().
func TestDestinationObjectFormatAsksThePushURL(t *testing.T) {
	work := t.TempDir()
	testutil.RunGit(t, work, "init", "--object-format=sha1")
	fetch := t.TempDir()
	testutil.RunGit(t, fetch, "init", "--bare", "--object-format=sha1")
	push := t.TempDir()
	testutil.RunGit(t, push, "init", "--bare", "--object-format=sha256")
	testutil.RunGit(t, work, "remote", "add", "fork", fetch)
	testutil.RunGit(t, work, "remote", "set-url", "--push", "fork", push)
	t.Chdir(work)

	got, err := DestinationObjectFormat(t.Context(), "fork")
	require.NoError(t, err)
	assert.Equal(t, "sha256", got)
}

// The lines are packet traces that git 2.56 wrote.
func TestAdvertisedObjectFormat(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		trace string
		want  string
	}{
		"v2 capability": {
			trace: "packet:  git< version 2\npacket:  git< object-format=sha256\npacket:  git< 0000\n",
			want:  "sha256",
		},
		"v0 capability on the first ref": {
			trace: "packet:    ls-remote< 0000000000000000000000000000000000000000000000000000000000000000 capabilities^{}\\0multi_ack side-band object-format=sha256 agent=git/2.56.1-Linux\n",
			want:  "sha256",
		},
		"v0 without the capability": {
			trace: "packet:    ls-remote< 0000000000000000000000000000000000000000 capabilities^{}\\0multi_ack side-band agent=git/2.56.1-Linux\n",
			want:  "sha1",
		},
		"only what the client sent": {
			trace: "packet:    ls-remote> object-format=sha256\n",
			want:  "",
		},
		"no trace": {trace: "", want: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, advertisedObjectFormat(tc.trace))
		})
	}
}

func TestIsObjectFormatMismatch(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	testutil.RunGit(t, work, "init", "--object-format=sha256")
	testutil.RunGit(t, work, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	bare := t.TempDir()
	testutil.RunGit(t, bare, "init", "--bare", "--object-format=sha1")

	_, err := PushWithOptions(t.Context(), PushOptions{Remote: bare, RefSpecs: []string{"HEAD:refs/heads/main"}, Dir: work})
	require.Error(t, err)
	assert.True(t, IsObjectFormatMismatch(err), "git's refusal %v", err)

	assert.False(t, IsObjectFormatMismatch(errors.New("push failed: ! [rejected] main -> main (non-fast-forward)")))
	assert.False(t, IsObjectFormatMismatch(nil))
	assert.False(t, IsObjectFormatMismatch(errors.New("push failed\nremote: fatal: mismatched algorithms: client sha1; server sha256\nerror: failed to push some refs")),
		"a remote hook quoting git's message is not this push's mismatch")
}

func TestObjectFormatMismatchMessage(t *testing.T) {
	t.Parallel()
	assert.Equal(t,
		"checkpoint remote origin uses sha1 and this repository uses sha256, so git cannot push between them",
		ObjectFormatMismatchMessage("origin", "sha1", "sha256"))
}

// Not parallel: uses t.Chdir() and t.Setenv().
func TestCheckpointRemoteURLFollowsOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin string
		want   string
	}{
		{"git@ghe.example:org/app.git", "git@ghe.example:org/checkpoints.git"},
		{"https://ghe.example/org/app.git", "https://ghe.example/org/checkpoints.git"},
		{"git@github.com:org/app.git", "git@github.com:org/checkpoints.git"},
		{"", "git@github.com:org/checkpoints.git"},
	} {
		t.Run(tc.origin, func(t *testing.T) {
			t.Setenv(CheckpointTokenEnvVar, "")
			dir := t.TempDir()
			testutil.RunGit(t, dir, "init")
			if tc.origin != "" {
				testutil.RunGit(t, dir, "remote", "add", "origin", tc.origin)
			}
			t.Chdir(dir)

			got := CheckpointRemoteURL(t.Context(), &settings.CheckpointRemoteConfig{Provider: ProviderGitHub, Repo: "org/checkpoints"})
			assert.Equal(t, tc.want, got)
		})
	}
}

// Not parallel: uses t.Chdir() and t.Setenv().
func TestCheckpointRemoteURLUsesHTTPSWithAToken(t *testing.T) {
	dir := t.TempDir()
	testutil.RunGit(t, dir, "init")
	testutil.RunGit(t, dir, "remote", "add", "origin", "ssh://git@ghe.example:2222/org/app.git")
	t.Chdir(dir)
	t.Setenv(CheckpointTokenEnvVar, "token")

	got := CheckpointRemoteURL(t.Context(), &settings.CheckpointRemoteConfig{Provider: ProviderGitHub, Repo: "org/checkpoints"})
	assert.Equal(t, "https://ghe.example/org/checkpoints.git", got)
}
