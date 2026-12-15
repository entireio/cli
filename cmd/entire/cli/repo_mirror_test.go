package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/internal/coreapi"
)

// fakeMirrorGetter feeds awaitMirrorReady a scripted sequence of statuses (the
// last entry repeats) or a fixed error, standing in for *coreapi.Client.GetMirror.
// errsBefore makes the first N calls return a transient error before the status
// sequence begins, to exercise the poll's retry tolerance.
type fakeMirrorGetter struct {
	statuses   []coreapi.MirrorStatus
	err        error
	errsBefore int
	calls      int
}

func (f *fakeMirrorGetter) GetMirror(_ context.Context, _ coreapi.GetMirrorParams) (*coreapi.Mirror, error) {
	n := f.calls
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if n < f.errsBefore {
		return nil, errors.New("transient: connection reset")
	}
	i := n - f.errsBefore
	if i >= len(f.statuses) {
		i = len(f.statuses) - 1
	}
	m := &coreapi.Mirror{}
	m.Status = coreapi.NewOptMirrorStatus(f.statuses[i])
	return m, nil
}

// scriptedMirrorGetter scripts GetMirror per call index (0-based) when a
// status sequence is not enough: calls that block until the deadline, or a
// mirror with no status yet. awaitMirrorReady polls sequentially, so the
// counter needs no lock.
type scriptedMirrorGetter struct {
	fn    func(ctx context.Context, call int) (*coreapi.Mirror, error)
	calls int
}

func mirrorGetterFunc(fn func(ctx context.Context, call int) (*coreapi.Mirror, error)) *scriptedMirrorGetter {
	return &scriptedMirrorGetter{fn: fn}
}

func (g *scriptedMirrorGetter) GetMirror(ctx context.Context, _ coreapi.GetMirrorParams) (*coreapi.Mirror, error) {
	n := g.calls
	g.calls++
	return g.fn(ctx, n)
}

// TestAwaitMirrorReady covers the clone-status poll that replaced the info/refs
// probe: terminal statuses resolve, processing keeps polling, and an exhausted
// deadline reports a timeout.
//
// Not parallel: shortens the package-level mirrorPollInterval.
func TestAwaitMirrorReady(t *testing.T) {
	prev := mirrorPollInterval
	mirrorPollInterval = time.Millisecond
	t.Cleanup(func() { mirrorPollInterval = prev })
	ctx := t.Context()

	t.Run("ready resolves with no error", func(t *testing.T) {
		f := &fakeMirrorGetter{statuses: []coreapi.MirrorStatus{coreapi.MirrorStatusReady}}
		status, err := awaitMirrorReady(ctx, f, "m", time.Second)
		require.NoError(t, err)
		require.Equal(t, coreapi.MirrorStatusReady, status)
	})

	t.Run("processing then ready keeps polling", func(t *testing.T) {
		f := &fakeMirrorGetter{statuses: []coreapi.MirrorStatus{
			coreapi.MirrorStatusProcessing, coreapi.MirrorStatusProcessing, coreapi.MirrorStatusReady,
		}}
		status, err := awaitMirrorReady(ctx, f, "m", time.Second)
		require.NoError(t, err)
		require.Equal(t, coreapi.MirrorStatusReady, status)
		require.GreaterOrEqual(t, f.calls, 3)
	})

	t.Run("failed returns errMirrorCloneFailed", func(t *testing.T) {
		f := &fakeMirrorGetter{statuses: []coreapi.MirrorStatus{coreapi.MirrorStatusFailed}}
		status, err := awaitMirrorReady(ctx, f, "m", time.Second)
		require.ErrorIs(t, err, errMirrorCloneFailed)
		require.Equal(t, coreapi.MirrorStatusFailed, status)
	})

	t.Run("suspended returns errMirrorSuspended", func(t *testing.T) {
		f := &fakeMirrorGetter{statuses: []coreapi.MirrorStatus{coreapi.MirrorStatusSuspended}}
		status, err := awaitMirrorReady(ctx, f, "m", time.Second)
		require.ErrorIs(t, err, errMirrorSuspended)
		require.Equal(t, coreapi.MirrorStatusSuspended, status)
	})

	// The server keeps cloning after the CLI stops waiting, so a deadline whose
	// last answer was "processing" is a clone still running, not a failure.
	t.Run("deadline while processing reports the clone still running", func(t *testing.T) {
		f := &fakeMirrorGetter{statuses: []coreapi.MirrorStatus{coreapi.MirrorStatusProcessing}}
		status, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
		require.ErrorIs(t, err, errMirrorStillCloning)
		require.NotErrorIs(t, err, context.DeadlineExceeded, "callers treat a bare deadline as a failure")
		require.Equal(t, coreapi.MirrorStatusProcessing, status)
	})

	// The deadline usually lands while a GetMirror call is in flight; that
	// call's own error must not hide the "processing" seen just before it.
	t.Run("deadline during an in-flight poll after processing reports the clone still running", func(t *testing.T) {
		f := mirrorGetterFunc(func(ctx context.Context, n int) (*coreapi.Mirror, error) {
			if n == 0 {
				return &coreapi.Mirror{Status: coreapi.NewOptMirrorStatus(coreapi.MirrorStatusProcessing)}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		status, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
		require.ErrorIs(t, err, errMirrorStillCloning)
		require.Equal(t, coreapi.MirrorStatusProcessing, status)
	})

	t.Run("deadline before any status was observed is a timeout", func(t *testing.T) {
		f := mirrorGetterFunc(func(context.Context, int) (*coreapi.Mirror, error) {
			return &coreapi.Mirror{}, nil // no status field yet
		})
		status, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, errMirrorStillCloning)
		require.Empty(t, status)
	})

	// A poll that failed after the last "processing" means the CLI no longer
	// knows the clone's state, so it must not vouch that it is still running.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"transport error", errors.New("transient: connection reset")},
		{"credential deadline", fmt.Errorf("load token: keyring timed out: %w", context.DeadlineExceeded)},
		{"independent cancellation", fmt.Errorf("load token: %w", context.Canceled)},
	} {
		t.Run("deadline after a failed poll/"+tc.name, func(t *testing.T) {
			// Not parallel: the parent changes mirrorPollInterval.
			f := mirrorGetterFunc(func(ctx context.Context, n int) (*coreapi.Mirror, error) {
				switch n {
				case 0:
					return &coreapi.Mirror{Status: coreapi.NewOptMirrorStatus(coreapi.MirrorStatusProcessing)}, nil
				case 1:
					require.NoError(t, ctx.Err(), "the poll failure precedes the wait deadline")
					return nil, tc.err
				}
				<-ctx.Done()
				return nil, ctx.Err()
			})
			_, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, errMirrorStillCloning)
			require.GreaterOrEqual(t, f.calls, 2, "must observe the independent poll failure")
		})
	}

	t.Run("credential timeout after the wait deadline is still a failure", func(t *testing.T) {
		// Not parallel: the parent changes mirrorPollInterval.
		f := mirrorGetterFunc(func(ctx context.Context, n int) (*coreapi.Mirror, error) {
			if n == 0 {
				return &coreapi.Mirror{Status: coreapi.NewOptMirrorStatus(coreapi.MirrorStatusProcessing)}, nil
			}
			// Keyring reads do not receive the request context. Their own
			// timeout can return after the mirror wait has already expired.
			<-ctx.Done()
			return nil, fmt.Errorf("security BearerAuth: %w", &coreapi.CredentialError{
				Err: fmt.Errorf("keyring timed out: %w", context.DeadlineExceeded),
			})
		})
		_, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, errMirrorStillCloning)
		require.Equal(t, 2, f.calls)
	})

	// "processing" is only as good as the answer that said it: a later answer
	// without a status leaves the clone's state unknown.
	t.Run("deadline after a status-less answer is a timeout even if processing was seen", func(t *testing.T) {
		f := mirrorGetterFunc(func(_ context.Context, n int) (*coreapi.Mirror, error) {
			if n == 0 {
				return &coreapi.Mirror{Status: coreapi.NewOptMirrorStatus(coreapi.MirrorStatusProcessing)}, nil
			}
			return &coreapi.Mirror{}, nil
		})
		_, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, errMirrorStillCloning)
	})

	// A real error (the mirror deleted, a 5xx) that lands just as the deadline
	// passes is still an error about the clone, not the deadline cutting a
	// healthy poll short.
	t.Run("a real poll error racing the deadline is a timeout", func(t *testing.T) {
		f := mirrorGetterFunc(func(ctx context.Context, n int) (*coreapi.Mirror, error) {
			if n == 0 {
				return &coreapi.Mirror{Status: coreapi.NewOptMirrorStatus(coreapi.MirrorStatusProcessing)}, nil
			}
			<-ctx.Done()
			return nil, errors.New("mirror not found")
		})
		_, err := awaitMirrorReady(ctx, f, "m", pollPhaseTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, errMirrorStillCloning)
	})

	t.Run("cancel while processing stays an interruption", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		f := mirrorGetterFunc(func(context.Context, int) (*coreapi.Mirror, error) {
			cancel()
			return &coreapi.Mirror{Status: coreapi.NewOptMirrorStatus(coreapi.MirrorStatusProcessing)}, nil
		})
		_, err := awaitMirrorReady(cctx, f, "m", time.Second)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, errMirrorStillCloning)
		var silent *SilentError
		require.ErrorAs(t, err, &silent)
	})

	t.Run("transient errors are tolerated, then ready", func(t *testing.T) {
		// Fewer consecutive errors than the cap, so the poll rides them out.
		f := &fakeMirrorGetter{errsBefore: maxConsecutivePollErrors - 1, statuses: []coreapi.MirrorStatus{coreapi.MirrorStatusReady}}
		status, err := awaitMirrorReady(ctx, f, "m", time.Second)
		require.NoError(t, err)
		require.Equal(t, coreapi.MirrorStatusReady, status)
	})

	t.Run("persistent errors give up after the cap", func(t *testing.T) {
		f := &fakeMirrorGetter{err: errors.New("boom")}
		_, err := awaitMirrorReady(ctx, f, "m", time.Second)
		require.ErrorContains(t, err, "poll mirror status")
		require.Equal(t, maxConsecutivePollErrors, f.calls, "should stop at the cap, not spin to the deadline")
	})
}

// TestRepoMirrorAdd_Flags pins the one-shot flags: the wait bound is
// TestTargetingClusterFlagsTakeAHost pins the one spelling --cluster takes
// wherever it names a cluster to ACT on. These verbs do not share a flag
// registration — each declares its own — and one that delegates its logic to
// repo clone's shared resolver can drift into promising a slug that resolver
// then rejects, with nothing to catch it when its behaviour test passes a host.
//
// `repo mirror list --cluster` is deliberately absent: it is a server-side
// filter that takes either spelling, not a target.
func TestTargetingClusterFlagsTakeAHost(t *testing.T) {
	t.Parallel()
	for name, newCmd := range map[string]func() *cobra.Command{
		"repo mirror add":    newRepoMirrorAddCmd,
		"repo mirror remove": newRepoMirrorRemoveCmd,
		"repo clone":         newRepoCloneCmd,
		"repo remote add":    newRepoRemoteAddCmd,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := newCmd()
			flag := cmd.Flags().Lookup("cluster")
			require.NotNil(t, flag)
			require.Contains(t, flag.Usage, "Cluster host", "--cluster names a cluster by its public host")
			require.NotContains(t, flag.Usage, "slug")
			for _, line := range strings.Split(cmd.Example, "\n") {
				if _, after, found := strings.Cut(line, "--cluster "); found {
					require.Contains(t, strings.Fields(after)[0], ".",
						"an example must show a host, which a bare slug is not: %s", strings.TrimSpace(line))
				}
			}
		})
	}
}

// runMirrorVerb runs `entire repo mirror <args>` to its first failure. Every
// call here is built to stop before any network: an unusable --cluster, or the
// confirmation a non-interactive detach refuses.
func runMirrorVerb(t *testing.T, args ...string) error {
	t.Helper()
	cmd := newRepoCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"mirror"}, args...))
	return cmd.ExecuteContext(t.Context())
}

// An entire.com URL is the path it spells on every mirror verb: the same
// outcome, the same message, whichever way the repo is typed.
func TestMirrorVerbs_AcceptEntireComURLs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		path, url  []string
		wantSubstr string
	}{
		{
			name:       "add",
			path:       []string{"add", "/gh/o/r", "--cluster", "bad host"},
			url:        []string{"add", "https://entire.com/gh/o/r", "--cluster", "bad host"},
			wantSubstr: "invalid --cluster",
		},
		{
			name:       "remove",
			path:       []string{"remove", "/gh/o/r", "--cluster", "bad host"},
			url:        []string{"remove", "https://entire.com/gh/o/r", "--cluster", "bad host"},
			wantSubstr: "invalid --cluster",
		},
		{
			name:       "detach",
			path:       []string{"detach", "/gh/o/r", "--into", "/et/proj/repo"},
			url:        []string{"detach", "https://entire.com/gh/o/r", "--into", "https://entire.com/et/proj/repo"},
			wantSubstr: "refusing to detach gh/o/r without confirmation",
		},
		{
			name:       "detach url repo only",
			path:       []string{"detach", "/gh/o/r", "--into", "/et/proj/repo"},
			url:        []string{"detach", "https://entire.com/gh/o/r", "--into", "/et/proj/repo"},
			wantSubstr: "refusing to detach gh/o/r without confirmation",
		},
		{
			name:       "detach url into only",
			path:       []string{"detach", "/gh/o/r", "--into", "/et/proj/repo"},
			url:        []string{"detach", "/gh/o/r", "--into", "entire.com/et/proj/repo"},
			wantSubstr: "refusing to detach gh/o/r without confirmation",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pathErr := runMirrorVerb(t, tc.path...)
			urlErr := runMirrorVerb(t, tc.url...)
			require.ErrorContains(t, pathErr, tc.wantSubstr)
			require.ErrorContains(t, urlErr, tc.wantSubstr)
			require.Equal(t, pathErr.Error(), urlErr.Error())
		})
	}
}

