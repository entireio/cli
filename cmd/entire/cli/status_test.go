package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/require"
)

func TestResolveWorktreeBranch_RegularRepo(t *testing.T) {
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	testutil.InitRepo(t, dir)

	// Read the default branch name directly from HEAD to avoid hard-coding it
	headData, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
	if err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	wantBranch := strings.TrimPrefix(strings.TrimSpace(string(headData)), "ref: refs/heads/")

	branch := resolveWorktreeBranch(context.Background(), dir)
	if branch != wantBranch {
		t.Errorf("resolveWorktreeBranch() = %q, want %q", branch, wantBranch)
	}
}

func TestResolveWorktreeBranch_DetachedHEAD(t *testing.T) {
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	testutil.InitRepo(t, dir)
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("git open: %v", err)
	}

	// Create a commit so we can detach HEAD
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	testFile := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := wt.Add("test.txt"); err != nil {
		t.Fatalf("add: %v", err)
	}
	hash, err := wt.Commit("initial", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test",
			Email: "test@test.com",
			When:  time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Detach HEAD by writing the raw hash to .git/HEAD
	headPath := filepath.Join(dir, ".git", "HEAD")
	if err := os.WriteFile(headPath, []byte(hash.String()+"\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	branch := resolveWorktreeBranch(context.Background(), dir)
	if branch != "HEAD" {
		t.Errorf("resolveWorktreeBranch() = %q, want %q for detached HEAD", branch, "HEAD")
	}
}

func TestResolveWorktreeBranch_WorktreeGitFile(t *testing.T) {
	// Simulate a worktree where .git is a file pointing to a gitdir
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	// Create a fake gitdir with a HEAD file
	gitdir := filepath.Join(dir, "fake-gitdir")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatalf("mkdir gitdir: %v", err)
	}
	headPath := filepath.Join(gitdir, "HEAD")
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/feature-branch\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	// Create a worktree-style .git file
	worktreeDir := filepath.Join(dir, "worktree")
	if err := os.MkdirAll(worktreeDir, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	gitFile := filepath.Join(worktreeDir, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: "+gitdir+"\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}

	branch := resolveWorktreeBranch(context.Background(), worktreeDir)
	if branch != "feature-branch" {
		t.Errorf("resolveWorktreeBranch() = %q, want %q", branch, "feature-branch")
	}
}

func TestResolveWorktreeBranch_WorktreeRelativePath(t *testing.T) {
	// Simulate a worktree where .git file uses a relative gitdir path
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	// Create the main .git dir structure
	mainGitDir := filepath.Join(dir, "main-repo", ".git", "worktrees", "wt1")
	if err := os.MkdirAll(mainGitDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	headPath := filepath.Join(mainGitDir, "HEAD")
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/develop\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	// Create worktree directory with relative .git file
	worktreeDir := filepath.Join(dir, "main-repo", "worktrees-dir", "wt1")
	if err := os.MkdirAll(worktreeDir, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	// Relative path from worktree to the gitdir
	relPath := filepath.Join("..", "..", ".git", "worktrees", "wt1")
	gitFile := filepath.Join(worktreeDir, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: "+relPath+"\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}

	branch := resolveWorktreeBranch(context.Background(), worktreeDir)
	if branch != "develop" {
		t.Errorf("resolveWorktreeBranch() = %q, want %q", branch, "develop")
	}
}

func TestResolveWorktreeBranch_NonExistentPath(t *testing.T) {
	t.Parallel()
	branch := resolveWorktreeBranch(context.Background(), "/nonexistent/path/that/does/not/exist")
	if branch != "" {
		t.Errorf("resolveWorktreeBranch() = %q, want empty string for non-existent path", branch)
	}
}

func TestResolveWorktreeBranch_NotARepo(t *testing.T) {
	dir := t.TempDir()
	// No .git directory or file
	branch := resolveWorktreeBranch(context.Background(), dir)
	if branch != "" {
		t.Errorf("resolveWorktreeBranch() = %q, want empty string for non-repo directory", branch)
	}
}

func TestResolveWorktreeBranch_ReftableStub(t *testing.T) {
	t.Parallel()

	// Simulate a reftable repo where .git/HEAD contains "ref: refs/heads/.invalid"
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	branch := resolveWorktreeBranch(context.Background(), dir)
	// Should fall back to git, which will fail on this fake repo and return "HEAD"
	if branch != "HEAD" {
		t.Errorf("resolveWorktreeBranch() = %q, want %q for reftable stub", branch, "HEAD")
	}
}

func TestRunStatus_Enabled(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if !strings.Contains(stdout.String(), "Enabled") {
		t.Errorf("Expected output to show 'Enabled', got: %s", stdout.String())
	}
}

// A new clone has the hooks but not the untracked setting, and Devin hides what
// the hooks print.
func TestRunStatus_DevinHooksWithoutExternalAgents(t *testing.T) {
	const warning = "Devin sessions are not recorded"
	hook := devinEntireHookCommands()["Stop"][0]
	hooks, err := json.Marshal(map[string]any{"Stop": []any{map[string]any{"hooks": []any{map[string]string{"type": "command", "command": hook}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		settings, local, hooks string
		want                   bool
	}{
		"new clone":          {settings: testSettingsEnabled, hooks: string(hooks), want: true},
		"turned on":          {settings: testSettingsEnabled, local: `{"external_agents": true}`, hooks: string(hooks)},
		"other hooks":        {settings: testSettingsEnabled, hooks: `{"Stop": []}`},
		"no hooks":           {settings: testSettingsEnabled},
		"Entire is disabled": {settings: `{"enabled": false}`, hooks: string(hooks)},
	} {
		t.Run(name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, tt.settings)
			if tt.local != "" {
				writeLocalSettings(t, tt.local)
			}
			if tt.hooks != "" {
				testutil.WriteFile(t, ".", devinHooksFile, tt.hooks)
			}
			for _, detailed := range []bool{false, true} {
				var stdout bytes.Buffer
				if err := runStatus(t.Context(), &stdout, detailed, false); err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(stdout.String(), warning); got != tt.want {
					t.Errorf("detailed %t: warned = %t, want %t:\n%s", detailed, got, tt.want, stdout.String())
				}
			}
		})
	}
}

// The hooks file comes with the repository. A link to a device would never end.
func TestRunStatus_DevinHooksFileIsNotAPlainFile(t *testing.T) {
	hook := devinEntireHookCommands()["Stop"][0]
	for name, prepare := range map[string]func(t *testing.T, path string){
		"link": func(t *testing.T, path string) {
			t.Helper()
			testutil.WriteFile(t, ".", "elsewhere.json", hook)
			if err := os.Symlink(filepath.Join("..", "elsewhere.json"), path); err != nil {
				t.Skip(err)
			}
		},
		"too large": func(t *testing.T, path string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(hook+strings.Repeat(" ", trustMaxFileBytes)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, testSettingsEnabled)
			if err := os.MkdirAll(filepath.Dir(devinHooksFile), 0o750); err != nil {
				t.Fatal(err)
			}
			prepare(t, devinHooksFile)
			var stdout bytes.Buffer
			if err := runStatus(t.Context(), &stdout, false, false); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(stdout.String(), "Devin sessions") {
				t.Errorf("the file was read:\n%s", stdout.String())
			}
		})
	}
}

// A relative agent relocation variable is refused, and several callers fail
// open on the refusal, so status is where it has to be visible — in the short
// output, the detailed output and --json alike.
func TestRunStatus_ReportsRefusedAgentHome(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	for _, envVar := range agent.RelocationEnvVars() {
		t.Setenv(envVar, "")
	}
	t.Setenv("CODEX_HOME", filepath.Join("relative", "codex"))

	for _, detailed := range []bool{false, true} {
		var stdout bytes.Buffer
		if err := runStatus(context.Background(), &stdout, detailed, false); err != nil {
			t.Fatalf("runStatus(detailed=%v) error = %v", detailed, err)
		}
		if !strings.Contains(stdout.String(), "ignoring agent home: CODEX_HOME must be an absolute path") {
			t.Errorf("runStatus(detailed=%v) did not report the refused CODEX_HOME:\n%s", detailed, stdout.String())
		}
	}

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus(json) error = %v", err)
	}
	var got statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("status --json is not JSON: %v\n%s", err, stdout.String())
	}
	if len(got.RefusedAgentHomes) != 1 || !strings.Contains(got.RefusedAgentHomes[0], "CODEX_HOME") {
		t.Errorf("refused_agent_homes = %q, want the relative CODEX_HOME", got.RefusedAgentHomes)
	}
}

// `entire status` surfaces the agent-help pointer for agents on transports
// without context injection (Cursor / Copilot / Droid), but only once entire is
// set up — not for not-set-up or not-a-git-repo states.
func TestRunStatus_ShowsAgentHelpHintWhenSetUp(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if !strings.Contains(stdout.String(), agentHelpCommand) {
		t.Errorf("expected agent-help hint in status output, got: %s", stdout.String())
	}
}

func TestRunStatus_NoAgentHelpHintWhenNotSetUp(t *testing.T) {
	setupTestRepo(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if strings.Contains(stdout.String(), agentHelpCommand) {
		t.Errorf("agent-help hint should not appear when not set up, got: %s", stdout.String())
	}
}

// agentHelpCommand is user-facing — docs, the installed skills, and agents key
// off the exact string — so pin its value here. Every other assertion uses the
// const; this guards against it silently drifting.
func TestAgentHelpCommandValue(t *testing.T) {
	t.Parallel()
	const want = "entire agent-help"
	if agentHelpCommand != want {
		t.Errorf("agentHelpCommand = %q, want %q", agentHelpCommand, want)
	}
}

func TestRunStatus_Disabled(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsDisabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if !strings.Contains(stdout.String(), "Disabled") {
		t.Errorf("Expected output to show 'Disabled', got: %s", stdout.String())
	}
	// The agent-help footer renders whenever entire is set up, including disabled.
	if !strings.Contains(stdout.String(), agentHelpCommand) {
		t.Errorf("Expected agent-help hint in disabled (but set-up) status, got: %s", stdout.String())
	}
}

func TestRunStatus_NotSetUp(t *testing.T) {
	setupTestRepo(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	if !strings.Contains(output, "○ not set up") {
		t.Errorf("Expected output to show '○ not set up', got: %s", output)
	}
	if !strings.Contains(output, "entire enable") {
		t.Errorf("Expected output to mention 'entire enable', got: %s", output)
	}
}

func TestRunStatus_NotGitRepository(t *testing.T) {
	setupTestDir(t) // No git init

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if !strings.Contains(stdout.String(), "✕ not a git repository") {
		t.Errorf("Expected output to show '✕ not a git repository', got: %s", stdout.String())
	}
}

func TestRunStatus_LocalSettingsOnly(t *testing.T) {
	setupTestRepo(t)
	writeLocalSettings(t, `{"enabled": true}`)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, true, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	// Should show effective status first (dot + Enabled + separator + strategy)
	if !strings.Contains(output, "Enabled") {
		t.Errorf("Expected output to show 'Enabled', got: %s", output)
	}
	// Should show per-file details
	if !strings.Contains(output, "Local") || !strings.Contains(output, "enabled") {
		t.Errorf("Expected output to show 'Local' and 'enabled', got: %s", output)
	}
	if strings.Contains(output, "Project") {
		t.Errorf("Should not show Project settings when only local exists, got: %s", output)
	}
}

func TestRunStatus_BothProjectAndLocal(t *testing.T) {
	setupTestRepo(t)
	// Project: enabled=true
	// Local: enabled=false
	// Detailed mode shows effective status first, then each file separately
	writeSettings(t, `{"enabled": true}`)
	writeLocalSettings(t, `{"enabled": false}`)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, true, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	// Should show effective status first (local overrides project)
	if !strings.Contains(output, "Disabled") {
		t.Errorf("Expected output to show effective 'Disabled', got: %s", output)
	}
	// Should show both settings separately
	if !strings.Contains(output, "Project") || !strings.Contains(output, "enabled") {
		t.Errorf("Expected output to show Project with enabled, got: %s", output)
	}
	if !strings.Contains(output, "Local") || !strings.Contains(output, "disabled") {
		t.Errorf("Expected output to show Local with disabled, got: %s", output)
	}
}

func TestRunStatus_BothProjectAndLocal_Short(t *testing.T) {
	setupTestRepo(t)
	// Project: enabled=true
	// Local: enabled=false
	// Short mode shows merged/effective settings
	writeSettings(t, `{"enabled": true}`)
	writeLocalSettings(t, `{"enabled": false}`)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	// Should show merged/effective state (local overrides project)
	if !strings.Contains(output, "Disabled") {
		t.Errorf("Expected output to show 'Disabled', got: %s", output)
	}
}

func TestTimeAgo(t *testing.T) {
	tests := []struct {
		name     string
		duration time.Duration
		want     string
	}{
		{"just now", 10 * time.Second, "just now"},
		{"30 seconds", 30 * time.Second, "just now"},
		{"1 minute", 1 * time.Minute, "1m ago"},
		{"5 minutes", 5 * time.Minute, "5m ago"},
		{"59 minutes", 59 * time.Minute, "59m ago"},
		{"1 hour", 1 * time.Hour, "1h ago"},
		{"3 hours", 3 * time.Hour, "3h ago"},
		{"23 hours", 23 * time.Hour, "23h ago"},
		{"1 day", 24 * time.Hour, "1d ago"},
		{"7 days", 7 * 24 * time.Hour, "7d ago"},
		{"29 days", 29 * 24 * time.Hour, "29d ago"},
		{"30 days", 30 * 24 * time.Hour, "1mo ago"},
		{"59 days", 59 * 24 * time.Hour, "1mo ago"},
		{"60 days", 60 * 24 * time.Hour, "2mo ago"},
		{"200 days", 200 * 24 * time.Hour, "6mo ago"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := timeAgo(time.Now().Add(-tt.duration))
			if got != tt.want {
				t.Errorf("timeAgo(%v ago) = %q, want %q", tt.duration, got, tt.want)
			}
		})
	}
}

// formatRelativeDuration is signed: `entire auth status` reports session
// expiries, which are in the future. The sign test has to precede the
// near-zero test, or a negative duration satisfies d < time.Minute and a login
// that expires in a month reports "just now".
func TestFormatRelativeDuration_FutureAndPast(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"a minute from now", -1 * time.Minute, "in 1m"},
		{"an hour from now", -1 * time.Hour, "in 1h"},
		{"a day from now", -24 * time.Hour, "in 1d"},
		{"29 days from now", -29 * 24 * time.Hour, "in 29d"},
		// Every unit band starts at 1, so a month-long session expiry reads
		// "in 1mo" rather than "in 30d".
		{"30 days from now", -30 * 24 * time.Hour, "in 1mo"},
		{"60 days from now", -60 * 24 * time.Hour, "in 2mo"},
		{"just past", 30 * time.Second, "just now"},
		{"just future (clock skew)", -30 * time.Second, "just now"},
		{"exactly now", 0, "just now"},
		{"a day ago", 24 * time.Hour, "1d ago"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := formatRelativeDuration(tt.d); got != tt.want {
				t.Errorf("formatRelativeDuration(%v) = %q, want %q", tt.d, got, tt.want)
			}
		})
	}
}

func TestWriteActiveSessions(t *testing.T) {
	setupTestRepo(t)

	// Create a state store with test data
	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	recentInteraction := now.Add(-5 * time.Minute)

	// Create active sessions with token usage
	states := []*session.State{
		{
			SessionID:           "abc-1234-session",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-2 * time.Hour),
			LastInteractionTime: &recentInteraction,
			LastPrompt:          "Fix auth bug in login flow",
			AgentType:           types.AgentType(testAgentClaude),
			TokenUsage: &agent.TokenUsage{
				InputTokens:  800,
				OutputTokens: 400,
			},
		},
		{
			SessionID:    "def-5678-session",
			WorktreePath: "/Users/test/repo",
			StartedAt:    now.Add(-15 * time.Minute),
			LastPrompt:   "Add dark mode support for the entire application and all components",
			AgentType:    agent.AgentTypeCursor,
			TokenUsage: &agent.TokenUsage{
				InputTokens:  500,
				OutputTokens: 300,
			},
		},
		{
			SessionID:    "ghi-9012-session",
			WorktreePath: "/Users/test/repo/.worktrees/3",
			StartedAt:    now.Add(-5 * time.Minute),
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	// Should contain "Active Sessions" in section header
	if !strings.Contains(output, "Active Sessions") {
		t.Errorf("Expected 'Active Sessions' header, got: %s", output)
	}

	// Should contain agent labels (without brackets in new format)
	if !strings.Contains(output, "Claude Code") {
		t.Errorf("Expected agent label 'Claude Code', got: %s", output)
	}
	if !strings.Contains(output, "Cursor") {
		t.Errorf("Expected agent label 'Cursor', got: %s", output)
	}
	// Session without AgentType should show unknown placeholder
	if !strings.Contains(output, unknownPlaceholder) {
		t.Errorf("Expected '%s' for missing agent type, got: %s", unknownPlaceholder, output)
	}

	// Should contain full session IDs
	if !strings.Contains(output, "abc-1234-session") {
		t.Errorf("Expected full session ID 'abc-1234-session', got: %s", output)
	}
	if !strings.Contains(output, "def-5678-session") {
		t.Errorf("Expected full session ID 'def-5678-session', got: %s", output)
	}
	if !strings.Contains(output, "ghi-9012-session") {
		t.Errorf("Expected full session ID 'ghi-9012-session', got: %s", output)
	}

	// Should contain first prompts with chevron
	if !strings.Contains(output, "> \"Fix auth bug in login flow\"") {
		t.Errorf("Expected first prompt with chevron, got: %s", output)
	}

	// Session without LastPrompt should NOT show a prompt line
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		if strings.Contains(line, "ghi-9012-session") {
			if strings.Contains(line, "\"") {
				t.Errorf("Session without prompt should not show quoted text on first line, got: %s", line)
			}
		}
	}

	// Should show "active 5m ago" for session with LastInteractionTime that differs from StartedAt
	if !strings.Contains(output, "active 5m ago") {
		t.Errorf("Expected 'active 5m ago' for session with LastInteractionTime, got: %s", output)
	}

	// Session started 15m ago with no LastInteractionTime should NOT show "active" in stats
	for _, line := range lines {
		if strings.Contains(line, "Cursor") {
			if strings.Contains(line, "active") {
				t.Errorf("Session without LastInteractionTime should not show 'active', got: %s", line)
			}
		}
	}

	// Should contain per-session token counts
	if !strings.Contains(output, "tokens 1.2k") {
		t.Errorf("Expected per-session 'tokens 1.2k' for first session (800+400), got: %s", output)
	}

	// Should contain aggregate footer with session count (no total tokens in footer)
	if !strings.Contains(output, "3 sessions") {
		t.Errorf("Expected aggregate '3 sessions' in footer, got: %s", output)
	}

	// Should NOT contain phase indicators (removed)
	if strings.Contains(output, "● active") || strings.Contains(output, "● idle") || strings.Contains(output, "● ended") {
		t.Errorf("Output should not contain phase indicators, got: %s", output)
	}

	// Should NOT contain file counts (removed)
	if strings.Contains(output, "files ") {
		t.Errorf("Output should not contain file counts, got: %s", output)
	}
}

// Status must report every session, and reporting must not change what it
// reports. Two sessions for the same agent are two sessions — --json collapses
// them to one entry per agent today — and a stale record must survive being
// looked at, because List deletes what ListReadOnly only reads. One fixture,
// because both are the same property: status observes, it does not mutate.
func TestRunStatusJSON_ListsEverySessionWithoutMutating(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	ctx := context.Background()

	store, err := session.NewStateStore(ctx)
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	recent := now.Add(-2 * time.Minute)
	// Two live sessions for the SAME agent, which --json collapses today.
	live := []*session.State{
		{
			SessionID:           "same-agent-worktree-a",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-30 * time.Minute),
			LastInteractionTime: &recent,
			AgentType:           types.AgentType("Claude Code"),
		},
		{
			SessionID:    "same-agent-worktree-b",
			WorktreePath: "/Users/test/repo/.worktrees/other",
			StartedAt:    now.Add(-10 * time.Minute),
			AgentType:    types.AgentType(testAgentClaude),
		},
	}
	// A stale record: List deletes it on read, ListReadOnly must not.
	staleInteraction := now.Add(-2 * session.StaleSessionThreshold)
	stale := &session.State{
		SessionID:           "stale-but-must-survive-a-read",
		WorktreePath:        "/Users/test/repo",
		StartedAt:           now.Add(-3 * session.StaleSessionThreshold),
		LastInteractionTime: &staleInteraction,
		AgentType:           types.AgentType("Codex"),
	}
	for _, st := range append(append([]*session.State{}, live...), stale) {
		if err := store.Save(ctx, st); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	repoRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		t.Fatalf("WorktreeRoot() error = %v", err)
	}
	statePath := filepath.Join(repoRoot, ".git", session.SessionStateDirName, stale.SessionID+".json")

	var stdout bytes.Buffer
	if err := runStatus(ctx, &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	claude := 0
	for _, entry := range result.ActiveSessions {
		if entry.Agent == testAgentClaude {
			claude++
		}
	}
	if claude != len(live) {
		t.Errorf("active_sessions has %d Claude Code entries, want %d — sessions must not be collapsed by agent (got %+v)",
			claude, len(live), result.ActiveSessions)
	}

	if _, err := os.Stat(statePath); err != nil {
		t.Errorf("status deleted the stale session state: %v", err)
	}
}

func TestWriteActiveSessions_ActiveTimeOmittedWhenClose(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	// LastInteractionTime is only 30 seconds after StartedAt — should be omitted
	startedAt := now.Add(-10 * time.Minute)
	lastInteraction := startedAt.Add(30 * time.Second)

	state := &session.State{
		SessionID:           "close-time-session",
		WorktreePath:        "/Users/test/repo",
		StartedAt:           startedAt,
		LastInteractionTime: &lastInteraction,
		LastPrompt:          "test prompt",
		AgentType:           types.AgentType("Claude Code"),
	}

	if err := store.Save(context.Background(), state); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()
	// Should not show "active Xm ago" when LastInteractionTime is close to StartedAt
	// But "active" may appear in phase indicator, so check for the specific pattern
	if strings.Contains(output, "active 10m ago") || strings.Contains(output, "active 9m ago") {
		t.Errorf("Expected no separate 'active' time when LastInteractionTime is close to StartedAt, got: %s", output)
	}
}

func TestWriteActiveSessions_NoSessions(t *testing.T) {
	setupTestRepo(t)

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	// Should produce no output when there are no sessions
	if buf.Len() != 0 {
		t.Errorf("Expected empty output with no sessions, got: %s", buf.String())
	}
}

func TestWriteActiveSessions_EndedSessionsExcluded(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	endedAt := time.Now()
	state := &session.State{
		SessionID:    "ended-session",
		WorktreePath: "/Users/test/repo",
		StartedAt:    time.Now().Add(-10 * time.Minute),
		EndedAt:      &endedAt,
	}

	if err := store.Save(context.Background(), state); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	// Should produce no output when all sessions are ended
	if buf.Len() != 0 {
		t.Errorf("Expected empty output with only ended sessions, got: %s", buf.String())
	}
}

// A session ended by `entire session attach` carries PhaseEnded with no EndedAt
// stamp. Status must drop it like any other ended session — filtering on EndedAt
// alone left it listed as active while `entire session stop`, which filters on
// IsEnded, refused to offer it.
func TestWriteActiveSessions_PhaseEndedWithoutEndedAtExcluded(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	state := &session.State{
		SessionID:    "attach-ended-session",
		WorktreePath: "/Users/test/repo",
		StartedAt:    time.Now().Add(-10 * time.Minute),
		Phase:        session.PhaseEnded,
	}

	if err := store.Save(context.Background(), state); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	if buf.Len() != 0 {
		t.Errorf("Expected empty output for a PhaseEnded session with no EndedAt, got: %s", buf.String())
	}
	if got := filterActiveSessions([]*session.State{state}); len(got) != 0 {
		t.Errorf("filterActiveSessions kept %d ended session(s); status and stop must agree", len(got))
	}
}

func TestWriteActiveSessions_ShowsDivergenceWarningWhenBaseCommitStale(t *testing.T) {
	setupTestRepo(t)

	repoDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}

	// Create two commits: the session tracks the first, HEAD is the second
	testutil.WriteFile(t, repoDir, "tracked.txt", "base")
	testutil.GitAdd(t, repoDir, "tracked.txt")
	testutil.GitCommit(t, repoDir, "base commit")
	baseCommit := testutil.GetHeadHash(t, repoDir)

	testutil.WriteFile(t, repoDir, "tracked.txt", "base\nnew")
	testutil.GitAdd(t, repoDir, "tracked.txt")
	testutil.GitCommit(t, repoDir, "second commit")

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	state := &session.State{
		SessionID:    "stale-base-session",
		WorktreePath: repoDir,
		StartedAt:    now.Add(-10 * time.Minute),
		BaseCommit:   baseCommit,
	}
	if err := store.Save(context.Background(), state); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()
	if !strings.Contains(output, "tracking diverged from current HEAD") {
		t.Fatalf("expected divergence warning when BaseCommit != HEAD, got: %s", output)
	}

	// Verify session state was NOT mutated (read-only)
	reloaded, err := store.Load(context.Background(), state.SessionID)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if reloaded.BaseCommit != baseCommit {
		t.Fatalf("BaseCommit was mutated: got %q, want %q", reloaded.BaseCommit, baseCommit)
	}
}

