package agent

import (
	"slices"
	"testing"
)

func TestClientFromEnv(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		value  string
		thread string
		want   string
	}{
		{name: "unset", value: "", want: ""},
		{name: "t3 thread id", thread: "thread-123", want: ClientT3Code},
		{name: "blank t3 thread id", thread: "  ", want: ""},
		{name: "unknown slug with t3 thread id", value: "my-gui", thread: "thread-123", want: ClientT3Code},
		{name: "known", value: "t3code", want: ClientT3Code},
		{name: "case and space folded", value: "  T3Code ", want: ClientT3Code},
		{name: "unknown slug", value: "my-gui", want: ""},
		{name: "free text", value: "T3 Code", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			getenv := func(name string) string {
				switch name {
				case EnvClient:
					return tt.value
				case EnvT3CodeThreadID:
					return tt.thread
				}
				return ""
			}
			if got := ClientFromEnv(getenv); got != tt.want {
				t.Errorf("ClientFromEnv(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestClientEnvVars_CoversEveryReadVariable(t *testing.T) {
	t.Parallel()

	var read []string
	ClientFromEnv(func(name string) string {
		read = append(read, name)
		return ""
	})
	for _, name := range read {
		if !slices.Contains(ClientEnvVars(), name) {
			t.Errorf("ClientFromEnv reads %s, which ClientEnvVars does not list", name)
		}
	}
}
