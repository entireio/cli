package agent

import (
	"slices"
	"strings"
)

// A client is the app a session ran inside — a GUI or harness that drives an
// agent — as opposed to the agent itself. T3 Code, for example, runs the real
// Claude Code binary through the Claude Agent SDK and Codex through
// `codex app-server`; the agent integrations capture those sessions unchanged,
// and the client records that they came from T3 Code. It never replaces the
// agent: model, tokens and transcript still belong to the agent.
//
// Values are slugs from a fixed allow-list, never raw strings read from the
// environment or a transcript, so they need no redaction and stay low
// cardinality for anything that groups by them.
const (
	ClientT3Code = "t3code"
)

var knownClients = []string{ClientT3Code}

// IsKnownClient reports whether slug is an allow-listed client.
func IsKnownClient(slug string) bool {
	return slices.Contains(knownClients, slug)
}

// EnvClient names the client explicitly. A host app sets it on the agent
// processes it starts; it is inherited by their hooks and git hooks.
const EnvClient = "ENTIRE_CLIENT"

// EnvT3CodeThreadID is set by T3 Code on every agent process it starts (Claude,
// Codex shells, OpenCode, Pi, Copilot, ACP agents) so tools can find their
// thread. Its presence means the session runs inside T3 Code; the value itself
// is never read or stored.
const EnvT3CodeThreadID = "T3CODE_THREAD_ID"

// clientEnvVars is every variable ClientFromEnv reads. Test harnesses clear the
// set so a developer running tests inside a client app does not leak its tag
// into spawned CLIs (see CallerSessionEnvVars for the same concern).
var clientEnvVars = []string{EnvClient, EnvT3CodeThreadID}

// ClientEnvVars returns every variable name client detection reads.
func ClientEnvVars() []string {
	return slices.Clone(clientEnvVars)
}

// ClientFromEnv returns the allow-listed client named in the environment, or
// "" when none is set or the value is not a known client.
//
// Environment is the weaker signal: it is inherited by everything a client
// spawns, including nested agents and terminals, so a per-session signal from
// the agent's own transcript (Event.Client) takes precedence over it.
func ClientFromEnv(getenv func(string) string) string {
	slug := strings.ToLower(strings.TrimSpace(getenv(EnvClient)))
	if IsKnownClient(slug) {
		return slug
	}
	if strings.TrimSpace(getenv(EnvT3CodeThreadID)) != "" {
		return ClientT3Code
	}
	return ""
}