func TestWriteActiveSessions_NoWarningWhenReconciled(t *testing.T) {
	setupTestRepo(t)

	repoDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}

	testutil.WriteFile(t, repoDir, "tracked.txt", "content")
	testutil.GitAdd(t, repoDir, "tracked.txt")
	testutil.GitCommit(t, repoDir, "initial commit")
	headCommit := testutil.GetHeadHash(t, repoDir)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	state := &session.State{
		SessionID:    "reconciled-session",
		WorktreePath: repoDir,
		StartedAt:    now.Add(-10 * time.Minute),
		BaseCommit:   headCommit,
	}
	if err := store.Save(context.Background(), state); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()
	if strings.Contains(output, "diverged") {
		t.Fatalf("expected no divergence warning when BaseCommit == HEAD, got: %s", output)
	}
}

// TestComputeSessionDivergenceWarnings_EmptyBaseCommit_EmitsLinkageWarning verifies
// that a partially-initialized session (BaseCommit == "") produces an explicit
// "linkage incomplete" warning rather than silently disappearing from status.
// Silently skipping such sessions was flagged as an observability regression:
// operators lose the clearest signal that the session cannot be migrated or
// attributed until reinitialization.
func TestComputeSessionDivergenceWarnings_EmptyBaseCommit_EmitsLinkageWarning(t *testing.T) {
	t.Parallel()

	repoRoot := t.TempDir()
	head := headLinkage{commitHash: strings.Repeat("e", 40)}

	active := []*session.State{
		{
			SessionID:    "partially-initialized",
			WorktreePath: repoRoot,
			BaseCommit:   "",
		},
	}

	warnings := computeSessionDivergenceWarnings(repoRoot, active, head)

	msg, ok := warnings["partially-initialized"]
	if !ok {
		t.Fatal("expected a linkage-incomplete warning for session with empty BaseCommit, got none")
	}
	if !strings.Contains(msg, "linkage incomplete") {
		t.Fatalf("expected warning to mention linkage incomplete, got %q", msg)
	}
}

func TestFormatTokenCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input int
		want  string
	}{
		{0, "0"},
		{500, "500"},
		{999, "999"},
		{1000, "1k"},
		{1200, "1.2k"},
		{4800, "4.8k"},
		{14300, "14.3k"},
		{100000, "100k"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			got := formatTokenCount(tt.input)
			if got != tt.want {
				t.Errorf("formatTokenCount(%d) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestTotalTokens(t *testing.T) {
	t.Parallel()

	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		if got := totalTokens(nil); got != 0 {
			t.Errorf("totalTokens(nil) = %d, want 0", got)
		}
	})

	t.Run("basic", func(t *testing.T) {
		t.Parallel()
		tu := &agent.TokenUsage{
			InputTokens:  100,
			OutputTokens: 50,
		}
		if got := totalTokens(tu); got != 150 {
			t.Errorf("totalTokens() = %d, want 150", got)
		}
	})

	t.Run("with subagents", func(t *testing.T) {
		t.Parallel()
		tu := &agent.TokenUsage{
			InputTokens:  100,
			OutputTokens: 50,
			SubagentTokens: &agent.TokenUsage{
				InputTokens:  200,
				OutputTokens: 100,
			},
		}
		if got := totalTokens(tu); got != 450 {
			t.Errorf("totalTokens() = %d, want 450", got)
		}
	})

	t.Run("all fields", func(t *testing.T) {
		t.Parallel()
		tu := &agent.TokenUsage{
			InputTokens:         100,
			CacheCreationTokens: 50,
			CacheReadTokens:     25,
			OutputTokens:        75,
		}
		if got := totalTokens(tu); got != 250 {
			t.Errorf("totalTokens() = %d, want 250", got)
		}
	})
}

func TestTotalTokens_ExcludesAPICallCount(t *testing.T) {
	t.Parallel()

	// APICallCount should NOT be included in token totals — it's a separate metric
	tu := &agent.TokenUsage{
		InputTokens:  100,
		OutputTokens: 50,
		APICallCount: 999, // should be ignored
	}
	got := totalTokens(tu)
	if got != 150 {
		t.Errorf("totalTokens() = %d, want 150 (APICallCount should be excluded)", got)
	}
}

func TestTotalTokens_DeepSubagentNesting(t *testing.T) {
	t.Parallel()

	tu := &agent.TokenUsage{
		InputTokens:  100,
		OutputTokens: 50,
		SubagentTokens: &agent.TokenUsage{
			InputTokens:  200,
			OutputTokens: 100,
			SubagentTokens: &agent.TokenUsage{
				InputTokens:  50,
				OutputTokens: 25,
			},
		},
	}
	// 100+50 + 200+100 + 50+25 = 525
	if got := totalTokens(tu); got != 525 {
		t.Errorf("totalTokens() = %d, want 525 (deep nesting)", got)
	}
}

func TestTotalTokens_SaturatesOverflow(t *testing.T) {
	t.Parallel()

	maxInt := int(^uint(0) >> 1)
	tu := &agent.TokenUsage{
		InputTokens: maxInt,
		SubagentTokens: &agent.TokenUsage{
			OutputTokens: 1,
		},
	}
	if got := totalTokens(tu); got != maxInt {
		t.Errorf("totalTokens() = %d, want %d", got, maxInt)
	}
}

func TestActiveTimeDisplay(t *testing.T) {
	t.Parallel()

	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		if got := activeTimeDisplay(nil); got != "" {
			t.Errorf("activeTimeDisplay(nil) = %q, want empty", got)
		}
	})

	t.Run("recent", func(t *testing.T) {
		t.Parallel()
		now := time.Now()
		if got := activeTimeDisplay(&now); got != "active now" {
			t.Errorf("activeTimeDisplay(now) = %q, want 'active now'", got)
		}
	})

	t.Run("older", func(t *testing.T) {
		t.Parallel()
		older := time.Now().Add(-5 * time.Minute)
		got := activeTimeDisplay(&older)
		if got != "active 5m ago" {
			t.Errorf("activeTimeDisplay(-5m) = %q, want 'active 5m ago'", got)
		}
	})
}

func TestShouldUseColor_NonTTY(t *testing.T) {
	t.Parallel()

	// bytes.Buffer is not a terminal → should return false
	var buf bytes.Buffer
	if shouldUseColor(&buf) {
		t.Error("shouldUseColor(bytes.Buffer) should be false")
	}
}

func TestShouldUseColor_NoColorEnv(t *testing.T) {
	// NO_COLOR env var should force color off even for a real file
	t.Setenv("NO_COLOR", "1")

	f, err := os.CreateTemp(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if shouldUseColor(f) {
		t.Error("shouldUseColor should be false when NO_COLOR is set")
	}
}

func TestShouldUseColor_RegularFile(t *testing.T) {
	t.Parallel()

	// A regular file (not a terminal) should return false
	f, err := os.CreateTemp(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if shouldUseColor(f) {
		t.Error("shouldUseColor(regular file) should be false")
	}
}

func TestNewStatusStyles_NonTTY(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)

	if sty.colorEnabled {
		t.Error("newStatusStyles(bytes.Buffer) should have colorEnabled=false")
	}
}

func TestRender_ColorDisabled(t *testing.T) {
	t.Parallel()

	// When color is disabled, render should return text unchanged
	sty := statusStyles{colorEnabled: false}
	style := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2"))

	got := sty.render(style, "hello")
	if got != "hello" {
		t.Errorf("render with color disabled = %q, want %q", got, "hello")
	}
}

func TestRender_ColorEnabled_CallsStyleRender(t *testing.T) {
	t.Parallel()

	// When colorEnabled=true, render should call style.Render (not return plain text).
	// Note: lipgloss may strip ANSI in test environments without a terminal, so we
	// can't assert ANSI codes. Instead, verify the code path is exercised and
	// the text content is preserved.
	sty := statusStyles{
		colorEnabled: true,
		bold:         lipgloss.NewStyle().Bold(true),
	}

	got := sty.render(sty.bold, "hello")
	if !strings.Contains(got, "hello") {
		t.Errorf("render with color enabled should preserve text content, got: %q", got)
	}
}

func TestRender_ColorToggle(t *testing.T) {
	t.Parallel()

	style := lipgloss.NewStyle().Bold(true)

	// Color disabled: must return exact input
	styOff := statusStyles{colorEnabled: false}
	got := styOff.render(style, "test")
	if got != "test" {
		t.Errorf("render(colorEnabled=false) = %q, want exact %q", got, "test")
	}

	// Color enabled: exercises style.Render code path, text preserved
	styOn := statusStyles{colorEnabled: true}
	got = styOn.render(style, "test")
	if !strings.Contains(got, "test") {
		t.Errorf("render(colorEnabled=true) should contain 'test', got: %q", got)
	}
}

func TestSectionRule_PlainText(t *testing.T) {
	t.Parallel()

	sty := statusStyles{colorEnabled: false, width: 40}
	rule := sty.sectionRule("Active Sessions", 40)

	// Plain text should contain the label
	if !strings.Contains(rule, "Active Sessions") {
		t.Errorf("sectionRule should contain label, got: %q", rule)
	}
	if !strings.Contains(rule, "─") {
		t.Errorf("sectionRule should contain rule characters, got: %q", rule)
	}
	// With color disabled, should have no ANSI escapes
	if strings.Contains(rule, "\x1b[") {
		t.Errorf("sectionRule with color disabled should have no ANSI escapes, got: %q", rule)
	}
}

func TestHorizontalRule_PlainText(t *testing.T) {
	t.Parallel()

	sty := statusStyles{colorEnabled: false}
	rule := sty.horizontalRule(15)

	// Should be no ANSI escapes
	if strings.Contains(rule, "\x1b[") {
		t.Errorf("horizontalRule with color disabled should have no ANSI escapes, got: %q", rule)
	}
	if len([]rune(rule)) != 15 {
		t.Errorf("horizontalRule(15) has %d runes, want 15", len([]rune(rule)))
	}
}

func TestHorizontalRule(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)

	rule := sty.horizontalRule(20)
	if len([]rune(rule)) != 20 {
		t.Errorf("horizontalRule(20) has %d runes, want 20", len([]rune(rule)))
	}
	// All characters should be the box-drawing dash
	for _, r := range rule {
		if r != '─' {
			t.Errorf("horizontalRule contains unexpected rune %q", r)
			break
		}
	}
}

func TestGetTerminalWidth_NonTTY(t *testing.T) {
	t.Parallel()

	// A bytes.Buffer is not a terminal — should fall back to 60
	var buf bytes.Buffer
	width := getTerminalWidth(&buf)
	// In CI/test environments without a real terminal on Stdout/Stderr,
	// the fallback should be 60. If running in a terminal, it may be
	// capped at 80. Either is acceptable.
	if width != 60 && width > 80 {
		t.Errorf("getTerminalWidth(bytes.Buffer) = %d, want 60 or ≤80", width)
	}
}

func TestGetTerminalWidth_RegularFile(t *testing.T) {
	t.Parallel()

	// A regular file (not a terminal) should not report a terminal width
	f, err := os.CreateTemp(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	width := getTerminalWidth(f)
	// Regular file fd won't have a terminal size, so it should fall back
	if width != 60 && width > 80 {
		t.Errorf("getTerminalWidth(regular file) = %d, want 60 or ≤80", width)
	}
}

func TestNewStatusStyles_Width(t *testing.T) {
	t.Parallel()

	// For a non-terminal writer, width should be the fallback (60)
	// unless Stdout/Stderr happen to be terminals
	var buf bytes.Buffer
	sty := newStatusStyles(&buf)

	if sty.width == 0 {
		t.Error("newStatusStyles should set a non-zero width")
	}
	if sty.width > 80 {
		t.Errorf("newStatusStyles width = %d, should be capped at 80", sty.width)
	}
}

func TestSectionRule_NarrowWidth(t *testing.T) {
	t.Parallel()

	// When width is very small (smaller than prefix + label), trailing should be at least 1
	sty := statusStyles{colorEnabled: false, width: 10}
	rule := sty.sectionRule("Active Sessions", 10)

	// Should still contain the label and at least one trailing dash
	if !strings.Contains(rule, "Active Sessions") {
		t.Errorf("sectionRule with narrow width should still contain label, got: %q", rule)
	}
	if !strings.Contains(rule, "─") {
		t.Errorf("sectionRule with narrow width should have at least one trailing dash, got: %q", rule)
	}
}

func TestActiveTimeDisplay_Hours(t *testing.T) {
	t.Parallel()

	hoursAgo := time.Now().Add(-3 * time.Hour)
	got := activeTimeDisplay(&hoursAgo)
	if got != "active 3h ago" {
		t.Errorf("activeTimeDisplay(-3h) = %q, want 'active 3h ago'", got)
	}
}

func TestActiveTimeDisplay_Days(t *testing.T) {
	t.Parallel()

	daysAgo := time.Now().Add(-48 * time.Hour)
	got := activeTimeDisplay(&daysAgo)
	if got != "active 2d ago" {
		t.Errorf("activeTimeDisplay(-48h) = %q, want 'active 2d ago'", got)
	}
}

func TestFormatSettingsStatusShort_Enabled(t *testing.T) {
	setupTestRepo(t)

	sty := statusStyles{colorEnabled: false, width: 60}
	s := &EntireSettings{
		Enabled: true,
	}

	result := formatSettingsStatusShort(context.Background(), s, sty)

	if !strings.Contains(result, "●") {
		t.Errorf("Enabled status should have green dot, got: %q", result)
	}
	if !strings.Contains(result, "Enabled") {
		t.Errorf("Expected 'Enabled' in output, got: %q", result)
	}
}

func TestFormatSettingsStatusShort_Disabled(t *testing.T) {
	setupTestRepo(t)

	sty := statusStyles{colorEnabled: false, width: 60}
	s := &EntireSettings{
		Enabled: false,
	}

	result := formatSettingsStatusShort(context.Background(), s, sty)

	if !strings.Contains(result, "○") {
		t.Errorf("Disabled status should have open dot, got: %q", result)
	}
	if !strings.Contains(result, "Disabled") {
		t.Errorf("Expected 'Disabled' in output, got: %q", result)
	}
}

func TestRunStatus_ShowsEnabledAgents(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeClaudeHooksFixture(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	if !strings.Contains(output, "Agents ·") {
		t.Errorf("Expected 'Agents ·' in output, got: %s", output)
	}
	if !strings.Contains(output, "Claude Code") {
		t.Errorf("Expected 'Claude Code' in output, got: %s", output)
	}
}

// TestRunStatus_ScannerSelectionLine covers the "Secret scanners · ..." line
// across both effective-settings call sites (short and --detailed) and both
// the non-default and default (line absent) cases.
func TestRunStatus_ScannerSelectionLine(t *testing.T) {
	tests := []struct {
		name        string
		settings    string
		detailed    bool
		want        string // substring checked for presence or absence per wantPresent
		wantPresent bool
	}{
		{
			name:        "goredact only, short",
			settings:    testSettingsGoredactOnly,
			want:        "Secret scanners · goredact",
			wantPresent: true,
		},
		{
			name:        "both enabled, short",
			settings:    `{"enabled": true, "redaction": {"betterleaks": {"enabled": true}, "goredact": {"enabled": true}}}`,
			want:        "Secret scanners · betterleaks, goredact",
			wantPresent: true,
		},
		{
			name:        "default, short",
			settings:    testSettingsEnabled,
			want:        "Secret scanners",
			wantPresent: false,
		},
		{
			name:        "goredact only, detailed",
			settings:    testSettingsGoredactOnly,
			detailed:    true,
			want:        "Secret scanners · goredact",
			wantPresent: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, tc.settings)

			var stdout bytes.Buffer
			if err := runStatus(context.Background(), &stdout, tc.detailed, false); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}

			output := stdout.String()
			if got := strings.Contains(output, tc.want); got != tc.wantPresent {
				t.Errorf("strings.Contains(output, %q) = %v, want %v; output: %s", tc.want, got, tc.wantPresent, output)
			}
		})
	}
}

// Status says whether session intent is on, so users who see their agent echo
// the intent can find out why, and users who opted out can confirm it.
func TestRunStatus_SessionIntentLine(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		detailed bool
		want     string // empty: no session intent line
	}{
		{name: "on by default, short", settings: testSettingsEnabled, want: "Session intent · on"},
		{name: "on by default, detailed", settings: testSettingsEnabled, detailed: true, want: "Session intent · on"},
		{name: "explicitly not disabled", settings: `{"enabled": true, "disable_session_intent": false}`, want: "Session intent · on"},
		{name: "turned off", settings: `{"enabled": true, "disable_session_intent": true}`, want: "Session intent · off (turned off by .entire/settings.json)"},
		{name: "Entire disabled", settings: `{"enabled": false}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, tc.settings)

			var stdout bytes.Buffer
			if err := runStatus(context.Background(), &stdout, tc.detailed, false); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}

			output := stdout.String()
			if tc.want == "" {
				if strings.Contains(output, "Session intent") {
					t.Errorf("unexpected session intent line; output: %s", output)
				}
				return
			}
			if !strings.Contains(output, tc.want) {
				t.Errorf("output missing %q; output: %s", tc.want, output)
			}
		})
	}
}

// The JSON status carries the same answer as the text line, so a script can
// check that an opt-out took effect.
func TestRunStatusJSON_SessionIntent(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		want     string // the session_intent value; empty: key absent
		offBy    string // the session_intent_off_by value; empty: key absent
	}{
		{name: "on by default", settings: testSettingsEnabled, want: "true"},
		{name: "turned off", settings: `{"enabled": true, "disable_session_intent": true}`, want: "false", offBy: `".entire/settings.json"`},
		{name: "Entire disabled", settings: `{"enabled": false}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, tc.settings)

			var stdout bytes.Buffer
			if err := runStatus(context.Background(), &stdout, false, true); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("parse status JSON: %v; output: %s", err, stdout.String())
			}
			if string(got["session_intent"]) != tc.want {
				t.Errorf("session_intent = %q, want %q", got["session_intent"], tc.want)
			}
			if string(got["session_intent_off_by"]) != tc.offBy {
				t.Errorf("session_intent_off_by = %q, want %q", got["session_intent_off_by"], tc.offBy)
			}
		})
	}
}

