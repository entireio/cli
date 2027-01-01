package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/e2e/agents"
	"github.com/entireio/cli/e2e/entire"
)

const droidRepoSettingsPath = ".factory/settings.json"

const (
	checkpointRefV1 = "entire/checkpoints/v1"
)

// RepoState holds the working state for a single test's cloned repository.
type RepoState struct {
	Agent            agents.Agent
	Dir              string
	ArtifactDir      string
	HeadBefore       string
	CheckpointBefore string
	ConsoleLog       *os.File
	session          agents.Session // interactive session, if started via StartSession
	skipArtifacts    bool           // suppresses artifact capture on scenario restart
}

// SetupRepo creates a fresh git repository in a temporary directory, seeds it
// with an initial commit, and runs `entire enable` for the given agent.
// Artifact capture is registered as a cleanup function.
//
// When E2E_KEEP_REPOS is set, the temporary directory is not cleaned up
// so it can be inspected after the test. A symlink in the artifact dir
// points to the preserved repo.
func SetupRepo(t *testing.T, agent agents.Agent) *RepoState {
	t.Helper()

	keepRepos := os.Getenv("E2E_KEEP_REPOS") != ""

	// Always use os.MkdirTemp instead of t.TempDir(). Go's t.TempDir()
	// creates nested subdirectories (TestName.../001/) whose structure
	// confuses some agents' (e.g. opencode) working-directory resolution.
	//
	// Codex refuses to operate from /tmp (e.g. "Refusing to create helper
	// binaries under temporary dir"), so for codex we place the repo under
	// $HOME/.cache/entire-e2e-repos/ instead.
	root := ""
	if agent.Name() == "codex" {
		cache, cerr := os.UserCacheDir()
		if cerr != nil {
			t.Fatalf("resolve user cache dir: %v", cerr)
		}
		root = filepath.Join(cache, "entire-e2e-repos")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("create e2e repo root %q: %v", root, err)
		}
	}
	dir, err := os.MkdirTemp(root, "e2e-repo-*")
	if err != nil {
		t.Fatalf("create temporary e2e repo under %q: %v", root, err)
	}
	if keepRepos {
		t.Logf("E2E_KEEP_REPOS: repo will be preserved at %s", dir)
	} else {
		t.Cleanup(func() { os.RemoveAll(dir) })
	}

	// Resolve symlinks (macOS: /var -> /private/var) so paths match
	// what agent CLIs see when they resolve their own CWD.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	Git(t, dir, "init")
	Git(t, dir, "config", "user.name", "E2E Test")
	Git(t, dir, "config", "user.email", "e2e@test.local")
	Git(t, dir, "config", "core.pager", "cat")
	Git(t, dir, "config", "core.autocrlf", "true")
	Git(t, dir, "commit", "--allow-empty", "-m", "initial commit")

	// Copilot prompt mode requires repository instructions. Commit the custom
	// agent fixture before Entire starts capture so setup files cannot be
	// attributed to the child under test.
	if agent.Name() == "copilot-cli" {
		agentsDir := filepath.Join(dir, ".github", "agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatalf("create Copilot agent directory: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".github", "copilot-instructions.md"), []byte("# E2E Test\n"), 0o644); err != nil {
			t.Fatalf("write copilot-instructions.md: %v", err)
		}
		agentFile := "---\nname: entire-e2e-subagent\ndescription: Creates the single file delegated by the parent.\ntools: [\"*\"]\n---\nCreate only the requested file and do not delegate further.\n"
		if err := os.WriteFile(filepath.Join(agentsDir, "entire-e2e-subagent.agent.md"), []byte(agentFile), 0o644); err != nil {
			t.Fatalf("write Copilot custom agent: %v", err)
		}
		Git(t, dir, "add", ".github")
		Git(t, dir, "commit", "-m", "Add Copilot E2E agent fixture")
	}

	// External agents need external_agents enabled in settings before enable,
	// so the CLI can discover the agent binary via PATH during DiscoverAndRegister.
	//
	// The grant goes in settings.local.json: it enables execution of
	// entire-agent-* binaries found on $PATH, so the loader honors it only
	// from an untracked local file. Nothing commits this one — the repo has
	// its initial commit already — so it verifies as this clone's own.
	//
	// An empty settings.json goes alongside it, and is load-bearing rather
	// than decorative. `entire enable` picks its target file by asking
	// whether project settings already exist, so a repo carrying only a local
	// file would send enable's own write there too and never create
	// settings.json — which PatchSettings below then cannot find. Creating
	// both keeps the target resolution exactly where it was when this fixture
	// wrote the grant into settings.json.
	if ea, ok := agent.(agents.ExternalAgent); ok && ea.IsExternalAgent() {
		entireDir := filepath.Join(dir, ".entire")
		if err := os.MkdirAll(entireDir, 0o755); err != nil {
			t.Fatalf("create .entire for external agent: %v", err)
		}
		if err := os.WriteFile(filepath.Join(entireDir, "settings.json"),
			[]byte("{}\n"), 0o644); err != nil {
			t.Fatalf("write project settings: %v", err)
		}
		if err := os.WriteFile(filepath.Join(entireDir, "settings.local.json"),
			[]byte("{\"external_agents\": true}\n"), 0o644); err != nil {
			t.Fatalf("write external_agents setting: %v", err)
		}
	}

	entire.Enable(t, dir, agent.EntireAgent())
	if preparer, ok := agent.(agents.RepoPreparer); ok {
		if err := preparer.PrepareRepo(dir); err != nil {
			t.Fatalf("prepare repo for %s: %v", agent.Name(), err)
		}
	}
	// Registered after the repo's own RemoveAll and before artifact capture
	// (t.Cleanup runs last-in first-out), so agent state beside the repo is
	// still there when artifacts are collected and gone when the test ends.
	if cleaner, ok := agent.(agents.RepoCleaner); ok && !keepRepos {
		t.Cleanup(func() {
			if err := cleaner.CleanupRepo(dir); err != nil {
				t.Logf("cleanup agent state for %s: %v", agent.Name(), err)
			}
		})
	}
	if agent.Name() == "factoryai-droid" {
		if err := configureDroidRepoSettings(dir); err != nil {
			t.Fatalf("configure droid repo settings: %v", err)
		}
	}
	// commit_linking keeps its default ("prompt"), as for users: whether a
	// commit links must come from the hook deciding nobody can answer, not from
	// a setting that skips the decision. Every E2E commit is made by an agent or
	// the harness, so a prompt shown is always a failure; see
	// failIfPrompted.
	//
	// Session intent is on by default and asks the agent for an extra echo
	// tool call; off here, so tests see the agent's work alone.
	PatchSettings(t, dir, map[string]any{"log_level": "debug", "disable_session_intent": true})
	t.Cleanup(func() { failIfPrompted(t, dir) })
	verifyRepoAtEnd(t, agent, dir)

	// Agents that need files planted before their first run in a repo get them
	// here — after `entire enable` has written the agent's own config, so a
	// seed can sit alongside it. opencode uses this for its config file and for
	// a pre-built .opencode dependency tree it would otherwise install on the
	// clock; keeping both in the agent is why this is an interface rather than
	// another arm of the name switch above.
	if seeder, ok := agent.(agents.RepoSeeder); ok {
		if err := seeder.SeedRepo(dir); err != nil {
			t.Fatalf("seed repo for %s: %v", agent.Name(), err)
		}
	}

	// Create artifact dir eagerly so console.log is written to disk
	// incrementally. Even if the test is killed by a global timeout,
	// partial output survives.
	artDir := artifactDir(t)
	consoleLog, err := os.Create(filepath.Join(artDir, "console.log"))
	if err != nil {
		t.Fatalf("create console.log: %v", err)
	}

	state := &RepoState{
		Agent:            agent,
		Dir:              dir,
		ArtifactDir:      artDir,
		HeadBefore:       GitOutput(t, dir, "rev-parse", "HEAD"),
		CheckpointBefore: CheckpointState(dir),
		ConsoleLog:       consoleLog,
	}

	t.Cleanup(func() {
		_ = consoleLog.Close()
		if !state.skipArtifacts {
			CaptureArtifacts(t, state)
		}
	})

	return state
}

