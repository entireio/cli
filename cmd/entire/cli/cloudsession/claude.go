// Package cloudsession recognizes an agent session that runs in a vendor's
// hosted cloud environment, from the variables that environment sets on the
// agent process. It depends on the standard library only.
//
// Everything read here is self-reported by the environment: anyone who can
// set the process env (a committed .claude/settings.json env block, the
// agent itself) can forge it. Treat an Identity as a claim, like a git author,
// never as proof of who ran the session.
package cloudsession

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
)

// Environment variables Claude Code sets in its cloud (claude.ai/code)
// environment. Only the ones read here are named: the account UUID,
// organization UUID and user email in the same env are deliberately never
// read, so they cannot reach checkpoint metadata.
const (
	EnvRemote          = "CLAUDE_CODE_REMOTE"
	EnvRemoteSessionID = "CLAUDE_CODE_REMOTE_SESSION_ID"
	EnvSessionID       = "CLAUDE_CODE_SESSION_ID"
	EnvSessionOwner    = "CLAUDE_CODE_SESSION_OWNER"
)

// ProviderClaudeCodeCloud is the provider recorded for a Claude Code cloud
// session.
const ProviderClaudeCodeCloud = "claude-code-cloud"

// Owner kinds derived from CLAUDE_CODE_SESSION_OWNER.
const (
	OwnerAccount    = "account"
	OwnerBot        = "bot"
	OwnerOrgService = "org_service"
	// OwnerUnknown records that the variable was set but could not be read
	// as exactly one kind, so consumers can tell "unparsed" from "absent".
	OwnerUnknown = "unknown"
)

// maxOwnerBytes bounds CLAUDE_CODE_SESSION_OWNER before it is parsed.
const maxOwnerBytes = 1024

// Errors name the check that failed and never carry an env value, so callers
// may log them.
var (
	ErrNotCloud         = errors.New("not a Claude Code cloud session")
	ErrInvalidSessionID = errors.New("remote session ID missing or malformed")
	ErrOtherSession     = errors.New("remote session belongs to another Claude session")
)

var sessionIDPattern = regexp.MustCompile(`^cse_[A-Za-z0-9]{8,120}$`)

// Identity is the validated cloud identity of one agent session.
type Identity struct {
	Provider  string
	SessionID string
	// OwnerKind is OwnerAccount, OwnerBot, OwnerOrgService, OwnerUnknown, or
	// empty when the environment did not say.
	OwnerKind string
}

// IsClaudeCloud reports whether this process runs in Claude Code's cloud
// environment.
func IsClaudeCloud() bool {
	return isClaudeCloud(os.Getenv)
}

// ClaudeCloudIdentity returns the cloud identity of the Claude Code session
// hookSessionID, read from the process env. It returns an error when the
// process is not in Claude Code's cloud, when the remote session ID is
// malformed, or when the env belongs to another Claude session (a nested
// `claude -p` or a review child inherits its parent's remote session ID).
func ClaudeCloudIdentity(hookSessionID string) (Identity, error) {
	return identityFrom(os.Getenv, hookSessionID)
}

// ValidSessionID reports whether id has the shape of a Claude Code cloud
// session ID. Readers use it before displaying a stored value, which anyone
// who can push checkpoints could have written.
func ValidSessionID(id string) bool {
	return sessionIDPattern.MatchString(id)
}

func isClaudeCloud(getenv func(string) string) bool {
	return getenv(EnvRemote) == "true"
}

func identityFrom(getenv func(string) string, hookSessionID string) (Identity, error) {
	if !isClaudeCloud(getenv) {
		return Identity{}, ErrNotCloud
	}
	remoteID := getenv(EnvRemoteSessionID)
	if !ValidSessionID(remoteID) {
		return Identity{}, ErrInvalidSessionID
	}
	if hookSessionID == "" || getenv(EnvSessionID) != hookSessionID {
		return Identity{}, ErrOtherSession
	}
	return Identity{
		Provider:  ProviderClaudeCodeCloud,
		SessionID: remoteID,
		OwnerKind: ownerKind(getenv(EnvSessionOwner)),
	}, nil
}

// ownerKind derives the owner kind from the booleans in
// CLAUDE_CODE_SESSION_OWNER. The "owner" string is not trusted; only
// {"owner":"account",...} has been observed.
func ownerKind(raw string) string {
	if raw == "" {
		return ""
	}
	if len(raw) > maxOwnerBytes {
		return OwnerUnknown
	}
	var owner struct {
		Account    bool `json:"account"`
		Bot        bool `json:"bot"`
		OrgService bool `json:"org_service"`
	}
	if err := json.Unmarshal([]byte(raw), &owner); err != nil {
		return OwnerUnknown
	}
	kind, count := "", 0
	for _, c := range []struct {
		set  bool
		kind string
	}{{owner.Account, OwnerAccount}, {owner.Bot, OwnerBot}, {owner.OrgService, OwnerOrgService}} {
		if c.set {
			kind = c.kind
			count++
		}
	}
	if count != 1 {
		return OwnerUnknown
	}
	return kind
}