// A malformed URL is echoed as typed, and a credentialed one never reaches the
// message with its secret.
func TestMirrorVerbs_URLErrorsEchoTypedAndRedacted(t *testing.T) {
	t.Parallel()

	const cred = "https://user:secret@entire.com/gh/o/r"
	for _, args := range [][]string{
		{"add", cred},
		{"remove", cred},
		{"resync", cred},
		{"detach", cred, "--into", "/et/proj/repo"},
		{"detach", "/gh/o/r", "--into", "https://user:secret@entire.com/et/proj/repo"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()
			err := runMirrorVerb(t, args...)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
		})
	}

	err := runMirrorVerb(t, "add", "https://entire.com/gh/o")
	require.ErrorContains(t, err, `"https://entire.com/gh/o"`)
}

// --timeout and the cluster host is --cluster, not a positional.
func TestRepoMirrorAdd_Flags(t *testing.T) {
	t.Parallel()

	add := newRepoMirrorAddCmd()
	timeout := add.Flags().Lookup("timeout")
	require.NotNil(t, timeout)
	require.Equal(t, "How long to wait for mirror request submission, placement, and clone readiness (0 waits indefinitely)", timeout.Usage)
	require.NotNil(t, add.Flags().Lookup("cluster"))
	require.ErrorContains(t, add.Args(add, []string{"github.com/o/r", "aws-us-east-2.entire.io"}), "accepts at most 1 arg")
}

// TestReportMirrorResults pins the presentation every add now shares — one
// repo on one cluster reports exactly like several on several, because the
// one-shot path and the wizard hand the same results to the same reporter.
func TestReportMirrorResults(t *testing.T) {
	t.Parallel()
	const mirrorURL = "entire://eu-west-1.entire.io/gh/octocat/hello-world"

	t.Run("a ready row is listed and offered as clone and remote commands", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", clusterHost: "eu-west-1.entire.io", status: mirrorStatusReady, cloneURL: mirrorURL},
		})
		require.NoError(t, err)
		require.Contains(t, out.String(), "/gh/octocat/hello-world")
		require.Contains(t, out.String(), "git clone "+mirrorURL)
		require.Contains(t, out.String(), "entire repo remote add origin --override --cluster eu-west-1.entire.io\n")
		require.Contains(t, out.String(), "(replaces its current URL)", "--override drops the old URL, so the hint must say so")
		require.NotContains(t, out.String(), "run one line", "a single cluster has no choice to make")
	})

	// The remote command reads the repo from the checkout it runs in, so it is
	// one line per cluster however many repos landed there: several repos on
	// one cluster share a line, and each extra cluster adds one.
	t.Run("remote commands are one per cluster, not per mirror", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", clusterHost: "eu-west-1.entire.io", status: mirrorStatusReady, cloneURL: mirrorURL},
			{forge: mirrorCloneForge, owner: "octocat", repo: "spoon-knife", regionLabel: "eu-west-1", clusterHost: "eu-west-1.entire.io", status: mirrorStatusReady, cloneURL: "entire://eu-west-1.entire.io/gh/octocat/spoon-knife"},
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "aws-us-east-2", clusterHost: "aws-us-east-2.entire.io", status: mirrorStatusReady, cloneURL: "entire://aws-us-east-2.entire.io/gh/octocat/hello-world"},
		})
		require.NoError(t, err)
		require.Equal(t, 3, strings.Count(out.String(), "git clone "))
		require.Equal(t, 2, strings.Count(out.String(), "entire repo remote add origin"))
		require.Contains(t, out.String(), "--cluster eu-west-1.entire.io\n")
		require.Contains(t, out.String(), "--cluster aws-us-east-2.entire.io\n")
		require.Contains(t, out.String(), "run one line", "two clusters are alternatives, not steps")
	})

	// An IPv6 literal is a valid cluster host, and pasted bare into zsh its
	// brackets glob ("no matches found") before git or entire ever runs. The
	// quotes follow the platform: cmd.exe keeps single quotes as part of the
	// argument, which validateClusterHost would then reject.
	t.Run("an IPv6 cluster host is shell-quoted in both commands", func(t *testing.T) {
		t.Parallel()
		const host = "[::1]:8080"
		const cloneURL = "entire://" + host + "/gh/octocat/hello-world"
		quote := func(s string) string { return "'" + s + "'" }
		if runtime.GOOS == "windows" {
			quote = func(s string) string { return `"` + s + `"` }
		}
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "local", clusterHost: host, status: mirrorStatusReady, cloneURL: cloneURL},
		})
		require.NoError(t, err)
		require.Contains(t, out.String(), "git clone "+quote(cloneURL)+"\n")
		require.Contains(t, out.String(), "entire repo remote add origin --override --cluster "+quote(host)+"\n")
	})

	// A placement that is registered but not yet cloned must not be offered as
	// a clone command: the URL does not work yet.
	t.Run("a registered row is listed without a clone command", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", status: mirrorStatusRegistered, cloneURL: mirrorURL},
		})
		require.NoError(t, err)
		require.Contains(t, out.String(), mirrorStatusRegistered)
		require.NotContains(t, out.String(), "git clone")
		require.NotContains(t, out.String(), "entire repo remote add")
	})

	// A clone the wait gave up on is still running on the server: the row says
	// so, the command does not fail, the URL is not offered yet (it does not
	// work until the clone lands), and the reader is told how to check on it.
	t.Run("a still-syncing row exits zero and names the command to check on it", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", clusterHost: "eu-west-1.entire.io", status: mirrorStatusSyncing, cloneURL: mirrorURL},
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "aws-us-east-2", clusterHost: "aws-us-east-2.entire.io", status: mirrorStatusSyncing, cloneURL: "entire://aws-us-east-2.entire.io/gh/octocat/hello-world"},
		})
		require.NoError(t, err)
		require.Contains(t, out.String(), mirrorStatusSyncing)
		require.NotContains(t, out.String(), mirrorStatusTimedOut)
		require.Contains(t, out.String(), "The initial clone is still running in the background")
		require.Equal(t, 1, strings.Count(out.String(), "entire repo view gh/octocat/hello-world\n"), "one check command per repo, not per cluster")
		require.NotContains(t, out.String(), "git clone")
		require.NotContains(t, out.String(), "entire repo remote add")
		require.Empty(t, errW.String())
	})

	t.Run("several still-syncing repos each get a check command", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", status: mirrorStatusSyncing, cloneURL: mirrorURL},
			{forge: mirrorCloneForge, owner: "octocat", repo: "spoon-knife", regionLabel: "eu-west-1", status: mirrorStatusSyncing, cloneURL: "entire://eu-west-1.entire.io/gh/octocat/spoon-knife"},
		})
		require.NoError(t, err)
		require.Contains(t, out.String(), "These initial clones are still running in the background")
		require.Contains(t, out.String(), "entire repo view gh/octocat/hello-world\n")
		require.Contains(t, out.String(), "entire repo view gh/octocat/spoon-knife\n")
	})

	// Still syncing is not a failure, but it must not mask one either: a
	// failed row in the same run still fails the command, and only the failed
	// row is named on stderr.
	t.Run("a still-syncing row beside a failure still exits non-zero", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", status: mirrorStatusSyncing, cloneURL: mirrorURL},
			{forge: mirrorCloneForge, owner: "octocat", repo: "spoon-knife", regionLabel: "eu-west-1", status: mirrorStatusFailed, err: errors.New("the initial clone failed; contact support")},
		})
		var silent *SilentError
		require.ErrorAs(t, err, &silent)
		require.ErrorContains(t, err, "1 mirror(s) failed")
		require.Contains(t, out.String(), "entire repo view gh/octocat/hello-world\n")
		require.NotContains(t, out.String(), "entire repo view /gh/octocat/spoon-knife")
		require.Contains(t, errW.String(), "gh/octocat/spoon-knife @ eu-west-1: the initial clone failed")
		require.NotContains(t, errW.String(), "hello-world")
	})

	// One failure fails the command but must not hide the ones that worked:
	// the table still lists everything, and the error names only the failures.
	t.Run("a partial failure exits non-zero and still reports the successes", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		err := reportMirrorResults(&out, &errW, []mirrorResult{
			{forge: mirrorCloneForge, owner: "octocat", repo: "hello-world", regionLabel: "eu-west-1", status: mirrorStatusReady, cloneURL: mirrorURL},
			{forge: nativeCloneForge, owner: "acme", repo: "web", regionLabel: "aws-ap-south-1", status: mirrorStatusFailed, err: errors.New("the seed failed")},
		})
		var silent *SilentError
		require.ErrorAs(t, err, &silent)
		require.ErrorContains(t, err, "1 mirror(s) failed")
		require.Contains(t, out.String(), "git clone "+mirrorURL, "the successful one is still usable")
		require.Contains(t, errW.String(), "et/acme/web @ aws-ap-south-1: the seed failed")
	})

	t.Run("no results prints nothing", func(t *testing.T) {
		t.Parallel()
		var out, errW bytes.Buffer
		require.NoError(t, reportMirrorResults(&out, &errW, nil))
		require.Empty(t, out.String())
	})
}

// recordedRequest captures the routing facts a command-level test asserts on:
// which endpoint the list command hit and with what query.
type recordedRequest struct {
	method string
	path   string
	query  url.Values
}

// onboardedEntry builds a /repos index entry for a GitHub mirror with a single
// ready placement on the given cluster slug — provider and the placement flag
// set the way the live index sets them for a mirror.
func onboardedEntry(fullName, visibility, slug string) coreapi.RepoIndexEntry {
	return coreapi.RepoIndexEntry{
		FullName:   fullName,
		Visibility: visibility,
		Provider:   coreapi.NewOptString(repoProviderGitHub),
		Placements: []coreapi.RepoPlacement{{ClusterSlug: slug, Status: coreapi.RepoPlacementStatusReady, Mirror: true}},
	}
}

// nativeEntry is an Entire-native repo, e.g. one created by `entire repo
// create`: provider "entire" and every placement mirror:false, as the live
// index returns them.
func nativeEntry(fullName, visibility, slug string) coreapi.RepoIndexEntry {
	return coreapi.RepoIndexEntry{
		FullName:   fullName,
		Visibility: visibility,
		Provider:   coreapi.NewOptString(repoProviderEntire),
		Placements: []coreapi.RepoPlacement{{ClusterSlug: slug, Status: coreapi.RepoPlacementStatusReady, Mirror: false}},
	}
}

// onboardedMulti builds a /repos entry placed on several clusters (all ready),
// so multi-placement grouping and the CLUSTERS cell are observable.
func onboardedMulti(fullName, visibility string, slugs ...string) coreapi.RepoIndexEntry {
	e := coreapi.RepoIndexEntry{FullName: fullName, Visibility: visibility, Provider: coreapi.NewOptString(repoProviderGitHub)}
	for _, s := range slugs {
		e.Placements = append(e.Placements, coreapi.RepoPlacement{ClusterSlug: s, Status: coreapi.RepoPlacementStatusReady, Mirror: true})
	}
	return e
}

// candidateEntry builds a /repos index entry for an onboardable GitHub repo.
func candidateEntry(fullName, visibility string, access coreapi.RepoCandidateAccess, onboardable bool) coreapi.RepoIndexEntry {
	return coreapi.RepoIndexEntry{
		FullName:   fullName,
		Visibility: visibility,
		Candidate:  coreapi.NewOptRepoCandidate(coreapi.RepoCandidate{Access: access, Onboardable: onboardable}),
	}
}

// Paths the fake control-plane servers below route on.
const (
	testClustersPath = "/api/v1/clusters"
	testReposPath    = "/api/v1/repos"
)

// bulkEntries builds n onboarded /repos entries named <prefix>/repo-0000…,
// for tests that need to cross the fetch budget.
func bulkEntries(prefix string, n int) []coreapi.RepoIndexEntry {
	entries := make([]coreapi.RepoIndexEntry, 0, n)
	for i := range n {
		entries = append(entries, onboardedEntry(fmt.Sprintf("%s/repo-%04d", prefix, i), "private", "us"))
	}
	return entries
}