// verifyRepoAtEnd registers agent's RepoVerifier, if it has one, to check dir
// when the test ends and fail the test on an error.
func verifyRepoAtEnd(t *testing.T, agent agents.Agent, dir string) {
	t.Helper()
	verifier, ok := agent.(agents.RepoVerifier)
	if !ok {
		return
	}
	t.Cleanup(func() {
		if err := verifier.VerifyRepo(dir); err != nil {
			t.Errorf("%s: %v", agent.Name(), err)
		}
	})
}

func checkpointReadRef() string {
	return checkpointRefV1
}

// CurrentCheckpointRef returns the current committed-checkpoint state used for
// advance detection in the active suite mode: the v1 branch hash (git-branch) or
// the per-checkpoint-ref digest (git-refs). Pair it with WaitForCheckpointAdvanceFrom.
func CurrentCheckpointRef(t *testing.T, dir string) string {
	t.Helper()
	if UsingGitRefs() {
		return CheckpointState(dir)
	}
	return GitOutput(t, dir, "rev-parse", checkpointReadRef())
}

// PushCheckpointRefs pushes the committed checkpoint refs to the origin remote.
// Remote-resume tests use this instead of hardcoding v1 branch pushes.
func PushCheckpointRefs(t *testing.T, dir string) {
	t.Helper()

	if UsingGitRefs() {
		Git(t, dir, "push", "origin", checkpointRefPrefix+"*:"+checkpointRefPrefix+"*")
		return
	}
	Git(t, dir, "push", "origin", checkpointRefV1+":"+checkpointRefV1)
}

