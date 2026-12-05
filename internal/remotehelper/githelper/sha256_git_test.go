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

// requireGitSHA256 skips when the installed git cannot create SHA-256
// repositories.
func requireGitSHA256(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	out, err := exec.CommandContext(t.Context(), "git", "init", "-q", "--object-format=sha256", dir).CombinedOutput()
	if err != nil {
		t.Skipf("git cannot create SHA-256 repositories: %v\n%s", err, out)
	}
}

// TestGitTransport_SHA256 drives real git through the helper against a
// SHA-256 repository served by git http-backend: a first push that creates a
// ref, a branch create and delete, a clone, and an incremental fetch. The
// helper hands pushes to git send-pack and proxies fetches, so this pins that
// nothing between git and the server assumes SHA-1 object IDs.
func TestGitTransport_SHA256(t *testing.T) {
	// No t.Parallel(): newRealGitRepo sets process env.
	if runtime.GOOS == goosWindows {
		t.Skip("shell-script helper stub is POSIX-only")
	}
	requireGitSHA256(t)
	for _, protocolVersion := range []int{2, 0} {
		t.Run("protocol v"+strconv.Itoa(protocolVersion), func(t *testing.T) {
			server, bare := gitBackendServerFormat(t, "sha256")
			dir, run := newRealGitRepoFormat(t, "sha256")
			const scheme = helperStubScheme
			path := helperStub(t, server.URL, protocolVersion)
			remoteURL := scheme + "://host/et/owner/repo"
			run("remote", "add", "origin", remoteURL)

			gitVia := func(t *testing.T, cwd string, args ...string) {
				t.Helper()
				full := append([]string{"-c", "protocol.version=" + strconv.Itoa(protocolVersion)}, args...)
				cmd := exec.CommandContext(t.Context(), "git", full...)
				cmd.Dir = cwd
				cmd.Env = append(os.Environ(), "PATH="+path)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}

			run("commit", "-q", "--allow-empty", "-m", "one")
			head := run("rev-parse", "HEAD")
			if len(head) != 64 {
				t.Fatalf("local HEAD %q is not a SHA-256 object ID", head)
			}

			gitVia(t, dir, "push", "origin", testRefMain+":"+testRefMain)
			if got := bareTip(t, bare); got != head {
				t.Fatalf("served tip = %s, want %s", got, head)
			}

			const topic = "refs/heads/topic"
			gitVia(t, dir, "push", "origin", testRefMain+":"+topic)
			if got := runGit(t, "-C", bare, "rev-parse", topic); got != head {
				t.Fatalf("served topic = %s, want %s", got, head)
			}
			gitVia(t, dir, "push", "origin", ":"+topic)
			if out, err := exec.CommandContext(t.Context(), "git", "-C", bare, "rev-parse", "--verify", "--quiet", topic).CombinedOutput(); err == nil {
				t.Fatalf("topic survived the delete push: %s", out)
			}

			clone := filepath.Join(t.TempDir(), "clone")
			gitVia(t, dir, "clone", "-q", remoteURL, clone)
			if got := runGit(t, "-C", clone, "rev-parse", "--show-object-format"); got != "sha256" {
				t.Errorf("clone object format = %q, want sha256", got)
			}
			if got := runGit(t, "-C", clone, "rev-parse", "HEAD"); got != head {
				t.Errorf("clone HEAD = %s, want %s", got, head)
			}

			run("commit", "-q", "--allow-empty", "-m", "two")
			next := run("rev-parse", "HEAD")
			gitVia(t, dir, "push", "origin", testRefMain+":"+testRefMain)
			gitVia(t, clone, "fetch", "-q", "origin")
			if got := runGit(t, "-C", clone, "rev-parse", "refs/remotes/origin/main"); got != next {
				t.Errorf("fetched origin/main = %s, want %s", got, next)
			}
		})
	}
}

// TestGitPush_SHA1RepoToSHA256Server pins that a push between repositories in
// different object formats fails without changing the served repository.
func TestGitPush_SHA1RepoToSHA256Server(t *testing.T) {
	// No t.Parallel(): newRealGitRepo sets process env.
	if runtime.GOOS == goosWindows {
		t.Skip("shell-script helper stub is POSIX-only")
	}
	requireGitSHA256(t)
	for _, protocolVersion := range []int{2, 0} {
		t.Run("protocol v"+strconv.Itoa(protocolVersion), func(t *testing.T) {
			server, bare := gitBackendServerFormat(t, "sha256")
			dir, run := newRealGitRepo(t)
			const scheme = helperStubScheme
			path := helperStub(t, server.URL, protocolVersion)
			run("remote", "add", "origin", scheme+"://host/et/owner/repo")
			run("commit", "-q", "--allow-empty", "-m", "one")

			cmd := exec.CommandContext(t.Context(), "git", "-c", "protocol.version="+strconv.Itoa(protocolVersion),
				"push", "origin", testRefMain+":"+testRefMain)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+path)
			out, err := cmd.CombinedOutput()
			t.Logf("push output:\n%s", out)
			if err == nil {
				t.Fatalf("push from a SHA-1 repository to a SHA-256 server succeeded:\n%s", out)
			}
			if !strings.Contains(string(out), "hash algorithm") && !strings.Contains(string(out), "object format") {
				t.Errorf("push failure does not name the object format mismatch:\n%s", out)
			}
			if out, err := exec.CommandContext(t.Context(), "git", "-C", bare, "rev-parse", "--verify", "--quiet", testRefMain).CombinedOutput(); err == nil {
				t.Errorf("served repository gained %s: %s", testRefMain, out)
			}
		})
	}
}

// TestHandlePush_SendPackRefusesBeforeRequest pins that a send-pack which
// exits before writing a request, here over an object format mismatch, is
// reported as ErrSendPackFailed. Send-pack has already printed why, so the
// helper must not add a pkt-line parse error after it.
func TestHandlePush_SendPackRefusesBeforeRequest(t *testing.T) {
	// No t.Parallel(): t.Chdir for send-pack cwd.
	requireGitSHA256(t)
	server, bare := gitBackendServerFormat(t, "sha256")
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
	if out, err := exec.CommandContext(t.Context(), "git", "-C", bare, "rev-parse", "--verify", "--quiet", testRefMain).CombinedOutput(); err == nil {
		t.Errorf("served repository gained %s: %s", testRefMain, out)
	}
}
