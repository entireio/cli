//go:build e2e

package controlplane

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/e2e/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nativeMirrorSeedTimeout bounds the wait for a seed. Measured against
// production, placing a mirror of a fresh repo took 9 seconds end to end — so
// these are ceilings for a stall, not an expected duration, and they stay
// generous because the cost of being wrong is asymmetric: a run killed by the
// harness skips t.Cleanup and leaks resources on the shared account, while an
// unused ceiling costs nothing.
//
// The CLI is given less than the harness so a stalled seed surfaces as the
// command's own message ("still being created, check with repo view") rather
// than as a killed process with no explanation.
const (
	nativeMirrorSeedTimeout = 5 * time.Minute
	nativeMirrorStepTimeout = 6 * time.Minute
)

type clusterJSON struct {
	Slug         string `json:"slug"`
	Jurisdiction string `json:"jurisdiction"`
	Host         string `json:"host"`
}

type placementJSON struct {
	Cluster      string `json:"cluster"`
	ClusterSlug  string `json:"clusterSlug"`
	Jurisdiction string `json:"jurisdiction"`
	Status       string `json:"status"`
	Role         string `json:"role"`
	Stage        string `json:"stage"`
	Removing     bool   `json:"removing"`
	CloneURL     string `json:"cloneUrl"`
}

type repoDirJSON struct {
	Repo       string          `json:"repo"`
	Placements []placementJSON `json:"placements"`
}