func configureDroidRepoSettings(repoDir string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("get home dir: %w", err)
	}

	globalSettingsPath := filepath.Join(home, ".factory", "settings.json")
	repoSettingsPath := filepath.Join(repoDir, droidRepoSettingsPath)

	if err := mergeDroidCustomModels(globalSettingsPath, repoSettingsPath); err != nil {
		return err
	}
	if err := ensureGitInfoExcludeContains(repoDir, droidRepoSettingsPath); err != nil {
		return fmt.Errorf("exclude droid settings from git: %w", err)
	}
	return nil
}

func mergeDroidCustomModels(globalSettingsPath, repoSettingsPath string) error {
	globalSettings, err := loadJSONMap(globalSettingsPath, "global droid settings")
	if err != nil {
		return err
	}

	customModels, ok := globalSettings["customModels"]
	if !ok {
		return fmt.Errorf(
			"global droid settings at %s missing customModels; repo-local %s shadows global settings",
			globalSettingsPath,
			repoSettingsPath,
		)
	}

	var models []json.RawMessage
	if err := json.Unmarshal(customModels, &models); err != nil {
		return fmt.Errorf("parse customModels in %s: %w", globalSettingsPath, err)
	}
	if len(models) == 0 {
		return fmt.Errorf("global droid settings at %s has empty customModels", globalSettingsPath)
	}

	repoSettings, err := loadJSONMap(repoSettingsPath, "repo-local droid settings")
	if err != nil {
		return err
	}
	repoSettings["customModels"] = customModels

	// Set the active custom model so interactive mode uses the BYOK model
	// instead of prompting for selection. The value must match the Model
	// field from the customModels entry (not the displayName).
	modelJSON, err := json.Marshal(agents.DefaultDroidModel())
	if err != nil {
		return fmt.Errorf("marshal model setting: %w", err)
	}
	repoSettings["model"] = json.RawMessage(modelJSON)

	// High autonomy prevents Droid from asking for confirmation during
	// interactive E2E tests, which would cause hangs waiting for input.
	repoSettings["autonomyMode"] = json.RawMessage(`"auto-high"`)
	repoSettings["completionSound"] = json.RawMessage(`"off"`)

	out, err := json.MarshalIndent(repoSettings, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal repo-local droid settings: %w", err)
	}
	out = append(out, '\n')

	if err := os.WriteFile(repoSettingsPath, out, 0o600); err != nil {
		return fmt.Errorf("write repo-local droid settings %s: %w", repoSettingsPath, err)
	}
	return nil
}

func loadJSONMap(path, description string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s at %s: %w", description, path, err)
	}

	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse %s at %s: %w", description, path, err)
	}
	if parsed == nil {
		parsed = make(map[string]json.RawMessage)
	}
	return parsed, nil
}

