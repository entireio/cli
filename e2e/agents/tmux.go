package agents

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

// TmuxSession implements Session using tmux for PTY-based interactive agents.
type TmuxSession struct {
	name         string
	stableAtSend string   // stable content snapshot when Send was last called
	rawAtSend    string   // unstripped snapshot from the same moment
	cleanups     []func() // run on Close
}

// OnClose registers a function to run when the session is closed.
func (s *TmuxSession) OnClose(fn func()) {
	s.cleanups = append(s.cleanups, fn)
}

// tmuxForwardedEnv are the variables a tmux session takes from the test
// process rather than from the tmux server, which may have started long before
// this run: PATH, so the freshly built entire is found, and the per-run
// directories and overrides TestMain sets for every entire the run spawns.
// Without them an agent in a developer's long-running tmux server would hand
// its hooks the developer's own ~/.config/entire, token store and checkpoint
// backend.
var tmuxForwardedEnv = []string{
	"PATH",
	"ENTIRE_CONFIG_DIR",
	"ENTIRE_DATA_DIR",
	"XDG_CACHE_HOME",
	"ENTIRE_TOKEN_STORE",
	"ENTIRE_TOKEN_STORE_PATH",
	"ENTIRE_CHECKPOINTS_PRIMARY",
}

// NewTmuxSession creates a new tmux session running the given command in dir.
// unsetEnv lists environment variable names to strip from the session.
//
// The command is wrapped with `env` to propagate tmuxForwardedEnv from the
// current process. tmux sessions inherit the tmux server's environment (not
// the client's), so without this, binaries added to PATH by the test runner
// (e.g., freshly built `entire` and `vogon`) would not be found inside the
// session.
func NewTmuxSession(name string, dir string, unsetEnv []string, command string, args ...string) (*TmuxSession, error) {
	s := &TmuxSession{name: name}

	tmuxArgs := []string{"new-session", "-d", "-s", name, "-c", dir}
	// Build a shell command string using `env` to:
	//   1. Propagate tmuxForwardedEnv from the current process (the tmux server
	//      may have a stale PATH and none of the run's directories)
	//   2. Unset harnessOnlyEnv and the variables listed in unsetEnv
	// All arguments are shell-quoted to prevent injection or splitting.
	// PATH is always forwarded from the current process so that the freshly-built
	// "entire" binary (prepended to PATH by main_test.go) is available inside the
	// tmux session. Without this, tmux inherits the server's environment which may
	// have an older binary (or none at all).
	var parts []string
	parts = append(parts, "env")
	// Options (-u) must precede variable assignments for BSD env on macOS.
	for _, v := range append(slices.Clone(harnessOnlyEnv), unsetEnv...) {
		parts = append(parts, "-u", shellQuote(v))
	}
	for _, name := range tmuxForwardedEnv {
		if v, ok := os.LookupEnv(name); ok {
			parts = append(parts, name+"="+shellQuote(v))
		}
	}
	parts = append(parts, shellQuote(command))
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	tmuxArgs = append(tmuxArgs, strings.Join(parts, " "))

	cmd := exec.Command("tmux", tmuxArgs...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("tmux new-session: %w\n%s", err, out)
	}
	// Keep the pane around after the command exits so we can capture error output.
	setCmd := exec.Command("tmux", "set-option", "-t", name, "remain-on-exit", "on")
	_ = setCmd.Run()
	return s, nil
}

func (s *TmuxSession) Send(input string) error {
	preSendRaw := s.Capture()
	// Send text and Enter separately — TUIs (Claude, droid) can swallow Enter
	// if it arrives before the input handler finishes processing the text.
	// Droid ingests long pasted prompts over several seconds, so wait until
	// the echoed input has fully rendered before submitting.
	if err := s.SendKeys(input); err != nil {
		return err
	}
	settled := s.waitForInputIngested(preSendRaw)

	// Snapshot the post-echo, pre-submit content. WaitFor requires content to
	// change from this snapshot before it can settle, preventing false matches
	// on prompt characters (e.g. ❯) in the echoed input. Taken before Enter so
	// it can never include response output from a fast agent.
	s.stableAtSend = stableContent(settled)
	s.rawAtSend = settled

	// Verify the pane reacted to Enter; a swallowed Enter leaves the prompt
	// sitting unsubmitted in the input box. Retry a couple of times — TUIs
	// treat Enter on an already-submitted (empty) input box as a no-op, and
	// the vogon REPL ignores empty lines.
	preEnter := settled
	for range 3 {
		if err := s.SendKeys("Enter"); err != nil {
			return err
		}
		if s.paneChangedFrom(preEnter, 2*time.Second) {
			break
		}
		preEnter = s.Capture()
	}
	return nil
}

// waitForInputIngested waits until the pane content has changed from preSend
// (the echoed input is visible) and held still for two consecutive polls
// (the TUI's input handler has caught up — droid renders long pastes in
// bursts, so a single quiet interval can fake stability), then returns the
// settled content. Gives up after 15s and returns the last capture.
//
// Compares raw captures: the input box lives in the bottom lines that
// stableContent strips, so stable comparison would be blind to the echo.
func (s *TmuxSession) waitForInputIngested(preSend string) string {
	deadline := time.Now().Add(15 * time.Second)
	last := s.Capture()
	stablePolls := 0
	for time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		current := s.Capture()
		if current != last || current == preSend {
			stablePolls = 0
			last = current
			continue
		}
		stablePolls++
		if stablePolls >= 2 {
			return current
		}
	}
	return last
}

func (s *TmuxSession) paneChangedFrom(prev string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if s.Capture() != prev {
			return true
		}
	}
	return false
}