// serveRepoList stands up a fake control-plane serving the two endpoints the
// merged `list` calls: GET /clusters (the slug→host catalog used to synthesise
// clone URLs) and GET /repos?scope=all (the directory). It points the
// active-context client seam at the server for the test. Only the /repos
// request is delivered on the returned channel — receiving it after the command
// runs is the happens-before edge that synchronises handler-goroutine writes
// with test-goroutine reads (HTTP completion alone is not an edge the race
// detector recognises; see TestBearerOnlySource_NoCookieOnTheWire). Buffered so
// the handler never blocks on the send.
func serveRepoList(t *testing.T, repos []coreapi.RepoIndexEntry, clusters []coreapi.Cluster, truncated bool) <-chan recordedRequest {
	t.Helper()
	recCh := make(chan recordedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case testClustersPath:
			if err := printJSON(w, &coreapi.ListClustersOutputBody{Clusters: clusters}); err != nil {
				t.Errorf("encode clusters response: %v", err)
			}
		case testReposPath:
			if err := printJSON(w, &coreapi.ListReposOutputBody{Repos: repos, Truncated: truncated}); err != nil {
				t.Errorf("encode repos response: %v", err)
			}
			recCh <- recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
	return recCh
}

// serveClusters stands up a fake control plane serving only GET /clusters, for
// the paths whose whole job is turning a cluster slug into its public host. It
// points the active-context client seam at the server for the test.
func serveClusters(t *testing.T, clusters []coreapi.Cluster) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != testClustersPath {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := printJSON(w, &coreapi.ListClustersOutputBody{Clusters: clusters}); err != nil {
			t.Errorf("encode clusters response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
}

// serveRepoListPaged is serveRepoList with a keyset-paginated /repos: each call
// answers with the page addressed by the pageToken query param ("" is the first
// page), echoing that page's NextPageToken so the client can walk the chain.
// Every /repos request is delivered on the returned channel (buffered to the
// page count so the handler never blocks).
func serveRepoListPaged(t *testing.T, pages []coreapi.ListReposOutputBody, clusters []coreapi.Cluster) <-chan recordedRequest {
	t.Helper()
	tokenToPage := make(map[string]coreapi.ListReposOutputBody, len(pages))
	for i, p := range pages {
		token := ""
		if i > 0 {
			token = pages[i-1].NextPageToken.Or("")
			require.NotEmpty(t, token, "every page but the last needs a NextPageToken linking to the next one")
		}
		tokenToPage[token] = p
	}
	recCh := make(chan recordedRequest, len(pages))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case testClustersPath:
			if err := printJSON(w, &coreapi.ListClustersOutputBody{Clusters: clusters}); err != nil {
				t.Errorf("encode clusters response: %v", err)
			}
		case testReposPath:
			page, ok := tokenToPage[r.URL.Query().Get("pageToken")]
			if !ok {
				t.Errorf("unexpected pageToken %q", r.URL.Query().Get("pageToken"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := printJSON(w, &page); err != nil {
				t.Errorf("encode repos response: %v", err)
			}
			recCh <- recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
	return recCh
}

// serveRepoListClustersError is serveRepoList with a failing /clusters catalog:
// /repos answers normally but the slug→host lookup 500s, so `list` must fail
// instead of returning mirror rows with silently empty clone URLs. Points the
// active-context client seam at the server for the test.
func serveRepoListClustersError(t *testing.T, repos []coreapi.RepoIndexEntry) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testClustersPath:
			w.WriteHeader(http.StatusInternalServerError)
		case testReposPath:
			w.Header().Set("Content-Type", "application/json")
			if err := printJSON(w, &coreapi.ListReposOutputBody{Repos: repos}); err != nil {
				t.Errorf("encode repos response: %v", err)
			}
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
}

// execMirrorList runs `list` under a parent that carries the control-plane
// persistent flags (--insecure-http-auth); --json is a local flag on the list
// command itself, so tests can exercise --json and the client-side --name/--sort
// together.
func execMirrorList(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	parent := &cobra.Command{Use: "mirror"}
	addControlPlaneFlags(parent)
	parent.AddCommand(newRepoMirrorListCmd())
	var out, errOut bytes.Buffer
	parent.SetOut(&out)
	parent.SetErr(&errOut)
	parent.SetArgs(append([]string{"list"}, args...))
	err = parent.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

// runMirrorList executes `repo mirror list` with args against the fake server,
// returning stdout (the table/JSON) and stderr (the routing banner).
func runMirrorList(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	stdout, stderr, err := execMirrorList(t, args...)
	require.NoError(t, err)
	return stdout, stderr
}

// TestRepoMirrorList_Merged pins the merged `repo mirror list`: one table from a
// single GET /repos?scope=all, with existing mirrors (one row per repo: clusters
// + clone status) and onboardable candidates (access + availability)
// interleaved. Per-row formatting is covered by TestRepoDirCells; this pins
// the end-to-end routing and rendering.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoMirrorList_Merged(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}

	t.Run("mirrors and candidates render in one table via scope=all", func(t *testing.T) {
		recCh := serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
			candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true),
			candidateEntry("alice/dotfiles", "private", coreapi.RepoCandidateAccessRead, false),
		}, clusters, false)
		stdout, stderr := runMirrorList(t)
		rec := <-recCh

		require.Equal(t, http.MethodGet, rec.method)
		require.Equal(t, testReposPath, rec.path)
		require.Equal(t, "all", rec.query.Get("scope"), "list must request the unified directory")
		require.Contains(t, stderr, "Listing repos on")
		for _, h := range []string{"NAME", "CLUSTERS", "VISIBILITY", "STATUS", "ACCESS"} {
			require.Contains(t, stdout, h)
		}
		// Mirror row: cluster host + clone status, access dashed.
		require.Regexp(t, `acme/web\s+aws-us-east-2\.entire\.io\s+Private\s+ready`, stdout)
		// Candidate rows: availability status + access, clusters dashed.
		require.Contains(t, stdout, "acme/marketing")
		require.Contains(t, stdout, "available")
		require.Contains(t, stdout, "admin")
		require.Contains(t, stdout, "alice/dotfiles")
		require.Contains(t, stdout, "owner-only")
		// The NAME cell is the handle into the detail view.
		require.Contains(t, stderr, "entire repo view gh/<owner>/<repo>")
	})

	t.Run("a multi-cluster repo lists once, clusters joined in one cell", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedMulti("acme/web", "private", "us", "eu"),
		}, []coreapi.Cluster{
			{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"},
			{Slug: "eu", PublicUrl: "https://eu-west-1.entire.io"},
		}, false)
		stdout, _ := runMirrorList(t)
		require.Equal(t, 1, strings.Count(stdout, "acme/web"), "one row per repo, not one per placement")
		require.Regexp(t, `acme/web\s+aws-us-east-2\.entire\.io, eu-west-1\.entire\.io\s+Private\s+ready`, stdout)
	})

	t.Run("the detail hint is withheld from empty tables and --json", func(t *testing.T) {
		serveRepoList(t, nil, clusters, false)
		_, stderr := runMirrorList(t)
		require.NotContains(t, stderr, "repo view", "no rows, nothing to drill into")

		serveRepoList(t, []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")}, clusters, false)
		_, stderr = runMirrorList(t, "--json")
		require.NotContains(t, stderr, "repo view", "scripts already get nested placements in the rows")
	})

	t.Run("empty directory prints the empty sentence", func(t *testing.T) {
		serveRepoList(t, nil, clusters, false)
		stdout, _ := runMirrorList(t)
		require.Contains(t, stdout, "No repos found.")
	})

	t.Run("the directory follows nextPageToken across every page", func(t *testing.T) {
		recCh := serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")},
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true)},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t)

		// The command has returned, so every request it made is already
		// buffered; a non-blocking receive distinguishes "never fetched the
		// second page" from a hang.
		first := <-recCh
		require.Empty(t, first.query.Get("pageToken"), "the first request starts the chain")
		select {
		case second := <-recCh:
			require.Equal(t, "p2", second.query.Get("pageToken"), "the second request passes the cursor back")
		default:
			t.Fatal("the directory stopped after page 1 instead of following nextPageToken")
		}
		require.Contains(t, stdout, "acme/web", "page-1 row renders")
		require.Contains(t, stdout, "acme/marketing", "page-2 row renders")
		require.NotContains(t, stderr, "truncated", "a fully-walked chain is not a truncated directory")
	})

	t.Run("--limit caps rows after the default name sort", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("zeta/last", "private", "us"),
			onboardedEntry("acme/web", "private", "us"),
			onboardedEntry("mid/way", "private", "us"),
		}, clusters, false)
		stdout, _ := runMirrorList(t, "--limit", "2")
		require.Contains(t, stdout, "acme/web")
		require.Contains(t, stdout, "mid/way")
		require.NotContains(t, stdout, "zeta/last", "sorted last, so --limit 2 drops it")
	})

	t.Run("--limit composes with filters before capping", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
			candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true),
			candidateEntry("acme/site", "public", coreapi.RepoCandidateAccessAdmin, true),
		}, clusters, false)
		stdout, _ := runMirrorList(t, "--status", "available", "--limit", "1")
		require.Contains(t, stdout, "acme/marketing", "first available candidate by name survives")
		require.NotContains(t, stdout, "acme/site", "capped after the filter")
		require.NotContains(t, stdout, "acme/web", "filtered out before the cap")
	})

	t.Run("a negative --limit fails fast", func(t *testing.T) {
		serveRepoList(t, nil, clusters, false)
		err := runMirrorListErr(t, "--limit", "-1")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--limit")
	})
}

// TestRepoMirrorList_FetchBudget pins the bounded cursor walk: by default at
// most coreListFetchBudget entries are fetched (raised to --limit when larger),
// a partial window is disclosed on stderr — including for --json — and --all
// lifts the bound entirely.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoMirrorList_FetchBudget(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}

	t.Run("the default fetch budget stops the walk and discloses the partial window", func(t *testing.T) {
		recCh := serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         bulkEntries("bulk", 1000),
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t)

		require.NotContains(t, stdout, "tail/end", "the walk must stop at the budget, not fetch page 2")
		<-recCh
		select {
		case rec := <-recCh:
			t.Fatalf("no second page request expected, got one with pageToken=%q", rec.query.Get("pageToken"))
		default:
		}
		require.Contains(t, stderr, "first 1000", "the note says how much was fetched")
		require.Contains(t, stderr, "local", "the note says filters/sort ran locally over the window")
		require.Contains(t, stderr, "--all", "the note points at the escape hatch")
	})

	t.Run("--all walks past the budget and prints no note", func(t *testing.T) {
		serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         bulkEntries("bulk", 1000),
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t, "--all")
		require.Contains(t, stdout, "tail/end", "--all fetches the full directory")
		require.NotContains(t, stderr, "--all", "a complete walk needs no note")
	})

	t.Run("--limit above the budget raises the fetch budget to match", func(t *testing.T) {
		serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         bulkEntries("aaa", 1000),
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos:         bulkEntries("bbb", 500),
				NextPageToken: coreapi.NewOptString("p3"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t, "--limit", "1200")
		require.Contains(t, stdout, "bbb/repo-0100", "rows past the default budget are shown when --limit asks for them")
		require.NotContains(t, stdout, "tail/end", "the walk still stops once --limit is satisfiable")
		require.Contains(t, stderr, "first 1500", "the note reports the real fetched count")
	})

	t.Run("a capped page mid-chain does not warn once the cursor walks past it", func(t *testing.T) {
		serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")},
				NextPageToken: coreapi.NewOptString("p2"),
				Truncated:     true,
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("acme/api", "private", "us")},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t)
		require.Contains(t, stdout, "acme/api", "the chain was walked to the end")
		require.NotContains(t, stderr, "truncated", "nothing was left unseen, so no warning")
	})

	t.Run("truncated result warns on stderr, not stdout", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
		}, clusters, true)
		stdout, stderr := runMirrorList(t)
		require.Contains(t, stderr, "truncated")
		require.NotContains(t, stdout, "truncated")
	})

	t.Run("truncated warning reaches --json runs on stderr", func(t *testing.T) {
		// Same rationale as the partial-window note: a script acting on
		// silently truncated data is the worst outcome, and stderr never
		// corrupts the stdout JSON.
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
		}, clusters, true)
		stdout, stderr := runMirrorList(t, "--json")
		require.Contains(t, stderr, "truncated")
		require.Contains(t, stdout, `"cloneUrl"`, "--json emits the directory rows with nested placements")
	})

	t.Run("a catalog fetch failure fails the whole command", func(t *testing.T) {
		// The clone URL is the payload of a mirror listing and --json suppresses
		// the banner, so a catalog error must abort rather than hand back rows
		// with silently empty clone URLs.
		serveRepoListClustersError(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
		})
		err := runMirrorListErr(t)
		require.Error(t, err)
	})

	t.Run("a malformed catalog publicUrl lists the mirror without a clone URL, never a spoofed one", func(t *testing.T) {
		// The `bad` cluster's publicUrl smuggles evil.com via userinfo; it must
		// never produce a clone URL. The mirror still lists — its slug in
		// CLUSTERS — and its --json placement carries no cloneUrl. The healthy
		// cluster's clone URL is unaffected.
		serve := func(t *testing.T) {
			t.Helper()
			serveRepoList(t, []coreapi.RepoIndexEntry{
				onboardedEntry("acme/web", "private", "us"),
				onboardedEntry("acme/bad", "private", "bad"),
			}, []coreapi.Cluster{
				{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"},
				{Slug: "bad", PublicUrl: "https://aws-us-east-2.entire.io@evil.com"},
			}, false)
		}
		serve(t)
		stdout, stderr, err := execMirrorList(t)
		require.NoError(t, err)
		require.Contains(t, stdout, "acme/bad", "the mirror is still listed")
		require.Regexp(t, `acme/bad\s+bad\s+`, stdout, "the unresolvable cluster still names itself in CLUSTERS")
		require.NotContains(t, stdout, "evil.com", "a spoofed host must never reach the output")
		require.NotContains(t, stderr, "omitted", "no warning: the row is kept")

		serve(t)
		stdout, _, err = execMirrorList(t, "--json")
		require.NoError(t, err)
		require.Contains(t, stdout, "entire://aws-us-east-2.entire.io/gh/acme/web", "the healthy placement keeps its clone URL")
		require.NotContains(t, stdout, "evil.com", "a spoofed host must never reach a clone URL")
	})
}

// runMirrorListErr is runMirrorList for the error paths (bad --sort column): it
// returns the command error instead of asserting success.
func runMirrorListErr(t *testing.T, args ...string) error {
	t.Helper()
	_, _, err := execMirrorList(t, args...)
	return err
}

// requireOrder asserts each needle appears in s, in the given order. It guards
// presence first: strings.Index returns -1 for an absent needle, so a bare
// index comparison would pass when the earlier needle is missing entirely
// (-1 < anyPresentIndex). This fails loudly instead.
func requireOrder(t *testing.T, s string, needles ...string) {
	t.Helper()
	prev := -1
	for _, n := range needles {
		i := strings.Index(s, n)
		require.GreaterOrEqualf(t, i, 0, "expected %q in output", n)
		require.Greaterf(t, i, prev, "expected %q to come after the previous item", n)
		prev = i
	}
}