func ensureGitInfoExcludeContains(repoDir, entry string) error {
	excludePath := filepath.Join(repoDir, ".git", "info", "exclude")

	data, err := os.ReadFile(excludePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", excludePath, err)
	}

	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if strings.TrimSpace(line) == entry {
			return nil
		}
	}

	var b strings.Builder
	if len(data) > 0 {
		b.Write(data)
		if data[len(data)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	b.WriteString(entry)
	b.WriteByte('\n')

	if err := os.MkdirAll(filepath.Dir(excludePath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(excludePath), err)
	}
	if err := os.WriteFile(excludePath, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", excludePath, err)
	}
	return nil
}

// ForEachAgent runs fn as a parallel subtest for every registered agent.
// It handles repo setup, concurrency gating, context timeout, and cleanup.
// The timeout is scaled by each agent's TimeoutMultiplier.
//
// If RunPrompt detects a transient API error (e.g. rate limit, token refresh
// failure), it panics with errScenarioRestart. ForEachAgent recovers from the
// panic and restarts the entire scenario with a fresh repository, up to
// maxScenarioRestarts times. This avoids stale CLI session state from the
// failed attempt poisoning the retry.
func ForEachAgent(t *testing.T, timeout time.Duration, fn func(t *testing.T, s *RepoState, ctx context.Context)) {
	t.Helper()
	t.Parallel()
	all := agents.All()
	if len(all) == 0 {
		t.Skip("no agents registered (check E2E_AGENT filter)")
	}
	runForAgents(t, all, timeout, fn)
}

// ForEachNamedAgent runs fn as a parallel subtest for each registered agent
// whose name matches one of the provided names.
func ForEachNamedAgent(t *testing.T, timeout time.Duration, names []string, fn func(t *testing.T, s *RepoState, ctx context.Context)) {
	t.Helper()
	t.Parallel()

	allowed := make(map[string]struct{}, len(names))
	for _, name := range names {
		allowed[name] = struct{}{}
	}

	var selected []agents.Agent
	for _, agent := range agents.All() {
		if _, ok := allowed[agent.Name()]; ok {
			selected = append(selected, agent)
		}
	}
	if len(selected) == 0 {
		t.Skip("no matching agents registered (check E2E_AGENT filter)")
	}

	runForAgents(t, selected, timeout, fn)
}

func runForAgents(t *testing.T, all []agents.Agent, timeout time.Duration, fn func(t *testing.T, s *RepoState, ctx context.Context)) {
	t.Helper()
	for _, agent := range all {
		t.Run(agent.Name(), func(t *testing.T) {
			// Use the global test deadline for slot wait so we don't
			// skip prematurely — only bail if the whole binary is dying.
			slotCtx := context.Background()
			if deadline, ok := t.Deadline(); ok {
				var cancel context.CancelFunc
				slotCtx, cancel = context.WithDeadline(slotCtx, deadline)
				defer cancel()
			}
			if err := agents.AcquireSlot(slotCtx, agent); err != nil {
				t.Fatalf("timed out waiting for agent slot: %v", err)
			}
			defer agents.ReleaseSlot(agent)

			// Per-test timeout starts after slot is acquired, scaled
			// by the agent's multiplier.
			scaled := time.Duration(float64(timeout) * agent.TimeoutMultiplier())

			var prevState *RepoState
			for attempt := range maxScenarioRestarts + 1 {
				s := SetupRepo(t, agent)
				ctx, cancel := context.WithTimeout(context.Background(), scaled)

				// On restart, suppress artifact capture from the previous
				// failed attempt so it doesn't overwrite the final one.
				if prevState != nil {
					prevState.skipArtifacts = true
				}

				restarted := runScenario(t, s, ctx, fn)
				cancel()

				if !restarted {
					return
				}
				prevState = s
				if attempt >= maxScenarioRestarts {
					t.Fatalf("exhausted %d scenario attempts due to transient API errors", maxScenarioRestarts+1)
				}
				t.Logf("transient error, restarting scenario (attempt %d/%d)", attempt+2, maxScenarioRestarts+1)
			}
		})
	}
}

// runScenario runs the test function and recovers from errScenarioRestart
// panics triggered by transient API errors in RunPrompt. Returns true if
// the scenario should be restarted with a fresh repository.
func runScenario(t *testing.T, s *RepoState, ctx context.Context, fn func(t *testing.T, s *RepoState, ctx context.Context)) (restarted bool) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(errScenarioRestart); ok {
				restarted = true
				return
			}
			panic(r) // re-panic for unexpected panics
		}
	}()
	fn(t, s, ctx)
	return false
}

