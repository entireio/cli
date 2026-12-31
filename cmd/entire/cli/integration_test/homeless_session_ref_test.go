//go:build integration && (linux || darwin)

package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/proclive"
)

// A session started outside any repository (global enable) is stored as a
// session ref in the personal store: its turn end starts the detached child,
// which writes refs/entire/sessions/<shard>/<hash>/<logID> with the redacted
// transcript; a later turn appends a chunk on top of the previous tip. Each
// write queues the ref for upload.
func TestHomelessSessionRef_TurnEndWritesRef(t *testing.T) {
	if _, ok := proclive.IdentityOf(os.Getpid()); !ok {
		t.Skip("process ancestry is not supported on this platform")
	}
	extra, _ := userTierEnv(t, `{"global_enable": true}`)
	data := t.TempDir()
	env := NewTestEnv(t) // RepoDir is a plain directory: the start directory
	env.ExtraEnv = append(append([]string(nil), extra...), "ENTIRE_DATA_DIR="+data)
	trackDetachedChildren(t, env)

	transcript := filepath.Join(env.ClaudeProjectDir, "homeless-1.jsonl")
	user := `{"type":"user","uuid":"u1","message":{"role":"user","content":"hello"}}` + "\n"
	secret := `{"type":"assistant","uuid":"a1","message":{"content":"token ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(user+secret), 0o600); err != nil {
		t.Fatal(err)
	}
	hook := func(name string) {
		t.Helper()
		r := NewHookRunner(env.RepoDir, env.ClaudeProjectDir, t)
		r.ExtraEnv = env.ExtraEnv
		input, err := json.Marshal(map[string]string{"session_id": "homeless-1", "transcript_path": transcript, "prompt": "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.runHookInRepoDir(name, input); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	store := filepath.Join(data, "personal", "sessions.git")
	refTip := func(wantChunks int) (string, string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			out, _ := exec.CommandContext(t.Context(), "git", "-C", store, "for-each-ref", "--format=%(refname) %(objectname)", "refs/entire/sessions/").Output() //nolint:errcheck // polled
			if fields := strings.Fields(string(out)); len(fields) == 2 {
				tree, _ := exec.CommandContext(t.Context(), "git", "-C", store, "ls-tree", "--name-only", fields[1]+":transcript").Output() //nolint:errcheck // polled
				if len(strings.Fields(string(tree))) == wantChunks {
					return fields[0], fields[1]
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("no session ref with %d chunks in %s: %s", wantChunks, store, out)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	hook("session-start")
	hook("user-prompt-submit")
	hook("stop")
	ref, first := refTip(1)
	sum := sha256.Sum256([]byte("claude-code:homeless-1"))
	hash := hex.EncodeToString(sum[:])
	if !regexp.MustCompile(`^refs/entire/sessions/` + hash[:2] + `/` + hash + `/[0-9A-HJKMNP-TV-Z]{26}$`).MatchString(ref) {
		t.Fatalf("ref = %s", ref)
	}
	chunk, err := exec.CommandContext(t.Context(), "git", "-C", store, "show", first+":transcript/000000.jsonl").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(chunk), "ghp_a1b2c1d2e1f2g1h2a1b2c1d2e1f2g1h2a1b2") || !strings.Contains(string(chunk), "REDACTED") {
		t.Fatalf("stored transcript not redacted: %s", chunk)
	}

	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Replace(user, "u1", "u2", 1)); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	hook("stop")
	again, second := refTip(2)
	if again != ref {
		t.Fatalf("second turn wrote %s, want the first turn's %s", again, ref)
	}
	parent, err := exec.CommandContext(t.Context(), "git", "-C", store, "rev-parse", second+"^").Output()
	if err != nil || strings.TrimSpace(string(parent)) != first {
		t.Fatalf("second commit's parent = %s (%v), want %s", parent, err, first)
	}

	// Each write queues the ref for upload; with no personal repository set
	// it waits locally, and status says so without reaching the network.
	var st struct {
		Repo     string `json:"repo"`
		Sessions int    `json:"sessions"`
		Unpushed int    `json:"unpushed"`
	}
	// RunCLI combines stderr, where global enable may report hooks it added.
	out := env.RunCLI("personal-repo", "status", "--json")
	if err := json.Unmarshal([]byte(out[max(strings.Index(out, "{"), 0):]), &st); err != nil {
		t.Fatalf("status output %q: %v", out, err)
	}
	if st.Repo != "" || st.Sessions != 1 || st.Unpushed != 1 {
		t.Fatalf("status = %+v, want one session waiting and no repository", st)
	}
}