// TestRepoMirrorList_FilterSort pins the client-side --name/--owner/--cluster
// filters and --sort applied to the merged `repo mirror list` before rendering,
// so they shape both the table and --json output.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoMirrorList_FilterSort(t *testing.T) {
	clusters := []coreapi.Cluster{
		{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"},
		{Slug: "eu", PublicUrl: "https://eu-west-1.entire.io"},
	}
	repos := func() []coreapi.RepoIndexEntry {
		return []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
			onboardedEntry("acme/cli", "public", "us"),
			onboardedEntry("other/api", "public", "eu"),
		}
	}

	t.Run("--name narrows the table by owner/repo substring", func(t *testing.T) {
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t, "--name", "cli")
		require.Contains(t, stdout, "acme/cli")
		require.NotContains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "other/api")
	})

	t.Run("--name matches the owner/repo form shown in the NAME column", func(t *testing.T) {
		// A value copied straight from the displayed NAME column must match the
		// row it came from; filtering on the bare repo name would drop it.
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t, "--name", "acme/web")
		require.Contains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "acme/cli")
		require.NotContains(t, stdout, "other/api")
	})

	t.Run("--owner narrows to a single owner login", func(t *testing.T) {
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t, "--owner", "acme")
		require.Contains(t, stdout, "acme/web")
		require.Contains(t, stdout, "acme/cli")
		require.NotContains(t, stdout, "other/api")
	})

	t.Run("--cluster keeps only mirrors on that cluster and drops candidates", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
			onboardedEntry("other/api", "public", "eu"),
			candidateEntry("acme/mkt", "public", coreapi.RepoCandidateAccessAdmin, true),
		}, clusters, false)
		// --cluster takes the host, which is also what the CLUSTERS cell prints:
		// the filter is client-side over these rows, so the two must agree.
		stdout, _ := runMirrorList(t, "--cluster", "aws-us-east-2.entire.io")
		require.Contains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "other/api", "the eu mirror must be dropped")
		require.NotContains(t, stdout, "acme/mkt", "candidates are cluster-agnostic and dropped by --cluster")
	})

	t.Run("--status filters by exact status across both row types", func(t *testing.T) {
		mixed := func() []coreapi.RepoIndexEntry {
			return []coreapi.RepoIndexEntry{
				onboardedEntry("acme/web", "private", "us"),                                  // mirror → STATUS "ready"
				candidateEntry("acme/mkt", "public", coreapi.RepoCandidateAccessAdmin, true), // candidate → STATUS "available"
			}
		}
		serveRepoList(t, mixed(), clusters, false)
		stdout, _ := runMirrorList(t, "--status", "ready")
		require.Contains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "acme/mkt", "available candidate dropped by --status ready")

		serveRepoList(t, mixed(), clusters, false)
		stdout, _ = runMirrorList(t, "--status", "available")
		require.Contains(t, stdout, "acme/mkt")
		require.NotContains(t, stdout, "acme/web", "ready mirror dropped by --status available")
	})

	t.Run("--status is case-insensitive", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "public", "us")}, clusters, false)
		stdout, _ := runMirrorList(t, "--status", "READY")
		require.Contains(t, stdout, "acme/web")
	})

	t.Run("--status matches any placement of a mixed-status repo", func(t *testing.T) {
		// One placement failed, the other ready: the STATUS cell reads
		// "mixed", but hunting failures with --status failed must still
		// surface the repo — and --status mixed matches the displayed cell.
		mixedRepo := func() []coreapi.RepoIndexEntry {
			return []coreapi.RepoIndexEntry{
				{FullName: "acme/web", Visibility: "private", Placements: []coreapi.RepoPlacement{
					{ClusterSlug: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: true},
					{ClusterSlug: "eu", Status: coreapi.RepoPlacementStatusFailed, Mirror: true},
				}},
				onboardedEntry("acme/fine", "private", "us"),
			}
		}
		serveRepoList(t, mixedRepo(), clusters, false)
		stdout, _ := runMirrorList(t, "--status", "failed")
		require.Contains(t, stdout, "acme/web", "a failed placement must surface the repo")
		require.NotContains(t, stdout, "acme/fine")

		serveRepoList(t, mixedRepo(), clusters, false)
		stdout, _ = runMirrorList(t, "--status", "mixed")
		require.Contains(t, stdout, "acme/web", "--status matches the displayed cell too")
		require.NotContains(t, stdout, "acme/fine")
	})

	t.Run("--mirrored and --available split the two row types", func(t *testing.T) {
		both := func() []coreapi.RepoIndexEntry {
			return []coreapi.RepoIndexEntry{
				onboardedEntry("acme/web", "private", "us"),
				candidateEntry("acme/mkt", "public", coreapi.RepoCandidateAccessAdmin, true),
				candidateEntry("alice/x", "private", coreapi.RepoCandidateAccessRead, false), // owner-only candidate
			}
		}
		serveRepoList(t, both(), clusters, false)
		stdout, _ := runMirrorList(t, "--mirrored")
		require.Contains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "acme/mkt", "candidate dropped by --mirrored")
		require.NotContains(t, stdout, "alice/x")
		require.Contains(t, stdout, "ACCESS", "--mirrored keeps the mirror list's columns; only `repo list` drops ACCESS")

		serveRepoList(t, both(), clusters, false)
		stdout, _ = runMirrorList(t, "--available")
		require.Contains(t, stdout, "acme/mkt")
		require.Contains(t, stdout, "alice/x", "--available keeps every candidate, owner-only included")
		require.NotContains(t, stdout, "acme/web", "mirror dropped by --available")

		serveRepoList(t, both(), clusters, false)
		err := runMirrorListErr(t, "--mirrored", "--available")
		require.Error(t, err, "the two type filters are mutually exclusive")
	})

	t.Run("--access filters candidates and drops mirrors, which have no access", func(t *testing.T) {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"), // mirror → empty ACCESS
			candidateEntry("acme/adm", "public", coreapi.RepoCandidateAccessAdmin, true),
			candidateEntry("acme/rdo", "public", coreapi.RepoCandidateAccessRead, true),
		}, clusters, false)
		stdout, _ := runMirrorList(t, "--access", "admin")
		require.Contains(t, stdout, "acme/adm")
		require.NotContains(t, stdout, "acme/rdo", "read candidate dropped by --access admin")
		require.NotContains(t, stdout, "acme/web", "mirror has no access dimension and is dropped by --access")
	})

	t.Run("--private is tri-state (private / public / all)", func(t *testing.T) {
		mixed := func() []coreapi.RepoIndexEntry {
			return []coreapi.RepoIndexEntry{
				onboardedEntry("acme/secret", "private", "us"),
				onboardedEntry("acme/open", "public", "us"),
			}
		}
		// --private → private only.
		serveRepoList(t, mixed(), clusters, false)
		stdout, _ := runMirrorList(t, "--private")
		require.Contains(t, stdout, "acme/secret")
		require.NotContains(t, stdout, "acme/open", "public dropped by --private")

		// --private=false → public only.
		serveRepoList(t, mixed(), clusters, false)
		stdout, _ = runMirrorList(t, "--private=false")
		require.Contains(t, stdout, "acme/open")
		require.NotContains(t, stdout, "acme/secret", "private dropped by --private=false")

		// omitted → both (the flag is not Changed, so no filtering).
		serveRepoList(t, mixed(), clusters, false)
		stdout, _ = runMirrorList(t)
		require.Contains(t, stdout, "acme/secret")
		require.Contains(t, stdout, "acme/open")
	})

	t.Run("default output is owner/repo sorted", func(t *testing.T) {
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t)
		// acme/cli < acme/web < other/api by owner/repo
		requireOrder(t, stdout, "acme/cli", "acme/web", "other/api")
	})

	t.Run("--sort -name reverses the order", func(t *testing.T) {
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t, "--sort", "-name")
		requireOrder(t, stdout, "other/api", "acme/web", "acme/cli")
	})

	t.Run("--sort name resolves the NAME column by its key", func(t *testing.T) {
		// The NAME header carries an inline "(owner/repo)" display hint, but the
		// sort key is the plain "name" — --sort matches on key, not header.
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t, "--sort", "name")
		requireOrder(t, stdout, "acme/cli", "acme/web", "other/api")
	})

	t.Run("--name applies to --json and keeps [] not null", func(t *testing.T) {
		serveRepoList(t, repos(), clusters, false)
		stdout, _ := runMirrorList(t, "--name", "cli", "--json")
		require.Contains(t, stdout, `"repo": "gh/acme/cli"`, "--json carries the same ref the verbs accept")
		require.NotContains(t, stdout, `"repo": "acme/web"`)

		serveRepoList(t, repos(), clusters, false)
		stdout, _ = runMirrorList(t, "--name", "zzz", "--json")
		require.Contains(t, stdout, "[]")
		require.NotContains(t, stdout, "null")
	})

	t.Run("--sort access resolves the ACCESS column by its key", func(t *testing.T) {
		// A candidate-only column, so unit-level TestSortRepoDir (which uses
		// mirror rows) can't reach it: this pins that --sort resolves the kebab
		// key "access" end-to-end. "admin" < "read" ascending, so the admin row
		// sorts before the read row. The sort's tiebreak/direction/whitespace/
		// bad-column semantics are covered by TestSortRepoDir.
		serveRepoList(t, []coreapi.RepoIndexEntry{
			candidateEntry("acme/read-repo", "public", coreapi.RepoCandidateAccessRead, true),
			candidateEntry("acme/admin-repo", "public", coreapi.RepoCandidateAccessAdmin, true),
		}, clusters, false)
		stdout, _ := runMirrorList(t, "--sort", "access")
		requireOrder(t, stdout, "acme/admin-repo", "acme/read-repo")
	})
}

// TestParseHostedGitHubURL pins the one distinction between the two GitHub
// parsers: parseGitHubURL accepts an unqualified `owner/repo` (its callers took
// a GitHub argument and nothing else), while parseHostedGitHubURL requires the
// host to be named, because its caller must not attribute a forge-less pair to
// GitHub — `repo clone` offers such a pair both readings instead.
func TestParseHostedGitHubURL(t *testing.T) {
	t.Parallel()
	hosted := []string{
		"https://github.com/acme/app",
		"https://github.com/acme/app.git",
		"git@github.com:acme/app",
		"git@github.com:acme/app.git",
		"github.com/acme/app",
		"github.com/acme/app.git",
	}
	for _, raw := range hosted {
		owner, repo, err := parseHostedGitHubURL(raw)
		require.NoErrorf(t, err, "parseHostedGitHubURL(%q)", raw)
		require.Equal(t, "acme", owner)
		require.Equal(t, "app", repo)
	}

	// An unqualified pair names no forge; parseGitHubURL still takes it.
	_, _, err := parseHostedGitHubURL("acme/app")
	require.Error(t, err)
	owner, repo, err := parseGitHubURL("acme/app")
	require.NoError(t, err)
	require.Equal(t, "acme", owner)
	require.Equal(t, "app", repo)

	// The dot-only guard applies to the host-qualified form too, so a
	// `github.com/owner/..` ref is not attributed to GitHub either.
	_, _, err = parseHostedGitHubURL("github.com/acme/..")
	require.Error(t, err)
}

// TestParseGitHubURL is ported from entiredb's cmd/entire-repo/cli
// mirror_test.go, since parseGitHubURL was carried over verbatim.
func TestParseGitHubURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		url       string
		wantOwner string
		wantRepo  string
		wantErr   bool
	}{
		{name: "HTTPS", url: "https://github.com/entirehq/entiredb", wantOwner: "entirehq", wantRepo: "entiredb"},
		{name: "HTTPS with .git", url: "https://github.com/entirehq/entiredb.git", wantOwner: "entirehq", wantRepo: "entiredb"},
		{name: "SSH", url: "git@github.com:entirehq/entiredb", wantOwner: "entirehq", wantRepo: "entiredb"},
		{name: "SSH with .git", url: "git@github.com:entirehq/entiredb.git", wantOwner: "entirehq", wantRepo: "entiredb"},
		{name: "HTTP", url: "http://github.com/owner/repo", wantOwner: "owner", wantRepo: "repo"},
		{name: "bare with github.com prefix", url: "github.com/octocat/hello-world", wantOwner: "octocat", wantRepo: "hello-world"},
		{name: "bare github.com prefix with .git", url: "github.com/octocat/hello-world.git", wantOwner: "octocat", wantRepo: "hello-world"},
		{name: "bare owner/repo", url: "octocat/hello-world", wantOwner: "octocat", wantRepo: "hello-world"},
		{name: "bare lowercased", url: "OctoCat/Hello-World", wantOwner: "octocat", wantRepo: "hello-world"},
		{name: "repo with dot", url: "github.com/octocat/hello.world", wantOwner: "octocat", wantRepo: "hello.world"},
		{name: "repo with underscore", url: "octocat/hello_world", wantOwner: "octocat", wantRepo: "hello_world"},
		{name: "GitLab", url: "https://gitlab.com/owner/repo", wantErr: true},
		{name: "missing repo", url: "https://github.com/owner", wantErr: true},
		{name: "not a URL", url: "not-a-url", wantErr: true},
		{name: "entire URL", url: "entire://host/git/owner/repo", wantErr: true},
		// Parameter-smuggling shapes the tightened owner/repo charset rejects:
		// these would otherwise mutate the audience / probe URL built from
		// owner/repo.
		{name: "repo with query smuggle", url: "octocat/repo?bypass=1", wantErr: true},
		{name: "repo with fragment", url: "octocat/repo#anchor", wantErr: true},
		{name: "owner with at-sign", url: "a@b/repo", wantErr: true},
		{name: "repo with encoded slash", url: "octocat/repo%2fevil", wantErr: true},
		{name: "owner with dot-dot", url: "../repo", wantErr: true},
		{name: "owner with underscore (not a GitHub login)", url: "oct_cat/repo", wantErr: true},
		// Dot-only repo names pass the gitHubRepoPat charset (which allows
		// dots) but would embed a literal "." or ".." in the audience and
		// probe URL — reject at the boundary.
		{name: "dot-only repo", url: "github.com/owner/..", wantErr: true},
		{name: "single-dot repo", url: "github.com/owner/.", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			owner, repo, err := parseGitHubURL(tt.url)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseGitHubURL(%q) expected error, got %q/%q", tt.url, owner, repo)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGitHubURL(%q) unexpected error: %v", tt.url, err)
			}
			if owner != tt.wantOwner || repo != tt.wantRepo {
				t.Errorf("parseGitHubURL(%q) = %q/%q, want %q/%q", tt.url, owner, repo, tt.wantOwner, tt.wantRepo)
			}
		})
	}
}

func TestParseEntireCloneURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                   string
		raw                    string
		wantCluster, wantForge string
		wantOwner, wantRepo    string
		wantErr                bool
	}{
		{name: "github clone URL", raw: "entire://aws-eu-central-1.entire.io/gh/entirehq/entire-api",
			wantCluster: "aws-eu-central-1.entire.io", wantForge: mirrorCloneForge, wantOwner: "entirehq", wantRepo: "entire-api"},
		// The form the CLONE URL column prints for a native repo, which is why
		// it has to parse: a URL read out of the table is pasted back in.
		{name: "native clone URL", raw: "entire://aws-us-east-2.entire.io/et/acme/web",
			wantCluster: "aws-us-east-2.entire.io", wantForge: nativeCloneForge, wantOwner: "acme", wantRepo: "web"},
		// A trailing .git is decoration on either forge, in any case
		// (621ecf062a): git tooling reserves the suffix — Git LFS derives its
		// endpoint by appending it — so a repo literally named `foo.git` is
		// indistinguishable from `foo` to anything following that convention.
		// Delegating to parseMirrorRepoRef is what keeps this URL following the
		// rule without the URL parser restating it, which is how five
		// spellings of one rule got three of them wrong.
		{name: "native clone URL drops a trailing .git", raw: "entire://c.entire.io/et/acme/web.git",
			wantCluster: "c.entire.io", wantForge: nativeCloneForge, wantOwner: "acme", wantRepo: "web"},
		{name: "owner and repo lowercased", raw: "entire://c.entire.io/gh/OctoCat/Hello-World",
			wantCluster: "c.entire.io", wantForge: mirrorCloneForge, wantOwner: "octocat", wantRepo: "hello-world"},
		{name: "trailing .git is trimmed", raw: "entire://c.entire.io/gh/entireio/cli.git",
			wantCluster: "c.entire.io", wantForge: mirrorCloneForge, wantOwner: "entireio", wantRepo: "cli"},
		// The suffix is cut BEFORE the name is lowercased. Doing it the other
		// way round — which is what shipped — left ".GIT" in place for the
		// case-sensitive cut, then lowercased the whole thing to "cli.git": a
		// repo spelling no stored mirror can ever match, so the lookup
		// reported no such mirror for a clone URL git itself resolves.
		{name: "uppercase .GIT is trimmed, not lowercased into the name", raw: "entire://c.entire.io/gh/EntireIO/CLI.GIT",
			wantCluster: "c.entire.io", wantForge: mirrorCloneForge, wantOwner: "entireio", wantRepo: "cli"},
		{name: "mixed-case .Git is trimmed", raw: "entire://c.entire.io/gh/entireio/cli.Git",
			wantCluster: "c.entire.io", wantForge: mirrorCloneForge, wantOwner: "entireio", wantRepo: "cli"},
		// The same three on the native side, because this parser serves both
		// forges and the rule is one rule: whatever parseMirrorRepoRef decides
		// about a suffix, a clone URL of either kind inherits.
		{name: "uppercase .GIT is trimmed on a native URL", raw: "entire://c.entire.io/et/acme/Web.GIT",
			wantCluster: "c.entire.io", wantForge: nativeCloneForge, wantOwner: "acme", wantRepo: "Web"},
		{name: "a longer dotted extension is not the suffix, natively too", raw: "entire://c.entire.io/et/acme/web.gitignore",
			wantCluster: "c.entire.io", wantForge: nativeCloneForge, wantOwner: "acme", wantRepo: "web.gitignore"},
		{name: "interior dots in repo name are kept", raw: "entire://c.entire.io/gh/entirehq/entire-trails.el",
			wantCluster: "c.entire.io", wantForge: mirrorCloneForge, wantOwner: "entirehq", wantRepo: "entire-trails.el"},
		{name: "a longer dotted extension is not the suffix", raw: "entire://c.entire.io/gh/entireio/cli.gitignore",
			wantCluster: "c.entire.io", wantForge: mirrorCloneForge, wantOwner: "entireio", wantRepo: "cli.gitignore"},
		{name: "wrong scheme", raw: "https://c.entire.io/gh/a/b", wantErr: true},
		{name: "unknown forge segment", raw: "entire://c.entire.io/git/a/b", wantErr: true},
		{name: "missing repo", raw: "entire://c.entire.io/gh/a", wantErr: true},
		{name: "native missing repo", raw: "entire://c.entire.io/et/acme", wantErr: true},
		{name: "extra path segment", raw: "entire://c.entire.io/gh/a/b/c", wantErr: true},
		{name: "not a URL", raw: "not-a-url", wantErr: true},
		{name: "host with a URL metacharacter", raw: "entire://c.entire.io:8080:9090/gh/a/b", wantErr: true},
		// url.Parse splits userinfo off before filling Host, so validating
		// u.Host saw a clean "evil.com" and the CLI would dial it — from a URL
		// that reads as naming the real cluster.
		{name: "userinfo smuggling another host", raw: "entire://real-cluster.entire.io@evil.com/gh/a/b", wantErr: true},
		{name: "userinfo on a native URL", raw: "entire://real-cluster.entire.io@evil.com/et/acme/web", wantErr: true},
		{name: "a differently-cased scheme is still checked", raw: "ENTIRE://real-cluster.entire.io@evil.com/gh/a/b", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster, ref, err := parseEntireCloneURL(tt.raw)
			if tt.wantErr {
				require.Error(t, err, "parseEntireCloneURL(%q) = (%q, %+v)", tt.raw, cluster, ref)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCluster, cluster)
			require.Equal(t, mirrorRepoRef{forge: tt.wantForge, owner: tt.wantOwner, repo: tt.wantRepo}, ref)
		})
	}
}

// viewClusterHost is the cluster a `repo view` clone URL names in these tests;
// it is deliberately not one of detailClusters' public hosts, so a test that
// resolves on the wrong core cannot pass by coincidence.
const viewClusterHost = "eukanuba.partial.to"

// seamActive / seamCluster point the two core-client constructors at a test
// server for the duration of one test. Which one a command reaches is the
// routing question these tests ask, so they are always set as a pair: the one
// that must not be dialed is pointed at a t.Error.
func seamActive(t *testing.T, fn func(context.Context) (*coreapi.Client, error)) {
	t.Helper()
	prev := activeCoreClient
	activeCoreClient = fn
	t.Cleanup(func() { activeCoreClient = prev })
}

func seamCluster(t *testing.T, fn func(context.Context, string) (*coreapi.Client, error)) {
	t.Helper()
	prev := clusterCoreClient
	clusterCoreClient = fn
	t.Cleanup(func() { clusterCoreClient = prev })
}

// runRepoView runs `repo view` under the real `repo` parent, so the ref lands
// in the routing the command itself wires rather than one the test rebuilds.
func runRepoView(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRepoCmd()
	var out, errW bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errW)
	cmd.SetArgs(append([]string{"view"}, args...))
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

func TestRepoView_Routing(t *testing.T) {
	const clusterHost = viewClusterHost
	const cloneURL = "entire://" + clusterHost + "/gh/entirehq/librarian"

	t.Run("a malformed clone URL errors before dialing any core", func(t *testing.T) {
		seamActive(t, func(context.Context) (*coreapi.Client, error) {
			t.Error("a malformed clone URL dialed the active context's core")
			return nil, errors.New("no dial expected")
		})
		seamCluster(t, func(context.Context, string) (*coreapi.Client, error) {
			t.Error("a malformed clone URL dialed a cluster core")
			return nil, errors.New("no dial expected")
		})
		_, err := runRepoView(t, "entire://")
		require.Error(t, err)
		require.ErrorContains(t, err, `invalid clone URL "entire://"`)
	})

	// serveRepoDetail answers the two endpoints the owner/repo form uses: the
	// exact-match /repos?filter= lookup and the cluster catalog.
	serveRepoDetail := func(t *testing.T, repos []coreapi.RepoIndexEntry, clusters []coreapi.Cluster) *string {
		t.Helper()
		var gotFilter string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case testClustersPath:
				assert.NoError(t, printJSON(w, &coreapi.ListClustersOutputBody{Clusters: clusters}))
			case testReposPath:
				gotFilter = r.URL.Query().Get("filter")
				assert.NoError(t, printJSON(w, &coreapi.ListReposOutputBody{Repos: repos}))
			default:
				t.Errorf("unexpected path %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		seamActive(t, func(context.Context) (*coreapi.Client, error) {
			return coreapi.NewWithBearer(srv.URL, "tok")
		})
		seamCluster(t, func(_ context.Context, host string) (*coreapi.Client, error) {
			t.Errorf("owner/repo get dialed cluster core %q; it has no cluster coordinate", host)
			return nil, errors.New("wrong core")
		})
		return &gotFilter
	}
	detailClusters := []coreapi.Cluster{
		{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"},
		{Slug: "eu", PublicUrl: "https://eu-west-1.entire.io"},
	}

	t.Run("/gh/owner/repo renders the record view with a per-cluster table", func(t *testing.T) {
		// The drill-down from the grouped `mirror list` NAME cell: identity
		// fields, then one row per cluster mirror with clone URL + status, in
		// the order the CLUSTER column prints — by host, which is what the
		// table sorts on, so the eye can follow it. The entry delivers eu first.
		gotFilter := serveRepoDetail(t, []coreapi.RepoIndexEntry{
			{FullName: "entirehq/entiredb", Visibility: "private", Placements: []coreapi.RepoPlacement{
				{ClusterSlug: "eu", Status: coreapi.RepoPlacementStatusFailed, Mirror: true},
				{ClusterSlug: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: true},
			}},
		}, detailClusters)

		out, err := runRepoView(t, "/gh/entirehq/entiredb")
		require.NoError(t, err)
		require.Equal(t, "entirehq/entiredb", *gotFilter, "the lookup must be the server-side exact-match filter")
		requireOrder(t, out,
			"Name:", "entirehq/entiredb",
			"Visibility:", "Private",
			"CLUSTER", "CLONE URL", "STATUS",
			"aws-us-east-2.entire.io", "entire://aws-us-east-2.entire.io/gh/entirehq/entiredb", "ready",
			"eu-west-1.entire.io", "entire://eu-west-1.entire.io/gh/entirehq/entiredb", "failed",
		)
	})

	t.Run("/gh/owner/repo on a candidate shows access and availability, no table", func(t *testing.T) {
		serveRepoDetail(t, []coreapi.RepoIndexEntry{
			candidateEntry("entirehq/notyet", "private", coreapi.RepoCandidateAccessWrite, true),
		}, detailClusters)

		out, err := runRepoView(t, "/gh/entirehq/notyet")
		require.NoError(t, err)
		requireOrder(t, out,
			"Name:", "entirehq/notyet",
			"Visibility:", "Private",
			"Access:", "write",
			"Not mirrored on any cluster (available).",
		)
		require.NotContains(t, out, "CLONE URL", "a candidate has no placements table")
	})

	// The cluster coordinates ride on a GitHub placement exactly as they do on a
	// native one: keying on a cluster rather than printing it is a property of a
	// placement, not of a forge, and the two forges share this row shape.
	t.Run("/gh/owner/repo --json emits the list's row shape, placements nested", func(t *testing.T) {
		serveRepoDetail(t, []coreapi.RepoIndexEntry{
			{FullName: "entirehq/entiredb", Visibility: "private", Placements: []coreapi.RepoPlacement{
				{ClusterSlug: "us", Jurisdiction: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: true},
			}},
		}, detailClusters)

		out, err := runRepoView(t, "/gh/entirehq/entiredb", "--json")
		require.NoError(t, err)
		var row repoDirRow
		require.NoError(t, json.Unmarshal([]byte(out), &row))
		require.Equal(t, repoDirRow{Repo: "gh/entirehq/entiredb", Private: visibilityOf("private"), Status: "ready", Placements: []repoDirPlacement{
			{Cluster: "aws-us-east-2.entire.io", ClusterSlug: "us", Jurisdiction: "us", Status: "ready", CloneURL: "entire://aws-us-east-2.entire.io/gh/entirehq/entiredb"},
		}}, row)
	})

	// The record view for a clone URL is resolved on the core fronting the
	// URL's own cluster, which is the whole reason this form exists: a mirror
	// in another federation is invisible to the active context's core.
	t.Run("a clone URL renders the record view on its own cluster's core", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case testClustersPath:
				assert.NoError(t, printJSON(w, &coreapi.ListClustersOutputBody{Clusters: detailClusters}))
			case testReposPath:
				assert.Equal(t, "entirehq/librarian", r.URL.Query().Get("filter"))
				assert.NoError(t, printJSON(w, &coreapi.ListReposOutputBody{Repos: []coreapi.RepoIndexEntry{
					{FullName: "entirehq/librarian", Visibility: "private", Placements: []coreapi.RepoPlacement{
						{ClusterSlug: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: true},
					}},
				}}))
			default:
				t.Errorf("unexpected path %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		seamActive(t, func(context.Context) (*coreapi.Client, error) {
			t.Error("a clone URL dialed the active context's core")
			return nil, errors.New("wrong core")
		})
		var gotHost string
		seamCluster(t, func(_ context.Context, host string) (*coreapi.Client, error) {
			gotHost = host
			return coreapi.NewWithBearer(srv.URL, "tok")
		})

		out, err := runRepoView(t, cloneURL)
		require.NoError(t, err)
		require.Equal(t, clusterHost, gotHost, "must resolve on the clone URL's cluster")
		require.Contains(t, out, "/gh/entirehq/librarian")
		require.Contains(t, out, "aws-us-east-2.entire.io")
	})

	t.Run("/gh/owner/repo with no matching repo is a friendly error", func(t *testing.T) {
		serveRepoDetail(t, nil, detailClusters)
		_, err := runRepoView(t, "/gh/entirehq/ghost")
		require.Error(t, err)
		require.ErrorContains(t, err, "no repo matching")
	})

	t.Run("a mismatched lookup cannot emit another repo's coordinates", func(t *testing.T) {
		gotFilter := serveRepoDetail(t, []coreapi.RepoIndexEntry{
			repoIndexFixture("other/repo", "mirror-eu", placementFixture{id: "mirror-eu", slug: euClusterSlug}),
		}, clustersWithSlugs())

		out, err := runRepoView(t, "/gh/entirehq/entiredb", "--json")
		require.ErrorContains(t, err, `control plane returned "other/repo" for entirehq/entiredb`)
		require.Empty(t, out, "must not emit coordinates for an unrelated repository")
		require.Equal(t, "entirehq/entiredb", *gotFilter)
	})
}