const maxScenarioRestarts = 2 // restart up to 2 times = 3 total attempts

// errScenarioRestart is panicked by RunPrompt when a transient API error is
// detected. ForEachAgent recovers from this panic and restarts the test
// scenario with a fresh repository, avoiding stale CLI state from the failed
// attempt.
type errScenarioRestart struct {
	msg string
}

// RunPrompt runs an agent prompt, logs the command and output to ConsoleLog,
// and returns the result. If the agent reports a transient API error, it
// panics with errScenarioRestart to trigger a full scenario restart in
// ForEachAgent (see runScenario).
func (s *RepoState) RunPrompt(t *testing.T, ctx context.Context, prompt string, opts ...agents.Option) (agents.Output, error) {
	t.Helper()
	out, err := s.Agent.RunPrompt(ctx, s.Dir, prompt, opts...)
	s.logPromptResult(out)

	if err != nil && s.Agent.IsTransientError(out, err) {
		errMsg := fmt.Sprintf("transient API error: %v (stderr: %s)", err, strings.TrimSpace(out.Stderr))
		t.Logf("%s — restarting scenario", errMsg)
		fmt.Fprintf(s.ConsoleLog, "> [transient] %s — restarting scenario\n", errMsg)
		panic(errScenarioRestart{msg: errMsg})
	}

	return out, err
}

func (s *RepoState) logPromptResult(out agents.Output) {
	s.ConsoleLog.WriteString("> " + out.Command + "\n")
	s.ConsoleLog.WriteString("stdout:\n" + out.Stdout + "\n")
	s.ConsoleLog.WriteString("stderr:\n" + out.Stderr + "\n")
}

// Git runs a git command in the repo and logs it to ConsoleLog.
func (s *RepoState) Git(t *testing.T, args ...string) {
	t.Helper()
	s.GitEnv(t, nil, args...)
}

// GitEnv is Git with env added to the command's environment, for a commit
// whose hooks must find the agent's per-run home.
func (s *RepoState) GitEnv(t *testing.T, env []string, args ...string) {
	t.Helper()
	s.ConsoleLog.WriteString("> git " + strings.Join(args, " ") + "\n")
	gitEnv(t, s.Dir, env, args...)
}

// StartSession starts an interactive session and registers it for pane
// capture in artifacts. Returns nil if the agent does not support interactive
// mode. The session is closed automatically during test cleanup.
func (s *RepoState) StartSession(t *testing.T, ctx context.Context) agents.Session {
	t.Helper()
	// Every agent's interactive driver is tmux-backed (agents/tmux.go), and
	// Windows has no tmux. main_test.go's preflight already states that
	// interactive tests are skipped there -- which is why it does not require
	// the tmux binary on Windows -- but nothing enforced it, so the tests ran
	// and every one failed with `exec: "tmux": executable file not found in
	// %PATH%`. Only claude carried a guard of its own, so antigravity and
	// droid, the other two agents on the Windows matrix, hit it.
	//
	// The guard belongs here rather than in each agent: the reason is the
	// platform, not the agent, and one place means the next tmux-driven agent
	// inherits it instead of having to remember.
	if runtime.GOOS == "windows" {
		return nil
	}
	session, err := s.Agent.StartSession(ctx, s.Dir)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if session == nil {
		return nil
	}
	s.session = session
	return session
}

// WaitFor waits for a pattern in the interactive session's pane and logs the
// pane content to ConsoleLog after the wait completes (success or failure).
func (s *RepoState) WaitFor(t *testing.T, session agents.Session, pattern string, timeout time.Duration) {
	t.Helper()
	content, err := session.WaitFor(pattern, timeout)
	fmt.Fprintf(s.ConsoleLog, "> pane after WaitFor(%q):\n%s\n", pattern, content)
	if err != nil {
		t.Fatalf("WaitFor(%q): %v", pattern, err)
	}
}