// statusLine returns the line of output that starts with prefix after its
// indent, or "" when there is none.
func statusLine(output, prefix string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, prefix) {
			return trimmed
		}
	}
	return ""
}

// Status says whether the overlap check is on, and what turned it off, in text
// and JSON. Only the user settings file can turn it on.
func TestRunStatus_OverlapCheck(t *testing.T) {
	const rejectedBy = "Entire rejects preferences, which may turn it off"
	tests := []struct {
		name     string
		project  string
		user     string
		wantText string // the whole line; with wantBy, its prefix
		wantBy   string // a part of the off reason that names a temp path
		wantJSON string // overlap_check; empty: key absent
		offBy    string // overlap_check_off_by; with wantBy, a part of it
	}{
		{name: "on", project: testSettingsEnabled, user: overlapCheckOnPrefs,
			wantText: "Overlap check · on", wantJSON: "true"},
		{name: "off by default", project: testSettingsEnabled, user: `{}`,
			wantText: "Overlap check · off", wantJSON: "false"},
		{name: "project file cannot turn it on", project: `{"enabled": true, "overlap_check": true}`, user: `{}`,
			wantText: "Overlap check · off", wantJSON: "false"},
		{name: "off by the project file", project: `{"enabled": true, "overlap_check": false}`, user: overlapCheckOnPrefs,
			wantText: "Overlap check · off (turned off by .entire/settings.json)", wantJSON: "false", offBy: `".entire/settings.json"`},
		{name: "off by a rejected user block", project: testSettingsEnabled, user: `{"preferences":{"overlap_check":true,"no_such_key":1}}`,
			wantText: "Overlap check · off (turned off by ", wantBy: rejectedBy, wantJSON: "false", offBy: rejectedBy},
		{name: "chosen but session intent off", project: `{"enabled": true, "disable_session_intent": true}`, user: overlapCheckOnPrefs,
			wantText: "Overlap check · on, but session intent is off", wantJSON: "false", offBy: `"session intent is off"`},
		{name: "Entire disabled", project: `{"enabled": false}`, user: overlapCheckOnPrefs},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Cannot use t.Parallel(): t.Chdir and t.Setenv.
			setupTestRepo(t)
			writeSettings(t, tc.project)
			writeOverlapUserSettings(t, tc.user)

			var text bytes.Buffer
			require.NoError(t, runStatus(context.Background(), &text, false, false))
			line := statusLine(text.String(), "Overlap check ·")
			switch {
			case tc.wantText == "":
				require.Empty(t, line, "output: %s", text.String())
			case tc.wantBy != "":
				require.True(t, strings.HasPrefix(line, tc.wantText), "line: %q", line)
				require.Contains(t, line, tc.wantBy)
			default:
				require.Equal(t, tc.wantText, line, "output: %s", text.String())
			}
			if tc.wantText != "" {
				lines := strings.Split(text.String(), "\n")
				at := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "Overlap check ·") })
				require.Positive(t, at)
				require.Contains(t, lines[at-1], "Session intent ·", "the overlap line follows the session intent line")
			}

			var out bytes.Buffer
			require.NoError(t, runStatus(context.Background(), &out, false, true))
			var got map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "output: %s", out.String())
			require.Equal(t, tc.wantJSON, string(got["overlap_check"]))
			if tc.wantBy != "" {
				require.Contains(t, string(got["overlap_check_off_by"]), tc.offBy)
			} else {
				require.Equal(t, tc.offBy, string(got["overlap_check_off_by"]))
			}
		})
	}
}

// With intent on but the repo's Claude Code hooks lacking the one that
// catches the intent echo, status must not just say "on": nothing is sent
// from Claude Code. Text and JSON both name the agent.
func TestRunStatus_SessionIntentHookMissing(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		wantText string
		wantJSON string // session_intent_unsent_agents; empty: key absent
	}{
		{name: "on", settings: testSettingsEnabled, wantText: "Session intent · on, not sent live from Claude Code (hooks out of date)", wantJSON: `["claude-code"]`},
		{name: "turned off", settings: `{"enabled": true, "disable_session_intent": true}`, wantText: "Session intent · off"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no user-level hooks to catch the intent instead
			t.Setenv("CLAUDE_PROJECT_DIR", "")         // answer for this repo, not a surrounding Claude session
			dir := setupTestRepo(t)
			writeSettings(t, tc.settings)
			removeClaudePostToolUseMatcher(t, installCurrentClaudeHooks(t, dir), "")

			var text bytes.Buffer
			require.NoError(t, runStatus(context.Background(), &text, false, false))
			require.Contains(t, text.String(), tc.wantText)
			if tc.wantJSON == "" {
				require.NotContains(t, text.String(), "not sent live")
			}

			var out bytes.Buffer
			require.NoError(t, runStatus(context.Background(), &out, false, true))
			var got map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "output: %s", out.String())
			require.Equal(t, tc.wantJSON, string(got["session_intent_unsent_agents"]))
		})
	}
}

// Current hooks send intents, so status says plain "on" and the JSON has no
// unsent agents.
func TestRunStatus_SessionIntentCurrentHooks(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "") // answer for this repo, not a surrounding Claude session
	dir := setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	installCurrentClaudeHooks(t, dir)

	var text bytes.Buffer
	require.NoError(t, runStatus(context.Background(), &text, false, false))
	require.Contains(t, text.String(), "Session intent · on")
	require.NotContains(t, text.String(), "not sent live")

	var out bytes.Buffer
	require.NoError(t, runStatus(context.Background(), &out, false, true))
	require.NotContains(t, out.String(), "session_intent_unsent_agents")
}

func TestRunStatus_EnabledNoAgentsHidesHooksLine(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	// No agent hooks installed

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	if strings.Contains(output, "Agents ·") {
		t.Errorf("Should not show hooks line when no agents installed, got: %s", output)
	}
}

