package devin

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/entireio/cli/cmd/entire/cli/review"
	reviewtypes "github.com/entireio/cli/cmd/entire/cli/review/types"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestBuildReviewCmd(t *testing.T) {
	t.Parallel()
	cfg := reviewtypes.RunConfig{Task: "Review it.", Model: "opus", WorkDir: "/work", ScopeDiff: "THE-DIFF", StartingSHA: "abc"}
	cmd := buildReviewCmd(t.Context(), cfg)
	if want := []string{"devin", "--permission-mode", "normal", "--model", "opus", "-p"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("Args = %q, want %q", cmd.Args, want)
	}
	if cmd.Dir != "/work" {
		t.Errorf("Dir = %q", cmd.Dir)
	}
	stdin, err := io.ReadAll(cmd.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(stdin), review.ReviewerGuardrail) || !strings.Contains(string(stdin), "Review it.") || !strings.Contains(string(stdin), "THE-DIFF") {
		t.Errorf("stdin = %q", stdin)
	}
	env := strings.Join(cmd.Env, "\n")
	for _, want := range []string{review.EnvSession + "=1", review.EnvAgent + "=devin", review.EnvStartingSHA + "=abc"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
	if strings.Contains(env, "THE-DIFF") {
		t.Error("the diff is in the environment, which Linux limits to 128 KB a variable")
	}
}

func collect(ch <-chan reviewtypes.Event) (text string, errs []error, finished []bool) {
	first := true
	for ev := range ch {
		switch e := ev.(type) {
		case reviewtypes.AssistantText:
			if e.Delta == first {
				errs = append(errs, errors.New("only the first text may start a message"))
			}
			first = false
			text += e.Text
		case reviewtypes.RunError:
			errs = append(errs, e.Err)
		case reviewtypes.Finished:
			finished = append(finished, e.Success)
		}
	}
	return text, errs, finished
}

func TestParseOutput(t *testing.T) {
	t.Parallel()
	t.Run("answer", func(t *testing.T) {
		t.Parallel()
		const answer = "approve with nits\n\n- [low] a.go:1 typo\n{\"summary\":\"x\",\"comments\":[]}"
		text, errs, finished := collect(parseOutput(strings.NewReader(answer)))
		if text != answer || len(errs) != 0 || !slices.Equal(finished, []bool{true}) {
			t.Errorf("got %q, %v, %v", text, errs, finished)
		}
	})
	t.Run("blank answer is a failure", func(t *testing.T) {
		t.Parallel()
		if _, errs, finished := collect(parseOutput(strings.NewReader(" \n\n"))); len(errs) != 1 || !slices.Equal(finished, []bool{false}) {
			t.Errorf("got %v, %v", errs, finished)
		}
	})
	t.Run("broken stream is a failure", func(t *testing.T) {
		t.Parallel()
		r := io.MultiReader(strings.NewReader("approve\n"), iotest.ErrReader(errors.New("torn")))
		if _, errs, finished := collect(parseOutput(r)); len(errs) != 1 || !slices.Equal(finished, []bool{false}) {
			t.Errorf("got %v, %v", errs, finished)
		}
	})
}

func TestCheckVersion(t *testing.T) {
	t.Parallel()
	for raw, ok := range map[string]bool{
		"devin 3000.18.13 (ff4183aacc5a)": true,
		"devin 3000.16.11 (x)":            true,
		"devin 3000.14.30821 (x)":         false,
		"devin 3000.16.10":                false,
		"something else":                  true,
	} {
		err := checkVersion(t.Context(), func(context.Context) (string, error) { return raw, nil })
		if (err == nil) != ok {
			t.Errorf("checkVersion(%q) = %v", raw, err)
		}
	}
	if err := checkVersion(t.Context(), func(context.Context) (string, error) { return "", errors.New("missing") }); err != nil {
		t.Errorf("a failed probe must not refuse the review: %v", err)
	}
}

func TestStart_RefusesAProfileConfig(t *testing.T) {
	if _, err := NewReviewer().Start(t.Context(), reviewtypes.RunConfig{AgentConfig: &reviewtypes.AgentConfig{}}); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("Start = %v", err)
	}
}

// standInDevin puts a devin on PATH that records how it was called.
func standInDevin(t *testing.T, version, body string) (log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	bin, log := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'devin " + version + " (test)'; exit 0; fi\n" +
		"pwd >'" + log + "/pwd'\ncat >'" + log + "/stdin'\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(bin, "devin"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// From a subdirectory, Devin still runs at the top, where the trust gate looked,
// and gets a change larger than an environment variable can hold.
func TestStart_StandIn(t *testing.T) {
	log := standInDevin(t, "3000.18.13", "echo approve")
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.WriteFile(t, dir, "sub/a.txt", "a\n")
	testutil.GitAdd(t, dir, "sub/a.txt")
	testutil.GitCommit(t, dir, "base")
	testutil.WriteFile(t, dir, "sub/a.txt", strings.Repeat("changed line\n", 15000))
	t.Chdir(filepath.Join(dir, "sub"))

	reviewer := NewReviewer()
	if !reviewer.NeedsScopeDiff() {
		t.Error("the reviewer does not ask for the diff, though Devin cannot run git")
	}
	diff, omitted, err := review.ScopeDiff(t.Context(), dir, "HEAD")
	if err != nil || omitted != "" {
		t.Fatalf("ScopeDiff: omitted %q, %v", omitted, err)
	}
	proc, err := reviewer.Start(t.Context(), reviewtypes.RunConfig{Task: "Review it.", ScopeBaseRef: "HEAD", ScopeDiff: diff})
	if err != nil {
		t.Fatal(err)
	}
	text, errs, finished := collect(proc.Events())
	if err := proc.Wait(); err != nil || text != "approve\n" || len(errs) != 0 || !slices.Equal(finished, []bool{true}) {
		t.Fatalf("got %q, %v, %v, %v", text, errs, finished, err)
	}
	stdin, err := os.ReadFile(filepath.Join(log, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(stdin), "+changed line"); n != 15000 {
		t.Errorf("stdin has %d changed lines, want 15000", n)
	}
	pwd, err := os.ReadFile(filepath.Join(log, "pwd"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(pwd)); got != want {
		t.Errorf("devin ran in %q, want %q", got, want)
	}
}

func TestStart_OldDevinIsNotRun(t *testing.T) {
	log := standInDevin(t, "3000.15.14", "echo approve")
	t.Chdir(t.TempDir())
	if _, err := NewReviewer().Start(t.Context(), reviewtypes.RunConfig{}); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Fatalf("Start = %v", err)
	}
	if _, err := os.Stat(filepath.Join(log, "stdin")); err == nil {
		t.Error("the old devin was run")
	}
}

// Devin's own refusal, such as an untrusted directory, reaches the user.
func TestStart_FailureKeepsDevinsMessage(t *testing.T) {
	standInDevin(t, "3000.18.13", "echo 'workspace is not trusted' >&2; exit 1")
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	proc, err := NewReviewer().Start(t.Context(), reviewtypes.RunConfig{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, finished := collect(proc.Events())
	err = proc.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(err.Error(), "workspace is not trusted") || !slices.Equal(finished, []bool{false}) {
		t.Fatalf("Wait = %v, finished %v", err, finished)
	}
}