// IsExternalAgent returns true if the agent implements the ExternalAgent
// interface and reports itself as external.
func (s *RepoState) IsExternalAgent() bool {
	ea, ok := s.Agent.(agents.ExternalAgent)
	return ok && ea.IsExternalAgent()
}

// Send sends input to an interactive session and logs it to ConsoleLog.
// Fails the test on error.
func (s *RepoState) Send(t *testing.T, session agents.Session, input string) {
	t.Helper()
	s.ConsoleLog.WriteString("> send: " + input + "\n")
	if err := session.Send(input); err != nil {
		t.Fatalf("send failed: %v", err)
	}
}

// PatchSettings merges extra keys into .entire/settings.json.
func PatchSettings(t *testing.T, dir string, extra map[string]any) {
	t.Helper()
	path := filepath.Join(dir, ".entire", "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	mergeSettings(settings, extra)
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
}

func mergeSettings(dst, src map[string]any) {
	for k, v := range src {
		srcMap, ok := v.(map[string]any)
		if !ok {
			dst[k] = v
			continue
		}

		if existing, ok := dst[k].(map[string]any); ok {
			mergeSettings(existing, srcMap)
			continue
		}

		dst[k] = cloneSettingsMap(srcMap)
	}
}

func cloneSettingsMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		if child, ok := v.(map[string]any); ok {
			dst[k] = cloneSettingsMap(child)
			continue
		}
		dst[k] = v
	}
	return dst
}

// EmptyDir returns the path to an empty temporary directory, cleaned up when
// the test finishes. Useful as a cross-platform replacement for /dev/null in
// git config paths like core.hooksPath (git on Windows cannot open NUL).
func EmptyDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// Git runs a git command in the given directory and fails the test if it
// returns a non-zero exit code.
func Git(t *testing.T, dir string, args ...string) {
	t.Helper()
	gitEnv(t, dir, nil, args...)
}

func gitEnv(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()

	cmd := execx.NonInteractive(context.Background(), "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// GitOutput runs a git command in the given directory, returns its trimmed
// stdout, and fails the test on error.
func GitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}

	out, err := cmd.Output()
	if err != nil {
		var stderr string
		ee := &exec.ExitError{}
		if errors.As(err, &ee) {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, stderr)
	}

	return strings.TrimSpace(string(out))
}

