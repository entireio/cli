package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const linkWontCount = "Entire won't link this session to commit"

// recordingLinkCheck answers with reason (or err) and records what it was asked.
type recordingLinkCheck struct {
	reason string
	err    error
	calls  []string
}

func (r *recordingLinkCheck) check(_ context.Context, remote, sha string) (string, error) {
	r.calls = append(r.calls, remote+" "+sha)
	return r.reason, r.err
}

// These tests chdir into a temp repo, so they cannot run in parallel.

// A pushed commit Entire says it won't link is called out before confirming:
// the recorded link would be dropped and the session never shown on the trail.
func TestAttachLinkCheck_WarnsWhenEntireWontLink(t *testing.T) {
	setupAttachTestRepo(t)
	head := commitAt(t, "work.txt")
	pushToOrigin(t)
	lc := &recordingLinkCheck{reason: linkCheckNotAuthor}

	out, err := attachHeadless(t, "attach-link-not-author", attachOptions{linkCheck: lc.check})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	if want := []string{"origin " + head.Hash.String()}; len(lc.calls) != 1 || lc.calls[0] != want[0] {
		t.Errorf("link check calls = %v, want %v", lc.calls, want)
	}
	if !strings.Contains(out, linkWontCount) {
		t.Errorf("expected the won't-link warning, got:\n%s", out)
	}
	// --force asks nothing, so there is no "No" to answer.
	if strings.Contains(out, "Answer No") {
		t.Errorf("warning offers a question --force never asks:\n%s", out)
	}
}

// Only a confirmation that is actually asked gets the advice to decline it.
func TestAttachWarning_AnswerNoOnlyWhenAsked(t *testing.T) {
	setupAttachTestRepo(t)
	head := commitAt(t, "work.txt")
	for _, asks := range []bool{true, false} {
		plan := attachLinkPlan{target: head, mode: attachRecordLink, remote: "origin", holder: "origin",
			linkReason: linkCheckNotAuthor, asksConfirmation: asks}
		text := strings.Join(attachWarning(context.Background(), plan, "s1", "", false, attachTranscriptWindow{}), "\n")
		if !strings.Contains(text, linkWontCount) {
			t.Fatalf("asks=%v: won't-link line missing:\n%s", asks, text)
		}
		if got := strings.Contains(text, "Answer No"); got != asks {
			t.Errorf("asks=%v: \"Answer No\" present = %v:\n%s", asks, got, text)
		}
	}
}

// The request the command sends, and how each answer reads, against a server
// shaped like entire-api's link-check route.
func TestRequestAttachLinkCheck(t *testing.T) {
	t.Parallel()
	const repoID = "01JREPO0000000000000000000"
	sha := strings.Repeat("A", 40)
	cases := []struct {
		name       string
		status     int
		body       string
		wantReason string
		wantErr    bool
	}{
		{name: "not author", status: http.StatusOK, body: `{"links":false,"reason":"not_author"}`, wantReason: linkCheckNotAuthor},
		{name: "links", status: http.StatusOK, body: `{"links":true,"reason":"links"}`, wantReason: "links"},
		{name: "older server without the route", status: http.StatusNotFound, body: `{"error":"Not Found"}`, wantErr: true},
		{name: "author lookup unavailable", status: http.StatusServiceUnavailable, body: `{"error":"Service Unavailable"}`, wantErr: true},
		{name: "unreadable body", status: http.StatusOK, body: `not json`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			t.Cleanup(srv.Close)

			reason, err := requestAttachLinkCheck(t.Context(), api.NewClientWithBaseURL("test-token", srv.URL), repoID, sha)

			if want := "/api/v1/repos/" + repoID + "/commits/" + strings.ToLower(sha) + "/link-check"; gotPath != want {
				t.Errorf("path = %q, want %q", gotPath, want)
			}
			if (err != nil) != tc.wantErr || reason != tc.wantReason {
				t.Errorf("= %q, %v; want %q, error=%v", reason, err, tc.wantReason, tc.wantErr)
			}
		})
	}
}

