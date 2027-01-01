package agents

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// claudeUnsetEnv are variables Claude Code must not inherit from the test
// runner: CLAUDECODE makes it refuse to start inside a Claude Code session, and
// CLAUDE_CODE_PLUGIN_DIRS would load the developer's own session plugins (it
// adds to --plugin-dir rather than replacing it).
var claudeUnsetEnv = []string{"CLAUDECODE", "CLAUDE_CODE_PLUGIN_DIRS"}

// unsetEnv returns the variables c's Claude Code must not inherit: the plugin
// leg also drops the Entire plugin's own inputs, so a developer's settings for
// the installed plugin cannot point the checkout's plugin at another binary,
// make it install one, or take it for a cloud session.
func (c *Claude) unsetEnv() []string {
	if c.pluginDir == "" {
		return claudeUnsetEnv
	}
	return append(slices.Clone(claudeUnsetEnv), claudePluginInputEnv...)
}

// cleanEnv returns os.Environ() as c's Claude Code should see it: agentEnv's
// harness-only variables removed, plus unsetEnv.
func (c *Claude) cleanEnv() []string {
	return agentEnv(os.Environ(), c.unsetEnv()...)
}

func init() {
	if env := os.Getenv("E2E_AGENT"); env != "" && env != "claude-code" {
		return
	}
	Register(&Claude{})
}

// Claude drives Claude Code. With pluginDir set it is the claude-code-plugin
// runner: Claude Code loads the Entire plugin from pluginDir with --plugin-dir,
// and PrepareRepo turns the repository over to the plugin's capture hooks.
type Claude struct {
	pluginDir string
}

func (c *Claude) Name() string {
	if c.pluginDir != "" {
		return ClaudePluginAgentName
	}
	return "claude-code"
}
func (c *Claude) Binary() string             { return "claude" }
func (c *Claude) EntireAgent() string        { return "claude-code" }
func (c *Claude) PromptPattern() string      { return `❯` }
func (c *Claude) TimeoutMultiplier() float64 { return 1.0 }

func (c *Claude) IsTransientError(out Output, _ error) bool {
	transientPatterns := []string{
		"overloaded",
		"rate limit",
		"529",
		"503",
		"ECONNRESET",
		"ETIMEDOUT",
	}
	for _, p := range transientPatterns {
		if strings.Contains(out.Stderr, p) {
			return true
		}
	}
	return false
}

func (c *Claude) Bootstrap() error {
	// On CI, write a config file so Claude Code uses the API key from the
	// environment instead of trying OAuth/Keychain.
	if os.Getenv("CI") == "" {
		return nil
	}
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("get home dir: %w", err)
	}
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	config := fmt.Sprintf(`{"primaryApiKey":%q,"hasCompletedOnboarding":true}`, apiKey)
	path := filepath.Join(dir, ".claude.json")
	return os.WriteFile(path, []byte(config), 0o644)
}

