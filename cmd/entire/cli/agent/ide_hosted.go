package agent

// IDEHostedAgent is implemented by agents whose session owner process can be
// an IDE application that also hosts the user's own terminals (Cursor,
// Antigravity). Such an owner being in a commit's process ancestry proves
// nothing about who made the commit: a commit typed in the IDE's terminal has
// the same ancestor. Only the agent's caller-session variable identifies it.
//
// Built-in only, so it has no DeclaredCaps entry.
type IDEHostedAgent interface {
	// OwnerHostsUserTerminals reports whether the agent's owner process may
	// also host terminals the user types in.
	OwnerHostsUserTerminals() bool
}

// AsIDEHostedAgent returns the agent as IDEHostedAgent if it implements it.
func AsIDEHostedAgent(ag Agent) (IDEHostedAgent, bool) {
	return builtinCapability[IDEHostedAgent](ag)
}
