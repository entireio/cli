package cli

import (
	"bytes"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/stretchr/testify/require"
)

// --others leaves a row out only for a caller Entire identified; a guessed
// session must never hide someone else's row.
func TestWithoutCallerSession(t *testing.T) {
	t.Parallel()
	mine := sessionIntentRow{Agent: "claude-code", SessionID: "mine"}
	theirs := sessionIntentRow{Agent: "codex", SessionID: "theirs"}
	both := []sessionIntentRow{mine, theirs}

	tests := []struct {
		name           string
		rows           []sessionIntentRow
		caller         strategy.ResolvedSession
		want           []sessionIntentRow
		wantIdentified bool
	}{
		{
			name:           "identified caller with a row",
			rows:           both,
			caller:         strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionCallerEnv, AgentType: agent.AgentTypeClaudeCode, Tracked: true},
			want:           []sessionIntentRow{theirs},
			wantIdentified: true,
		},
		{
			name:           "identified by ancestry",
			rows:           both,
			caller:         strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionAncestry, Tracked: true},
			want:           []sessionIntentRow{theirs},
			wantIdentified: true,
		},
		{
			name:           "identified caller without a row",
			rows:           []sessionIntentRow{theirs},
			caller:         strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionCallerEnv, Tracked: true},
			want:           []sessionIntentRow{theirs},
			wantIdentified: true,
		},
		{
			name:           "identified untracked caller",
			rows:           both,
			caller:         strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionCallerEnv, AgentType: agent.AgentTypeClaudeCode, Tracked: false},
			want:           []sessionIntentRow{theirs},
			wantIdentified: true,
		},
		{
			name:   "worktree fallback names a guess",
			rows:   both,
			caller: strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionWorktree, Tracked: true},
			want:   both,
		},
		{
			name:   "other worktree fallback names a guess",
			rows:   both,
			caller: strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionOtherWorktree, Tracked: true},
			want:   both,
		},
		{
			name:   "ambiguous caller",
			rows:   both,
			caller: strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionCallerAmbiguous, AgentType: agent.AgentTypeClaudeCode},
			want:   both,
		},
		{
			name:   "no session",
			rows:   both,
			caller: strategy.ResolvedSession{Resolution: strategy.ResolutionNone},
			want:   both,
		},
		{
			name:           "no rows",
			rows:           []sessionIntentRow{},
			caller:         strategy.ResolvedSession{SessionID: "mine", Resolution: strategy.ResolutionCallerEnv, Tracked: true},
			want:           []sessionIntentRow{},
			wantIdentified: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, identified := withoutCallerSession(tt.rows, tt.caller)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantIdentified, identified)
		})
	}
}

func TestWriteSessionIntents_EmptyWording(t *testing.T) {
	t.Parallel()
	t.Run("all sessions", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		writeSessionIntents(&buf, "gh/acme/widgets", nil, false)
		require.Equal(t, "No active session intents in gh/acme/widgets.\n", buf.String())
	})
	t.Run("other sessions", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		writeSessionIntents(&buf, "gh/acme/widgets", nil, true)
		require.Equal(t, "No other active session intents in gh/acme/widgets.\n", buf.String())
	})
}

func TestSessionIntentsHelp_DescribesOthers(t *testing.T) {
	t.Parallel()
	cmd := newSessionIntentsCmd()
	require.Contains(t, cmd.Long, "--others")
	flag := cmd.Flags().Lookup("others")
	require.NotNil(t, flag, "--others flag")
	require.Equal(t, "Leave out the session running this command, when Entire can tell which one it is", flag.Usage)
}