// TestControlPlane_NativeMirrorLifecycle drives a native repo through the whole
// mirror surface: see where it lives, place a replica in another region, clone
// from it, push through it, repoint a git remote at it, and tear it back down.
//
// Phases are ordered subtests sharing one repo — the suite is serial against a
// single account, and a seed is too slow to pay for more than once. Each phase
// skips when an earlier one failed, so a single real failure does not read as
// six.
//
// Not parallel: the suite shares one test account.
func TestControlPlane_NativeMirrorLifecycle(t *testing.T) {
	dir := t.TempDir()
	sweepLeaked(t, dir)
	name := fmt.Sprintf("%s%d", namePrefix, time.Now().Unix())
	ref := "/et/" + name + "/" + name
	// Output names repos without the leading slash; ref keeps it as input,
	// which the CLI still accepts.
	shown := strings.TrimPrefix(ref, "/")

	// Each cleanup is registered as soon as the create returns, by name, so a
	// create that succeeds but prints unusable JSON still gets deleted.
	stdout, _ := mustRunEntire(t, dir, "org", "create", name, "--json")
	orgRef := name
	t.Cleanup(func() { deleteResource(t, dir, "org", orgRef) })
	org := decodeJSON[struct {
		ID string `json:"id"`
	}](t, stdout)
	require.NotEmpty(t, org.ID)
	orgRef = org.ID

	stdout, _ = mustRunEntire(t, dir, "project", "create", name, "--owner", org.ID, "--json")
	projectRef := name
	t.Cleanup(func() { deleteResource(t, dir, "project", projectRef) })
	project := decodeJSON[struct {
		ID string `json:"id"`
	}](t, stdout)
	require.NotEmpty(t, project.ID)
	projectRef = project.ID

	stdout, _ = mustRunEntire(t, dir, "repo", "create", name, "--project", project.ID, "--json")
	repoRef := ref
	t.Cleanup(func() { deleteResource(t, dir, "repo", repoRef) })
	created := decodeJSON[repoJSON](t, stdout)
	require.NotEmpty(t, created.ID)
	repoRef = created.ID

	repo := waitForRepoClonable(t, dir, ref)
	require.NotEmpty(t, repo.primary().ClusterSlug, "a provisioned repo names its primary cluster")

	// A native mirror goes in a region other than the repo's own, so the target
	// is read from the catalog rather than hardcoded: the account's home region
	// is not this test's to assume.
	home, target := pickClusters(t, dir, repo)
	t.Logf("repo %s is primary on %s (%s); mirroring to %s (%s)", ref, repo.primary().ClusterSlug, repo.primary().Jurisdiction, target.Slug, target.Jurisdiction)

	// Each phase's own t shadows this one; anything that must outlive a phase
	// is registered on lifecycle instead.
	lifecycle := t
	phase := func(label string, fn func(t *testing.T)) {
		if t.Failed() {
			t.Run(label, func(t *testing.T) { t.Skip("an earlier phase failed") })
			return
		}
		t.Run(label, fn)
	}

	phase("before: only the primary is listed", func(t *testing.T) {
		stdout, _ := mustRunEntire(t, dir, "repo", "view", ref, "--json")
		row := decodeJSON[repoDirJSON](t, stdout)
		require.Equal(t, shown, row.Repo)
		require.Len(t, row.Placements, 1, "a fresh repo has only its primary")
		require.Equal(t, "primary", row.Placements[0].Role)
		require.Equal(t, home.Host, row.Placements[0].Cluster, "placements name their cluster by host, as --cluster takes it")
	})

	phase("the forge filter decides which directory the repo is in", func(t *testing.T) {
		waitForRepoListed(t, dir, ref, "--forge", "et", "--all", "--json")

		// Asked after the native view lists the repo, so the absence is unlikely
		// to be lag: this is a separate stale read, and nothing guarantees it
		// sees what the earlier one did, so treat the check as best-effort.
		gh, _ := mustRunEntire(t, dir, "repo", "mirror", "list", "--all", "--json")
		require.NotContains(t, gh, shown, "the default view is GitHub and must not change") //TODO: this should be addressed in a follow up PR.  this command should print both forges
	})

	phase("refusals cost no write", func(t *testing.T) {
		// Every case must fail before anything is created, which is why they run
		// against a repo whose placements are known to be exactly the primary.
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"the repo's own cluster is its primary", []string{"mirror", "add", ref, "--cluster", home.Host}, "primary"},
			// --cluster takes the HOST column; the CLUSTER column is the
			// plausible mistake, and the answer names the hosts to use instead.
			{"a slug is not a cluster host", []string{"mirror", "add", ref, "--cluster", target.Slug}, "unknown cluster"},
			{"an unknown cluster names the known ones", []string{"mirror", "add", ref, "--cluster", "no-such-cluster.entire.io"}, "unknown cluster"},
			{"removing the primary is repo delete", []string{"mirror", "remove", ref, "--cluster", home.Host}, "entire repo delete"},
			{"a bare pair names no forge", []string{"mirror", "add", name + "/" + name}, "must name its forge"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, stderr, err := runEntire(t, dir, append([]string{"repo"}, tc.args...)...)
				require.Error(t, err)
				require.Contains(t, stderr, tc.want)
			})
		}
	})

	var cloneURL string
	phase("add places a replica and waits for it to be readable", func(t *testing.T) {
		// Registered on the whole test, not this phase: a subtest's cleanups run
		// when the subtest returns, which removed the mirror before any later
		// phase could see it. On the parent it runs at the end, BEFORE the repo
		// delete that was registered earlier (cleanups are LIFO). And before the
		// add, not after: an add that fails client-side may still have created
		// the placement, and the require below would skip past a later
		// registration. Removing a placement that does not exist is harmless.
		lifecycle.Cleanup(func() {
			_, _, _ = runEntireWithTimeout(lifecycle, dir, nativeMirrorStepTimeout, "repo", "mirror", "remove", ref, "--cluster", target.Host)
		})
		stdout, stderr, err := runEntireWithTimeout(t, dir, nativeMirrorStepTimeout,
			"repo", "mirror", "add", ref, "--cluster", target.Host, "--timeout", nativeMirrorSeedTimeout.String())
		require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		cloneURL = "entire://" + target.Host + ref
		require.Contains(t, stdout, cloneURL, "a ready mirror prints the URL to clone it from")
	})

	phase("get shows the primary and the mirror, each by role", func(t *testing.T) {
		stdout, _ := mustRunEntire(t, dir, "repo", "view", ref, "--json")
		row := decodeJSON[repoDirJSON](t, stdout)
		require.Len(t, row.Placements, 2)
		require.Equal(t, "primary", row.Placements[0].Role)
		byCluster := map[string]placementJSON{}
		for _, p := range row.Placements {
			byCluster[p.Cluster] = p
		}
		mirror, ok := byCluster[target.Host]
		require.True(t, ok, "the mirror is listed under the cluster it was placed on")
		require.Equal(t, "mirror", mirror.Role)
		require.Equal(t, "ready", mirror.Status)
		require.False(t, mirror.Removing)
		require.Equal(t, cloneURL, mirror.CloneURL)
	})

	// Anchored on the STATUS token rather than a sentence: the status vocabulary
	// ("exists", "registered", "ready", "removed") is what the summary table and
	// the progress lines both carry, while prose moves whenever the reporting is
	// reshaped — which is exactly how the previous assertions here rotted
	// unnoticed, this suite not running on PRs.
	phase("add is idempotent and says so", func(t *testing.T) {
		stdout, _ := mustRunEntire(t, dir, "repo", "mirror", "add", ref, "--cluster", target.Host, "--no-wait")
		requirePrintsRef(t, stdout, shown)
		require.Contains(t, stdout, "exists", "a second add must report the placement it found, not a fresh create")
		require.NotContains(t, stdout, "registered", "registered is for a placement this run created")
	})

	clone := filepath.Join(dir, "from-mirror")
	phase("the mirror clones from the active login", func(t *testing.T) {
		// Whether a cross-jurisdiction clone needs a login in the mirror's own
		// region is COR-1043; the note predates the 421-following transport, so
		// this asserts the behaviour rather than assuming either answer.
		_, stderr, err := runEntireWithTimeout(t, dir, nativeMirrorStepTimeout, "repo", "clone", cloneURL, clone)
		require.NoError(t, err, "cloning a mirror with the home-region login failed; if this is COR-1043, record it: %s", stderr)
	})
	// The `remote add` phases are their own sequence against the placements
	// above; lifted out so this test stays one readable list of lifecycle steps.
	remoteAddPhases(t, phase, clone, ref, cloneURL, home, target)

	phase("remove tears the replica down", func(t *testing.T) {
		stdout, stderr, err := runEntireWithTimeout(t, dir, nativeMirrorStepTimeout, "repo", "mirror", "remove", ref, "--cluster", target.Host)
		require.NoError(t, err, stderr)
		requirePrintsRef(t, stdout, shown)
		require.Contains(t, stdout, "removed")

		after, _ := mustRunEntire(t, dir, "repo", "view", ref, "--json")
		row := decodeJSON[repoDirJSON](t, after)
		require.Len(t, row.Placements, 1, "only the primary is left")
		require.Equal(t, "primary", row.Placements[0].Role)
	})

	// The server refuses to delete a project with repos or an org with projects.
	// After a failed phase the mirror may still exist and the server refuses to
	// delete its primary, so this skips and the cleanups tear down in order.
	phase("the three delete in reverse", func(t *testing.T) {
		assertDeleted(t, dir, "repo", created.ID, created.ID)
		assertDeleted(t, dir, "project", project.ID, "et/"+name)
		assertDeleted(t, dir, "org", org.ID, org.ID)
	})
}

