//go:build integration && (linux || darwin)

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pollSessionRefs waits until dir holds a ref under refs/entire/sessions/ and
// returns "<ref> <sha>" lines.
func pollSessionRefs(t *testing.T, dir string) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		out, _ := exec.CommandContext(t.Context(), "git", "-C", dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/entire/sessions/").Output() //nolint:errcheck // polled
		if lines := strings.Fields(strings.TrimSpace(string(out))); len(lines) > 0 {
			return strings.Split(strings.TrimSpace(string(out)), "\n")
		}
		if time.Now().After(deadline) {
			t.Fatalf("no session ref in %s", dir)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// pollCopy waits until dir holds a session ref whose transcript, all its
// chunks in order, satisfies ready, and returns the ref and that transcript.
// A copy is written at the commit from what the personal ref held then and
// rewritten after each later personal write, so its first version may
// predate the content a test waits for.
func pollCopy(t *testing.T, dir string, ready func(string) bool) (ref, body string) {
	t.Helper()
	git := func(args ...string) string {
		out, _ := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).Output() //nolint:errcheck // polled
		return string(out)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if fields := strings.Fields(git("for-each-ref", "--format=%(refname)", "refs/entire/sessions/")); len(fields) > 0 {
			ref = fields[0]
			var b strings.Builder
			for _, chunk := range strings.Fields(git("ls-tree", "--name-only", ref+":transcript")) {
				b.WriteString(git("show", ref+":transcript/"+chunk))
			}
			body = b.String()
			if ready(body) {
				return ref, body
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no session copy in %s satisfying the test; last transcript: %s", dir, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func sessionRefsIn(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "for-each-ref", "--format=%(refname)", "refs/entire/sessions/").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// useRefsBackend puts env's repository on the git-refs backend.
func useRefsBackend(env *TestEnv) {
	env.WriteFile(".entire/settings.json", `{"enabled": true, "checkpoints": {"primary": {"type": "git-refs"}}}`)
}

// startRecordedTurn starts sessionID and a turn of it, with its transcript
// where the agent keeps it, and waits for its personal session ref.
func (h *homelessEnv) startRecordedTurn(t *testing.T, sessionID string) string {
	t.Helper()
	transcript := filepath.Join(h.claudeDir, sessionID+".jsonl")
	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"commit in b"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	h.hook(t, "session-start", sessionID, transcript)
	h.hook(t, "user-prompt-submit", sessionID, transcript)
	// A commit finds the session by its ref, which a detached child writes.
	h.waitForRef(t, "claude-code", sessionID)
	return transcript
}

// A session started outside any repository commits in B: B gets its marker
// and, after the turn ends, a copy of the session under the personal store's
// ref name, redacted. The copy stays on the machine until the user agrees,
// then goes out with B's checkpoints.
func TestHomeless_CommitCopiesTheSessionIntoTheRepository(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	data := h.dataDir // newHomelessEnv isolates it
	h.b.ExtraEnv = h.extra
	useRefsBackend(h.b)
	trackDetachedChildren(t, h.b)
	h.extra = h.b.ExtraEnv
	remote := h.b.SetupBareRemote()
	h.retrackChildren(t)

	const sess = "homeless-copy-1"
	transcript := h.startRecordedTurn(t, sess)
	sha, cpID := commitAsSession(t, h.b, sess, "b.txt")
	if cpID == "" {
		t.Fatalf("commit in B not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	// A later turn in repository A, whose own rules redact its codename.
	h.a.WriteFile(".entire/settings.json", `{"enabled": true, "redaction": {"custom_redactions": {"codename": "PROJECTX[0-9]+"}}}`)
	secret := `{"type":"assistant","uuid":"a1","message":{"content":"token ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2"}}` + "\n" +
		`{"type":"assistant","uuid":"a2","cwd":"` + h.a.RepoDir + `","message":{"content":"working on PROJECTX42 in a"}}` + "\n"
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(secret); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	h.hook(t, "stop", sess, transcript)

	personal := pollSessionRefs(t, filepath.Join(data, "personal", "sessions.git"))
	copiedRef, body := pollCopy(t, h.b.RepoDir, func(b string) bool { return strings.Contains(b, "REDACTED") })
	personalRef := strings.Fields(personal[0])[0]
	if personalRef != copiedRef {
		t.Fatalf("B's copy %s is not under the personal ref's name %s", copiedRef, personalRef)
	}
	if strings.Contains(body, "ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2") || !strings.Contains(body, "REDACTED") {
		t.Fatalf("copy not redacted: %s", body)
	}
	if strings.Contains(body, "PROJECTX42") || !strings.Contains(body, "in a") {
		t.Fatalf("the turn in A is not in B's copy redacted with A's rules: %s", body)
	}

	// Not shared yet: the push holds the copy and says how to share it.
	out := h.b.GitPushWithHooksOutput("origin", "HEAD")
	if !strings.Contains(out, "entire personal-repo share-copies --yes") {
		t.Fatalf("push did not say the copy is held:\n%s", out)
	}
	if got := sessionRefsIn(t, remote); got != "" {
		t.Fatalf("copy pushed before the user agreed: %s", got)
	}

	h.b.RunCLI("personal-repo", "share-copies", "--yes")
	h.b.WriteFile("b2.txt", "more")
	h.b.GitAdd("b2.txt")
	h.b.GitCommit("user commit")
	h.b.GitPushWithHooksOutput("origin", "HEAD")
	if got := pollSessionRefs(t, remote); strings.Fields(got[0])[0] != copiedRef {
		t.Fatalf("remote holds %v, want %s", got, copiedRef)
	}
}

// A repository gets a copy only when the session commits there. Turns that
// move into repository A and read files there, with a turn ending inside A,
// put those turns in B's copy (B is where it committed) but make A no
// target: A holds no session ref and its pushes carry none.
func TestHomeless_CopyGoesOnlyWhereTheSessionCommits(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	data := h.dataDir // newHomelessEnv isolates it
	h.a.ExtraEnv, h.b.ExtraEnv = h.extra, h.extra
	useRefsBackend(h.a)
	useRefsBackend(h.b)
	trackDetachedChildren(t, h.a)
	trackDetachedChildren(t, h.b)
	remoteA := h.a.SetupBareRemote()
	h.retrackChildren(t)
	h.b.RunCLI("personal-repo", "share-copies", "--yes")

	const sess = "homeless-copy-only-commits"
	transcript := h.startRecordedTurn(t, sess)
	readInA := `{"type":"assistant","uuid":"r1","cwd":"` + h.a.RepoDir + `","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"cd ` + h.a.RepoDir + ` && cat README.md"}}]}}` + "\n" +
		`{"type":"user","uuid":"r2","cwd":"` + h.a.RepoDir + `","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"read only in a"}]}}` + "\n"
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(readInA); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	h.hookIn(t, h.a.RepoDir, "stop", sess, transcript)

	h.hook(t, "user-prompt-submit", sess, transcript)
	if _, cpID := commitAsSession(t, h.b, sess, "b.txt"); cpID == "" {
		t.Fatal("commit in B not linked")
	}
	h.hook(t, "stop", sess, transcript)

	_, body := pollCopy(t, h.b.RepoDir, func(b string) bool { return strings.Contains(b, "read only in a") })
	if !strings.Contains(body, "read only in a") {
		t.Fatalf("B's copy lacks the turn in A: %s", body)
	}
	targets, _ := filepath.Glob(filepath.Join(data, "personal", "targets", "*.json")) //nolint:errcheck // empty on error
	if len(targets) != 1 {
		t.Fatalf("targets files %v, want one", targets)
	}
	listed, err := os.ReadFile(targets[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(listed), h.a.RepoDir) || !strings.Contains(string(listed), h.b.RepoDir) {
		t.Fatalf("targets list repositories other than B: %s", listed)
	}
	if got := sessionRefsIn(t, h.a.RepoDir); got != "" {
		t.Fatalf("A, where the session only read, holds a copy: %s", got)
	}
	h.a.WriteFile("a2.txt", "user work")
	h.a.GitAdd("a2.txt")
	h.a.GitCommit("user commit in a")
	h.a.GitPushWithHooksOutput("origin", "HEAD")
	if got := sessionRefsIn(t, remoteA); got != "" {
		t.Fatalf("A's push carried a copy: %s", got)
	}
}

// Turning copies off keeps the marker and writes no copy.
func TestHomeless_CopiesOffWritesMarkerOnly(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	data := h.dataDir // newHomelessEnv isolates it
	h.b.ExtraEnv = h.extra
	useRefsBackend(h.b)
	trackDetachedChildren(t, h.b)
	h.extra = h.b.ExtraEnv
	h.b.RunCLI("personal-repo", "share-copies", "--off")

	const sess = "homeless-copy-off"
	transcript := h.startRecordedTurn(t, sess)
	sha, cpID := commitAsSession(t, h.b, sess, "b.txt")
	if cpID == "" {
		t.Fatalf("commit in B not linked:\n%s", h.b.GetCommitMessage(sha))
	}
	h.hook(t, "stop", sess, transcript)
	pollSessionRefs(t, filepath.Join(data, "personal", "sessions.git"))
	// With copies off the commit records no target, so no copy child can
	// ever write one: the targets directory never exists.
	if _, err := os.Stat(filepath.Join(data, "personal", "targets")); !os.IsNotExist(err) {
		t.Fatalf("copies are off but a session copy target was recorded (%v)", err)
	}
	if got := sessionRefsIn(t, h.b.RepoDir); got != "" {
		t.Fatalf("copies are off but B holds %s", got)
	}
}