// Each answer gets its own repository: a second attach to the same commit
// joins the first one's checkpoint, which is never asked about.
func TestAttachLinkCheck_QuietWhenTheLinkCounts(t *testing.T) {
	cases := []struct {
		name string
		lc   *recordingLinkCheck
	}{
		{"links", &recordingLinkCheck{reason: "links"}},
		{"commit not found", &recordingLinkCheck{reason: "commit_not_found"}},
		{"no answer", &recordingLinkCheck{err: errors.New("not logged in")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupAttachTestRepo(t)
			commitAt(t, "work.txt")
			pushToOrigin(t)

			out, err := attachHeadless(t, "attach-link-quiet", attachOptions{linkCheck: tc.lc.check})
			if err != nil {
				t.Fatalf("runAttach: %v\n%s", err, out)
			}
			if !strings.Contains(out, "Created checkpoint") {
				t.Fatalf("expected a new checkpoint, got:\n%s", out)
			}
			if len(tc.lc.calls) != 1 {
				t.Errorf("link check calls = %v, want one", tc.lc.calls)
			}
			if strings.Contains(out, linkWontCount) {
				t.Errorf("unexpected won't-link warning:\n%s", out)
			}
		})
	}
}

// Joining a checkpoint another attach linked changes nothing about that link,
// so it isn't asked about; rerunning a session the checkpoint already holds is,
// and the answer is shown, since that rerun is how a dropped link gets noticed.
func TestAttachLinkCheck_JoinNotAskedRerunTold(t *testing.T) {
	setupAttachTestRepo(t)
	commitAt(t, "work.txt")
	pushToOrigin(t)
	if out, err := attachHeadless(t, "attach-link-first", attachOptions{linkCheck: (&recordingLinkCheck{reason: "links"}).check}); err != nil {
		t.Fatalf("first attach: %v\n%s", err, out)
	}

	join := &recordingLinkCheck{reason: linkCheckNotAuthor}
	out, err := attachHeadless(t, "attach-link-second", attachOptions{linkCheck: join.check})
	if err != nil {
		t.Fatalf("join: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Added to existing checkpoint") {
		t.Fatalf("expected a join, got:\n%s", out)
	}
	if len(join.calls) != 0 || strings.Contains(out, linkWontCount) {
		t.Errorf("join: calls = %v, output:\n%s", join.calls, out)
	}

	rerun := &recordingLinkCheck{reason: linkCheckNotAuthor}
	out, err = attachHeadless(t, "attach-link-first", attachOptions{linkCheck: rerun.check})
	if err != nil {
		t.Fatalf("rerun: %v\n%s", err, out)
	}
	if !strings.Contains(out, "is already in checkpoint") {
		t.Fatalf("expected the already-attached path, got:\n%s", out)
	}
	if len(rerun.calls) != 1 || !strings.Contains(out, "Note: "+linkWontCount) {
		t.Errorf("rerun: calls = %v, output:\n%s", rerun.calls, out)
	}
}

// Git compares emails case-insensitively, and so does the author match.
func TestAttachLinkCheck_AuthorEmailCaseInsensitive(t *testing.T) {
	setupAttachTestRepo(t)
	head := commitAt(t, "work.txt")
	pushToOrigin(t)
	testutil.RunGit(t, mustGetwd(t), "config", "user.email", strings.ToUpper(head.Author.Email))
	lc := &recordingLinkCheck{reason: linkCheckNotAuthor}

	out, err := attachHeadless(t, "attach-link-case", attachOptions{linkCheck: lc.check})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	if len(lc.calls) != 1 || !strings.Contains(out, linkWontCount) {
		t.Errorf("calls = %v, output:\n%s", lc.calls, out)
	}
}

// The check runs under attachLinkCheckTimeout, and running out of time is no
// answer rather than a failed attach.
func TestAttachLinkCheck_Deadline(t *testing.T) {
	setupAttachTestRepo(t)
	commitAt(t, "work.txt")
	pushToOrigin(t)
	var deadline time.Time
	var hasDeadline bool
	start := time.Now()
	check := func(ctx context.Context, _, _ string) (string, error) {
		deadline, hasDeadline = ctx.Deadline()
		return "", context.DeadlineExceeded
	}

	out, err := attachHeadless(t, "attach-link-deadline", attachOptions{linkCheck: check})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	if !hasDeadline || deadline.Sub(start) > attachLinkCheckTimeout+time.Second {
		t.Errorf("deadline = %v (set %v), want within %v of the start", deadline.Sub(start), hasDeadline, attachLinkCheckTimeout)
	}
	if strings.Contains(out, linkWontCount) {
		t.Errorf("unexpected won't-link warning:\n%s", out)
	}
}

// A remote that isn't an Entire forge is an error, before any login or
// network use.
func TestEntireAttachLinkCheck_NotAnEntireRemote(t *testing.T) {
	setupAttachTestRepo(t)
	head := commitAt(t, "work.txt")
	pushToOrigin(t) // a local bare repository

	for _, remote := range []string{"origin", "no-such-remote"} {
		if reason, err := entireAttachLinkCheck(t.Context(), remote, head.Hash.String()); err == nil {
			t.Errorf("%s: = %q, nil; want an error", remote, reason)
		}
	}
}

// An unpushed commit gets a trailer, which Entire links without the author
// check, so there is nothing to ask.
func TestAttachLinkCheck_NotAskedForATrailer(t *testing.T) {
	setupAttachTestRepo(t)
	commitAt(t, "work.txt")
	lc := &recordingLinkCheck{reason: linkCheckNotAuthor}

	out, err := attachHeadless(t, "attach-link-unpushed", attachOptions{linkCheck: lc.check})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	if len(lc.calls) != 0 || strings.Contains(out, linkWontCount) {
		t.Errorf("calls = %v, output:\n%s\nwant no check for a trailer link", lc.calls, out)
	}
}

// Someone else's commit already gets the local author warning; asking Entire
// about the caller's account adds nothing.
func TestAttachLinkCheck_NotAskedForSomeoneElsesCommit(t *testing.T) {
	setupAttachTestRepo(t)
	dir := mustGetwd(t)
	testutil.WriteFile(t, dir, "theirs.txt", "theirs")
	testutil.GitAdd(t, dir, "theirs.txt")
	testutil.RunGit(t, dir, "-c", "user.name=Someone Else", "-c", "user.email=someone@example.com", "commit", "-q", "-m", "their commit")
	pushToOrigin(t)
	lc := &recordingLinkCheck{reason: linkCheckNotAuthor}

	out, err := attachHeadless(t, "attach-link-theirs", attachOptions{linkCheck: lc.check})
	if err != nil {
		t.Fatalf("runAttach: %v\n%s", err, out)
	}
	if len(lc.calls) != 0 || strings.Contains(out, linkWontCount) {
		t.Errorf("calls = %v, output:\n%s\nwant only the local author warning", lc.calls, out)
	}
	if !strings.Contains(out, "someone@example.com") {
		t.Errorf("local author warning missing:\n%s", out)
	}
}

// A server that keeps the link as an unverified claim answers "claimed": the
// warning says the session will show as unverified, and never suggests
// declining, which is the one choice that keeps it off the trail.
func TestAttachWarning_ClaimedSaysUnverifiedWithoutAnswerNo(t *testing.T) {
	setupAttachTestRepo(t)
	head := commitAt(t, "work.txt")
	plan := attachLinkPlan{target: head, mode: attachRecordLink, remote: "origin", holder: "origin",
		linkReason: linkCheckClaimed, asksConfirmation: true}
	text := strings.Join(attachWarning(context.Background(), plan, "s1", "", false, attachTranscriptWindow{}), "\n")
	if !strings.Contains(text, "will show on the trail as unverified") {
		t.Fatalf("claimed line missing:\n%s", text)
	}
	if strings.Contains(text, linkWontCount) || strings.Contains(text, "Answer No") {
		t.Errorf("claimed warning says it won't link or suggests declining:\n%s", text)
	}
	var out, errOut bytes.Buffer
	reportAlreadyAttached(&out, &errOut, plan, "s1", "")
	if !strings.Contains(errOut.String(), "Note: This session will show on the trail as unverified") {
		t.Errorf("rerun note = %q, want the unverified line", errOut.String())
	}
}