// repoListedTimeout bounds how long the repo directory may trail a create.
// GET /repos reads stale on purpose: its SpiceDB lookup trails writes by ~10s
// in prod and its rows are follower reads ~4.8s behind, and it honours a
// create's commit token only for an exact-name filter, which the directory
// listing is not. repo view reads fresh, so a repo it reports ready can still
// be missing here. The bound is triple that lag, so a repo that never appears
// still fails.
const repoListedTimeout = 30 * time.Second

// waitForRepoListed polls `entire repo mirror list` with args until its output
// names ref, failing once repoListedTimeout passes without it.
func waitForRepoListed(t *testing.T, dir, ref string, args ...string) {
	t.Helper()
	listArgs := append([]string{"repo", "mirror", "list"}, args...)
	deadline := time.Now().Add(repoListedTimeout)
	for {
		stdout, _ := mustRunEntire(t, dir, listArgs...)
		if printsRef(stdout, strings.TrimPrefix(ref, "/")) {
			return
		}
		require.True(t, time.Now().Before(deadline), "entire %s never listed %s within %s; last output:\n%s",
			strings.Join(listArgs, " "), ref, repoListedTimeout, stdout)
		time.Sleep(2 * time.Second)
	}
}

// pickClusters returns the repo's own cluster and one outside its region — the
// only kind a native mirror may be placed on. Both are read from the catalog
// rather than hardcoded, so the test keeps working wherever the account's repos
// land, and both are needed as HOSTS because that is what --cluster takes.
func pickClusters(t *testing.T, dir string, repo repoJSON) (home, foreign clusterJSON) {
	t.Helper()
	stdout, _ := mustRunEntire(t, dir, "cluster", "list", "--json")
	var clusters []clusterJSON
	require.NoError(t, json.Unmarshal([]byte(stdout), &clusters), "stdout is not JSON:\n%s", stdout)
	for _, cl := range clusters {
		switch {
		case cl.Slug == repo.primary().ClusterSlug:
			home = cl
		case cl.Jurisdiction != repo.primary().Jurisdiction && cl.Host != "" && foreign.Host == "":
			foreign = cl
		}
	}
	require.NotEmpty(t, home.Host, "the repo's own cluster %s is in the catalog: %s", repo.primary().ClusterSlug, stdout)
	require.NotEmpty(t, foreign.Host, "a cluster outside %s to mirror into: %s", repo.primary().Jurisdiction, stdout)
	return home, foreign
}

