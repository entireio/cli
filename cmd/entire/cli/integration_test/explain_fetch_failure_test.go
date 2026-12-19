//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/stretchr/testify/require"
)

// Checkpoint IDs no remote holds, one per ID kind each backend mints.
const (
	missingLegacyCheckpointID = "a1b2c3d4e5f6"
	missingULIDCheckpointID   = "01JD8X9Q2M3N4P5R6S7T8V9W0X"
)

func missingCheckpointIDFor(backend string) string {
	if backend == StoreGitRefs {
		return missingULIDCheckpointID
	}
	return missingLegacyCheckpointID
}

type explainJSONError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Target  string `json:"target"`
	} `json:"error"`
}

// runExplainJSON runs `entire checkpoint explain --json` with stdout and
// stderr kept apart, since the JSON contract lives on stdout alone.
func runExplainJSON(t *testing.T, env *TestEnv, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := execx.NonInteractive(t.Context(), getTestBinary(), append([]string{"checkpoint", "explain", "--json"}, args...)...)
	cmd.Dir = env.RepoDir
	cmd.Env = env.cliEnv()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// requireExplainJSONError asserts explain failed with the given error code on
// stdout and returns the decoded error.
func requireExplainJSONError(t *testing.T, env *TestEnv, wantCode string, args ...string) explainJSONError {
	t.Helper()
	stdout, stderr, err := runExplainJSON(t, env, args...)
	require.Error(t, err, "explain must fail\nstdout: %s\nstderr: %s", stdout, stderr)
	var got explainJSONError
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout must be the JSON error\nstdout: %s\nstderr: %s", stdout, stderr)
	require.Equal(t, wantCode, got.Error.Code, "message: %s", got.Error.Message)
	require.NotEmpty(t, got.Error.Message)
	require.Contains(t, stderr, got.Error.Message, "stderr must carry the human-readable message")
	return got
}

// sshCommandEnv is the GIT_SSH_COMMAND entry for a fake ssh script. git runs
// that variable through a shell, so the path is quoted: a temp directory with a
// space in it would otherwise split into a command and an argument.
func sshCommandEnv(script string) string {
	return "GIT_SSH_COMMAND='" + strings.ReplaceAll(script, "'", `'\''`) + "'"
}

// loggingSSH installs a fake ssh that appends the command of every connection
// (git-upload-pack and the repository path) to a log, then runs body with that
// command in $last. It returns the log path.
func loggingSSH(t *testing.T, env *TestEnv, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake ssh is a shell script")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "connections")
	script := filepath.Join(dir, "ssh")
	content := "#!/bin/sh\nfor last; do :; done\necho \"$last\" >> '" + log + "'\n" + body
	require.NoError(t, os.WriteFile(script, []byte(content), 0o755))
	env.ExtraEnv = append(env.ExtraEnv, sshCommandEnv(script))
	return log
}

// sshConnections counts the logged connections whose command contains match.
func sshConnections(t *testing.T, log, match string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" && strings.Contains(line, match) {
			n++
		}
	}
	return n
}

const sshRefusesConnection = "echo 'ssh: connect to host example.invalid port 22: Connection refused' >&2\nexit 255\n"

// denySSHOrigin points origin at an ssh remote whose server refuses every key,
// the way a missing or unauthorized deploy key fails.
func denySSHOrigin(t *testing.T, env *TestEnv) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake ssh is a shell script")
	}
	script := filepath.Join(t.TempDir(), "ssh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho 'git@example.invalid: Permission denied (publickey).' >&2\nexit 255\n"), 0o755))
	env.ExtraEnv = append(env.ExtraEnv, sshCommandEnv(script))
	testutil.RunGit(t, env.RepoDir, "remote", "add", "origin", "ssh://git@example.invalid/acme/app.git")
	env.setGitConfigBaseline()
}

func TestExplainJSON_SSHDenialIsNotReportedAsNotFound(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		denySSHOrigin(t, env)
		cpID := missingCheckpointIDFor(backend)

		got := requireExplainJSONError(t, env, "auth_denied", cpID)
		require.Contains(t, got.Error.Message, "Permission denied (publickey)")
		require.NotContains(t, got.Error.Message, "checkpoint not found")
		require.Equal(t, cpID, got.Error.Target)

		out, err := env.RunCLIWithError("checkpoint", "explain", "--checkpoint", cpID, "--no-pager")
		require.Error(t, err)
		require.Contains(t, out, "Permission denied (publickey)", "the prose explain path must report the denial too")
		require.NotContains(t, out, "checkpoint not found")

		// A positional target that is not a commit either must still report
		// the denial, not "no checkpoint or commit found".
		out, err = env.RunCLIWithError("checkpoint", "explain", cpID, "--no-pager")
		require.Error(t, err)
		require.Contains(t, out, "Permission denied (publickey)")
	})
}

