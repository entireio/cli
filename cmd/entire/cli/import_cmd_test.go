package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

func TestImportClaudeCode_DryRunReportsCounts(t *testing.T) {
	// Not parallel: uses t.Chdir for CWD-based repo/worktree resolution.
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	testutil.WriteFile(t, repoDir, "f.txt", "x")
	testutil.GitAdd(t, repoDir, "f.txt")
	testutil.GitCommit(t, repoDir, "init")
	t.Chdir(repoDir)

	claudeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(claudeDir, "s.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","cwd":`+importFixtureCwdJSON(t, repoDir)+`,"message":{"role":"user","content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := newImportCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"claude-code", "--path", claudeDir, "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v (out=%q)", err, out.String())
	}
	if !strings.Contains(out.String(), "Would import 1") {
		t.Fatalf("dry-run summary missing count: %q", out.String())
	}
}

// TestImportClaudeCode_WindowFlags: a transcript older than the default window
// is skipped by default and imported by --all, a wide enough --since, or naming
// its session, and the dry run names the window it used.
func TestImportClaudeCode_WindowFlags(t *testing.T) {
	// Not parallel: uses t.Chdir for CWD-based repo/worktree resolution.
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	testutil.WriteFile(t, repoDir, "f.txt", "x")
	testutil.GitAdd(t, repoDir, "f.txt")
	testutil.GitCommit(t, repoDir, "init")
	t.Chdir(repoDir)

	claudeDir := t.TempDir()
	transcript := filepath.Join(claudeDir, "old-session.jsonl")
	if err := os.WriteFile(transcript,
		[]byte(`{"type":"user","uuid":"u1","cwd":`+importFixtureCwdJSON(t, repoDir)+`,"message":{"role":"user","content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -120)
	if err := os.Chtimes(transcript, old, old); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		args       []string
		wantCount  string
		wantWindow string
	}{
		{"default window", nil, "Would import 0", "(the last 30 days; widen with --since or --all)"},
		{"all", []string{"--all"}, "Would import 1", "Window: all history"},
		{"since wider", []string{"--since", "180d"}, "Would import 1", "Window: transcripts modified since "},
		{"since narrower", []string{"--since", "60d"}, "Would import 0", "Window: transcripts modified since "},
		{"named session", []string{"--session", "old-session"}, "Would import 1", "Window: the named sessions, whatever their age"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newImportCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append([]string{"claude-code", "--path", claudeDir, "--dry-run"}, tc.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute: %v (out=%q)", err, out.String())
			}
			if !strings.Contains(out.String(), tc.wantCount) {
				t.Fatalf("output %q, want %q", out.String(), tc.wantCount)
			}
			if !strings.Contains(out.String(), tc.wantWindow) {
				t.Fatalf("output %q, want window line %q", out.String(), tc.wantWindow)
			}
		})
	}
}

func TestImportClaudeCode_WindowFlagErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"since and all", []string{"--since", "10d", "--all"}, "none of the others can be"},
		{"unparseable since", []string{"--since", "last fortnight"}, "--since"},
		{"future since", []string{"--since", time.Now().AddDate(1, 0, 0).Format("2006-01-02")}, "in the future"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := newImportCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append([]string{"claude-code", "--dry-run"}, tc.args...))
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