// TestControlPlane_RepoCreateRejectsClusterHost pins that a repo's home cluster
// is not the caller's to choose: it is the primary cell of the owning project's
// region. Flag parsing fails before any network call, so this creates nothing.
func TestControlPlane_RepoCreateRejectsClusterHost(t *testing.T) {
	_, stderr, err := runEntire(t, t.TempDir(), "repo", "create", "irrelevant",
		"--project", "irrelevant", "--cluster-host", "aws-us-east-2.entire.io")
	require.Error(t, err)
	require.True(t, strings.Contains(stderr, "unknown flag") && strings.Contains(stderr, "cluster-host"),
		"expected an unknown-flag error, got:\n%s", stderr)
}

// remoteAddPhases exercises `repo remote add` against a repo that is on both
// its primary and a mirror: the write itself, the refusal that protects an
// occupied name, and the no-terminal default. Split out of the lifecycle test
// so neither grows past being readable.
func remoteAddPhases(t *testing.T, phase func(string, func(*testing.T)), clone, ref, cloneURL string, home, target clusterJSON) {
	t.Helper()

	// A placement serves pushes as well as fetches, so `remote add` writes ONE
	// URL and git needs no pushurl. This pins that: a remote pointed at a mirror
	// both fetches and pushes through it. If mirrors ever became read-only, the
	// push below is what would say so, rather than a user discovering it.
	phase("remote add points one URL at the mirror, and pushing through it works", func(t *testing.T) {
		_, stderr, err := runEntire(t, clone, "repo", "remote", "add", "mirror", "--cluster", target.Host)
		require.NoError(t, err, stderr)

		remotes := testutil.GitOutput(t, clone, "remote", "-v")
		assert.Contains(t, remotes, "mirror\t"+cloneURL+" (fetch)")
		assert.Contains(t, remotes, "mirror\t"+cloneURL+" (push)",
			"one URL per remote: a mirror serves pushes too, so there is no split push target")

		require.NoError(t, os.WriteFile(filepath.Join(clone, "through-the-mirror.txt"), []byte("hello\n"), 0o644))
		// The harness isolates global git config, and a clone carries no identity.
		testutil.Git(t, clone, "config", "user.name", "E2E Clone")
		testutil.Git(t, clone, "config", "user.email", "e2e-clone@test.local")
		testutil.CommitIfDirty(t, clone, "push through the mirror")
		out, perr := testutil.GitOutputErr(clone, "push", "mirror", "HEAD")
		require.NoError(t, perr, "pushing through a mirror must work:\n%s", out)
	})

	// The whole point of naming the remote: a second add of the same name is an
	// error, not a silent repoint — and the URL already there survives it.
	phase("an occupied remote name is refused without --override", func(t *testing.T) {
		_, stderr, err := runEntire(t, clone, "repo", "remote", "add", "mirror", "--cluster", home.Host)
		require.Error(t, err)
		require.Contains(t, stderr, "--override")
		require.Equal(t, cloneURL, testutil.GitOutput(t, clone, "remote", "get-url", "mirror"),
			"a refused add leaves the remote exactly as it was")

		// Re-adding the URL the remote already carries is the requested end
		// state, not a collision, so it reports instead of failing.
		stdout, stderr, err := runEntire(t, clone, "repo", "remote", "add", "mirror", "--cluster", target.Host)
		require.NoError(t, err, stderr)
		require.Contains(t, stdout, "already points at")
	})

	// With several placements and no --cluster, a script gets the repo's own
	// cluster. This runs non-interactively, which is exactly the path that used
	// to refuse outright the moment a repo gained a second placement.
	primaryURL := "entire://" + home.Host + ref
	phase("no --cluster resolves the primary, and --override repoints", func(t *testing.T) {
		// A cluster the repo is not on names the clusters it IS on, rather than
		// the failed dial to the named one — and writes no remote.
		_, stderr, err := runEntire(t, clone, "repo", "remote", "add", "stray", "--cluster", "no-such-cluster.entire.io")
		require.Error(t, err)
		require.Contains(t, stderr, "not mirrored on")
		require.Contains(t, stderr, home.Host)
		require.Contains(t, stderr, target.Host)
		_, gerr := testutil.GitOutputErr(clone, "remote", "get-url", "stray")
		require.Error(t, gerr, "a refused add writes no remote")

		_, stderr, err = runEntire(t, clone, "repo", "remote", "add", "home")
		require.NoError(t, err, stderr)
		require.Equal(t, primaryURL, testutil.GitOutput(t, clone, "remote", "get-url", "home"),
			"a non-interactive add with no --cluster takes the repo's primary")

		stdout, stderr, err := runEntire(t, clone, "repo", "remote", "add", "home", "--cluster", target.Host, "--override")
		require.NoError(t, err, stderr)
		require.Equal(t, cloneURL, testutil.GitOutput(t, clone, "remote", "get-url", "home"))
		require.Contains(t, stdout, primaryURL,
			"the replaced URL is echoed, since --override copies it nowhere")
	})
}

// printsRef reports whether out names ref as a reference of its own, not
// inside a longer one: "et/a/b" must not match "/et/a/b" or the
// "entire://host/et/a/b" clone URL, so an output that still printed the old
// slashed form fails.
func printsRef(out, ref string) bool {
	return regexp.MustCompile(`(^|[\s"'(])` + regexp.QuoteMeta(ref) + `($|[\s"',)])`).MatchString(out)
}

func requirePrintsRef(t *testing.T, out, ref string) {
	t.Helper()
	require.True(t, printsRef(out, ref), "output does not name %s on its own:\n%s", ref, out)
}
