package githelper

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v6/plumbing/format/pktline"
)

// TestHandlePush_RealSendPack_ShallowRepoAmendsAgent pushes from a shallow
// clone with the real git send-pack, pinning the protocol shape the agent
// amend relies on: the client's shallow lines come ahead of the first
// command, and the helper agent belongs on that command's capabilities.
//
// It is not the regression test for the first-chunk amend: on this path a
// single shallow line leaves the command inside send-pack's first payload,
// so the old code passes it too. The failing cases (a command split across
// payloads, and shallow lines first on the connect path) are in gitproto's
// body_test.go, where the framing is built directly instead of from a
// repository with over a thousand grafts.
func TestHandlePush_RealSendPack_ShallowRepoAmendsAgent(t *testing.T) {
	// No t.Parallel(): t.Chdir, because send-pack runs in the process cwd.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	for _, f := range []struct {
		name   string
		hexLen int
	}{{formatSHA1, 40}, {formatSHA256, 64}} {
		t.Run(f.name, func(t *testing.T) {
			assertShallowPushAmendsAgent(t, f.name, f.hexLen)
		})
	}
}

func assertShallowPushAmendsAgent(t *testing.T, objectFormat string, hexLen int) {
	t.Helper()
	src, runSrc := newRealGitRepoFormat(t, objectFormat)
	for i := range 3 {
		runSrc("commit", "-q", "--allow-empty", "-m", fmt.Sprintf("c%d", i))
	}
	dir := filepath.Join(t.TempDir(), "shallow")
	runSrc("clone", "-q", "--depth", "1", "file://"+src, dir)
	run := func(args ...string) string {
		t.Helper()
		base := []string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}
		out, err := exec.CommandContext(context.Background(), "git", append(base, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("commit", "-q", "--allow-empty", "-m", "on shallow")
	head := run("rev-parse", "HEAD")
	t.Chdir(dir)

	var mu sync.Mutex
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "info/refs"):
			w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
			fmt.Fprint(w, serviceAnnouncement(serviceReceivePack,
				strings.Repeat("0", hexLen)+" capabilities^{}\x00report-status ofs-delta shallow object-format="+objectFormat+" agent=test-server\n"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, serviceReceivePack):
			got, _ := io.ReadAll(r.Body) //nolint:errcheck // test server
			mu.Lock()
			body = got
			mu.Unlock()
			w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			fmt.Fprint(w, pktLine("unpack ok\n"))
			fmt.Fprint(w, pktLine("ok "+testRefMain+"\n"))
			fmt.Fprint(w, "0000")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var stdout bytes.Buffer
	err := handlePush(t.Context(), testTransport(server), &refAdvCache{}, "push "+head+":"+testRefMain,
		&Options{}, bufio.NewReader(strings.NewReader("\n")), &stdout)
	if err != nil {
		t.Fatalf("handlePush: %v\nstdout: %s", err, stdout.String())
	}

	mu.Lock()
	defer mu.Unlock()
	// The command line has no trailing LF, so the lines are split by their
	// pkt-line lengths.
	r := bytes.NewReader(body)
	_, shallowLine, err := pktline.ReadLine(r)
	if err != nil || !bytes.HasPrefix(shallowLine, []byte("shallow ")) {
		t.Fatalf("fixture: send-pack did not lead with a shallow line (%v): %q", err, body[:min(len(body), 80)])
	}
	_, command, err := pktline.ReadLine(r)
	if err != nil {
		t.Fatalf("reading the command line: %v", err)
	}
	update, caps, ok := bytes.Cut(command, []byte{0})
	if !ok {
		t.Fatalf("command %q carries no capabilities", command)
	}
	if want := strings.Repeat("0", hexLen) + " " + head + " " + testRefMain; string(update) != want {
		t.Errorf("command = %q, want %q", update, want)
	}
	if !bytes.Contains(caps, []byte("+"+Agent)) {
		t.Errorf("capabilities %q lack the helper agent %q", caps, Agent)
	}
}
