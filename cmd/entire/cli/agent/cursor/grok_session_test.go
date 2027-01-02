package cursor

import (
	"context"
	"strings"
	"testing"
)

// Grok 2 runs Cursor's hooks when told to, with Cursor's payloads. Recording
// them would claim a Grok session as Cursor's.
func TestParseHookEvent_IgnoresGrokSessions(t *testing.T) {
	// Captured from Grok 2.0.31, shortened.
	const id = "0ccbb1cc-ebb0-460f-b6b3-a64d34d20570"
	payload := `{"conversation_id":"` + id + `","generation_id":"148bd61c-7b10-4767-9c4c-3c88df5eaac7","session_id":"` + id + `",` +
		`"cursor_version":"headless","transcript_path":"/t.jsonl","prompt":"hi","task":"read it","subagent_id":"5e7da794-9f06-4962-b133-db2762e56b28"}`
	c := &CursorAgent{}

	for name, tt := range map[string]struct {
		env     string
		ignored bool
	}{
		"Grok's session":              {id, true},
		"Cursor":                      {"", false},
		"Cursor started from in Grok": {"01a2c3f7-1042-7683-88c8-2b65edf62297", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(grokSessionEnv, tt.env)
			for _, verb := range c.HookNames() {
				event, err := c.ParseHookEvent(context.Background(), verb, strings.NewReader(payload))
				if err != nil {
					t.Fatalf("%s: %v", verb, err)
				}
				if (event == nil) != tt.ignored {
					t.Errorf("%s: event = %+v, want ignored = %v", verb, event, tt.ignored)
				}
			}
		})
	}
}
