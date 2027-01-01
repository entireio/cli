package grokbot

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/cursor"
)

// The app sets Cursor's chat ID variable, so only one of the two may claim it.
func TestCallerSession_GrokBotIsNotCursor(t *testing.T) {
	cursorAgent, ok := agent.AsCallerSessionIdentifier(cursor.NewCursorAgent())
	require.True(t, ok)
	for inApp, want := range map[string][2]string{"1": {"", chatIDEnvVar}, "": {chatIDEnvVar, ""}} {
		t.Setenv("SAND_AGENT", inApp)
		require.Equal(t, want, [2]string{cursorAgent.CallerSessionEnvVar(), (&Agent{}).CallerSessionEnvVar()})
	}
}

func TestExcerptForCommit_OnlyFromTheChatItself(t *testing.T) {
	t.Setenv("SAND_AGENT", "1")
	t.Setenv(chatIDEnvVar, "another-chat")
	t.Setenv(requestIDEnvVar, "r1")
	_, err := (&Agent{}).ExcerptForCommit(t.Context(), agent.CommitExcerptRequest{SessionID: testChat})
	if Supported() {
		require.ErrorContains(t, err, "from that chat")
	} else {
		require.ErrorContains(t, err, "only on a Mac")
	}
}
