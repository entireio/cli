package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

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
}

func TestAttachLinkCheck_QuietWhenTheLinkCounts(t *testing.T) {
	setupAttachTestRepo(t)
	commitAt(t, "work.txt")
	pushToOrigin(t)

	for name, lc := range map[string]*recordingLinkCheck{
		"links":            {reason: "links"},
		"commit not found": {reason: "commit_not_found"},
		"no answer":        {err: errors.New("not logged in")},
	} {
		out, err := attachHeadless(t, "attach-link-"+strings.ReplaceAll(name, " ", "-"), attachOptions{linkCheck: lc.check})
		if err != nil {
			t.Fatalf("%s: runAttach: %v\n%s", name, err, out)
		}
		if len(lc.calls) != 1 {
			t.Errorf("%s: link check calls = %v, want one", name, lc.calls)
		}
		if strings.Contains(out, linkWontCount) {
			t.Errorf("%s: unexpected won't-link warning:\n%s", name, out)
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