// TestRepoView_NativeCloneURL pins the native half of the clone-URL form: it is
// the URL the CLONE URL column prints for an /et/ repo, so a reader pasting a
// row back has to reach the same repo — and on the cluster the row named, not
// on the active context's core.
//
// Not parallel: it replaces the process-global client seams.
func TestRepoView_NativeCloneURL(t *testing.T) {
	const clusterHost = viewClusterHost
	const repoID = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		// A name pair resolves through repos/resolve, which needs repo#pull
		// alone; the project-scoped routes would need project#inspect.
		case r.URL.Path == "/api/v1/repos/resolve":
			assert.NoError(t, printJSON(w, nativeResolution("acme/web", repoID)))
		case strings.HasSuffix(r.URL.Path, "/native-mirrors"):
			fmt.Fprint(w, `{"nativeMirrors":[]}`)
		case r.URL.Path == testClustersPath:
			assert.NoError(t, printJSON(w, &coreapi.ListClustersOutputBody{Clusters: []coreapi.Cluster{
				{Slug: "us", PublicUrl: "https://" + clusterHost},
			}}))
		case r.URL.Path == "/api/v1/repos/"+repoID:
			fmt.Fprintf(w, `{"id":%q,"name":"web","owningProjectId":%q,"provider":"entire","path":"/et/acme/web","clusterSlug":"us","state":"active","visibility":"private"}`, repoID, testProjectULID)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	seamActive(t, func(context.Context) (*coreapi.Client, error) {
		t.Error("a native clone URL dialed the active context's core")
		return nil, errors.New("wrong core")
	})
	var gotHost string
	seamCluster(t, func(_ context.Context, host string) (*coreapi.Client, error) {
		gotHost = host
		return coreapi.NewWithBearer(srv.URL, "tok")
	})

	out, err := runRepoView(t, "entire://"+clusterHost+"/et/acme/web")
	require.NoError(t, err)
	require.Equal(t, clusterHost, gotHost, "must resolve on the clone URL's cluster")
	requireOrder(t, out,
		"Name:", "et/acme/web",
		"Visibility:", "Private",
		"CLUSTER", "ROLE", "CLONE URL", "STATUS",
		clusterHost, "primary", "entire://"+clusterHost+"/et/acme/web", "ready",
	)
}

// TestSharedPlacementStatus pins the fold, and above all that it does not
// depend on the ORDER of the placements. A status the server did not state is
// evidence neither way: folding it as agreement made a row claim ready while
// its primary was unknown, and folding it as disagreement made an unreadable
// state read as partial degradation. Which of the two you got was decided by
// position, since "nothing seen yet" was spelled the same as "unknown".
func TestSharedPlacementStatus(t *testing.T) {
	t.Parallel()
	of := func(ss ...string) []repoDirPlacement {
		out := make([]repoDirPlacement, len(ss))
		for i, st := range ss {
			out[i] = repoDirPlacement{Status: st}
		}
		return out
	}

	require.Empty(t, sharedPlacementStatus(nil))
	require.Equal(t, "ready", sharedPlacementStatus(of("ready", "ready")))
	require.Equal(t, repoDirStatusMixed, sharedPlacementStatus(of("ready", "failed")))

	// The pair that used to disagree with itself. The native path builds the
	// primary first, so the left spelling is the one that occurs today.
	require.Equal(t, "ready", sharedPlacementStatus(of("", "ready")))
	require.Equal(t, "ready", sharedPlacementStatus(of("ready", "")))

	require.Empty(t, sharedPlacementStatus(of("", "")), "nothing stated is nothing to report")
	require.Equal(t, repoDirStatusMixed, sharedPlacementStatus(of("", "ready", "failed")),
		"an unstated status neither creates agreement nor hides a real disagreement")
}

// TestValidateClusterFilter pins that --cluster names a cluster or fails. The
// filter is client-side over the printed rows, so an unknown value matched
// nothing and exited 0 with "No repos found" — indistinguishable from a repo
// that genuinely has no mirror there.
func TestValidateClusterFilter(t *testing.T) {
	t.Parallel()
	catalog := []coreapi.Cluster{
		{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"},
		{Slug: "eu", PublicUrl: "https://eu-west-1.entire.io"},
		// A publicUrl that smuggles a host via userinfo: clusterHostBySlug
		// drops it, so this cluster has a slug and no usable host.
		{Slug: "bad", PublicUrl: "https://aws-us-east-2.entire.io@evil.com"},
	}
	hosts := clusterHostBySlug(catalog)
	require.NotContains(t, hosts, "bad", "the fixture only works if the unsafe host is dropped")

	require.NoError(t, validateClusterFilter("", hosts, catalog), "no filter is not a bad filter")
	require.NoError(t, validateClusterFilter("aws-us-east-2.entire.io", hosts, catalog))
	require.NoError(t, validateClusterFilter("AWS-US-EAST-2.entire.io", hosts, catalog), "hosts compare case-insensitively")

	// A slug is the likely mistake, because `entire cluster list` still heads
	// its own column CLUSTER while printing slugs.
	err := validateClusterFilter("us", hosts, catalog)
	require.ErrorContains(t, err, "is a cluster slug")
	require.ErrorContains(t, err, "aws-us-east-2.entire.io", "the message names the spelling that works")

	// The cluster with no usable host renders under its SLUG (placementCluster's
	// fallback), so that slug is the only value its rows ever show — refusing it
	// refused the exact string the column prints, and sent the reader to a HOST
	// column showing `-`.
	require.NoError(t, validateClusterFilter("bad", hosts, catalog),
		"a slug the catalog has but the host map cannot resolve is what the CLUSTER column prints")

	require.ErrorContains(t, validateClusterFilter("nope.entire.io", hosts, catalog), "names no cluster in the catalog")

	// A value that is one cluster's slug AND another's host must always be
	// accepted: it names a cluster. Resolving it in a single pass let Go's
	// randomised map order decide, so the same input passed or failed by run.
	collide := []coreapi.Cluster{
		{Slug: "aws-us-east-2.entire.io", PublicUrl: "https://eu-west-1.entire.io"},
		{Slug: "eu", PublicUrl: "https://aws-us-east-2.entire.io"},
	}
	for range 50 {
		require.NoError(t, validateClusterFilter("aws-us-east-2.entire.io", clusterHostBySlug(collide), collide))
	}
}

// TestMirrorRefOwner pins the owner extraction the --owner filter uses, now
// that a directory row carries the forge-qualified name.
func TestMirrorRefOwner(t *testing.T) {
	t.Parallel()
	require.Equal(t, "acme", mirrorRefOwner("/gh/acme/web"))
	require.Equal(t, "acme", mirrorRefOwner(qualifyRepoRef(mirrorCloneForge, "acme/web")))
	require.Empty(t, mirrorRefOwner(""))
}

func TestRepoDirCells(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		row  repoDirRow
		want []string
	}{
		{
			name: "mirror row: clusters + status, access dashed",
			row: repoDirRow{Repo: "acme/web", Private: visibilityOf("private"), Status: "ready", Placements: []repoDirPlacement{
				{Cluster: "us", Status: "ready", CloneURL: "entire://h/gh/acme/web"},
			}},
			want: []string{"acme/web", "us", "Private", "ready", "-"},
		},
		{
			name: "multi-cluster mirror row joins its clusters in one cell",
			row: repoDirRow{Repo: "acme/web", Private: visibilityOf("private"), Status: "ready", Placements: []repoDirPlacement{
				{Cluster: "us", Status: "ready"},
				{Cluster: "eu", Status: "ready"},
			}},
			want: []string{"acme/web", "us, eu", "Private", "ready", "-"},
		},
		{
			name: "candidate row: access + availability, clusters dashed",
			row:  repoDirRow{Repo: "acme/mkt", Private: visibilityOf("public"), Status: "available", Access: "admin"},
			want: []string{"acme/mkt", "-", "Public", "available", "admin"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, repoDirCells(tt.row))
		})
	}
}

// TestRepoStatusColor pins the STATUS→color mapping shared by the list and
// the get views: lifecycle states get a color, owner-only and unknown values
// stay uncolored. The concrete styles come from statusStyles, tested with the
// rest of the styling infra; here only the routing is observable.
func TestRepoStatusColor(t *testing.T) {
	t.Parallel()
	st := newStatusStyles(io.Discard)
	for _, status := range []string{"ready", "available", "processing", "mixed", "failed", "suspended"} {
		if _, ok := repoStatusColor(st, status); !ok {
			t.Errorf("repoStatusColor(%q) ok = false, want a lifecycle color", status)
		}
	}
	for _, status := range []string{"owner-only", "", "unheard-of"} {
		if _, ok := repoStatusColor(st, status); ok {
			t.Errorf("repoStatusColor(%q) ok = true, want uncolored", status)
		}
	}
}

// TestStyledCellsDisabledGate pins that the styled cell/header wrappers are
// exact identities when color is off (pipes, tests, NO_COLOR): agents and
// scripts must see the bare text, byte for byte.
func TestStyledCellsDisabledGate(t *testing.T) {
	t.Parallel()
	st := newStatusStyles(io.Discard) // never a TTY → color disabled
	require.False(t, st.colorEnabled)

	row := repoDirRow{Repo: "acme/web", Private: visibilityOf("private"), Status: "ready", Placements: []repoDirPlacement{
		{Cluster: "us", Status: "ready", CloneURL: "entire://h/gh/acme/web"},
	}}
	require.Equal(t, repoDirCells(row), repoDirCellsStyled(st)(row))

	headers := columnHeaders(repoDirColumns)
	require.Equal(t, headers, styledHeaders(st, headers))
}

