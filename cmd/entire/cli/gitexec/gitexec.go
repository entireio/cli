// Package gitexec runs the git CLI from inside the codebase. Callers that
// need plain stdout from `git <args>` (e.g. parsing `rev-parse HEAD`
// output) get a shared exec.Command + stderr-capture + error-wrap helper.
package gitexec

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Run runs `git <args>` in repoRoot and returns stdout as a string.
// stderr is captured separately and surfaced in the error wrap on non-zero
// exit. Stdout and stderr are NOT combined — git emits warnings on stderr
// even on successful commands (shallow-clone notices, safe.directory
// advisories, etc.) and merging them would corrupt parsed output (e.g.,
// strconv.Atoi on the result of `rev-list --count` would fail).
func Run(ctx context.Context, repoRoot string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repoRoot
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		stderrTxt := strings.TrimSpace(stderr.String())
		if stderrTxt != "" {
			return "", fmt.Errorf("git %s: %w (stderr: %s)", args[0], err, stderrTxt)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

// HeadSHA returns the current HEAD commit hash as a 40-char hex string.
func HeadSHA(ctx context.Context, repoRoot string) (string, error) {
	out, err := Run(ctx, repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// AppendConfigEnv appends config entries (key, value) as GIT_CONFIG_* env vars.
//
// Existing GIT_CONFIG_KEY_*/GIT_CONFIG_VALUE_* entries are preserved; the new
// ones are appended from the next free index and GIT_CONFIG_COUNT is updated
// accordingly. This keeps caller-injected git config (e.g., safe.directory,
// custom CA settings) intact.
func AppendConfigEnv(baseEnv []string, entries [][2]string) []string {
	if len(entries) == 0 {
		return baseEnv
	}
	existingCount := 0
	for _, e := range baseEnv {
		rest, ok := strings.CutPrefix(e, "GIT_CONFIG_COUNT=")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(rest); err == nil && n > 0 {
			existingCount = n
		}
	}

	// Strip the old GIT_CONFIG_COUNT entry (we'll emit a new one) but keep
	// GIT_CONFIG_KEY_*/GIT_CONFIG_VALUE_* entries in place.
	env := make([]string, 0, len(baseEnv)+1+2*len(entries))
	for _, e := range baseEnv {
		if strings.HasPrefix(e, "GIT_CONFIG_COUNT=") {
			continue
		}
		env = append(env, e)
	}

	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", existingCount+len(entries)))
	for i, entry := range entries {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", existingCount+i, entry[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", existingCount+i, entry[1]),
		)
	}
	return env
}