func TestRunStatus_DetailedShowsEnabledAgents(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeClaudeHooksFixture(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, true, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	if !strings.Contains(output, "Agents ·") {
		t.Errorf("Expected 'Agents ·' in detailed output, got: %s", output)
	}
	if !strings.Contains(output, "Claude Code") {
		t.Errorf("Expected 'Claude Code' in detailed output, got: %s", output)
	}
}

func TestWriteActiveSessions_OmitsTokensWhenNoTokenData(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	recentInteraction := now.Add(-5 * time.Minute)

	states := []*session.State{
		{
			SessionID:           "no-token-session",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-30 * time.Minute),
			LastInteractionTime: &recentInteraction,
			Phase:               session.PhaseActive,
			LastPrompt:          "explain this code",
			AgentType:           "Claude Code",
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	if strings.Contains(output, "tokens") {
		t.Errorf("Session with no token data should NOT show tokens, got: %s", output)
	}
}

func TestWriteActiveSessions_ShowsTokensWithCheckpoints(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	recentInteraction := now.Add(-5 * time.Minute)

	states := []*session.State{
		{
			SessionID:           "has-checkpoint-session",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-30 * time.Minute),
			LastInteractionTime: &recentInteraction,
			Phase:               session.PhaseActive,
			LastPrompt:          "fix the bug",
			AgentType:           "Claude Code",
			StepCount:           2,
			TokenUsage: &agent.TokenUsage{
				InputTokens:  800,
				OutputTokens: 400,
			},
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	if !strings.Contains(output, "tokens 1.2k") {
		t.Errorf("Session with checkpoints should show tokens, got: %s", output)
	}
}

func TestRunStatus_DetailedDisabledDoesNotShowAgents(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsDisabled)
	writeClaudeHooksFixture(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, true, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	if strings.Contains(output, "Agents ·") {
		t.Errorf("Disabled detailed status should not show agents, got: %s", output)
	}
}

func TestRunStatus_DisabledDoesNotShowAgents(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsDisabled)
	writeClaudeHooksFixture(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	output := stdout.String()
	if strings.Contains(output, "Agents ·") {
		t.Errorf("Disabled status should not show agents, got: %s", output)
	}
}

func TestFormatSettingsStatus_Project(t *testing.T) {
	t.Parallel()

	sty := statusStyles{colorEnabled: false, width: 60}
	s := &EntireSettings{
		Enabled: true,
	}

	result := formatSettingsStatus("Project", s, sty)

	if !strings.Contains(result, "Project") {
		t.Errorf("Expected 'Project' prefix, got: %q", result)
	}
	if !strings.Contains(result, "enabled") {
		t.Errorf("Expected 'enabled' in output, got: %q", result)
	}
}

func TestFormatSettingsStatus_LocalDisabled(t *testing.T) {
	t.Parallel()

	sty := statusStyles{colorEnabled: false, width: 60}
	s := &EntireSettings{
		Enabled: false,
	}

	result := formatSettingsStatus("Local", s, sty)

	if !strings.Contains(result, "Local") {
		t.Errorf("Expected 'Local' prefix, got: %q", result)
	}
	if !strings.Contains(result, "disabled") {
		t.Errorf("Expected 'disabled' in output, got: %q", result)
	}
}

func TestWriteActiveSessions_StaleIndicator(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	staleInteraction := now.Add(-2 * time.Hour) // well past 1hr threshold

	states := []*session.State{
		{
			SessionID:           "stale-session-1",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-3 * time.Hour),
			LastInteractionTime: &staleInteraction,
			Phase:               session.PhaseActive,
			LastPrompt:          "fix the bug",
			AgentType:           "Claude Code",
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	if !strings.Contains(output, "stale") {
		t.Errorf("Expected 'stale' indicator for session with interaction >1hr ago, got: %s", output)
	}
	if !strings.Contains(output, "entire doctor") {
		t.Errorf("Expected 'entire doctor' hint in stale indicator, got: %s", output)
	}
}

func TestIsStuckActiveSession(t *testing.T) {
	t.Parallel()

	now := time.Now()
	recent := now.Add(-5 * time.Minute)
	stale := now.Add(-2 * time.Hour)
	brandNew := now.Add(-10 * time.Second)

	tests := []struct {
		name  string
		state *session.State
		want  bool
	}{
		{
			name:  "active with stale interaction",
			state: &session.State{Phase: session.PhaseActive, LastInteractionTime: &stale},
			want:  true,
		},
		{
			name:  "active with nil interaction and old start",
			state: &session.State{Phase: session.PhaseActive, LastInteractionTime: nil, StartedAt: now.Add(-2 * time.Hour)},
			want:  true,
		},
		{
			name:  "active with nil interaction and recent start",
			state: &session.State{Phase: session.PhaseActive, LastInteractionTime: nil, StartedAt: brandNew},
			want:  false,
		},
		{
			name:  "active with recent interaction",
			state: &session.State{Phase: session.PhaseActive, LastInteractionTime: &recent},
			want:  false,
		},
		{
			name:  "idle with stale interaction",
			state: &session.State{Phase: session.PhaseIdle, LastInteractionTime: &stale},
			want:  false,
		},
		{
			name:  "ended with stale interaction",
			state: &session.State{Phase: session.PhaseEnded, LastInteractionTime: &stale},
			want:  false,
		},
		{
			name:  "empty phase with stale interaction",
			state: &session.State{Phase: "", LastInteractionTime: &stale},
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.state.IsStuckActive(); got != tt.want {
				t.Errorf("IsStuckActive() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWriteActiveSessions_StaleWithNilInteractionOldStart(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()

	states := []*session.State{
		{
			SessionID:           "old-nil-interaction-session",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-2 * time.Hour),
			LastInteractionTime: nil,
			Phase:               session.PhaseActive,
			LastPrompt:          "do something",
			AgentType:           "Claude Code",
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	if !strings.Contains(output, "stale") {
		t.Errorf("Old session with nil LastInteractionTime should show stale indicator, got: %s", output)
	}
}

func TestWriteActiveSessions_NotStaleWhenBrandNew(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()

	states := []*session.State{
		{
			SessionID:           "brand-new-session",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-10 * time.Second),
			LastInteractionTime: nil,
			Phase:               session.PhaseActive,
			LastPrompt:          "hello",
			AgentType:           "Claude Code",
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	if strings.Contains(output, "stale") {
		t.Errorf("Brand-new session should NOT show stale indicator, got: %s", output)
	}
}

func TestWriteActiveSessions_NotStaleWhenRecent(t *testing.T) {
	setupTestRepo(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	recentInteraction := now.Add(-5 * time.Minute)

	states := []*session.State{
		{
			SessionID:           "fresh-session-1",
			WorktreePath:        "/Users/test/repo",
			StartedAt:           now.Add(-30 * time.Minute),
			LastInteractionTime: &recentInteraction,
			Phase:               session.PhaseActive,
			LastPrompt:          "add feature",
			AgentType:           "Claude Code",
		},
	}

	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var buf bytes.Buffer
	sty := newStatusStyles(&buf)
	writeActiveSessions(context.Background(), &buf, sty)

	output := buf.String()

	if strings.Contains(output, "stale") {
		t.Errorf("Session with recent interaction should NOT show stale indicator, got: %s", output)
	}
}

func TestFormatSettingsStatus_Separators(t *testing.T) {
	t.Parallel()

	sty := statusStyles{colorEnabled: false, width: 60}
	s := &EntireSettings{
		Enabled: true,
	}

	result := formatSettingsStatus("Project", s, sty)

	// Should use · as separator (plain text, no ANSI)
	if !strings.Contains(result, "·") {
		t.Errorf("Expected '·' separators in output, got: %q", result)
	}
}

func TestRunStatusJSON_Enabled(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeClaudeHooksFixture(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if !result.Enabled {
		t.Error("Expected enabled=true")
	}
	found := false
	for _, a := range result.Agents {
		if a == "Claude Code" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Expected agents to contain 'Claude Code', got %v", result.Agents)
	}
	if result.Error != "" {
		t.Errorf("Expected no error, got %q", result.Error)
	}
	// No-channel agents (Cursor/Copilot/Droid) parse --json, not the text
	// footer, so the agent-help pointer must be present once entire is set up.
	if result.AgentHelp != agentHelpCommand {
		t.Errorf("Expected agent_help='entire agent-help', got %q", result.AgentHelp)
	}
}

// secret_scanners is omitted for the default selection and lists the enabled
// engines for a non-default one.
func TestRunStatusJSON_SecretScanners(t *testing.T) {
	cases := []struct {
		name     string
		settings string
		want     []string // nil: field omitted for the default selection
	}{
		{"default omitted", testSettingsEnabled, nil},
		{"goredact only listed", testSettingsGoredactOnly, []string{"goredact"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, tc.settings)

			var stdout bytes.Buffer
			if err := runStatus(context.Background(), &stdout, false, true); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}

			var result statusJSON
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if !slices.Equal(result.SecretScanners, tc.want) {
				t.Errorf("secret_scanners = %v, want %v", result.SecretScanners, tc.want)
			}
		})
	}
}

// TestRunStatusJSON_HooksOutdated — when Claude Code hooks are installed under
// the outdated Task/TodoWrite matchers, `entire status --json` reports the agent
// under hooks_outdated so scripts/agents can detect the drift.
func TestRunStatusJSON_HooksOutdated(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeOutdatedClaudeHooks(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if !slices.Contains(result.HooksOutdated, "claude-code") {
		t.Errorf("Expected hooks_outdated to contain 'claude-code', got %v", result.HooksOutdated)
	}
}

// TestRunStatus_HooksOutdatedPointsToDoctor: `entire enable --force` rebuilds
// every Entire hook and drops the timeouts and fields the user set on them, while
// doctor repairs what it can in place and names the fix for the rest.
func TestRunStatus_HooksOutdatedPointsToDoctor(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeOutdatedClaudeHooks(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "hooks out of date · run 'entire doctor'") {
		t.Errorf("status output does not point outdated hooks to doctor:\n%s", out)
	}
	if strings.Contains(out, "enable --force") {
		t.Errorf("status output suggests enable --force:\n%s", out)
	}
}

// writeOutdatedClaudeHooks writes Claude Code hooks under the retired
// Task/TodoWrite matchers.
func writeOutdatedClaudeHooks(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(".claude", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	stale := `{
  "hooks": {
    "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}],
    "PreToolUse": [{"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code pre-task"}]}],
    "PostToolUse": [
      {"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code post-task"}]},
      {"matcher": "TodoWrite", "hooks": [{"type": "command", "command": "entire hooks claude-code post-todo"}]}
    ]
  }
}`
	if err := os.WriteFile(".claude/settings.json", []byte(stale), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestRunStatusJSON_CodexLinkedWorktreeHooksReportInactiveDiscovery(t *testing.T) {
	setupTestRepo(t)
	repoRoot, err := paths.WorktreeRoot(context.Background())
	if err != nil {
		t.Fatalf("WorktreeRoot() error = %v", err)
	}
	linkedRoot := filepath.Join(t.TempDir(), "linked")
	testutil.RunGit(t, repoRoot, "worktree", "add", "-b", "codex-linked-status", linkedRoot)
	t.Chdir(linkedRoot)
	writeSettings(t, testSettingsEnabled)
	if err := os.MkdirAll(".codex", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	legacy := `{"hooks":{"Stop":[{"matcher":null,"hooks":[{"type":"command","command":"entire hooks codex stop"}]}]}}`
	if err := os.WriteFile(filepath.Join(".codex", "hooks.json"), []byte(legacy), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if slices.Contains(result.Agents, "Codex") {
		t.Fatalf("ignored worktree-local hooks must not report Codex installed: %v", result.Agents)
	}
	if slices.Contains(result.HooksOutdated, "codex") {
		t.Fatalf("Codex freshness must be represented by codex_hooks only: %v", result.HooksOutdated)
	}
	if result.CodexHooks == nil {
		t.Fatal("expected codex_hooks diagnostic")
	}
	if result.CodexHooks.State != codexHookStateInactiveWorktreePath {
		t.Fatalf("codex_hooks.state = %q, want %q", result.CodexHooks.State, codexHookStateInactiveWorktreePath)
	}
	if result.CodexHooks.WorktreePath != resolvedHooksPath(t, linkedRoot) {
		t.Fatalf("worktree_path = %q", result.CodexHooks.WorktreePath)
	}
	if result.CodexHooks.DiscoveredPath != resolvedHooksPath(t, repoRoot) {
		t.Fatalf("discovered_path = %q", result.CodexHooks.DiscoveredPath)
	}
}

func TestRunStatus_CodexLinkedWorktreeRootHooksAreActive(t *testing.T) {
	tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
	ag := &codex.CodexAgent{}
	t.Chdir(repoRoot)
	_, err := ag.InstallHooks(context.Background(), false)
	if err != nil {
		t.Fatalf("install root Codex hooks: %v", err)
	}
	t.Chdir(linkedRoot)
	_, err = ag.InstallHooks(context.Background(), false)
	if err != nil {
		t.Fatalf("install linked-worktree Codex hooks: %v", err)
	}
	t.Chdir(linkedRoot)
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))
	writeSettings(t, testSettingsEnabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	out := stdout.String()
	if strings.Contains(out, "Codex ignores this worktree's hooks file") {
		t.Fatalf("active root hooks should not produce a status warning: %s", out)
	}
	if strings.Contains(out, "CURRENT-WORKTREE FILE NOT DISCOVERED") {
		t.Fatalf("active root hooks should not produce a doctor warning: %s", out)
	}
}

func TestRunStatusJSON_CodexInvalidWorktreePrecedesDiscovery(t *testing.T) {
	if runtime.GOOS == windowsGOOS {
		t.Skip("directory symlinks require privileges on Windows")
	}

	for _, test := range []struct {
		name       string
		discovered string
	}{
		{name: "healthy discovered hooks", discovered: canonicalCodexHooksJSON()},
		{name: "invalid discovered hooks", discovered: "{"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tmp, repoRoot, linkedRoot := setupLinkedRepoForDoctorTest(t)
			writeCodexHooksForDiagnosticTest(t, repoRoot, test.discovered)
			if err := os.Symlink(filepath.Join(repoRoot, ".codex"), filepath.Join(linkedRoot, ".codex")); err != nil {
				t.Fatalf("create redirected project layer: %v", err)
			}
			t.Chdir(linkedRoot)
			t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex-home"))
			writeSettings(t, testSettingsEnabled)

			var stdout bytes.Buffer
			if err := runStatus(context.Background(), &stdout, false, true); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}
			var result statusJSON
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if result.CodexHooks == nil {
				t.Fatal("expected codex_hooks diagnostic")
			}
			wantState := codexHookStateProjectLayerMissing
			if test.discovered == "{" {
				wantState = codexHookStateMalformedDiscovered
			}
			if result.CodexHooks.State != wantState {
				t.Fatalf("codex_hooks.state = %q, want %q", result.CodexHooks.State, wantState)
			}
			if result.CodexHooks.WorktreePath != resolvedHooksPath(t, linkedRoot) {
				t.Fatalf("worktree_path = %q", result.CodexHooks.WorktreePath)
			}
			if test.discovered == "{" && !strings.Contains(result.CodexHooks.Error, "unexpected end of JSON input") {
				t.Fatalf("codex_hooks.error = %q", result.CodexHooks.Error)
			}
		})
	}
}

func TestRunStatusJSON_Disabled(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsDisabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if result.Enabled {
		t.Error("Expected enabled=false")
	}
	// Disabled-but-set-up still advertises the passive agent-help pointer (the
	// hint is gated on "set up", not on "enabled") — matches the text footer.
	if result.AgentHelp != agentHelpCommand {
		t.Errorf("Expected agent_help='entire agent-help' when disabled-but-set-up, got %q", result.AgentHelp)
	}
}

func TestRunStatusJSON_NotSetUp(t *testing.T) {
	setupTestRepo(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if result.Enabled {
		t.Error("Expected enabled=false")
	}
	if result.Error != "not set up" {
		t.Errorf("Expected error='not set up', got %q", result.Error)
	}
	// Mirrors the text footer: no agent-help pointer until entire is set up.
	if result.AgentHelp != "" {
		t.Errorf("agent_help should be empty when not set up, got %q", result.AgentHelp)
	}
}

func TestRunStatusJSON_NotGitRepo(t *testing.T) {
	setupTestDir(t)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if result.Enabled {
		t.Error("Expected enabled=false")
	}
	if result.Error != "not a git repository" {
		t.Errorf("Expected error='not a git repository', got %q", result.Error)
	}
	if result.AgentHelp != "" {
		t.Errorf("agent_help should be empty when not a git repo, got %q", result.AgentHelp)
	}
}

func TestRunStatusJSON_WithActiveSessions(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeClaudeHooksFixture(t)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	state := &session.State{
		SessionID:    "test-json-session",
		WorktreePath: "/test/repo",
		StartedAt:    time.Now(),
		Phase:        session.PhaseActive,
		AgentType:    "Claude Code",
		ModelName:    "sonnet-4.1",
	}
	if err := store.Save(context.Background(), state); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if len(result.ActiveSessions) != 1 {
		t.Fatalf("Expected 1 active session, got %d", len(result.ActiveSessions))
	}
	s := result.ActiveSessions[0]
	if s.Agent != "Claude Code" {
		t.Errorf("Expected agent='Claude Code', got %q", s.Agent)
	}
	if s.Model != "sonnet-4.1" {
		t.Errorf("Expected model='sonnet-4.1', got %q", s.Model)
	}
	if s.Status != "active" {
		t.Errorf("Expected status='active', got %q", s.Status)
	}
	if result.AgentHelp != agentHelpCommand {
		t.Errorf("Expected agent_help='entire agent-help' with active sessions, got %q", result.AgentHelp)
	}
}

// Replaces TestRunStatusJSON_DeduplicatesSessions, which pinned the old
// one-entry-per-agent shape. That shape could not represent two concurrent
// sessions for the same agent — a real setup, one per worktree — so the
// second one was invisible. Each session is now its own entry; consumers that
// want a per-agent view can group on the agent field, which they could not do
// in reverse.
func TestRunStatusJSON_ReportsEachSessionSeparately(t *testing.T) {
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	store, err := session.NewStateStore(context.Background())
	if err != nil {
		t.Fatalf("NewStateStore() error = %v", err)
	}

	now := time.Now()
	states := []*session.State{
		{
			SessionID:    "codex-idle-1",
			WorktreePath: "/test/repo",
			StartedAt:    now.Add(-30 * time.Minute),
			Phase:        session.PhaseIdle,
			AgentType:    "Codex",
		},
		{
			SessionID:    "codex-idle-2",
			WorktreePath: "/test/repo",
			StartedAt:    now.Add(-20 * time.Minute),
			Phase:        session.PhaseIdle,
			AgentType:    "Codex",
		},
		{
			SessionID:    "codex-active",
			WorktreePath: "/test/repo",
			StartedAt:    now.Add(-5 * time.Minute),
			Phase:        session.PhaseActive,
			AgentType:    "Codex",
			ModelName:    "codex-mini",
		},
	}
	for _, s := range states {
		if err := store.Save(context.Background(), s); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if len(result.ActiveSessions) != len(states) {
		t.Fatalf("Expected %d session entries, got %d: %+v", len(states), len(result.ActiveSessions), result.ActiveSessions)
	}

	byID := make(map[string]sessionBriefJSON, len(result.ActiveSessions))
	for _, entry := range result.ActiveSessions {
		if entry.Agent != "Codex" {
			t.Errorf("Expected agent='Codex', got %q", entry.Agent)
		}
		byID[entry.SessionID] = entry
	}
	for _, want := range states {
		if _, ok := byID[want.SessionID]; !ok {
			t.Errorf("session %s missing from active_sessions", want.SessionID)
		}
	}
	if got := byID["codex-active"]; got.Status != "active" || got.Model != "codex-mini" {
		t.Errorf("active session entry = %+v, want status=active model=codex-mini", got)
	}
	if got := byID["codex-idle-1"]; got.Status != string(session.PhaseIdle) {
		t.Errorf("idle session status = %q, want %q", got.Status, session.PhaseIdle)
	}
}

func writeStatusHeadCheckpoint(t *testing.T, hasReview, hasInvestigation bool) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	repo, err := git.PlainOpen(cwd)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}

	// Use a deterministic id per (review, investigation) pairing so multiple
	// status tests writing different combinations don't collide on the same id.
	cpHex := "abcdef011234"
	switch {
	case hasReview && hasInvestigation:
		cpHex = "abcdef011111"
	case hasReview:
		cpHex = "abcdef012222"
	case hasInvestigation:
		cpHex = "abcdef013333"
	}
	cpID := id.MustCheckpointID(cpHex)
	store := checkpoint.NewGitStore(repo, checkpoint.DefaultV1Refs())
	if err := store.Write(context.Background(), checkpoint.Session{
		CheckpointID:     cpID,
		SessionID:        "status-test-session",
		Strategy:         "manual-commit",
		Transcript:       redact.AlreadyRedacted([]byte(`{"type":"user","message":{"content":[{"type":"text","text":"hi"}]}}` + "\n")),
		AuthorName:       "Status Test",
		AuthorEmail:      "status-test@entire.local",
		HasReview:        hasReview,
		HasInvestigation: hasInvestigation,
	}); err != nil {
		t.Fatalf("WriteCommitted: %v", err)
	}

	runGitInDir(t, cwd, "commit", "--amend", "-m", "init\n\nEntire-Checkpoint: "+cpID.String())
}

func TestRunStatus_PrintsInvestigationLine(t *testing.T) {
	setupTestRepo(t)
	// Need an initial commit before we can amend it with the trailer.
	testutil.WriteFile(t, ".", "init.txt", "init")
	testutil.GitAdd(t, ".", "init.txt")
	testutil.GitCommit(t, ".", "init")
	writeSettings(t, `{"enabled": true}`)
	writeStatusHeadCheckpoint(t, false, true)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Investigation") || !strings.Contains(out, "investigated") {
		t.Errorf("expected 'Investigation' / 'investigated' line in status output; got:\n%s", out)
	}
	if strings.Contains(out, "Review · ") {
		t.Errorf("Review line must not appear when only HasInvestigation is set; got:\n%s", out)
	}
}

func TestRunStatus_PrintsBothReviewAndInvestigation(t *testing.T) {
	setupTestRepo(t)
	testutil.WriteFile(t, ".", "init.txt", "init")
	testutil.GitAdd(t, ".", "init.txt")
	testutil.GitCommit(t, ".", "init")
	writeSettings(t, `{"enabled": true}`)
	writeStatusHeadCheckpoint(t, true, true)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Review") || !strings.Contains(out, "reviewed") {
		t.Errorf("expected 'Review' / 'reviewed' line in status output; got:\n%s", out)
	}
	if !strings.Contains(out, "Investigation") || !strings.Contains(out, "investigated") {
		t.Errorf("expected 'Investigation' / 'investigated' line in status output; got:\n%s", out)
	}
}

// --- Checkpoint sync visibility (single-remote gate observability) ---

// originRemoteName is the primary remote these fixtures create. Named rather
// than repeated: it is also the remote the checkpoint election defaults to and
// the read chain's legacy tier, so the string carries meaning here.
const originRemoteName = "origin"

func TestRunStatus_CheckpointPushDisabled(t *testing.T) {
	testCheckpointPushDisabledFork(t, false)
}

func TestRunStatusJSON_CheckpointPushDisabled(t *testing.T) {
	testCheckpointPushDisabledFork(t, true)
}

func testCheckpointPushDisabledFork(t *testing.T, jsonOutput bool) {
	t.Helper()
	// setupTestRepo changes CWD and git-config isolation changes process env.
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled":true,"strategy_options":{"push_sessions":false,"checkpoint_push_remote":"fork"}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/org/repo.git")
	testutil.AddRemote(t, ".", "fork", "https://github.com/user/repo.git")
	head := checkpointSyncTestCommit(t, "a.txt", "one")
	testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, head)
	assertCheckpointPushDisabledStatus(t, jsonOutput, false, "fork", "")
}

// assertCheckpointPushDisabledStatus asserts the disabled-pushing report:
// wantRemote is the elected read destination status must still name, wantFallback
// the remote reads fall open to when the election failed instead (at most one is
// set; both "" means nothing resolved), and no phrasing may survive that
// promises a push.
func assertCheckpointPushDisabledStatus(t *testing.T, jsonOutput, detailed bool, wantRemote, wantFallback string) {
	t.Helper()
	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, detailed, jsonOutput); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	t.Logf("status output:\n%s", stdout.String())
	if jsonOutput {
		var result map[string]json.RawMessage
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		for _, key := range []string{"enabled", "checkpoint_push_disabled"} {
			raw, exists := result[key]
			if !exists {
				t.Errorf("missing %s", key)
				continue
			}
			var value bool
			if err := json.Unmarshal(raw, &value); err != nil || !value {
				t.Errorf("%s = %s, want true (decode error: %v)", key, raw, err)
			}
		}
		// The elected remote is still the read source, so the destination
		// field stays populated; only the phrasing around it changes. A
		// fail-open read source is reported separately, because nothing was
		// elected — checkpoint_sync_remote must stay absent for it.
		wantJSON := func(key, want string) {
			if want != "" {
				want = `"` + want + `"`
			}
			if got := string(result[key]); got != want {
				t.Errorf("%s = %s, want %s: %s", key, got, want, stdout.String())
			}
		}
		wantJSON("checkpoint_sync_remote", wantRemote)
		wantJSON("checkpoint_read_fallback", wantFallback)
		return
	}
	if !strings.Contains(stdout.String(), "Automatic checkpoint pushing: disabled (push_sessions=false)") {
		t.Error("missing automatic checkpoint pushing disabled message")
	}
	for _, unwanted := range []string{"Checkpoints sync to:", "Checkpoints NOT syncing:", "not yet", "next 'git push"} {
		if strings.Contains(stdout.String(), unwanted) {
			t.Errorf("disabled pushing must not show %q", unwanted)
		}
	}
	named := wantRemote + wantFallback
	if named != "" && !strings.Contains(stdout.String(), "Checkpoints read from: ") {
		t.Errorf("disabled pushing must still name the read source %q: %s", named, stdout.String())
	}
	if named == "" && strings.Contains(stdout.String(), "Checkpoints read from: ") {
		t.Errorf("nothing resolved, so no read source may be named: %s", stdout.String())
	}
	if (wantFallback != "") != strings.Contains(stdout.String(), "(fallback; nothing was elected)") {
		t.Errorf("fallback suffix must appear only for a failed election (want fallback %q): %s", wantFallback, stdout.String())
	}
}

// formatUnpushedCheckpointsLine is pure, so its four branches are pinned here
// rather than through a repo fixture. What the counter must never say with
// pushing disabled is that the data is local-only: Unpushed compares against
// the elected destination alone, so it cannot establish that checkpoints exist
// nowhere else, and claiming otherwise would falsely reassure someone asking
// whether checkpoint data has left their machine.
func TestFormatUnpushedCheckpointsLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		info checkpointSyncInfo
		want string
	}{
		{"pushing_enabled", checkpointSyncInfo{Remote: "origin", Source: "default", Unpushed: 2},
			"2 checkpoints not yet on origin — they sync with your next 'git push origin'"},
		{"pushing_enabled_dedicated", checkpointSyncInfo{Remote: "org/cp", Source: checkpointSyncSourceDedicated, Unpushed: 2},
			"2 checkpoints not yet pushed"},
		{"pushing_disabled", checkpointSyncInfo{PushDisabled: true, Remote: "origin", Source: "default", Unpushed: 1},
			"1 checkpoint not on origin"},
		{"pushing_disabled_dedicated", checkpointSyncInfo{PushDisabled: true, Remote: "org/cp", Source: checkpointSyncSourceDedicated, Unpushed: 2},
			"2 checkpoints not pushed to the checkpoint remote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatUnpushedCheckpointsLine(tc.info); got != tc.want {
				t.Errorf("formatUnpushedCheckpointsLine() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunStatus_CheckpointPushDisabledDestinations(t *testing.T) {
	// These subtests mutate CWD and environment and cannot run in parallel.
	for _, backend := range []string{"git-branch", "git-refs"} {
		for _, tc := range []struct {
			name    string
			options string
			origin  string
			// wantRemote is the read destination status must still report with
			// pushing disabled; wantSource is its provenance ("" when nothing
			// resolved). Populating them is the point: the elected remote stays
			// the checkpoint read source when push_sessions is false.
			wantRemote string
			wantSource string
			// wantFallback is the remote reads fall OPEN to when the election
			// failed closed, reported instead of (never alongside) wantRemote.
			wantFallback string
			// fork is the fetch URL of a second remote named "fork" ("" = none);
			// forkPush overrides its push URL, so the two can have different
			// owners and the push- and fetch-side ownership votes disagree.
			fork     string
			forkPush string
			// originName renames the primary remote ("" = "origin"). A
			// configured checkpoint_remote with no origin makes the read
			// probe fail outright, which is not the same as it resolving
			// elsewhere.
			originName string
			// wantReadUnknown pins that the probe failure is what suppressed
			// the read source, rather than the row passing because nothing
			// resolved for some other reason.
			wantReadUnknown bool
			// wantErr is the fail-closed election, and wantIgnored the
			// "checkpoint_remote not in use" warning. Stated per row rather
			// than matched on tc.name: several rows now reach each, and name
			// matching silently mis-expects every row added afterwards.
			wantErr     bool
			wantIgnored bool
		}{
			{name: "origin", origin: "https://github.com/org/repo.git", wantRemote: "origin", wantSource: "default"},
			{
				name: "explicit_fork", options: `,"checkpoint_push_remote":"fork"`,
				origin: "https://github.com/org/repo.git", fork: "https://github.com/user/repo.git",
				wantRemote: "fork", wantSource: "config",
			},
			{
				name: "dedicated", options: `,"checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin:     "https://github.com/org/repo.git",
				wantRemote: "org/checkpoints", wantSource: checkpointSyncSourceDedicated,
			},
			{
				name: "inherited_dedicated_rejected", options: `,"checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin:     "https://github.com/other/repo.git",
				wantRemote: "origin", wantSource: "default", wantIgnored: true,
			},
			{name: "no_remotes"},
			{
				name: "missing_configured_remote", options: `,"checkpoint_push_remote":"gone"`,
				origin: "https://github.com/org/repo.git", wantFallback: "origin", wantErr: true,
			},
			// The candidate's fetch and push urls have different owners. Both
			// ownership votes — push side (InheritedCheckpointRemote) and
			// read side (ReadsDedicatedStore) — require EVERY identity to be
			// owned by the checkpoint repo's owner over the SAME set: origin
			// plus the candidate's PUSH urls. Its FETCH url is deliberately
			// not a vote: reads must land where writes went, and writes are
			// decided by push urls (#2342). So a candidate fetching from
			// another owner but pushing to the store's owner is accepted on
			// both sides, and the dedicated store is the read source ...
			{
				name:    "dedicated_accepted_by_push_owner",
				options: `,"checkpoint_push_remote":"fork","checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin:  "https://github.com/org/repo.git",
				fork:    "https://github.com/other/fork.git", forkPush: "https://github.com/org/fork.git",
				wantRemote: "org/checkpoints", wantSource: checkpointSyncSourceDedicated,
			},
			// ... while one fetching from the store's owner but pushing
			// elsewhere is rejected on both, so the elected remote is the
			// read source and the configured store is reported as not in use.
			// Before the votes were aligned this row's mirror image passed on
			// the push side and failed on the read side.
			{
				name:    "dedicated_rejected_by_push_owner",
				options: `,"checkpoint_push_remote":"fork","checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin:  "https://github.com/org/repo.git",
				fork:    "https://github.com/org/fork.git", forkPush: "https://github.com/other/fork.git",
				wantRemote: "fork", wantSource: "config", wantIgnored: true,
			},
			// A failed election does not stop reads: they fail open, so the
			// dedicated store still serves them when the fetch side owns it,
			// and status reports it rather than nothing. The elected-remote
			// fields carry it — nothing was elected, but "dedicated" was
			// never an election — so wantFallback stays empty.
			{
				name:       "missing_configured_remote_with_dedicated",
				options:    `,"checkpoint_push_remote":"gone","checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin:     "https://github.com/org/repo.git",
				wantRemote: "org/checkpoints", wantSource: checkpointSyncSourceDedicated, wantErr: true,
			},
			// Same, but the fetch side does not own the store, so reads land
			// on the fail-open candidate and that is what is reported.
			{
				name:         "missing_configured_remote_with_disowned_dedicated",
				options:      `,"checkpoint_push_remote":"gone","checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin:       "https://github.com/other/repo.git",
				wantFallback: "origin", wantErr: true,
			},
			// The read probe cannot resolve any URL (a configured
			// checkpoint_remote derives from origin, and there is none), so
			// no read source is named rather than the sole remote being
			// reported as one while reads fail.
			{
				name: "dedicated_without_origin", options: `,"checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`,
				origin: "https://github.com/org/repo.git", originName: "upstream",
				wantReadUnknown: true,
			},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				testutil.IsolateGitConfigEnv(t)
				setupTestRepo(t)
				writeSettings(t, `{"enabled":true,"strategy_options":{"push_sessions":false`+tc.options+`},"checkpoints":{"primary":{"type":"`+backend+`"}}}`)
				if tc.origin != "" {
					name := tc.originName
					if name == "" {
						name = originRemoteName
					}
					testutil.AddRemote(t, ".", name, tc.origin)
				}
				if tc.fork != "" {
					testutil.AddRemote(t, ".", "fork", tc.fork)
					if tc.forkPush != "" {
						testutil.RunGit(t, ".", "remote", "set-url", "--push", "fork", tc.forkPush)
					}
				}
				head := checkpointSyncTestCommit(t, "a.txt", "one")
				testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, head)
				cwd, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				queue := checkpoint.NewPushQueue(filepath.Join(cwd, ".git"))
				if backend == "git-refs" {
					for _, ref := range []string{"refs/entire/checkpoints/aa/bb0000000001", "refs/entire/checkpoints/aa/bb0000000002"} {
						// Only refs that exist locally count: the push drops the rest.
						testutil.GitUpdateRef(t, ".", ref, head)
						if err := queue.EnqueueEntry(checkpoint.PushQueueEntry{Ref: plumbing.ReferenceName(ref)}); err != nil {
							t.Fatal(err)
						}
					}
				}
				before, err := queue.Peek()
				if err != nil {
					t.Fatal(err)
				}
				s, err := LoadEntireSettings(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				info := computeCheckpointSyncInfo(t.Context(), s)
				// Both "not in use" rows reach that warning through the
				// push-side verdict, which votes on the same identity set as
				// the read side. The read-side branch behind it covers the
				// non-ownership reasons reads can decline a store (an origin
				// URL that will not parse, a protocol with no checkpoint
				// mapping), none of which this table stages.
				if (info.Err != "") != tc.wantErr || (info.IgnoredRemote != "") != tc.wantIgnored {
					t.Errorf("unexpected remote diagnostics: %+v", info)
				}
				if !info.PushDisabled || info.Remote != tc.wantRemote || info.Source != tc.wantSource {
					t.Errorf("disabled pushing must still resolve the read destination %q/%q: %+v", tc.wantRemote, tc.wantSource, info)
				}
				// Reads fail open where the election failed closed, so the
				// fallback is reported — but never through Remote, which
				// means "elected" and has nothing to name here.
				if info.ReadFallback != tc.wantFallback {
					t.Errorf("read fallback = %q, want %q: %+v", info.ReadFallback, tc.wantFallback, info)
				}
				if info.ReadSourceUnknown != tc.wantReadUnknown {
					t.Errorf("read source unknown = %v, want %v: %+v", info.ReadSourceUnknown, tc.wantReadUnknown, info)
				}
				// The counter is the only signal that checkpoint data is not
				// reaching the destination, so it survives disabled pushing
				// wherever it is meaningful at all. Dedicated URL mode on
				// git-branch has no tracking ref to compare against and stays
				// uncounted, as it does with pushing enabled.
				// The fail-closed path returns before counting: with no
				// election there is no destination to count against, even
				// when the dedicated store still serves reads.
				wantCount := !tc.wantErr && tc.wantRemote != "" &&
					(tc.wantSource != checkpointSyncSourceDedicated || backend != "git-branch")
				if (info.Unpushed > 0) != wantCount {
					t.Errorf("unpushed count = %d, want counted: %v (%+v)", info.Unpushed, wantCount, info)
				}
				for _, jsonOutput := range []bool{false, true} {
					assertCheckpointPushDisabledStatus(t, jsonOutput, false, tc.wantRemote, tc.wantFallback)
					after, err := queue.Peek()
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(before, after) {
						t.Errorf("status changed pending queue: before=%v after=%v", before, after)
					}
				}
			})
		}
	}
}

// inheritedClaimCommand is the fix status must name for the fixture below: a
// command to run, not a settings file to go and edit.
const inheritedClaimCommand = "entire enable --local --checkpoint-remote github:org/checkpoints"

// Not parallel: setupTestRepo changes CWD and isolates process environment.
func TestRunStatus_CheckpointDiagnosticsWithPushDisabled(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		for _, tc := range []struct {
			name, options, key, text string
		}{
			{"inherited", `"checkpoint_remote":{"provider":"github","repo":"org/checkpoints"}`, "checkpoint_remote_ignored", "org/checkpoints"},
			{"missing", `"checkpoint_push_remote":"gone"`, "checkpoint_sync_error", `checkpoint_push_remote "gone"`},
		} {
			label := "pushing_enabled/" + tc.name
			pushSetting := strconv.FormatBool(!disabled)
			if disabled {
				label = "pushing_disabled/" + tc.name
			}
			t.Run(label, func(t *testing.T) {
				testutil.IsolateGitConfigEnv(t)
				setupTestRepo(t)
				writeSettings(t, `{"enabled":true,"strategy_options":{"push_sessions":`+pushSetting+`,`+tc.options+`}}`)
				testutil.AddRemote(t, ".", originRemoteName, "https://github.com/other/repo.git")
				for _, mode := range []struct {
					name           string
					detailed, json bool
				}{{"text", false, false}, {"detailed", true, false}, {"json", false, true}} {
					t.Run(mode.name, func(t *testing.T) {
						var out bytes.Buffer
						if err := runStatus(t.Context(), &out, mode.detailed, mode.json); err != nil {
							t.Fatal(err)
						}
						if mode.json {
							var result map[string]json.RawMessage
							if err := json.Unmarshal(out.Bytes(), &result); err != nil {
								t.Fatal(err)
							}
							var diagnostic string
							if err := json.Unmarshal(result[tc.key], &diagnostic); err != nil || !strings.Contains(diagnostic, tc.text) {
								t.Errorf("missing %s diagnostic: %s", tc.key, out.String())
							}
							if tc.name == "inherited" && !strings.Contains(string(result["checkpoint_remote_ignored_reason"]), "differs from checkpoint owner") {
								t.Errorf("missing rejection reason: %s", out.String())
							}
							// An agent reading --json has to be able to ACT on
							// the rejection, not only report it, which is the
							// whole reason the remedy is carried rather than
							// left for the reader to assemble.
							if tc.name == "inherited" && string(result["checkpoint_remote_ignored_verdict"]) != `"disproved"` {
								t.Errorf("an owner mismatch must be reported as disproved: %s", out.String())
							}
							if tc.name == "inherited" && !strings.Contains(string(result["checkpoint_remote_ignored_remedy"]), inheritedClaimCommand) {
								t.Errorf("missing remedy: %s", out.String())
							}
							if disabled {
								var pushDisabled bool
								if err := json.Unmarshal(result["checkpoint_push_disabled"], &pushDisabled); err != nil || !pushDisabled {
									t.Errorf("missing disabled flag: %s", out.String())
								}
							}
							return
						}
						if !strings.Contains(out.String(), tc.text) || (tc.name == "inherited" && !strings.Contains(out.String(), "not to the configured checkpoint_remote")) {
							t.Errorf("missing remote diagnostic: %s", out.String())
						}
						if tc.name == "inherited" && !strings.Contains(out.String(), inheritedClaimCommand) {
							t.Errorf("rejection named no command to fix it: %s", out.String())
						}
						if disabled && (!strings.Contains(out.String(), "Automatic checkpoint pushing: disabled") || strings.Contains(out.String(), "Checkpoints NOT syncing:")) {
							t.Errorf("diagnostic must coexist with disabled pushing, not claim a push failure: %s", out.String())
						}
					})
				}
			})
		}
	}
}

func TestRunStatus_CheckpointPushDisabledSettingsPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shared   string
		local    string
		disabled bool
	}{
		{"local_false_overrides_shared_true", `{"enabled":true,"strategy_options":{"push_sessions":true}}`, `{"strategy_options":{"push_sessions":false}}`, true},
		{"local_true_overrides_shared_false", `{"enabled":true,"strategy_options":{"push_sessions":false}}`, `{"strategy_options":{"push_sessions":true}}`, false},
		{"absent", `{"enabled":true}`, "", false},
		{"explicit_true", `{"enabled":true,"strategy_options":{"push_sessions":true}}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGitConfigEnv(t)
			setupTestRepo(t)
			writeSettings(t, tc.shared)
			if tc.local != "" {
				testutil.WriteFile(t, ".", ".entire/settings.local.json", tc.local)
			}
			testutil.AddRemote(t, ".", originRemoteName, "https://github.com/org/repo.git")
			head := checkpointSyncTestCommit(t, "a.txt", "one")
			testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, head)
			for _, jsonOutput := range []bool{false, true} {
				if tc.disabled {
					// --detailed and --json are mutually exclusive: only text
					// exercises the detailed settings view.
					assertCheckpointPushDisabledStatus(t, jsonOutput, !jsonOutput, "origin", "")
					continue
				}
				var stdout bytes.Buffer
				if err := runStatus(context.Background(), &stdout, false, jsonOutput); err != nil {
					t.Fatal(err)
				}
				if jsonOutput {
					var result map[string]json.RawMessage
					if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					if _, exists := result["checkpoint_push_disabled"]; exists {
						t.Errorf("enabled pushing must omit checkpoint_push_disabled: %s", stdout.String())
					}
					if string(result["checkpoint_sync_remote"]) != `"origin"` || string(result["checkpoint_sync_remote_source"]) != `"default"` || string(result["unpushed_checkpoints"]) != "1" {
						t.Errorf("enabled pushing lost existing destination/counter fields: %s", stdout.String())
					}
				} else if strings.Contains(stdout.String(), "Automatic checkpoint pushing:") || !strings.Contains(stdout.String(), "Checkpoints sync to: origin") || !strings.Contains(stdout.String(), "next 'git push origin'") {
					t.Errorf("enabled pushing changed existing output: %s", stdout.String())
				}
			}
		})
	}
}

func TestRunStatus_CheckpointPushDisabledAbsentWithoutEnabledEntire(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
	}{
		{"entire_disabled", `{"enabled":false,"strategy_options":{"push_sessions":false}}`},
		{"not_set_up", ""},
		{"invalid_settings", `{"enabled":true,"strategy_options":{"push_sessions":false},`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGitConfigEnv(t)
			setupTestRepo(t)
			if tc.settings != "" {
				writeSettings(t, tc.settings)
			}
			for _, jsonOutput := range []bool{false, true} {
				var stdout bytes.Buffer
				err := runStatus(context.Background(), &stdout, false, jsonOutput)
				if tc.name == "invalid_settings" && !jsonOutput {
					if err == nil || !strings.Contains(err.Error(), "failed to load settings") {
						t.Fatalf("invalid text settings error = %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(stdout.String(), "checkpoint_push_disabled") || strings.Contains(stdout.String(), "Automatic checkpoint pushing:") {
					t.Errorf("inactive Entire must omit disabled-pushing status: %s", stdout.String())
				}
			}
		})
	}
}

// checkpointSyncTestCommit creates a commit in the cwd test repo and returns
// its hash. setupTestRepo leaves the repo without commits, and both the v1
// counter and ref updates need at least one.
func checkpointSyncTestCommit(t *testing.T, name, content string) string {
	t.Helper()
	testutil.WriteFile(t, ".", name, content)
	testutil.GitAdd(t, ".", name)
	testutil.GitCommit(t, ".", "commit "+name)
	return testutil.GetHeadHash(t, ".")
}

func TestRunStatus_CheckpointSyncDestination_Origin(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")
	testutil.AddRemote(t, ".", "publish", "https://example.com/publish.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: origin") {
		t.Errorf("expected destination line naming origin, got:\n%s", out)
	}
	if strings.Contains(out, "(set by checkpoint_push_remote)") {
		t.Errorf("default election must not carry the config annotation, got:\n%s", out)
	}
	if strings.Contains(out, "not yet on") {
		t.Errorf("counter line must be omitted when nothing is unpushed, got:\n%s", out)
	}
}

func TestRunStatus_CheckpointSyncDestination_ConfigAnnotated(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_push_remote": "private"}}`)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")
	testutil.AddRemote(t, ".", "private", "https://example.com/private.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: private (set by checkpoint_push_remote)") {
		t.Errorf("expected annotated destination line for configured remote, got:\n%s", out)
	}
}

func TestRunStatus_CheckpointSyncDestination_CapturedAnnotated(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")
	testutil.AddRemote(t, ".", "fork", "https://example.com/fork.git")
	// A captured election (evidence-elected by a past tracked push) must be
	// distinguishable from both the silent default and the explicit setting.
	if err := os.WriteFile(filepath.Join(".git", "entire-checkpoint-sync-remotes.json"), []byte(`{"remotes":["fork"]}`), 0o600); err != nil {
		t.Fatalf("write capture state: %v", err)
	}

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: fork (follows your branch's push destination)") {
		t.Errorf("expected annotated destination line for captured remote, got:\n%s", out)
	}
}

func TestRunStatus_CheckpointSyncFailClosed(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)

	for _, tt := range []struct {
		name          string
		remote        string
		pushurlOnly   bool
		emptyFetchURL bool
		wantReason    string
	}{
		{name: "missing remote", remote: "gone"},
		{name: "pushurl-only remote", remote: "pushonly", pushurlOnly: true, wantReason: "fetch URL"},
		{name: "empty fetch URL", remote: "empty", emptyFetchURL: true, wantReason: "fetch URL"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setupTestRepo(t)
			writeSettings(t, fmt.Sprintf(`{"enabled": true, "strategy_options": {"checkpoint_push_remote": %q}}`, tt.remote))
			if tt.pushurlOnly {
				testutil.RunGit(t, ".", "config", "remote."+tt.remote+".pushurl", "https://example.com/pushonly.git")
			}
			if tt.emptyFetchURL {
				testutil.RunGit(t, ".", "config", "remote."+tt.remote+".url", "")
			}
			testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")

			var stdout bytes.Buffer
			if err := runStatus(context.Background(), &stdout, false, false); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}

			out := stdout.String()
			if !strings.Contains(out, "Checkpoints NOT syncing:") {
				t.Errorf("expected fail-closed warning line, got:\n%s", out)
			}
			if !strings.Contains(out, fmt.Sprintf("%q", tt.remote)) {
				t.Errorf("fail-closed line should name remote %q, got:\n%s", tt.remote, out)
			}
			if tt.wantReason != "" && !strings.Contains(out, tt.wantReason) {
				t.Errorf("fail-closed line should contain %q, got:\n%s", tt.wantReason, out)
			}
			if strings.Contains(out, "Checkpoints sync to:") {
				t.Errorf("fail-closed status must not also print a destination line, got:\n%s", out)
			}
		})
	}
}

// TestRunStatus_CheckpointSyncUnroutableStore: a checkpoint_remote the
// developer owns (local settings) but no URL can be built for is withheld by
// pre-push, so status must say checkpoints are not syncing rather than name
// the elected remote as their destination.
func TestRunStatus_CheckpointSyncUnroutableStore(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true}`)
	writeLocalSettings(t, `{"strategy_options": {"checkpoint_remote": {"provider": "entire", "repo": "org/checkpoints"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/org/repo.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints NOT syncing:") || !strings.Contains(out, `provider "entire"`) {
		t.Errorf("expected not-syncing line naming the provider, got:\n%s", out)
	}
	if strings.Contains(out, "Checkpoints sync to:") {
		t.Errorf("a withheld store must not report a destination, got:\n%s", out)
	}
}

// TestRunStatus_CheckpointSyncCommittedStoreUnderGlobalEnable: in a repository
// on only through global enable, a committed checkpoint_remote owned by the
// repository's own owner passes the ownership gate and is reported as the
// destination, the same as in a repository the developer enabled.
func TestRunStatus_CheckpointSyncCommittedStoreUnderGlobalEnable(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "myorg/app-checkpoints"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/myorg/app.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: dedicated checkpoint remote (myorg/app-checkpoints)") {
		t.Errorf("expected the committed store as destination, got:\n%s", out)
	}
	if strings.Contains(out, "Checkpoints NOT syncing:") || strings.Contains(out, "strategy_options.checkpoint_remote") {
		t.Errorf("the committed store must not be reported as withheld, got:\n%s", out)
	}
}

// TestRunStatus_MalformedCheckpointRemote: a checkpoint_remote whose repo
// would dodge the ownership check is ignored, so checkpoints use origin, and
// status must say so rather than leave the setting silently without effect.
// The value is repository-controlled, so the text form is sanitized.
//
// Not parallel: setupTestRepo changes CWD and isolates process environment.
func TestRunStatus_MalformedCheckpointRemote(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "myorg/../attacker/loot\u001b[2J"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/myorg/app.git")

	var text bytes.Buffer
	if err := runStatus(t.Context(), &text, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	out := text.String()
	if !strings.Contains(out, "Ignoring checkpoint_remote:") || !strings.Contains(out, "myorg/../attacker/loot") {
		t.Errorf("expected a malformed checkpoint_remote warning naming the value, got:\n%s", out)
	}
	if strings.Contains(out, "\x1b[2J") {
		t.Errorf("the repo-controlled value reached the terminal unsanitized:\n%q", out)
	}
	if !strings.Contains(out, "Checkpoints sync to: ") || strings.Contains(out, "dedicated checkpoint remote") {
		t.Errorf("checkpoints must sync to origin, not a dedicated store, got:\n%s", out)
	}

	var js bytes.Buffer
	if err := runStatus(t.Context(), &js, false, true); err != nil {
		t.Fatalf("runStatus(json) error = %v", err)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(js.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var malformed string
	if err := json.Unmarshal(result["checkpoint_remote_malformed"], &malformed); err != nil || !strings.Contains(malformed, "not a valid owner/name path") {
		t.Errorf("missing checkpoint_remote_malformed: %s", js.String())
	}
	if string(result["checkpoint_sync_remote_source"]) == `"dedicated"` {
		t.Errorf("a malformed store must not be reported as dedicated: %s", js.String())
	}
}

// TestRunStatus_MalformedLocalCheckpointRemoteIsWithheld: a malformed
// checkpoint_remote in the developer's own untracked settings.local.json is
// withheld at pre-push, so status must say checkpoints are not syncing rather
// than name the git remote they would have fallen back to.
//
// Not parallel: repository CWD is process-global.
func TestRunStatus_MalformedLocalCheckpointRemoteIsWithheld(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	writeLocalSettings(t, `{"strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "myorg/private-checkpoints/"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/myorg/app.git")

	var text bytes.Buffer
	if err := runStatus(t.Context(), &text, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}
	out := text.String()
	if !strings.Contains(out, "Checkpoints NOT syncing:") || !strings.Contains(out, ".entire/settings.local.json") {
		t.Errorf("expected a withheld warning naming the local file, got:\n%s", out)
	}
	if strings.Contains(out, "Checkpoints sync to: ") || strings.Contains(out, "use the git remote instead") {
		t.Errorf("a withheld store must not be reported as falling back to the git remote, got:\n%s", out)
	}

	// --json agrees with the text: the sync error carries the reason, and the
	// malformed field, which means "falling back", is absent.
	var js bytes.Buffer
	if err := runStatus(t.Context(), &js, false, true); err != nil {
		t.Fatalf("runStatus(json) error = %v", err)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(js.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if _, ok := result["checkpoint_remote_malformed"]; ok {
		t.Errorf("a withheld entry must not be reported as checkpoint_remote_malformed: %s", js.String())
	}
	var syncErr string
	if err := json.Unmarshal(result["checkpoint_sync_error"], &syncErr); err != nil ||
		!strings.Contains(syncErr, "not a valid owner/name path") || !strings.Contains(syncErr, ".entire/settings.local.json") {
		t.Errorf("checkpoint_sync_error must name the reason and the file: %s", js.String())
	}
}

// TestRunStatus_MalformedLocalCheckpointRemoteWithheldOnEveryPath: the
// withheld report does not depend on a push probe against the elected remote,
// so it holds with pushing off and with no remotes, where "checkpoints use the
// git remote instead" would misstate it.
//
// Not parallel: repository CWD is process-global.
func TestRunStatus_MalformedLocalCheckpointRemoteWithheldOnEveryPath(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed string
		addOrigin bool
		wantText  string
	}{
		{name: "push_sessions_off", committed: `{"enabled": true, "strategy_options": {"push_sessions": false}}`, addOrigin: true, wantText: "Checkpoint remote configuration:"},
		{name: "no_remotes", committed: testSettingsEnabled, wantText: "Checkpoints NOT syncing:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGitConfigEnv(t)
			setupTestRepo(t)
			writeSettings(t, tc.committed)
			writeLocalSettings(t, `{"strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "myorg/private-checkpoints/"}}}`)
			if tc.addOrigin {
				testutil.AddRemote(t, ".", originRemoteName, "https://github.com/myorg/app.git")
			}

			var text bytes.Buffer
			if err := runStatus(t.Context(), &text, false, false); err != nil {
				t.Fatalf("runStatus() error = %v", err)
			}
			out := text.String()
			if !strings.Contains(out, tc.wantText) || !strings.Contains(out, ".entire/settings.local.json") {
				t.Errorf("expected %q naming the local file, got:\n%s", tc.wantText, out)
			}
			if strings.Contains(out, "use the git remote instead") {
				t.Errorf("a withheld store must not be reported as falling back to the git remote, got:\n%s", out)
			}

			var js bytes.Buffer
			if err := runStatus(t.Context(), &js, false, true); err != nil {
				t.Fatalf("runStatus(json) error = %v", err)
			}
			var result map[string]json.RawMessage
			if err := json.Unmarshal(js.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if _, ok := result["checkpoint_remote_malformed"]; ok {
				t.Errorf("a withheld entry must not be reported as checkpoint_remote_malformed: %s", js.String())
			}
			var syncErr string
			if err := json.Unmarshal(result["checkpoint_sync_error"], &syncErr); err != nil || !strings.Contains(syncErr, ".entire/settings.local.json") {
				t.Errorf("checkpoint_sync_error must name the file: %s", js.String())
			}
		})
	}
}

func TestRunStatus_CheckpointSyncHiddenWhenNoRemotes(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if strings.Contains(stdout.String(), "Checkpoints sync") || strings.Contains(stdout.String(), "Checkpoints NOT syncing") {
		t.Errorf("no remotes: checkpoint sync lines must be absent, got:\n%s", stdout.String())
	}
}

func TestRunStatus_CheckpointSyncHiddenWhenDisabled(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsDisabled)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	if strings.Contains(stdout.String(), "Checkpoints sync to:") {
		t.Errorf("disabled: checkpoint sync lines must be absent, got:\n%s", stdout.String())
	}
}

func TestRunStatus_CheckpointSyncCounter_GitBranchAhead(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")
	checkpointSyncTestCommit(t, "a.txt", "one")
	second := checkpointSyncTestCommit(t, "b.txt", "two")
	// Local v1 with no origin-tracking ref: every v1 commit counts as unpushed
	// (the deferred-publish reading).
	testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, second)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "2 checkpoints not yet on origin — they sync with your next 'git push origin'") {
		t.Errorf("expected unpushed counter line, got:\n%s", out)
	}
	if strings.Contains(out, "checkpoint list --outgoing") {
		t.Errorf("git-branch: --outgoing is git-refs only, so the counter must not point at it, got:\n%s", out)
	}
}

func TestRunStatus_CheckpointSyncCounterOmitted_WhenSynced(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")
	head := checkpointSyncTestCommit(t, "a.txt", "one")
	testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, head)
	testutil.GitUpdateRef(t, ".", "refs/remotes/origin/"+paths.MetadataBranchName, head)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: origin") {
		t.Errorf("expected destination line, got:\n%s", out)
	}
	if strings.Contains(out, "not yet on") {
		t.Errorf("tracking ref equals local v1: counter must be omitted, got:\n%s", out)
	}
}

func TestRunStatus_CheckpointSyncDedicated_GitBranch_NoCounter(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`)
	// Same owner ("org") as checkpoint_remote and a parseable GitHub URL, so
	// PushURL derivation succeeds locally and dedicated mode is verified.
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/org/repo.git")
	head := checkpointSyncTestCommit(t, "a.txt", "one")
	// A local v1 branch exists, but in dedicated URL mode on the git-branch
	// backend the tracking-ref comparison would permanently read "all
	// unpushed" — the counter must be suppressed.
	testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, head)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: dedicated checkpoint remote (org/checkpoints)") {
		t.Errorf("expected dedicated destination line with repo slug, got:\n%s", out)
	}
	if strings.Contains(out, "not yet") {
		t.Errorf("dedicated + git-branch: counter must be suppressed, got:\n%s", out)
	}
}

func TestRunStatus_CheckpointSyncDedicated_GitRefs_QueueCounter(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}, "checkpoints": {"primary": {"type": "git-refs"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/org/repo.git")
	head := checkpointSyncTestCommit(t, "a.txt", "one")
	testutil.GitUpdateRef(t, ".", "refs/entire/checkpoints/aa/bb0000000001", head)
	testutil.GitUpdateRef(t, ".", "refs/entire/checkpoints/aa/bb0000000002", head)

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	queue := checkpoint.NewPushQueue(filepath.Join(cwd, ".git"))
	if err := queue.EnqueueEntry(checkpoint.PushQueueEntry{Ref: "refs/entire/checkpoints/aa/bb0000000001"}); err != nil {
		t.Fatalf("EnqueueEntry: %v", err)
	}
	if err := queue.EnqueueEntry(checkpoint.PushQueueEntry{Ref: "refs/entire/checkpoints/aa/bb0000000002"}); err != nil {
		t.Fatalf("EnqueueEntry: %v", err)
	}

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, "Checkpoints sync to: dedicated checkpoint remote (org/checkpoints)") {
		t.Errorf("expected dedicated destination line, got:\n%s", out)
	}
	// Dedicated mode has no remote name to phrase the counter around.
	if !strings.Contains(out, "2 checkpoints not yet pushed · see 'entire checkpoint list --outgoing'") {
		t.Errorf("expected queue counter without a remote name, pointing at the listing, got:\n%s", out)
	}
	if strings.Contains(out, "not yet on") {
		t.Errorf("dedicated counter must not name a git remote, got:\n%s", out)
	}
}

func TestRunStatusJSON_CheckpointSync_Elected(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")
	checkpointSyncTestCommit(t, "a.txt", "one")
	second := checkpointSyncTestCommit(t, "b.txt", "two")
	testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, second)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if result.CheckpointSyncRemote != "origin" {
		t.Errorf("checkpoint_sync_remote = %q, want %q", result.CheckpointSyncRemote, "origin")
	}
	if result.CheckpointSyncRemoteSource != "default" {
		t.Errorf("checkpoint_sync_remote_source = %q, want %q", result.CheckpointSyncRemoteSource, "default")
	}
	if result.CheckpointSyncError != "" {
		t.Errorf("checkpoint_sync_error should be empty, got %q", result.CheckpointSyncError)
	}
	if result.UnpushedCheckpoints != 2 {
		t.Errorf("unpushed_checkpoints = %d, want 2", result.UnpushedCheckpoints)
	}
}

func TestRunStatusJSON_CheckpointSync_FailClosed(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_push_remote": "gone"}}`)
	testutil.AddRemote(t, ".", "origin", "https://example.com/origin.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if result.CheckpointSyncRemote != "" {
		t.Errorf("checkpoint_sync_remote should be empty when unresolved, got %q", result.CheckpointSyncRemote)
	}
	if result.CheckpointSyncRemoteSource != "" {
		t.Errorf("checkpoint_sync_remote_source should be empty when unresolved, got %q", result.CheckpointSyncRemoteSource)
	}
	if !strings.Contains(result.CheckpointSyncError, `"gone"`) {
		t.Errorf("checkpoint_sync_error should name the misconfigured remote, got %q", result.CheckpointSyncError)
	}
}