func TestClusterHostBySlug(t *testing.T) {
	t.Parallel()
	m := clusterHostBySlug([]coreapi.Cluster{
		{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"},
		{Slug: "bare", PublicUrl: "eu-west-1.entire.io"}, // no scheme: normalized safely
	})
	require.Equal(t, "aws-us-east-2.entire.io", m["us"])
	require.Equal(t, "eu-west-1.entire.io", m["bare"])

	// A publicUrl that smuggles a host via userinfo is rejected and omitted, so
	// its slug has no entry — a mirror there renders a dashed clone URL, never
	// a spoofed one.
	m = clusterHostBySlug([]coreapi.Cluster{
		{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io@evil.com"},
	})
	require.Empty(t, m)
}

func TestBuildRepoDir(t *testing.T) {
	t.Parallel()
	hosts := map[string]string{"us": "aws-us-east-2.entire.io"}

	t.Run("groups mirrors one row per repo and maps candidates", func(t *testing.T) {
		t.Parallel()
		rows := buildRepoDir([]coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
			candidateEntry("acme/mkt", "public", coreapi.RepoCandidateAccessAdmin, true),
			candidateEntry("alice/x", "private", coreapi.RepoCandidateAccessRead, false),
		}, hosts, mirrorCloneForge)
		require.Equal(t, []repoDirRow{
			{Repo: "gh/acme/web", Private: visibilityOf("private"), Status: "ready", Placements: []repoDirPlacement{
				{Cluster: "aws-us-east-2.entire.io", ClusterSlug: "us", Status: "ready", CloneURL: "entire://aws-us-east-2.entire.io/gh/acme/web"},
			}},
			{Repo: "gh/acme/mkt", Private: visibilityOf("public"), Status: "available", Access: "admin", candidate: true},
			{Repo: "gh/alice/x", Private: visibilityOf("private"), Status: "owner-only", Access: "read", candidate: true},
		}, rows)
	})

	t.Run("a multi-cell mirror stays one row, its placements nested in order", func(t *testing.T) {
		t.Parallel()
		rows := buildRepoDir([]coreapi.RepoIndexEntry{
			onboardedMulti("acme/web", "private", "us", "eu"),
		}, map[string]string{"us": "aws-us-east-2.entire.io", "eu": "eu-west-1.entire.io"}, mirrorCloneForge)
		require.Len(t, rows, 1)
		require.Equal(t, []repoDirPlacement{
			{Cluster: "aws-us-east-2.entire.io", ClusterSlug: "us", Status: "ready", CloneURL: "entire://aws-us-east-2.entire.io/gh/acme/web"},
			{Cluster: "eu-west-1.entire.io", ClusterSlug: "eu", Status: "ready", CloneURL: "entire://eu-west-1.entire.io/gh/acme/web"},
		}, rows[0].Placements)
		require.Equal(t, "ready", rows[0].Status, "placements agree, so the row carries their shared status")
	})

	t.Run("disagreeing placement statuses roll up to mixed", func(t *testing.T) {
		t.Parallel()
		rows := buildRepoDir([]coreapi.RepoIndexEntry{
			{FullName: "acme/web", Visibility: "private", Placements: []coreapi.RepoPlacement{
				{ClusterSlug: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: true},
				{ClusterSlug: "eu", Status: coreapi.RepoPlacementStatusFailed, Mirror: true},
			}},
		}, hosts, mirrorCloneForge)
		require.Len(t, rows, 1)
		require.Equal(t, repoDirStatusMixed, rows[0].Status)
		require.Equal(t, "failed", rows[0].Placements[1].Status, "per-placement statuses stay exact")
	})

	t.Run("unknown cluster slug keeps the placement with an empty clone URL", func(t *testing.T) {
		t.Parallel()
		rows := buildRepoDir([]coreapi.RepoIndexEntry{
			onboardedEntry("a/b", "public", "ghost"),
		}, map[string]string{}, mirrorCloneForge)
		require.Len(t, rows, 1)
		require.Equal(t, []repoDirPlacement{
			{Cluster: "ghost", ClusterSlug: "ghost", Status: "ready"},
		}, rows[0].Placements, "unresolved host → no clone URL, and the slug names the placement in the host's place")
	})

	t.Run("native (non-mirror) placements are dropped, not given fabricated clone URLs", func(t *testing.T) {
		t.Parallel()
		// A repo created by `entire repo create` is placed but not mirrored;
		// it must not appear in the mirror directory with a fake gh clone URL.
		rows := buildRepoDir([]coreapi.RepoIndexEntry{
			nativeEntry("acme/native", "private", "us"),
			onboardedEntry("acme/web", "public", "us"),
		}, hosts, mirrorCloneForge)
		require.Equal(t, []repoDirRow{
			{Repo: "gh/acme/web", Private: visibilityOf("public"), Status: "ready", Placements: []repoDirPlacement{
				{Cluster: "aws-us-east-2.entire.io", ClusterSlug: "us", Status: "ready", CloneURL: "entire://aws-us-east-2.entire.io/gh/acme/web"},
			}},
		}, rows, "only the mirror row survives; the native repo is dropped")
	})

	t.Run("a repo with mixed placements keeps only its mirror placements", func(t *testing.T) {
		t.Parallel()
		rows := buildRepoDir([]coreapi.RepoIndexEntry{
			{FullName: "acme/web", Visibility: "public", Placements: []coreapi.RepoPlacement{
				{ClusterSlug: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: false},
				{ClusterSlug: "us", Status: coreapi.RepoPlacementStatusReady, Mirror: true},
			}},
		}, hosts, mirrorCloneForge)
		require.Equal(t, []repoDirRow{
			{Repo: "gh/acme/web", Private: visibilityOf("public"), Status: "ready", Placements: []repoDirPlacement{
				{Cluster: "aws-us-east-2.entire.io", ClusterSlug: "us", Status: "ready", CloneURL: "entire://aws-us-east-2.entire.io/gh/acme/web"},
			}},
		}, rows)
	})
}

// TestChooseMirrorAddRegions_NonInteractive locks in which clusters a
// non-interactive `repo mirror add <repo>` targets. GitHub keeps a fixed
// default so scripts are stable; a native repo has none, because which clusters
// are eligible depends on the repo's own region. A default missing from the
// catalog is an error naming what is there, never a silent fallback to some
// other cluster.
//
// Under `go test`, CanPromptInteractively() is false, so this is exactly the
// script path.
func TestChooseMirrorAddRegions_NonInteractive(t *testing.T) {
	t.Parallel()
	clusters := []coreapi.Cluster{
		{Slug: "aws-eu-central-1", Jurisdiction: "eu", PublicUrl: "https://aws-eu-central-1.entire.io"},
		{Slug: "aws-us-east-2", Jurisdiction: "us", PublicUrl: "https://" + defaultClusterHost},
	}
	regions := clustersToRegions(clusters)
	ghRef := mirrorRepoRef{forge: mirrorCloneForge, owner: "acme", repo: "web"}
	nativeRef := mirrorRepoRef{forge: nativeCloneForge, owner: "acme", repo: "web"}

	t.Run("github falls back to the default cluster", func(t *testing.T) {
		t.Parallel()
		got, err := chooseMirrorAddRegions(&cobra.Command{}, ghRef, nil, clusters, regions, nil)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, defaultClusterHost, got[0].host)
	})

	t.Run("a default absent from the catalog errors naming the available clusters", func(t *testing.T) {
		t.Parallel()
		only := clusters[:1]
		_, err := chooseMirrorAddRegions(&cobra.Command{}, ghRef, nil, only, clustersToRegions(only), nil)
		require.ErrorContains(t, err, defaultClusterHost)
		require.ErrorContains(t, err, "aws-eu-central-1")
	})

	t.Run("several named clusters all resolve", func(t *testing.T) {
		t.Parallel()
		got, err := chooseMirrorAddRegions(&cobra.Command{}, ghRef, nil, clusters, regions,
			[]string{"aws-eu-central-1.entire.io", defaultClusterHost})
		require.NoError(t, err)
		require.Equal(t, []string{"aws-eu-central-1", "aws-us-east-2"}, regionSlugs(got))
	})

	// Naming a cluster twice asks for one placement, not two — the create is
	// idempotent per (repo, cluster), so a duplicate would race itself.
	t.Run("a repeated cluster collapses", func(t *testing.T) {
		t.Parallel()
		got, err := chooseMirrorAddRegions(&cobra.Command{}, ghRef, nil, clusters, regions,
			[]string{"aws-eu-central-1.entire.io", "AWS-EU-CENTRAL-1.ENTIRE.IO"})
		require.NoError(t, err)
		require.Len(t, got, 1)
	})

	// A batch must not half-apply on a mistake: one bad cluster refuses the lot.
	t.Run("an unknown cluster refuses the whole batch", func(t *testing.T) {
		t.Parallel()
		_, err := chooseMirrorAddRegions(&cobra.Command{}, ghRef, nil, clusters, regions,
			[]string{"aws-eu-central-1.entire.io", "nope.entire.io"})
		require.ErrorContains(t, err, "unknown cluster")
	})

	t.Run("a native repo has no safe default", func(t *testing.T) {
		t.Parallel()
		_, err := chooseMirrorAddRegions(&cobra.Command{}, nativeRef, nativeTestRepo(), clusters, regions, nil)
		require.ErrorContains(t, err, "pass --cluster")
		require.ErrorContains(t, err, "aws-eu-central-1", "it names the regions that ARE eligible")
		require.NotContains(t, err.Error(), defaultClusterHost, "the repo's own region is not one of them")
	})
}

func TestValidateClusterHost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		host    string
		wantErr bool
	}{
		{name: "default cluster", host: "aws-us-east-2.entire.io"},
		{name: "other region", host: "eu-west-1.entire.io"},
		{name: "single label", host: "localhost"},
		{name: "host with port", host: "localhost:8080"},
		{name: "ipv4", host: "10.0.0.1"},
		{name: "ipv4 with port", host: "10.0.0.1:8080"},
		// IPv6 takes a different path through validateClusterHost: the
		// host must be bracketed for url.Parse to round-trip, and
		// u.Hostname() strips the brackets before net.ParseIP sees it.
		{name: "ipv6 with port", host: "[::1]:8080"},
		// The token-leak primitive: userinfo demotes the real cluster so the
		// request (and basic-auth token) targets evil.com.
		{name: "userinfo smuggle", host: "aws-us-east-2.entire.io@evil.com", wantErr: true},
		{name: "path smuggle", host: "aws-us-east-2.entire.io/../evil", wantErr: true},
		{name: "query smuggle", host: "aws-us-east-2.entire.io?x=1", wantErr: true},
		{name: "fragment smuggle", host: "aws-us-east-2.entire.io#x", wantErr: true},
		{name: "scheme prefix", host: "https://evil.com", wantErr: true},
		{name: "empty", host: "", wantErr: true},
		{name: "whitespace", host: "   ", wantErr: true},
		{name: "leading hyphen label", host: "-bad.entire.io", wantErr: true},
		{name: "space in host", host: "evil .com", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateClusterHost(tt.host)
			if tt.wantErr && err == nil {
				t.Errorf("validateClusterHost(%q) = nil, want error", tt.host)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("validateClusterHost(%q) = %v, want nil", tt.host, err)
			}
		})
	}
}

// TestRemoveOneMirror covers one placement's teardown, the unit the parallel
// remover fans out over. It drives the helper directly against an httptest
// server because removeMirrors dials per target, which the activeCoreClient
// seam does not intercept.
func TestRemoveOneMirror(t *testing.T) {
	t.Parallel()
	target := mirrorTarget{
		forge: mirrorCloneForge, owner: "octocat", repo: "hello-world",
		region: regionChoice{slug: "aws-us-east-2", host: "aws-us-east-2.entire.io"},
	}

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)
		c, err := coreapi.NewWithBearer(srv.URL, "tok")
		require.NoError(t, err)

		got := removeOneMirror(t.Context(), target, c, nil, time.Minute, nil)
		require.NoError(t, got.err)
		require.Equal(t, mirrorStatusRemoved, got.status)
		require.Equal(t, "gh/octocat/hello-world", got.ref())
	})

	// A failure folds into the result rather than returning: one placement must
	// not sink a batch of them.
	t.Run("a server error becomes a failed row, not a returned error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			if _, werr := w.Write([]byte(`{"status":500,"detail":"boom"}`)); werr != nil {
				t.Errorf("write problem: %v", werr)
			}
		}))
		t.Cleanup(srv.Close)
		c, err := coreapi.NewWithBearer(srv.URL, "tok")
		require.NoError(t, err)

		got := removeOneMirror(t.Context(), target, c, nil, time.Minute, nil)
		require.Error(t, got.err)
		require.Equal(t, mirrorStatusError, got.status)
		// Rendered for display, like createOneMirror's failures: the row carries
		// the server's own detail rather than ogen's decoded struct.
		require.ErrorContains(t, got.err, "boom")
	})

	t.Run("a client that could not be built fails only its own row", func(t *testing.T) {
		t.Parallel()
		got := removeOneMirror(t.Context(), target, nil, errors.New("no login for that cluster"), time.Minute, nil)
		require.ErrorContains(t, got.err, "no login for that cluster")
		require.Equal(t, mirrorStatusError, got.status)
	})
}

// repoDirKeys renders each row as "repo@clusters" so a sorted slice's order
// (including the CLUSTERS-cell tiebreak) is asserted in one line.
func repoDirKeys(rows []repoDirRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Repo + "@" + repoDirClusters(r)
	}
	return out
}

// placedOn builds the nested placements for a sort fixture row, one ready
// placement per slug.
func placedOn(slugs ...string) []repoDirPlacement {
	out := make([]repoDirPlacement, len(slugs))
	for i, s := range slugs {
		out[i] = repoDirPlacement{Cluster: s, Status: "ready"}
	}
	return out
}

func TestSortRepoDir(t *testing.T) {
	t.Parallel()

	// Two same-owner repos plus a row colliding with one of them on every
	// non-name column, so both the primary key and the name/clusters tiebreak
	// are observable.
	base := func() []repoDirRow {
		return []repoDirRow{
			{Repo: "acme/web", Private: visibilityOf("private"), Status: "ready", Placements: placedOn("us", "eu")},
			{Repo: "beta/api", Private: visibilityOf("public"), Status: "ready", Placements: placedOn("eu")},
			{Repo: "acme/api", Private: visibilityOf("public"), Status: "ready", Placements: placedOn("us")},
		}
	}

	t.Run("default sorts by repo name ascending", func(t *testing.T) {
		t.Parallel()
		r := base()
		require.NoError(t, sortRepoDir(r, ""))
		require.Equal(t, []string{
			"acme/api@us",
			"acme/web@us, eu",
			"beta/api@eu",
		}, repoDirKeys(r))
	})

	t.Run("-name reverses the ordering", func(t *testing.T) {
		t.Parallel()
		r := base()
		require.NoError(t, sortRepoDir(r, "-name"))
		require.Equal(t, []string{
			"beta/api@eu",
			"acme/web@us, eu",
			"acme/api@us",
		}, repoDirKeys(r))
	})

	t.Run("non-name column sort falls back to the name tiebreak", func(t *testing.T) {
		t.Parallel()
		// beta/api and acme/api collide on "ready"+Public; within the tie the
		// order must fall back to repo name, not the input order.
		r := base()
		require.NoError(t, sortRepoDir(r, "visibility"))
		require.Equal(t, []string{
			// "private" sorts before "public"; the Private row leads, the
			// Public group follows ordered by repo name.
			"acme/web@us, eu",
			"acme/api@us",
			"beta/api@eu",
		}, repoDirKeys(r))
	})

	t.Run("clusters sorts by the joined CLUSTERS cell", func(t *testing.T) {
		t.Parallel()
		r := base()
		require.NoError(t, sortRepoDir(r, "clusters"))
		require.Equal(t, []string{
			// "eu" < "us" < "us, eu"; the eu-only row leads.
			"beta/api@eu",
			"acme/api@us",
			"acme/web@us, eu",
		}, repoDirKeys(r))
	})

	t.Run("whitespace spec parses direction from the trimmed spec", func(t *testing.T) {
		t.Parallel()
		r := base()
		require.NoError(t, sortRepoDir(r, " -name"))
		require.Equal(t, []string{
			"beta/api@eu",
			"acme/web@us, eu",
			"acme/api@us",
		}, repoDirKeys(r))
	})

	t.Run("unknown column errors naming valid columns", func(t *testing.T) {
		t.Parallel()
		err := sortRepoDir(base(), "nope")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unknown sort column")
		require.Contains(t, err.Error(), "name")
	})
}