// SendKeys sends raw tmux key names without appending Enter.
func (s *TmuxSession) SendKeys(keys ...string) error {
	args := append([]string{"send-keys", "-t", s.name}, keys...)
	cmd := exec.Command("tmux", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmux send-keys: %w\n%s", err, out)
	}
	return nil
}

const (
	settleTime   = 2 * time.Second
	pollInterval = 500 * time.Millisecond
)

// stableContent returns the content with the last few lines stripped,
// so that TUI status bar updates don't prevent the settle timer.
func stableContent(content string) string {
	lines := strings.Split(content, "\n")
	if len(lines) > 3 {
		lines = lines[:len(lines)-3]
	}
	return strings.Join(lines, "\n")
}

// paneLines counts the lines in a pane capture. WaitFor compares growth
// rather than raw inequality: the tail lines a capture ends with repaint on
// their own (spinners, clocks, prompt redraws) without adding lines, so only
// growth is evidence of appended output.
func paneLines(content string) int {
	if content == "" {
		return 0
	}
	return strings.Count(content, "\n") + 1
}

func (s *TmuxSession) WaitFor(pattern string, timeout time.Duration) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid pattern: %w", err)
	}

	deadline := time.Now().Add(timeout)
	var matchedAt time.Time
	var lastStable string
	contentChanged := s.stableAtSend == "" // skip change requirement for initial waits

	for time.Now().Before(deadline) {
		content := s.Capture()
		stable := stableContent(content)

		// Bail early if the process has exited and the pattern doesn't match.
		// remain-on-exit keeps the pane alive, so without this check we'd
		// poll a dead pane for the full timeout duration.
		if !re.MatchString(content) {
			if s.IsPaneDead() {
				return content, fmt.Errorf("process exited while waiting for %q\n--- pane content ---\n%s\n--- end pane content ---", pattern, content)
			}
			// Pattern lost — reset
			matchedAt = time.Time{}
			lastStable = ""
			time.Sleep(pollInterval)
			continue
		}

		// Detect content change since Send was called. The stripped compare
		// aliases when a fast agent's entire response fits in the stripped
		// tail (a 2-line echo is identical before and after "Working/Done/>"
		// are appended and stripped), so also accept the raw pane having
		// grown: an unsubmitted echo plus tail-chrome repaints adds no lines.
		// Copilot's custom Send leaves rawAtSend unset; the empty check keeps
		// its exact previous behavior.
		if !contentChanged && (stable != s.stableAtSend || (s.rawAtSend != "" && paneLines(content) > paneLines(s.rawAtSend))) {
			contentChanged = true
		}

		if stable != lastStable {
			// Pattern matches but content is still changing — reset settle timer
			matchedAt = time.Now()
			lastStable = stable
			time.Sleep(pollInterval)
			continue
		}

		// Pattern matches and content hasn't changed since matchedAt.
		// Only settle if content changed at least once after Send
		// (prevents false settle on echoed input before agent starts).
		if contentChanged && time.Since(matchedAt) >= settleTime {
			return content, nil
		}

		time.Sleep(pollInterval)
	}
	content := s.Capture()
	return content, fmt.Errorf("timed out waiting for %q after %s\n--- pane content ---\n%s\n--- end pane content ---", pattern, timeout, content)
}

// IsPaneDead returns true if the process inside the tmux pane has exited.
// This relies on the remain-on-exit option being set (which NewTmuxSession does).
func (s *TmuxSession) IsPaneDead() bool {
	cmd := exec.Command("tmux", "display-message", "-t", s.name, "-p", "#{pane_dead}")
	out, err := cmd.Output()
	if err != nil {
		// If tmux itself fails (e.g. session/pane no longer exists),
		// treat it as dead so WaitFor doesn't poll until timeout.
		return true
	}
	return strings.TrimSpace(string(out)) == "1"
}

func (s *TmuxSession) Capture() string {
	cmd := exec.Command("tmux", "capture-pane", "-t", s.name, "-p")
	out, _ := cmd.Output()
	return strings.TrimRight(string(out), "\n")
}

func (s *TmuxSession) Close() error {
	for _, fn := range s.cleanups {
		fn()
	}
	return s.Terminate()
}

// Quit asks the foreground program to exit the way a user would — by sending
// Ctrl+C — and waits for the process to actually exit. It sends Ctrl+C again
// each poll because some TUIs (Codex among them) treat a single Ctrl+C as
// "cancel the current turn" and need a second press to quit, and that gesture
// is version-dependent. If the process has still not exited by timeout it falls
// back to a hard kill: callers use Quit when they need the process gone (e.g.
// to release a lock it holds) and must not hang on an agent that changed its
// quit keybinding. Like Terminate, it does NOT run the OnClose cleanups, so a
// caller that needs a registered resource torn down owns that itself.
func (s *TmuxSession) Quit(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if s.IsPaneDead() {
			return nil
		}
		if time.Now().After(deadline) {
			return s.Terminate()
		}
		_ = s.SendKeys("C-c")
		time.Sleep(pollInterval)
	}
}

// Terminate kills the tmux session (and the process it runs) WITHOUT running
// the registered OnClose cleanups. Use it when the process must die but a
// resource it registered for teardown — e.g. an isolated HOME that a later
// step in the same test still reads — has to outlive the process. Callers that
// bypass Close this way own the surviving resource's cleanup themselves.
func (s *TmuxSession) Terminate() error {
	cmd := exec.Command("tmux", "kill-session", "-t", s.name)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmux kill-session: %w\n%s", err, out)
	}
	return nil
}

// shellQuote wraps s in single quotes with proper escaping for POSIX shells.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