func TestRunStatusJSON_CheckpointSync_Dedicated(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/org/repo.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if result.CheckpointSyncRemote != "org/checkpoints" {
		t.Errorf("checkpoint_sync_remote = %q, want the org/repo slug", result.CheckpointSyncRemote)
	}
	if result.CheckpointSyncRemoteSource != "dedicated" {
		t.Errorf("checkpoint_sync_remote_source = %q, want %q", result.CheckpointSyncRemoteSource, "dedicated")
	}
	if result.UnpushedCheckpoints != 0 {
		t.Errorf("dedicated + git-branch must not report a count, got %d", result.UnpushedCheckpoints)
	}
}

// Dedicated mode is reported only when PushURL derivation succeeds (the same
// condition the pre-push gate's exemption uses). An owner mismatch between the
// elected remote and checkpoint_remote makes derivation fall back, so the next
// push uses normal single-remote sync — status must say so.
func TestRunStatus_CheckpointSyncDedicated_IneligibleFallsBackToElected(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`)
	// Remote owner "other" != checkpoint_remote owner "org": fork detection
	// rejects the dedicated store at push time.
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/other/repo.git")
	checkpointSyncTestCommit(t, "a.txt", "one")
	second := checkpointSyncTestCommit(t, "b.txt", "two")
	testutil.GitUpdateRef(t, ".", "refs/heads/"+paths.MetadataBranchName, second)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, false); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	out := stdout.String()
	if strings.Contains(out, "dedicated") {
		t.Errorf("ineligible derivation must not render dedicated mode, got:\n%s", out)
	}
	if !strings.Contains(out, "Checkpoints sync to: origin") {
		t.Errorf("expected normal elected-remote destination line, got:\n%s", out)
	}
	// The elected-remote counter applies in normal mode (v1 ahead, no
	// tracking ref -> all commits count).
	if !strings.Contains(out, "2 checkpoints not yet on origin") {
		t.Errorf("expected elected-remote counter in fallback mode, got:\n%s", out)
	}
}

func TestRunStatusJSON_CheckpointSync_DedicatedIneligible(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, `{"enabled": true, "strategy_options": {"checkpoint_remote": {"provider": "github", "repo": "org/checkpoints"}}}`)
	testutil.AddRemote(t, ".", originRemoteName, "https://github.com/other/repo.git")

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if result.CheckpointSyncRemote != "origin" {
		t.Errorf("checkpoint_sync_remote = %q, want the elected remote %q", result.CheckpointSyncRemote, "origin")
	}
	if result.CheckpointSyncRemoteSource != "default" {
		t.Errorf("checkpoint_sync_remote_source = %q, want %q (not dedicated)", result.CheckpointSyncRemoteSource, "default")
	}
	if result.CheckpointSyncError != "" {
		t.Errorf("checkpoint_sync_error should be empty, got %q", result.CheckpointSyncError)
	}
}

func TestRunStatusJSON_CheckpointSync_AbsentWhenNoRemotes(t *testing.T) {
	testutil.IsolateGitConfigEnv(t)
	setupTestRepo(t)
	writeSettings(t, testSettingsEnabled)

	var stdout bytes.Buffer
	if err := runStatus(context.Background(), &stdout, false, true); err != nil {
		t.Fatalf("runStatus() error = %v", err)
	}

	var result statusJSON
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if result.CheckpointSyncRemote != "" || result.CheckpointSyncRemoteSource != "" || result.CheckpointSyncError != "" {
		t.Errorf("no remotes: checkpoint sync JSON fields must be absent, got remote=%q source=%q err=%q",
			result.CheckpointSyncRemote, result.CheckpointSyncRemoteSource, result.CheckpointSyncError)
	}
	if strings.Contains(stdout.String(), "checkpoint_sync_remote") {
		t.Errorf("omitempty should drop empty checkpoint sync fields, got: %s", stdout.String())
	}
}

// A user who wrote external_agents into .entire/settings.json sees it there
// and has no other way to learn it is not in effect: discovery just does not
// happen, and the agent simply never appears. Detailed status renders the
// files, so it is where the discrepancy has to be named.
func TestRunStatusDetailed_ReportsRejectedExternalAgents(t *testing.T) { //nolint:paralleltest // t.Chdir
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	entireDir := filepath.Join(dir, ".entire")
	if err := os.MkdirAll(entireDir, 0o755); err != nil {
		t.Fatalf("create .entire: %v", err)
	}
	projectPath := filepath.Join(entireDir, "settings.json")
	if err := os.WriteFile(projectPath, []byte(`{"enabled":true,"external_agents":true}`), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	t.Chdir(dir)

	var out bytes.Buffer
	sty := statusStyles{colorEnabled: false, width: 80}
	if err := runStatusDetailed(t.Context(), &out, sty, projectPath,
		filepath.Join(entireDir, "settings.local.json"), true, false); err != nil {
		t.Fatalf("runStatusDetailed: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "external_agents") {
		t.Errorf("status does not mention external_agents:\n%s", got)
	}
	if !strings.Contains(got, settings.EntireSettingsLocalFile) {
		t.Errorf("status does not name where the setting must live:\n%s", got)
	}
}