// TestRepoMirrorList_PageMode pins single-page cursor passthrough on the
// merged directory: one /repos request per call, an --json envelope carrying
// nextPageToken, a table resume hint on stderr, and the (experimental)
// client-side filters/sort applying to just that page.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoMirrorList_PageMode(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}

	t.Run("--page-size makes one request and hints the resume token", func(t *testing.T) {
		recCh := serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")},
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t, "--page-size", "1")
		rec := <-recCh
		require.Equal(t, "1", rec.query.Get("pageSize"))
		select {
		case rec := <-recCh:
			t.Fatalf("page mode must make exactly one request, got a second with pageToken=%q", rec.query.Get("pageToken"))
		default:
		}
		require.Contains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "tail/end")
		require.Contains(t, stderr, "--page-token p2")
	})

	t.Run("--json page mode emits the envelope and filters apply to the page", func(t *testing.T) {
		serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos: []coreapi.RepoIndexEntry{
					onboardedEntry("acme/web", "private", "us"),
					candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true),
				},
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		stdout, _ := runMirrorList(t, "--json", "--page-size", "2", "--status", "available")
		var envelope struct {
			Items         []repoDirRow `json:"items"`
			NextPageToken string       `json:"nextPageToken"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &envelope))
		require.Len(t, envelope.Items, 1, "the client-side --status filter applies to the fetched page")
		require.Equal(t, "gh/acme/marketing", envelope.Items[0].Repo)
		require.Equal(t, "p2", envelope.NextPageToken, "the cursor survives local filtering")
	})

	t.Run("an explicitly empty --page-token still selects page mode", func(t *testing.T) {
		// A script's resume loop naturally starts with an empty cursor; the
		// output shape must not flip to the multi-page walk on the token's
		// value — page mode is opted into by setting the flag.
		recCh := serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")},
				NextPageToken: coreapi.NewOptString("p2"),
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		stdout, stderr := runMirrorList(t, "--page-token", "")
		rec := <-recCh
		require.Empty(t, rec.query.Get("pageToken"), "an empty cursor addresses the first page")
		select {
		case rec := <-recCh:
			t.Fatalf("page mode must make exactly one request, got a second with pageToken=%q", rec.query.Get("pageToken"))
		default:
		}
		require.Contains(t, stdout, "acme/web")
		require.NotContains(t, stdout, "tail/end")
		require.Contains(t, stderr, "--page-token p2")
	})

	t.Run("a truncated page with no cursor warns on stderr, --json included", func(t *testing.T) {
		// The server said the directory was cut short and offered no cursor to
		// continue from: the page must not read as complete, in either output
		// mode — a script acting on silently truncated data is the worst
		// outcome, and stderr never corrupts the stdout JSON.
		entries := []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")}
		serveRepoList(t, entries, clusters, true)
		_, stderr := runMirrorList(t, "--page-size", "5")
		require.Contains(t, stderr, "truncated")

		serveRepoList(t, entries, clusters, true)
		stdout, stderr := runMirrorList(t, "--json", "--page-size", "5")
		require.Contains(t, stderr, "truncated")
		require.Contains(t, stdout, `"items"`, "the envelope still renders")
	})

	t.Run("a truncated page with a cursor to continue from does not warn", func(t *testing.T) {
		// A capped page the cursor can walk past leaves nothing unreachable;
		// the resume hint already tells the caller how to continue.
		serveRepoListPaged(t, []coreapi.ListReposOutputBody{
			{
				Repos:         []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")},
				NextPageToken: coreapi.NewOptString("p2"),
				Truncated:     true,
			},
			{
				Repos: []coreapi.RepoIndexEntry{onboardedEntry("tail/end", "private", "us")},
			},
		}, clusters)
		_, stderr := runMirrorList(t, "--page-size", "1")
		require.NotContains(t, stderr, "truncated")
		require.Contains(t, stderr, "--page-token p2")
	})

	t.Run("page mode excludes the walk flags", func(t *testing.T) {
		serveRepoListPaged(t, nil, clusters)
		for _, combo := range [][]string{
			{"--page-size", "5", "--all"},
			{"--page-token", "p2", "--limit", "3"},
		} {
			err := runMirrorListErr(t, combo...)
			require.Error(t, err, "combo %v must be rejected", combo)
		}
	})
}

// TestRepoMirrorList_FilterGroupNote pins the fetched-window caveat: stated
// once, at the Filtering & Sorting group level (between the section header
// and its first flag), telling the user what the flags apply to and how to
// widen it. Every flag in the group runs on the client today (/repos offers
// the server no filter or sort params); a flag that gains a server-side
// implementation must leave the group.
func TestRepoMirrorList_FilterGroupNote(t *testing.T) {
	stdout, _, err := execMirrorList(t, "--help")
	require.NoError(t, err)
	const note = "Applied only to the fetched rows; combine with --all to filter/sort the complete mirror list."
	require.Equal(t, 1, strings.Count(stdout, note), "the window note appears exactly once, at group level")
	idx := strings.Index(stdout, "Filtering & Sorting Flags:")
	require.GreaterOrEqual(t, idx, 0, "expected a Filtering & Sorting Flags section")
	requireOrder(t, stdout[idx:],
		"Filtering & Sorting Flags:", note, "--access",
	)
}

// TestRepoMirrorList_GroupedFlagHelp pins the grouped help layout: flags are
// presented by usage — navigation (how much is fetched / which page),
// filtering & sorting (client-side, window-scoped), formatting — so the
// window semantics are legible at a glance.
func TestRepoMirrorList_GroupedFlagHelp(t *testing.T) {
	stdout, _, err := execMirrorList(t, "--help")
	require.NoError(t, err)
	// Anchor past the Long text (which mentions flags by name) so the order
	// assertions see only the flag sections.
	idx := strings.Index(stdout, "Navigation Flags:")
	require.GreaterOrEqual(t, idx, 0, "expected a Navigation Flags section")
	requireOrder(t, stdout[idx:],
		"Navigation Flags:", "--all", "--limit", "--page-size", "--page-token",
		"Filtering & Sorting Flags:", "--access", "--available", "--cluster", "--mirrored", "--name", "--owner", "--private", "--sort", "--status",
		"Formatting Flags:", "--json", "--no-pager",
	)
}

// seamClusterCoreClient routes every cluster-addressed core call at client for
// the test's duration.
func seamClusterCoreClient(t *testing.T, client *coreapi.Client) {
	t.Helper()
	prev := clusterCoreClient
	clusterCoreClient = func(context.Context, string) (*coreapi.Client, error) { return client, nil }
	t.Cleanup(func() { clusterCoreClient = prev })
}

// testClusterCatalog is the catalog the cluster-flag tests resolve --cluster
// against: one slug whose host is obviously not derivable from it, plus the
// default, so a test that passed a host through unchanged would fail.
var testClusterCatalog = []coreapi.Cluster{
	{Slug: "eu", PublicUrl: "https://eu.example"},
	{Slug: "aws-us-east-2", PublicUrl: "https://" + defaultClusterHost},
}

// serveRemovePlacements stands up the active-context half of `mirror remove`:
// the cluster catalog, and the pull-gated placement list that says where the
// repo actually is. The delete itself goes to the cluster's own core, which
// seamClusterCoreClient intercepts separately.
func serveRemovePlacements(t *testing.T, hosts ...string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == testClustersPath:
			assert.NoError(t, printJSON(w, &coreapi.ListClustersOutputBody{Clusters: testClusterCatalog}))
		case strings.HasSuffix(r.URL.Path, "/mirrors/placements"):
			placements := make([]coreapi.ResolvedPlacement, 0, len(hosts))
			for _, h := range hosts {
				placements = append(placements, coreapi.ResolvedPlacement{ClusterHost: h})
			}
			assert.NoError(t, printJSON(w, &coreapi.ResolvePlacementsOutputBody{Placements: placements}))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
}

// TestRepoMirrorRemove_ClusterFlag pins how `mirror remove` chooses what to
// remove: --cluster takes catalog SLUGS and several at once, the command
// resolves each to the host it dials, and there is NO default — removing is
// destructive and which clusters a repo is on is a property of the repo, so a
// non-interactive run with no --cluster refuses rather than guessing.
//
// Not parallel: swaps the package-level activeCoreClient and clusterCoreClient
// seams.
func TestRepoMirrorRemove_ClusterFlag(t *testing.T) {
	var deleted []string
	var mu sync.Mutex
	client := newMirrorRequestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		mu.Lock()
		deleted = append(deleted, r.URL.Query().Get("clusterHost"))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	// The resolver lists only eu. aws-us-east-2 is in the catalog but NOT in the
	// listing — the shape a failed or unpullable placement takes, which must
	// still be removable when named.
	serveRemovePlacements(t, "eu.example")
	seamClusterCoreClient(t, client)
	run := func(args ...string) (stdout string, err error) {
		mu.Lock()
		deleted = nil
		mu.Unlock()
		cmd := newRepoMirrorRemoveCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		err = cmd.ExecuteContext(t.Context())
		return out.String(), err
	}

	t.Run("--cluster names the cluster by host", func(t *testing.T) {
		stdout, err := run("/gh/o/r", "--cluster", "eu.example")
		require.NoError(t, err)
		require.Equal(t, []string{"eu.example"}, deleted)
		require.Contains(t, stdout, "gh/o/r")
		require.Contains(t, stdout, mirrorStatusRemoved)
	})

	// The whole point of accepting several: one invocation, one summary. The
	// second cluster is also the unlisted one, so this pins that a cluster the
	// caller named explicitly reaches the server even when the pull-gated
	// resolver did not report it — otherwise the placement most worth tearing
	// down (failed, suspended, unpullable) would be unreachable.
	t.Run("several clusters are removed in one run, listed or not", func(t *testing.T) {
		_, err := run("/gh/o/r", "--cluster", "eu.example,"+defaultClusterHost)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"eu.example", "aws-us-east-2.entire.io"}, deleted)
	})

	// No default: guessing a cluster would delete a copy the caller never named.
	t.Run("omitting --cluster refuses and names where the repo is", func(t *testing.T) {
		_, err := run("/gh/o/r")
		require.ErrorContains(t, err, "pass --cluster")
		require.ErrorContains(t, err, "eu.example")
		require.Empty(t, deleted)
	})

	// A cluster in neither the listing nor the catalog is a typo, and the
	// answer names where the repo actually is.
	t.Run("a cluster that exists nowhere names where the repo is", func(t *testing.T) {
		_, err := run("/gh/o/r", "--cluster", "nope.example")
		require.ErrorContains(t, err, "unknown cluster")
		require.ErrorContains(t, err, "eu.example")
		require.Empty(t, deleted)
	})

	t.Run("a second positional is refused before any request", func(t *testing.T) {
		_, err := run("/gh/o/r", "eu.example")
		require.ErrorContains(t, err, "accepts 1 arg(s)")
		require.Empty(t, deleted)
	})
}

// TestRepoView_NamesARepoOneWay pins the grammar of `repo view`: a repo is
// named with its forge, so a bare pair is REFUSED — and because the verb
// serves both forges, the refusal suggests both spellings rather than the one
// the resolver happens to reach first.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoView_NamesARepoOneWay(t *testing.T) {
	var filters []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		filters = append(filters, r.URL.Query().Get("filter"))
		writeJSONResponse(t, w, http.StatusOK, &coreapi.ListReposOutputBody{})
	}))
	t.Cleanup(srv.Close)
	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })

	run := func(ref string) error {
		filters = nil
		cmd := newRepoViewCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{ref})
		return cmd.ExecuteContext(t.Context())
	}

	t.Run("the qualified form reaches the by-name lookup", func(t *testing.T) {
		err := run("/gh/octocat/hello-world")
		require.ErrorContains(t, err, "no repo matching", "the fake server holds nothing")
		// The server filter is the bare pair; the forge is the CLI's grammar.
		require.Equal(t, []string{"octocat/hello-world"}, filters)
	})

	t.Run("a bare pair is refused and offered both forges", func(t *testing.T) {
		err := run("octocat/hello-world")
		require.ErrorContains(t, err, "must name its forge")
		require.ErrorContains(t, err, "gh/octocat/hello-world")
		require.ErrorContains(t, err, "et/octocat/hello-world")
		require.Empty(t, filters, "it must not reach the control plane")
	})

	// A native ref is served now, so it leaves the GitHub directory filter
	// alone: a native repo is found through its project, and its placements come
	// from the repo itself plus its native-mirror list. (The fake server answers
	// every path, so the project lookup below fails on an empty response rather
	// than on the grammar.)
	t.Run("a native ref takes the native lookup, not the repos filter", func(t *testing.T) {
		err := run("/et/my-project/my-repo")
		require.Error(t, err)
		require.NotContains(t, err.Error(), "does not support")
		require.NotContains(t, filters, "my-project/my-repo",
			"the GitHub directory filter is not how a native repo is found")
	})
}

func regionSlugs(regions []regionChoice) []string {
	out := make([]string, 0, len(regions))
	for _, r := range regions {
		out = append(out, r.slug)
	}
	slices.Sort(out)
	return out
}

// Repos print without a leading slash, as projects and service accounts do,
// and what prints is a reference every command takes back.
func TestRepoRefsPrintWithoutLeadingSlash(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "gh/acme/web", qualifyRepoRef(mirrorCloneForge, "acme/web"))
	assert.Equal(t, "et/acme/web", nativeRepoPath("acme/web"))
	assert.Equal(t, "et/acme/web", nativeRepoPath("/acme/web/"))
	assert.Equal(t, "gh/acme/web", mirrorRepoRef{forge: mirrorCloneForge, owner: "acme", repo: "web"}.qualified())
	for _, printed := range []string{"gh/acme/web", "et/acme/web"} {
		ref, err := parseMirrorRepoRef(printed)
		require.NoError(t, err, printed)
		assert.Equal(t, printed, ref.qualified(), "a printed ref parses back to itself")
	}
}

// --name matches the NAME column, which no longer has a leading slash; a
// filter typed in the older /gh/... form still matches, and either form stays
// anchored at the forge rather than matching an owner that merely ends in it.
//
// Not parallel: serveRepoList swaps the package-level core client.
func TestRepoMirrorList_NameFilterTakesEitherForm(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}
	for _, name := range []string{"gh/acme", "/gh/acme"} {
		serveRepoList(t, []coreapi.RepoIndexEntry{
			onboardedEntry("acme/web", "private", "us"),
			onboardedEntry("other/web", "private", "us"),
			onboardedEntry("xgh/acme-api", "private", "us"),
		}, clusters, false)
		stdout, _ := runMirrorList(t, "--name", name)
		assert.Contains(t, stdout, "gh/acme/web", name)
		assert.NotContains(t, stdout, "other/web", name)
		assert.NotContains(t, stdout, "xgh/acme-api", name)
	}
}

func TestFilterRepoDirByName(t *testing.T) {
	t.Parallel()
	rows := func() []repoDirRow {
		return []repoDirRow{
			{Repo: "gh/acme/web"},
			{Repo: "gh/xgh/acme-api"},
			{Repo: "et/high/acme"},
			{Repo: "et/acme/site"},
		}
	}
	names := func(rs []repoDirRow) []string {
		out := make([]string, len(rs))
		for i, r := range rs {
			out[i] = r.Repo
		}
		return out
	}
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"gh/acme", []string{"gh/acme/web"}},
		{"/gh/acme", []string{"gh/acme/web"}},
		{"GH/Acme", []string{"gh/acme/web"}},
		{"et/acme", []string{"et/acme/site"}},
		{"/et/", []string{"et/high/acme", "et/acme/site"}},
		{"acme", []string{"gh/acme/web", "gh/xgh/acme-api", "et/high/acme", "et/acme/site"}},
		{"acme/web", []string{"gh/acme/web"}},
		{"/gh", []string{"gh/acme/web", "gh/xgh/acme-api"}},
		{"/et", []string{"et/high/acme", "et/acme/site"}},
		{"/web", []string{"gh/acme/web"}},
		{"/high", []string{"et/high/acme"}},
		{"gh", []string{"gh/acme/web", "gh/xgh/acme-api", "et/high/acme"}},
		{"", []string{"gh/acme/web", "gh/xgh/acme-api", "et/high/acme", "et/acme/site"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, names(filterRepoDirByName(rows(), tc.name)))
		})
	}
}
