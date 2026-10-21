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
		env         string
		want        string
		wantChanged bool
	}{
		{name: "nothing known", want: ""},
		{name: "from event", eventClient: agent.ClientT3Code, want: agent.ClientT3Code, wantChanged: true},
		{name: "from env", env: "t3code", want: agent.ClientT3Code, wantChanged: true},
		{name: "unknown env value ignored", env: "some-gui", want: ""},
		{name: "event outranks env", eventClient: agent.ClientT3Code, env: "bogus", want: agent.ClientT3Code, wantChanged: true},
		{name: "first value sticks", existing: agent.ClientT3Code, env: "t3code", want: agent.ClientT3Code},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := &strategy.SessionState{Client: tt.existing}
			changed := adoptEventClient(&agent.Event{Client: tt.eventClient}, state, envClient(tt.env))
			if state.Client != tt.want {
				t.Errorf("Client = %q, want %q", state.Client, tt.want)
			}
			if changed != tt.wantChanged {
				t.Errorf("changed = %v, want %v", changed, tt.wantChanged)
			}
		})
	}
}
