// Package cloudsession recognizes an agent session that runs in a vendor's
// hosted cloud environment, from the variables that environment sets on the
// agent process. It depends on the standard library only.
//
// Everything read here is self-reported by the environment: anyone who can
// set the process env (a committed .claude/settings.json env block, the
// agent itself) can forge it. Treat it as a claim, never as proof of where
// the session ran.
package cloudsession

import "os"

// EnvRemote is set to "true" by Claude Code in its cloud (claude.ai/code)
// environment.
const EnvRemote = "CLAUDE_CODE_REMOTE"

// IsClaudeCloud reports whether this process runs in Claude Code's cloud
// environment.
func IsClaudeCloud() bool {
	return isClaudeCloud(os.Getenv)
}

func isClaudeCloud(getenv func(string) string) bool {
	return getenv(EnvRemote) == "true"
}
