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
// where the agent keeps it, so a turn end writes its personal session ref.
func (h *homelessEnv) startRecordedTurn(t *testing.T, sessionID string) string {
	t.Helper()
	transcript := filepath.Join(h.claudeDir, sessionID+".jsonl")
	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"commit in b"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	h.hook(t, "session-start", sessionID, transcript)
	h.hook(t, "user-prompt-submit", sessionID, transcript)
	return transcript
}

// A session started outside any repository commits in B: B gets its marker
// and, after the turn ends, a copy of the session under the personal store's
// ref name, redacted. The copy stays on the machine until the user agrees,
// then goes out with B's checkpoints.
func TestHomeless_CommitCopiesTheSessionIntoTheRepository(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	data := filepath.Join(t.TempDir(), "data")
	h.extra = append(h.extra, "ENTIRE_DATA_DIR="+data)
	h.b.ExtraEnv = h.extra
	useRefsBackend(h.b)
	trackDetachedChildren(t, h.b)
	h.extra = h.b.ExtraEnv
	remote := h.b.SetupBareRemote()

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
	copied := pollSessionRefs(t, h.b.RepoDir)
	personalRef, copiedRef := strings.Fields(personal[0])[0], strings.Fields(copied[0])[0]
	if personalRef != copiedRef {
		t.Fatalf("B's copy %s is not under the personal ref's name %s", copiedRef, personalRef)
	}
	body, err := exec.CommandContext(t.Context(), "git", "-C", h.b.RepoDir, "show", copiedRef+":transcript/000000.jsonl").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2") || !strings.Contains(string(body), "REDACTED") {
		t.Fatalf("copy not redacted: %s", body)
	}
	if strings.Contains(string(body), "PROJECTX42") || !strings.Contains(string(body), "in a") {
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

// Turning copies off keeps the marker and writes no copy.
func TestHomeless_CopiesOffWritesMarkerOnly(t *testing.T) {
	t.Parallel()
	h := newHomelessEnv(t)
	data := filepath.Join(t.TempDir(), "data")
	h.extra = append(h.extra, "ENTIRE_DATA_DIR="+data)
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
