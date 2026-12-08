package githelper

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const (
	formatSHA1   = "sha1"
	formatSHA256 = "sha256"

	helperStubRemote = helperStubScheme + "://host/et/owner/repo"
)

// forEachHelperProtocol runs fn once per wire protocol the helper speaks.
func forEachHelperProtocol(t *testing.T, fn func(t *testing.T, protocolVersion int)) {
	t.Helper()
	if runtime.GOOS == goosWindows {
		t.Skip("shell-script helper stub is POSIX-only")
	}
	for _, protocolVersion := range []int{2, 0} {
		t.Run("protocol v"+strconv.Itoa(protocolVersion), func(t *testing.T) {
			fn(t, protocolVersion)
		})
	}
}

// gitVia runs git in cwd with the helper stub directory first on PATH.
func gitVia(t *testing.T, path, cwd string, protocolVersion int, args ...string) (string, error) {
	t.Helper()
	full := append([]string{"-c", "protocol.version=" + strconv.Itoa(protocolVersion)}, args...)
	cmd := exec.CommandContext(t.Context(), "git", full...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "PATH="+path)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustGitVia(t *testing.T, path, cwd string, protocolVersion int, args ...string) string {
	t.Helper()
	out, err := gitVia(t, path, cwd, protocolVersion, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func refExists(t *testing.T, bare, ref string) bool {
	t.Helper()
	return exec.CommandContext(t.Context(), "git", "-C", bare, "rev-parse", "--verify", "--quiet", ref).Run() == nil
}

// TestGitTransport_SHA256 drives real git through the helper against a
// SHA-256 repository served by git http-backend: a first push that creates a
// ref, a branch create and delete, a clone, an incremental fetch, and pushes
// that git must judge against the served tip. The helper hands pushes to git
// send-pack and proxies fetches, so this pins that nothing between git and the
// server assumes SHA-1 object IDs.
func TestGitTransport_SHA256(t *testing.T) {
	// No t.Parallel(): newRealGitRepo sets process env.
	forEachHelperProtocol(t, func(t *testing.T, protocolVersion int) {
		server, bare := gitBackendServerFormat(t, formatSHA256)
		dir, run := newRealGitRepoFormat(t, formatSHA256)
		path := helperStub(t, server.URL, protocolVersion)
		run("remote", "add", "origin", helperStubRemote)
		const mainSpec = testRefMain + ":" + testRefMain

		run("commit", "-q", "--allow-empty", "-m", "one")
		head := run("rev-parse", "HEAD")
		if len(head) != 64 {
			t.Fatalf("local HEAD %q is not a SHA-256 object ID", head)
		}

		mustGitVia(t, path, dir, protocolVersion, "push", "origin", mainSpec)
		if got := bareTip(t, bare); got != head {
			t.Fatalf("served tip = %s, want %s", got, head)
		}

		const topic = "refs/heads/topic"
		mustGitVia(t, path, dir, protocolVersion, "push", "origin", testRefMain+":"+topic)
		if got := runGit(t, "-C", bare, "rev-parse", topic); got != head {
			t.Fatalf("served topic = %s, want %s", got, head)
		}
		mustGitVia(t, path, dir, protocolVersion, "push", "origin", ":"+topic)
		if refExists(t, bare, topic) {
			t.Fatal("topic survived the delete push")
		}

		clone := filepath.Join(t.TempDir(), "clone")
		mustGitVia(t, path, dir, protocolVersion, "clone", "-q", helperStubRemote, clone)
		if got := runGit(t, "-C", clone, "rev-parse", "--show-object-format"); got != formatSHA256 {
			t.Errorf("clone object format = %q, want sha256", got)
		}
		if got := runGit(t, "-C", clone, "rev-parse", "HEAD"); got != head {
			t.Errorf("clone HEAD = %s, want %s", got, head)
		}

		run("commit", "-q", "--allow-empty", "-m", "two")
		next := run("rev-parse", "HEAD")
		mustGitVia(t, path, dir, protocolVersion, "push", "origin", mainSpec)
		mustGitVia(t, path, clone, protocolVersion, "fetch", "-q", "origin")
		if got := runGit(t, "-C", clone, "rev-parse", "refs/remotes/origin/main"); got != next {
			t.Errorf("fetched origin/main = %s, want %s", got, next)
		}

		// Git decides the pushes below by comparing local history with the
		// served tip from the helper's ref listing. If the helper drops the
		// ":object-format" line, git reads that tip as a truncated SHA-1 ID:
		// it then accepts the non-fast-forward and calls the valid lease stale.
		run("reset", "-q", "--hard", head)
		run("commit", "-q", "--allow-empty", "-m", "diverged")
		diverged := run("rev-parse", "HEAD")
		out, err := gitVia(t, path, dir, protocolVersion, "push", "origin", mainSpec)
		if err == nil || !strings.Contains(out, "non-fast-forward") {
			t.Errorf("non-fast-forward push: err = %v, want a non-fast-forward rejection:\n%s", err, out)
		}
		if got := bareTip(t, bare); got != next {
			t.Fatalf("served tip after non-fast-forward push = %s, want %s", got, next)
		}

		stale := strings.Repeat("1", 64)
		out, err = gitVia(t, path, dir, protocolVersion, "push", "--force-with-lease=main:"+stale, "origin", mainSpec)
		if err == nil || !strings.Contains(out, "stale info") {
			t.Errorf("stale lease push: err = %v, want a stale info rejection:\n%s", err, out)
		}
		if got := bareTip(t, bare); got != next {
			t.Fatalf("served tip after stale lease push = %s, want %s", got, next)
		}

		mustGitVia(t, path, dir, protocolVersion, "push", "--force-with-lease=main:"+next, "origin", mainSpec)
		if got := bareTip(t, bare); got != diverged {
			t.Errorf("served tip after valid lease push = %s, want %s", got, diverged)
		}
	})
}

// TestGitTransport_SHA256_EmptyClone pins that a clone of an empty SHA-256
// repository takes the remote's object format, which only the advertisement
// can tell it, and can push its first commit back.
func TestGitTransport_SHA256_EmptyClone(t *testing.T) {
	// No t.Parallel(): gitBackendServer sets process env.
	forEachHelperProtocol(t, func(t *testing.T, protocolVersion int) {
		server, bare := gitBackendServerFormat(t, formatSHA256)
		path := helperStub(t, server.URL, protocolVersion)

		clone := filepath.Join(t.TempDir(), "clone")
		mustGitVia(t, path, t.TempDir(), protocolVersion, "clone", "-q", helperStubRemote, clone)
		if got := runGit(t, "-C", clone, "rev-parse", "--show-object-format"); got != formatSHA256 {
			t.Fatalf("empty clone object format = %q, want sha256", got)
		}

		runGit(t, "-C", clone, "-c", "user.name=test", "-c", "user.email=test@example.com",
			"commit", "-q", "--allow-empty", "-m", "one")
		head := runGit(t, "-C", clone, "rev-parse", "HEAD")
		mustGitVia(t, path, clone, protocolVersion, "push", "-q", "origin", "HEAD:"+testRefMain)
		if got := bareTip(t, bare); got != head {
			t.Errorf("served tip = %s, want %s", got, head)
		}
	})
}

// TestGitTransport_SHA256_Operations covers the remaining everyday operations
// against a SHA-256 repository: an atomic push with an annotated tag, ref
// listing with peeled tags and symrefs, a dry-run push, shallow clone with
// deepen and unshallow, and a fetch by object ID.
func TestGitTransport_SHA256_Operations(t *testing.T) {
	// No t.Parallel(): newRealGitRepo sets process env.
	forEachHelperProtocol(t, func(t *testing.T, protocolVersion int) {
		server, bare := gitBackendServerFormat(t, formatSHA256)
		dir, run := newRealGitRepoFormat(t, formatSHA256)
		path := helperStub(t, server.URL, protocolVersion)
		run("remote", "add", "origin", helperStubRemote)
		const (
			commits  = 5
			mainSpec = testRefMain + ":" + testRefMain
			tagRef   = "refs/tags/v1"
		)
		for i := range commits {
			run("commit", "-q", "--allow-empty", "-m", "c"+strconv.Itoa(i))
		}
		run("tag", "-a", "v1", "-m", "v1")
		head := run("rev-parse", "HEAD")
		tag := run("rev-parse", tagRef)

		mustGitVia(t, path, dir, protocolVersion, "push", "--atomic", "origin", mainSpec, tagRef)
		if got := bareTip(t, bare); got != head {
			t.Fatalf("served tip = %s, want %s", got, head)
		}

		listed := mustGitVia(t, path, dir, protocolVersion, "ls-remote", "--symref", "origin")
		for _, want := range []string{
			"ref: " + testRefMain + "\tHEAD",
			head + "\tHEAD",
			head + "\t" + testRefMain,
			tag + "\t" + tagRef,
			head + "\t" + tagRef + "^{}",
		} {
			if !strings.Contains(listed, want) {
				t.Errorf("ls-remote lacks %q:\n%s", want, listed)
			}
		}

		run("commit", "-q", "--allow-empty", "-m", "unpushed")
		mustGitVia(t, path, dir, protocolVersion, "push", "--dry-run", "origin", mainSpec)
		if got := bareTip(t, bare); got != head {
			t.Errorf("served tip after dry-run push = %s, want %s", got, head)
		}

		shallow := filepath.Join(t.TempDir(), "shallow")
		mustGitVia(t, path, dir, protocolVersion, "clone", "-q", "--depth=1", helperStubRemote, shallow)
		depth := func() string { return runGit(t, "-C", shallow, "rev-list", "--count", "HEAD") }
		if got := depth(); got != "1" {
			t.Fatalf("shallow clone has %s commits, want 1", got)
		}
		mustGitVia(t, path, shallow, protocolVersion, "fetch", "-q", "--deepen=2", "origin")
		if got := depth(); got != "3" {
			t.Errorf("deepened clone has %s commits, want 3", got)
		}
		mustGitVia(t, path, shallow, protocolVersion, "fetch", "-q", "--unshallow", "origin")
		if got := depth(); got != strconv.Itoa(commits) {
			t.Errorf("unshallowed clone has %s commits, want %d", got, commits)
		}

		byID := filepath.Join(t.TempDir(), "by-id")
		runGit(t, "init", "-q", "--object-format="+formatSHA256, byID)
		mustGitVia(t, path, byID, protocolVersion, "fetch", "-q", helperStubRemote, head)
		if got := runGit(t, "-C", byID, "rev-parse", "FETCH_HEAD"); got != head {
			t.Errorf("FETCH_HEAD = %s, want %s", got, head)
		}
	})
}

// TestGit_ObjectFormatMismatch pins that no operation crosses object formats
// in either direction: pushes, a delete-only push and fetches all fail naming
// the mismatch, and the served repository is left as it was.
func TestGit_ObjectFormatMismatch(t *testing.T) {
	// No t.Parallel(): newRealGitRepo sets process env.
	directions := []struct{ local, served string }{
		{formatSHA1, formatSHA256},
		{formatSHA256, formatSHA1},
	}
	for _, d := range directions {
		t.Run(d.local+" repository, "+d.served+" server", func(t *testing.T) {
			forEachHelperProtocol(t, func(t *testing.T, protocolVersion int) {
				server, bare := gitBackendServerFormat(t, d.served)
				dir, run := newRealGitRepoFormat(t, d.local)
				path := helperStub(t, server.URL, protocolVersion)
				run("remote", "add", "origin", helperStubRemote)
				run("commit", "-q", "--allow-empty", "-m", "one")

				assertMismatch := func(what string, args ...string) {
					t.Helper()
					out, err := gitVia(t, path, dir, protocolVersion, args...)
					if err == nil {
						t.Fatalf("%s across object formats succeeded:\n%s", what, out)
					}
					if !strings.Contains(out, "hash algorithm") && !strings.Contains(out, "object format") &&
						!strings.Contains(out, "mismatched algorithms") {
						t.Errorf("%s failure does not name the object format mismatch:\n%s", what, out)
					}
				}

				const topic = "refs/heads/topic"
				assertMismatch("push to an empty server", "push", "origin", testRefMain+":"+topic)

				_, runServed := newRealGitRepoFormat(t, d.served)
				runServed("commit", "-q", "--allow-empty", "-m", "served")
				runServed("push", "-q", bare, "HEAD:"+testRefMain)
				served := bareTip(t, bare)

				assertMismatch("push", "push", "origin", testRefMain+":"+topic)
				assertMismatch("delete-only push", "push", "origin", ":"+testRefMain)
				assertMismatch("fetch", "fetch", "origin")

				if refExists(t, bare, topic) {
					t.Errorf("served repository gained %s", topic)
				}
				if got := bareTip(t, bare); got != served {
					t.Errorf("served tip = %s, want %s", got, served)
				}
			})
		})
	}
}

// TestHandlePush_SendPackRefusesBeforeRequest pins that a send-pack which
// exits before writing a request, here over an object format mismatch, is
// reported as ErrSendPackFailed. Send-pack has already printed why, so the
// helper must not add a pkt-line parse error after it.
func TestHandlePush_SendPackRefusesBeforeRequest(t *testing.T) {
	// No t.Parallel(): t.Chdir for send-pack cwd.
	server, bare := gitBackendServerFormat(t, formatSHA256)
	dir, run := newRealGitRepo(t)
	run("commit", "-q", "--allow-empty", "-m", "one")
	t.Chdir(dir)

	var stdout bytes.Buffer
	err := handlePush(t.Context(), testTransport(server), &refAdvCache{},
		"push "+testRefMain+":"+testRefMain, &Options{},
		bufio.NewReader(strings.NewReader("\n")), &stdout)
	if !errors.Is(err, ErrSendPackFailed) {
		t.Fatalf("handlePush error = %v, want ErrSendPackFailed", err)
	}
	if strings.Contains(err.Error(), "pkt") || strings.Contains(err.Error(), "packet") {
		t.Errorf("error leaks pkt-line parsing: %v", err)
	}
	if refExists(t, bare, testRefMain) {
		t.Errorf("served repository gained %s", testRefMain)
	}
}
