//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// entire-brain runs `entire checkpoint explain --json <id>` in a loop. Each
// local miss fetches from the checkpoint_remote; that fetch must not rewrite
// FETCH_HEAD, which a concurrent `git pull` reads after its own fetch (#3399).
func TestCheckpointExplain_LocalMissLeavesFetchHeadAlone(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env, ft, _ := explainFetchFixture(t, backend)

		fetchHead := filepath.Join(env.RepoDir, ".git", "FETCH_HEAD")
		const pullInFlight = "1111111111111111111111111111111111111111\t\tbranch 'main' of github.com:alice/app\n"
		require.NoError(t, os.WriteFile(fetchHead, []byte(pullInFlight), 0o600))

		before := strings.Count(ft.Contacted(t), "git-upload-pack github.com/alice/app-checkpoints")
		_, _ = env.RunCLIWithError("checkpoint", "explain", "--json", "--no-pager", absentCheckpointID(backend)) //nolint:errcheck // a miss errors; only its side effects matter here
		require.Greater(t, strings.Count(ft.Contacted(t), "git-upload-pack github.com/alice/app-checkpoints"), before,
			"fixture: a local miss must reach the checkpoint store")

		got, err := os.ReadFile(fetchHead)
		require.NoError(t, err)
		assert.Equal(t, pullInFlight, string(got), "explain's fetch must not rewrite the user's FETCH_HEAD")
	})
}

// A polling caller must not fetch from the checkpoint store on every call
// (#3399). On git-branch a checkpoint already local never fetches; git-refs
// fetches the legacy v1 branch even then.
func TestCheckpointExplain_RepeatedCallsFetchAtMostOnce(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		for _, tc := range []struct {
			name       string
			id         func(present string) string
			found      bool
			maxFetches int
		}{
			{"absent", func(string) string { return absentCheckpointID(backend) }, false, 1},
			{"present", func(present string) string { return present }, true, presentMaxFetches(backend)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				env, _, present := explainFetchFixture(t, backend)
				trace := filepath.Join(t.TempDir(), "trace.log")
				env.ExtraEnv = append(env.ExtraEnv, "GIT_TRACE="+trace)

				for range 3 {
					_, err := env.RunCLIWithError("checkpoint", "explain", "--json", "--no-pager", tc.id(present))
					assert.Equal(t, tc.found, err == nil, "explain error: %v", err)
				}

				data, err := os.ReadFile(trace)
				if !os.IsNotExist(err) {
					require.NoError(t, err)
				}
				var fetches []string
				for line := range strings.SplitSeq(string(data), "\n") {
					if strings.Contains(line, "built-in: git fetch ") && strings.Contains(line, "alice/app-checkpoints") {
						fetches = append(fetches, line)
					}
				}
				assert.LessOrEqual(t, len(fetches), tc.maxFetches,
					"three explains must not each fetch from the checkpoint store:\n%s", strings.Join(fetches, "\n"))
			})
		}
	})
}

func explainFetchFixture(t *testing.T, backend string) (*TestEnv, *forgeTransport, string) {
	t.Helper()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = backend
	ft := newForgeTransport(t, env)
	ft.Bare(t, "github.com", "alice/app")
	store := ft.Bare(t, "github.com", "alice/app-checkpoints")
	addForgeRemote(t, env, "origin", "git@github.com:alice/app.git")
	setCheckpointRemote(t, env, paths.SettingsFileName, "github", "alice/app-checkpoints")
	id := createCheckpointedCommit(t, env, "Add a", "a.go", "package a", "Add a")
	pushWithHooksOutput(t, env, "origin")
	require.True(t, env.CheckpointExistsOnRemote(store, id), "fixture: the store holds a checkpoint")
	return env, ft, id
}

func presentMaxFetches(backend string) int {
	if backend == StoreGitRefs {
		return 1
	}
	return 0
}

func absentCheckpointID(backend string) string {
	if backend == StoreGitRefs {
		return "01KVBJCWYA4YW6J5M9GP655HZ9"
	}
	return "deadbeefcafe"
}