// A stale local v1 branch used to satisfy the metadata read after the fetch
// failed, so the miss looked authoritative.
func TestExplainJSON_SSHDenialWithStaleLocalMetadataBranch(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = StoreGitBranch
	createCheckpointedCommit(t, env, "Add stale", "stale.go", "package stale", "Add stale")
	testutil.RunGit(t, env.RepoDir, "rev-parse", "--verify", "refs/heads/"+paths.MetadataBranchName)
	denySSHOrigin(t, env)

	got := requireExplainJSONError(t, env, "auth_denied", missingLegacyCheckpointID)
	require.Contains(t, got.Error.Message, "Permission denied (publickey)")
}

func TestExplainJSON_UnreachableRemoteIsFetchFailed(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		testutil.RunGit(t, env.RepoDir, "remote", "add", "origin", filepath.Join(t.TempDir(), "missing.git"))
		env.setGitConfigBaseline()

		requireExplainJSONError(t, env, "fetch_failed", missingCheckpointIDFor(backend))
	})
}

// A reachable remote that lacks the checkpoint (for v1, lacks the metadata
// branch entirely) answered the question: the checkpoint is not there.
func TestExplainJSON_MissOnReachableRemoteIsNotFound(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		env.SetupBareRemote()

		requireExplainJSONError(t, env, "checkpoint_not_found", missingCheckpointIDFor(backend))
	})
}

func TestExplainJSON_NoRemotesIsNotFound(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend

		requireExplainJSONError(t, env, "checkpoint_not_found", missingCheckpointIDFor(backend))
	})
}

// A positional commit SHA is first tried as a checkpoint prefix, which fetches
// on a miss. A failed fetch must not stop it from resolving as a commit whose
// checkpoint is local.
func TestExplainJSON_PositionalCommitResolvesDespiteFetchFailure(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		cpID := createCheckpointedCommit(t, env, "Add local", "local.go", "package local", "Add local")
		require.NotEmpty(t, cpID)
		denySSHOrigin(t, env)

		stdout, stderr, err := runExplainJSON(t, env, env.GetHeadHash()[:12])
		require.NoError(t, err, "stdout: %s\nstderr: %s", stdout, stderr)
		var got struct {
			CheckpointID string `json:"checkpoint_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
		require.Equal(t, cpID, got.CheckpointID)
	})
}

func TestExplainJSON_CommitWhoseCheckpointCannotBeFetched(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		cpID := missingCheckpointIDFor(backend)
		env.WriteFile("trailer.txt", "content")
		env.GitAdd("trailer.txt")
		env.GitCommitWithCheckpointID("Commit with unfetchable checkpoint", cpID)
		denySSHOrigin(t, env)

		got := requireExplainJSONError(t, env, "auth_denied", "--commit", env.GetHeadHash()[:12])
		require.Contains(t, got.Error.Message, cpID, "the error must name the checkpoint the commit references")
	})
}

// checkpoint resume shares explain's remote lookup, so a refused key must not
// read as "no committed checkpoint matched".
func TestCheckpointResume_SSHDenialIsNotReportedAsNoMatch(t *testing.T) {
	t.Parallel()
	ForEachBackend(t, func(t *testing.T, backend string) {
		env := NewFeatureBranchEnv(t)
		env.CheckpointStore = backend
		denySSHOrigin(t, env)
		cpID := missingCheckpointIDFor(backend)

		for _, args := range [][]string{
			{"checkpoint", "resume", "--checkpoint", cpID},
			{"checkpoint", "resume", cpID},
		} {
			out, err := env.RunCLIWithError(args...)
			require.Error(t, err, "args: %v\n%s", args, out)
			require.Contains(t, out, "Permission denied (publickey)", "args: %v", args)
			require.NotContains(t, out, "no committed checkpoint matched", "args: %v", args)
			require.NotContains(t, out, "nothing matched", "args: %v", args)
		}
	})
}

// flakySSHOrigin points origin at an ssh URL for bareDir whose fake ssh refuses
// the first connection and serves the rest from bareDir, the way a transient
// failure clears up between two fetches of one read.
func flakySSHOrigin(t *testing.T, env *TestEnv, bareDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake ssh is a shell script")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "ssh")
	body := `#!/bin/sh
count="` + filepath.Join(dir, "count") + `"
n=$(cat "$count" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "$count"
if [ "$n" -eq 1 ]; then
  echo 'git@example.invalid: Permission denied (publickey).' >&2
  exit 255
fi
for last; do :; done
exec sh -c "$last"
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))
	env.ExtraEnv = append(env.ExtraEnv, sshCommandEnv(script))
	testutil.RunGit(t, env.RepoDir, "remote", "set-url", "origin", "ssh://git@example.invalid"+filepath.ToSlash(bareDir))
	env.setGitConfigBaseline()
}

