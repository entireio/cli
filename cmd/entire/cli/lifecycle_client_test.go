package cli

import (
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
)

func TestAdoptEventClient(t *testing.T) {
	t.Parallel()

	envClient := func(value string) func(string) string {
		return func(name string) string {
			if name == agent.EnvClient {
				return value
			}
			return ""
		}
	}

	tests := []struct {
		name        string
		existing    string
		eventClient string
		fromSession bool
		env         string
		want        string
	}{
		{name: "nothing known", want: ""},
		{name: "from event", eventClient: agent.ClientT3Code, fromSession: true, want: agent.ClientT3Code},
		{name: "from env", env: "t3code", want: agent.ClientT3Code},
		{name: "unknown env value ignored", env: "some-gui", want: ""},
		{name: "event outranks env", eventClient: agent.ClientT3Code, fromSession: true, env: "bogus", want: agent.ClientT3Code},
		{name: "known non-client originator suppresses env", fromSession: true, env: "t3code", want: ""},
		{name: "first value sticks", existing: agent.ClientT3Code, env: "t3code", want: agent.ClientT3Code},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := &strategy.SessionState{Client: tt.existing}
			adoptEventClient(&agent.Event{Client: tt.eventClient, ClientFromSession: tt.fromSession}, state, envClient(tt.env))
			if state.Client != tt.want {
				t.Errorf("Client = %q, want %q", state.Client, tt.want)
			}
		})
	}
}