func (c *Claude) RunPrompt(ctx context.Context, dir string, prompt string, opts ...Option) (Output, error) {
	cfg := &runConfig{Model: "haiku"}
	for _, o := range opts {
		o(cfg)
	}

	ctx, cancel, err := boundPrompt(ctx, 0, cfg)
	if err != nil {
		return Output{}, err
	}
	defer cancel()

	configDir := cfg.Home
	if configDir == "" {
		configDir, err = cleanConfigDir()
		if err != nil {
			return Output{}, fmt.Errorf("create clean config dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(configDir) }()
	}

	env := append(c.cleanEnv(),
		"ACCESSIBLE=1",

		// See https://code.claude.com/docs/en/settings - without this setting Claude was going off and
		// trying to Git-clone its plugin marketplace, which meant calling git commands that could fail
		// due to a user's exotic config (e.g. in paul's case, needing SSH-keychain access granted every
		// time).  That's no good, so for the E2E tests, we tell Claude not to make calls to auto-update
		// itself, clone its plugins, etc.
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"CLAUDE_CONFIG_DIR="+configDir,
	)
	env = append(env, cfg.Env...)

	args := []string{"-p", prompt, "--model", cfg.Model, "--dangerously-skip-permissions"}
	displayArgs := []string{"-p", fmt.Sprintf("%q", prompt), "--model", cfg.Model, "--dangerously-skip-permissions"}
	args = append(args, c.pluginArgs()...)
	displayArgs = append(displayArgs, c.pluginArgs()...)
	if cfg.ResumeSessionID != "" {
		args = append(args, "--resume", cfg.ResumeSessionID)
		displayArgs = append(displayArgs, "--resume", cfg.ResumeSessionID)
	}
	cmd := exec.CommandContext(ctx, c.Binary(), args...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = env
	setupProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	exitCode := 0
	if err != nil {
		exitErr := &exec.ExitError{}
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	return Output{
		Command:  c.Binary() + " " + strings.Join(displayArgs, " "),
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}, err
}

func (c *Claude) NewHome(string) (string, error) { return cleanConfigDir() }

func (c *Claude) HomeEnv(home string) []string { return []string{"CLAUDE_CONFIG_DIR=" + home} }

func (c *Claude) StartSession(ctx context.Context, dir string) (Session, error) {
	if runtime.GOOS == "windows" {
		return nil, nil //nolint:nilnil // nil session signals "not supported" per Agent interface contract
	}
	name := fmt.Sprintf("claude-test-%d", time.Now().UnixNano())

	configDir, err := cleanConfigDir()
	if err != nil {
		return nil, fmt.Errorf("create clean config dir: %w", err)
	}

	envArgs := []string{
		"ACCESSIBLE=1",

		// See https://code.claude.com/docs/en/settings - without this setting Claude was going off and
		// trying to Git-clone its plugin marketplace, which meant calling git commands that could fail
		// due to a user's exotic config (e.g. in paul's case, needing SSH-keychain access granted every
		// time).  That's no good, so for the E2E tests, we tell Claude not to make calls to auto-update
		// itself, clone its plugins, etc.
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"CLAUDE_CONFIG_DIR=" + configDir,
	}

	args := append([]string{"env"}, envArgs...)
	args = append(args, c.Binary(), "--dangerously-skip-permissions")
	args = append(args, c.pluginArgs()...)
	s, err := NewTmuxSession(name, dir, c.unsetEnv(), args[0], args[1:]...)
	if err != nil {
		_ = os.RemoveAll(configDir)
		return nil, err
	}
	s.OnClose(func() { _ = os.RemoveAll(configDir) })

	// Dismiss startup dialogs until we reach the input prompt.
	for range 5 {
		content, err := s.WaitFor(`❯`, 15*time.Second)
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("waiting for startup prompt: %w", err)
		}
		if !claudeStartupIsDialog(content) {
			break
		}
		// Permission and workspace-trust dialogs both default to a negative
		// option, so walk down to the affirmative one before confirming. Only
		// dialogs that offer such a choice get the walk — first-run dialogs
		// like theme selection also say "Enter to confirm" and are answered by
		// their default. Once committed to the walk, bail rather than confirm
		// blind: Enter on the wrong option quits Claude, and that surfaces as
		// the next iteration's "waiting for startup prompt" timeout, which
		// hides the cause.
		if claudeStartupOffersYes(content) {
			for range 3 {
				if claudeStartupSelectionIsYes(content) {
					break
				}
				_ = s.SendKeys("Down")
				time.Sleep(200 * time.Millisecond)
				content = s.Capture()
			}
			if !claudeStartupSelectionIsYes(content) {
				_ = s.Close()
				return nil, fmt.Errorf("startup dialog: affirmative option not reachable, wording may have changed\n%s", content)
			}
		}
		_ = s.SendKeys("Enter")
		time.Sleep(500 * time.Millisecond)
	}
	s.stableAtSend = ""

	return s, nil
}

// claudeStartupIsDialog reports whether the pane shows a startup dialog that
// waits for Enter. Claude Code 2.1.341 lowercased its footer to "enter to
// confirm", so the match ignores case; a case-sensitive match missed the trust
// dialog and sent the test prompt into "No, exit".
func claudeStartupIsDialog(content string) bool {
	return strings.Contains(strings.ToLower(content), "enter to confirm")
}

// claudeStartupOffersYes reports whether the dialog presents an affirmative
// option at all, distinguishing a trust/permission choice from a first-run
// dialog whose default answer is the right one.
func claudeStartupOffersYes(content string) bool {
	return strings.Contains(strings.ToLower(content), "yes")
}

// claudeStartupSelectionIsYes reports whether the highlighted option in a
// startup dialog is the affirmative one. It keys on the affirmative wording
// rather than the negative because both are release-dependent, and only one of
// them is safe to press Enter on: a reworded negative ("No, cancel") read as
// affirmative quits Claude, while a reworded affirmative merely costs another
// Down keypress.
// The dialog renders below whatever it was drawn over, so the last cursor line
// in the pane is its selection; an earlier "❯" belongs to prior content.
func claudeStartupSelectionIsYes(content string) bool {
	selected := ""
	for line := range strings.SplitSeq(content, "\n") {
		if strings.Contains(line, "❯") {
			selected = line
		}
	}
	return strings.Contains(strings.ToLower(selected), "yes")
}

// cleanConfigDir creates an isolated temp directory for CLAUDE_CONFIG_DIR so
// that E2E test runs don't inherit any user settings (CLAUDE.md, skills,
// projects, plugins, etc.).
func cleanConfigDir() (string, error) {
	dst, err := os.MkdirTemp("", "claude-config-*")
	if err != nil {
		return "", err
	}

	if os.Getenv("CI") != "" {
		if home, err := os.UserHomeDir(); err == nil {
			src := filepath.Join(home, ".claude", ".claude.json")
			if _, err := os.Stat(src); err == nil {
				_ = linkFile(src, filepath.Join(dst, ".claude.json"))
			}
		}
	} else {
		_ = os.WriteFile(filepath.Join(dst, ".claude.json"),
			[]byte(`{"hasCompletedOnboarding":true}`), 0o644)
	}

	return dst, nil
}