// NewCheckpointCommits returns the SHAs of checkpoint commits to capture for
// artifacts. Under git-branch these are the commits added to entire/checkpoints/v1
// since setup, oldest first. Under git-refs there is no single advancing branch,
// so it returns the tip commit of each per-checkpoint ref (diagnostic only).
func NewCheckpointCommits(t *testing.T, s *RepoState) []string {
	t.Helper()

	if UsingGitRefs() {
		out := gitOutputSafe(s.Dir, "for-each-ref", "--format=%(objectname)", checkpointRefPrefix)
		if strings.TrimSpace(out) == "" {
			return nil
		}
		return strings.Split(strings.TrimSpace(out), "\n")
	}

	log := GitOutput(t, s.Dir, "log", "--reverse", "--format=%H", s.CheckpointBefore+".."+checkpointReadRef())
	if log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

// CheckpointIDs lists all checkpoint IDs from the tree at the tip of the
// checkpoint branch. It parses the two-level directory structure
// ({prefix}/{suffix}/metadata.json) and returns the concatenated IDs.
func CheckpointIDs(t *testing.T, dir string) []string {
	t.Helper()
	if UsingGitRefs() {
		out := gitOutputSafe(dir, "for-each-ref", "--format=%(refname)", checkpointRefPrefix)
		if strings.TrimSpace(out) == "" {
			return nil
		}
		seen := map[string]bool{}
		var ids []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			// refs/entire/checkpoints/<shard>/<id> — the ID is the last segment.
			parts := strings.Split(strings.TrimSpace(line), "/")
			id := parts[len(parts)-1]
			if id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		return ids
	}
	out := gitOutputSafe(dir, "ls-tree", "-r", "--name-only", checkpointReadRef())
	if out == "" {
		return nil
	}
	seen := map[string]bool{}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		// Match {prefix}/{suffix}/metadata.json (top-level, not session-level)
		parts := strings.Split(line, "/")
		if len(parts) == 3 && parts[2] == "metadata.json" {
			id := parts[0] + parts[1]
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// ReadCheckpointMetadata reads the checkpoint-level metadata.json from the
// tip of the checkpoint branch for the given checkpoint ID.
func ReadCheckpointMetadata(t *testing.T, dir string, checkpointID string) CheckpointMetadata {
	t.Helper()

	blob := checkpointBlobSpec(checkpointID, "metadata.json")

	raw := GitOutput(t, dir, "show", blob)

	var meta CheckpointMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("unmarshal checkpoint metadata from %s: %v", blob, err)
	}

	return meta
}

// ReadSessionMetadata reads a session's metadata.json from the tip of the
// checkpoint branch for the given checkpoint ID and session index.
func ReadSessionMetadata(t *testing.T, dir string, checkpointID string, sessionIndex int) SessionMetadata {
	t.Helper()

	blob := checkpointBlobSpec(checkpointID, fmt.Sprintf("%d/metadata.json", sessionIndex))

	raw := GitOutput(t, dir, "show", blob)

	var meta SessionMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("unmarshal session metadata from %s: %v", blob, err)
	}

	return meta
}

// ReadCheckpointTranscript reads a session's stored transcript, the copy
// `entire resume` restores, for the given checkpoint ID and session index.
func ReadCheckpointTranscript(t *testing.T, dir string, checkpointID string, sessionIndex int) string {
	t.Helper()
	return GitOutput(t, dir, "show", checkpointBlobSpec(checkpointID, fmt.Sprintf("%d/full.jsonl", sessionIndex)))
}

// WaitForSessionMetadata polls until session metadata exists on the checkpoint
// branch for the given checkpoint ID and session index, then returns it.
// This handles the race where the checkpoint branch advances before session
// metadata is fully committed.
func WaitForSessionMetadata(t *testing.T, dir string, checkpointID string, sessionIndex int, timeout time.Duration) SessionMetadata {
	t.Helper()

	blob := checkpointBlobSpec(checkpointID, fmt.Sprintf("%d/metadata.json", sessionIndex))

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw := gitOutputSafe(dir, "show", blob)
		if raw != "" {
			var meta SessionMetadata
			if err := json.Unmarshal([]byte(raw), &meta); err != nil {
				t.Fatalf("unmarshal session metadata from %s: %v", blob, err)
			}
			return meta
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("session metadata %s did not appear within %s", blob, timeout)
	return SessionMetadata{}
}

// SetupBareRemote creates a bare git repo, adds it as "origin", and pushes
// the initial commit. Returns the bare repo path.
func SetupBareRemote(t *testing.T, s *RepoState) string {
	t.Helper()

	var bareDir string
	if os.Getenv("E2E_KEEP_REPOS") != "" {
		var err error
		bareDir, err = os.MkdirTemp("", "e2e-bare-*")
		if err != nil {
			t.Fatalf("create bare remote dir: %v", err)
		}
		t.Logf("E2E_KEEP_REPOS: bare remote will be preserved at %s", bareDir)
	} else {
		bareDir = t.TempDir()
	}

	Git(t, bareDir, "init", "--bare")
	Git(t, s.Dir, "remote", "add", "origin", bareDir)
	Git(t, s.Dir, "push", "-u", "origin", "HEAD")
	return bareDir
}

// GitOutputErr runs a git command and returns (output, error) without
// failing the test. For commands expected to fail.
func GitOutputErr(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// CommitIfDirty stages all changes and creates a commit only when the worktree
// or index is non-empty. This keeps cloned-repo E2E tests robust when
// `entire enable` is already idempotent and produces no repo changes.
func CommitIfDirty(t *testing.T, dir string, message string) {
	t.Helper()

	status, err := GitOutputErr(dir, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status --porcelain failed: %v\n%s", err, status)
	}
	if strings.TrimSpace(status) == "" {
		return
	}

	Git(t, dir, "add", ".")
	Git(t, dir, "commit", "-m", message)
}

// GetCheckpointTrailer extracts the Entire-Checkpoint trailer value from a
// code commit. Returns the trimmed trailer value, or an empty string if the
// trailer is not present.
func GetCheckpointTrailer(t *testing.T, dir string, ref string) string {
	t.Helper()

	return GitOutput(t, dir, "log", "-1", "--format=%(trailers:key=Entire-Checkpoint,valueonly)", ref)
}
