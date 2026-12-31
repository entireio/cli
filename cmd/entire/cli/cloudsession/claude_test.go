package cloudsession

import "testing"

// TestIsClaudeCloud sets process env, so it does not run in parallel.
func TestIsClaudeCloud(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "TRUE", want: false},
		{value: "1", want: false},
		{value: "false", want: false},
		{value: "true", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(EnvRemote, tt.value)
			if got := IsClaudeCloud(); got != tt.want {
				t.Fatalf("IsClaudeCloud() with %s=%q = %v, want %v", EnvRemote, tt.value, got, tt.want)
			}
		})
	}
}