// A failed fetch says nothing once a later fetch of the same remotes succeeds:
// the miss against the fresh tree is real.
func TestExplainJSON_MissAfterARetriedFetchSucceedsIsNotFound(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = StoreGitBranch
	createCheckpointedCommit(t, env, "Add remote", "remote.go", "package remote", "Add remote")
	bareDir := env.SetupBareRemote()
	metadataRef := "refs/heads/" + paths.MetadataBranchName
	testutil.RunGit(t, env.RepoDir, "push", "--no-verify", "origin", metadataRef+":"+metadataRef)
	testutil.RunGit(t, env.RepoDir, "update-ref", "-d", metadataRef)
	testutil.RunGit(t, env.RepoDir, "update-ref", "-d", "refs/remotes/origin/"+paths.MetadataBranchName)
	flakySSHOrigin(t, env, bareDir)

	got := requireExplainJSONError(t, env, "checkpoint_not_found", missingLegacyCheckpointID)
	require.NotContains(t, got.Error.Message, "Permission denied")
}

// The elected checkpoint remote is where new checkpoints are pushed. When it
// cannot be read, a miss against origin's copy of the branch is not an answer.
func TestExplainJSON_UnreadableElectedRemoteIsFetchFailed(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = StoreGitBranch
	createCheckpointedCommit(t, env, "Add remote", "remote.go", "package remote", "Add remote")
	env.SetupBareRemote()
	metadataRef := "refs/heads/" + paths.MetadataBranchName
	testutil.RunGit(t, env.RepoDir, "push", "--no-verify", "origin", metadataRef+":"+metadataRef)
	testutil.RunGit(t, env.RepoDir, "update-ref", "-d", metadataRef)
	testutil.RunGit(t, env.RepoDir, "update-ref", "-d", "refs/remotes/origin/"+paths.MetadataBranchName)
	log := loggingSSH(t, env, sshRefusesConnection)
	testutil.RunGit(t, env.RepoDir, "remote", "add", "upstream", "ssh://git@example.invalid/acme/app.git")
	env.PatchSettings(map[string]any{"strategy_options": map[string]any{"checkpoint_push_remote": "upstream"}})
	env.setGitConfigBaseline()

	got := requireExplainJSONError(t, env, "fetch_failed", missingLegacyCheckpointID)
	require.Contains(t, got.Error.Message, "Connection refused")
	require.Positive(t, sshConnections(t, log, "acme/app.git"), "the elected remote must have been asked")
}

// A checkpoint remote that ran past its fetch budget already showed it hangs.
// Asking it again with ls-remote would hold the command for another window.
func TestExplainJSON_CheckpointRemoteOverBudgetIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = StoreGitBranch
	log := loggingSSH(t, env, "case \"$last\" in *acme/checkpoints*) sleep 3 ;; esac\n"+sshRefusesConnection)
	testutil.RunGit(t, env.RepoDir, "remote", "add", "origin", "git@github.com:acme/app.git")
	setCheckpointRemote(t, env, "settings.json", "github", "acme/checkpoints")
	env.ExtraEnv = append(env.ExtraEnv, "ENTIRE_CHECKPOINT_FETCH_TIMEOUT=1s")
	env.setGitConfigBaseline()

	requireExplainJSONError(t, env, "fetch_failed", missingLegacyCheckpointID)
	require.Equal(t, 1, sshConnections(t, log, "acme/checkpoints"),
		"the checkpoint remote must be dialed once: by the fetch that ran out of time")
}

// A remote that answers without the metadata branch has answered. The full
// fetch tier must not ask it the same question again.
func TestExplainJSON_AbsentMetadataBranchIsAskedOnce(t *testing.T) {
	t.Parallel()
	env := NewFeatureBranchEnv(t)
	env.CheckpointStore = StoreGitBranch
	bareDir := env.SetupBareRemote()
	log := loggingSSH(t, env, "exec sh -c \"$last\"\n")
	testutil.RunGit(t, env.RepoDir, "remote", "set-url", "origin", "ssh://git@example.invalid"+filepath.ToSlash(bareDir))
	env.setGitConfigBaseline()

	requireExplainJSONError(t, env, "checkpoint_not_found", missingLegacyCheckpointID)
	require.Equal(t, 2, sshConnections(t, log, ""),
		"one fetch and the ls-remote that tells a missing branch from an unreadable remote")
}
