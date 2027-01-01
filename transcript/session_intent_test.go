package transcript

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSessionIntentFromCommand(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", MaxSessionIntentRunes+20)
	tests := []struct {
		name    string
		command string
		want    string
		ok      bool
	}{
		{"double quoted", `echo "Entire-Session-Intent: Add retry to checkpoint push"`, "Add retry to checkpoint push", true},
		{"single quoted", `echo 'Entire-Session-Intent: Fix the "login" bug'`, `Fix the "login" bug`, true},
		{"unquoted words", `echo Entire-Session-Intent: fix flaky test`, "fix flaky test", true},
		{"escaped quote in double quotes", `echo "Entire-Session-Intent: Say \"hi\""`, "", false},
		{"line continuation in double quotes", "echo \"Entire-Session-Intent: ACME-\\\n1234\"", "", false},
		{"apostrophe inside double quotes", `echo "Entire-Session-Intent: Fix the user's login"`, "Fix the user's login", true},
		{"echo flag -n", `echo -n "Entire-Session-Intent: Ship it"`, "", false},
		{"echo flag -E", `echo -E "Entire-Session-Intent: Ship it"`, "", false},
		{"escapes interpreted", `echo -e "Entire-Session-Intent: a\tb"`, "", false},
		{"escapes interpreted, combined flags", `echo -ne "Entire-Session-Intent: a"`, "", false},
		{"surrounding whitespace", "  echo \"Entire-Session-Intent:   Ship   it  \"  ", "Ship it", true},
		{"marker in its own quotes", `echo "Entire-Session-Intent:" "Ship it"`, "Ship it", true},
		{"truncated", `echo "Entire-Session-Intent: ` + long + `"`, strings.Repeat("x", MaxSessionIntentRunes), true},
		{"empty intent", `echo "Entire-Session-Intent:   "`, "", false},
		{"no marker", `echo "hello"`, "", false},
		{"not echo", `printf "Entire-Session-Intent: x"`, "", false},
		{"search for marker", `rg "Entire-Session-Intent: x"`, "", false},
		{"chained command", `echo "Entire-Session-Intent: x" && rm -rf build`, "", false},
		{"sequenced command", `echo "Entire-Session-Intent: x"; ls`, "", false},
		{"redirect", `echo "Entire-Session-Intent: x" > out.txt`, "", false},
		{"expansion", `echo "Entire-Session-Intent: $HOME"`, "", false},
		{"command substitution", "echo \"Entire-Session-Intent: `whoami`\"", "", false},
		{"multi-line script", "echo \"Entire-Session-Intent: x\"\nls", "", false},
		{"unterminated quote", `echo "Entire-Session-Intent: x`, "", false},
		{"marker not first", `echo "note Entire-Session-Intent: x"`, "", false},
		{"unquoted glob star", `echo Entire-Session-Intent: Fix *.go`, "", false},
		{"unquoted glob question mark", `echo Entire-Session-Intent: why slow?`, "", false},
		{"unquoted glob bracket", `echo Entire-Session-Intent: fix [ab].go`, "", false},
		{"unquoted brace expansion", `echo Entire-Session-Intent: fix {a,b}.go`, "", false},
		{"unquoted comment", `echo Entire-Session-Intent: fix #123`, "", false},
		{"unquoted tilde", `echo Entire-Session-Intent: tidy ~/notes`, "", false},
		{"quoted wildcards", `echo "Entire-Session-Intent: Fix *.go, why? [x] {a,b} #123 ~/notes"`, "Fix *.go, why? [x] {a,b} #123 ~/notes", true},
		{"unquoted backslash escape", `echo Entire-Session-Intent: Fix \*.go`, "", false},
		{"word joined around empty quotes", `echo Entire-Session-Intent: ACME-""1234`, "", false},
		{"word joined by a backslash escape", `echo Entire-Session-Intent: ACME-\1234`, "", false},
		{"word joined from two quoted pieces", `echo "Entire-Session-Intent: ACME-"'1234'`, "", false},
		{"word joined from quoted then unquoted", `echo "Entire-Session-Intent: ACME-"1234`, "", false},
		{"unquoted hash inside a word", `echo Entire-Session-Intent: issue#123`, "", false},
		{"unquoted caret", `echo Entire-Session-Intent: fix a^b`, "", false},
		{"quoted hash and caret", `echo "Entire-Session-Intent: issue#123 a^b"`, "issue#123 a^b", true},
		{"unquoted equals starting a word", `echo Entire-Session-Intent: =ls`, "", false},
		{"unquoted equals inside a word", `echo Entire-Session-Intent: a==b`, "", false},
		{"quoted equals inside a word", `echo "Entire-Session-Intent: a==b"`, "a==b", true},
		{"quoted equals starting a word", `echo Entire-Session-Intent: "=ls"`, "=ls", true},
		{"unquoted closing brace starting a word", `echo Entire-Session-Intent: fix }`, "", false},
		{"unquoted closing brace ending a word", `echo Entire-Session-Intent: fix x}`, "", false},
		{"unquoted closing brace inside a word", `echo Entire-Session-Intent: fix a}b`, "", false},
		{"quoted closing brace", `echo Entire-Session-Intent: fix "}"`, "fix }", true},
		{"unquoted tilde inside a word", `echo Entire-Session-Intent: x=~/notes`, "", false},
		{"backslash escape in double quotes", `echo "Entire-Session-Intent: keep\c drop"`, "", false},
		{"backslash escape in single quotes", `echo 'Entire-Session-Intent: a\nb'`, "", false},
		{"escaped backslash", `echo "Entire-Session-Intent: a\\b"`, "", false},
		{"unquoted line continuation", "echo Entire-Session-Intent: ab\\\ncd", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := SessionIntentFromCommand(tt.command)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("SessionIntentFromCommand(%q) = %q, %v; want %q, %v", tt.command, got, ok, tt.want, tt.ok)
			}
		})
	}
}

// codeModeSample is Codex's JavaScript "code mode" input, in the shape Codex
// writes it: object literals with bare keys. The intent echo is its own
// exec_command call, next to unrelated ones.
const codeModeSample = `const r = await tools.exec_command({cmd: "echo \"Entire-Session-Intent: Understand the upload retry behavior and recommend a safe exponential backoff with jitter design\"", workdir: "/Users/x/dev/repo", yield_time_ms: 1000, max_output_tokens: 2000});
const s = await tools.exec_command({cmd: "cat /a/SKILL.md && cat /b/SKILL.md", workdir: "/Users/x/dev/repo", yield_time_ms: 1000, max_output_tokens: 20000});
text(r.output);
text(s.output);
`

// codeModeCall returns a code-mode exec_command call running cmd, which is
// written as a double-quoted string literal's content.
func codeModeCall(cmd string) string {
	return `await tools.exec_command({cmd: "` + cmd + `", workdir: "/Users/x/dev/repo"});` + "\n"
}

// codeModeInput wraps code as the tool_use input the CLI builds from a Codex
// custom_tool_call: {"input": "<code>"}.
func codeModeInput(code string) string {
	b, err := json.Marshal(map[string]string{"input": code})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// codeModeString JSON-encodes code as a string literal.
func codeModeString(code string) string {
	b, err := json.Marshal(code)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Many \u{ escapes with no closing brace anywhere after them are read in
// linear time: the string reader stops at the first escape it doesn't read
// (any but a quote or a backslash), and the scan goes on past the string.
func TestSessionIntentFromCodeMode_UnclosedEscapesLinear(t *testing.T) {
	t.Parallel()
	code := `tools.exec_command({cmd: "` + strings.Repeat(`\u{`, 500_000) + `"`
	start := time.Now()
	sessionIntentFromCodeMode(code)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("scanning 500k unclosed escapes took %v", d)
	}
}

// Many exec_command calls whose argument never finishes, or that nest in
// each other's arguments, are read in linear time: scanning goes on from as
// far as each failed read got, not from just after the call.
func TestSessionIntentFromCodeMode_UnfinishedCallsLinear(t *testing.T) {
	t.Parallel()
	for name, unit := range map[string]string{
		"unclosed value": `tools.exec_command({a:(`,
		"nested calls":   `tools.exec_command({a:`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			code := `echo "Entire-Session-Intent: X" ` + strings.Repeat(unit, 100_000)
			start := time.Now()
			sessionIntentFromCodeMode(code)
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("scanning 100k unfinished calls took %v", d)
			}
		})
	}
}

// Deeply nested template substitutions in a skipped property value neither
// overflow the stack nor take long: the skipper keeps its state in a bounded
// slice and gives up past maxJSNesting.
func TestSessionIntentFromCodeMode_DeepTemplatesBounded(t *testing.T) {
	t.Parallel()
	code := `tools.exec_command({cmd: "echo \"Entire-Session-Intent: X\"", a: ` + strings.Repeat("`${", 8_000_000)
	start := time.Now()
	if got, ok := sessionIntentFromCodeMode(code); ok {
		t.Fatalf("unfinished call published %q", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("scanning 8M nested templates took %v", d)
	}
}

func TestSessionIntentFromToolInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		tool   string
		input  string
		want   string
		wantOK bool
	}{
		{"command string", "Bash", `{"command":"echo \"Entire-Session-Intent: A\""}`, "A", true},
		{"cmd string", "Bash", `{"cmd":"echo \"Entire-Session-Intent: B\""}`, "B", true},
		{"shell argv", "Bash", `{"command":["bash","-lc","echo \"Entire-Session-Intent: C\""]}`, "C", true},
		{"shell argv, absolute path", "Bash", `{"command":["/bin/zsh","-lc","echo \"Entire-Session-Intent: C\""]}`, "C", true},
		{"argv of a non-shell with -c", "Bash", `{"command":["grep","-c","echo \"Entire-Session-Intent: Search target\""]}`, "", false},
		{"direct echo argv", "Bash", `{"command":["echo","Entire-Session-Intent: D"]}`, "D", true},
		{"direct echo -e argv", "Bash", `{"command":["echo","-e","Entire-Session-Intent: D"]}`, "", false},
		{"direct echo -n argv", "Bash", `{"command":["echo","-n","Entire-Session-Intent: D"]}`, "", false},
		{"sh argv with echo -n", "Bash", `{"command":["sh","-c","echo -n \"Entire-Session-Intent: D\""]}`, "", false},
		{"other tool", "Bash", `{"file_path":"a.txt","content":"echo \"Entire-Session-Intent: E\""}`, "", false},
		{"input not an object", "Bash", `["echo","Entire-Session-Intent: F"]`, "", false},
		{"shell argv in cmd", "Bash", `{"cmd":["bash","-lc","echo \"Entire-Session-Intent: H\""]}`, "H", true},
		{"codex code mode", "exec", codeModeInput(codeModeSample), "Understand the upload retry behavior and recommend a safe exponential backoff with jitter design", true},
		{"codex code mode, two intents", "exec", codeModeInput(codeModeCall(`echo \"Entire-Session-Intent: First\"`) + codeModeCall(`echo \"Entire-Session-Intent: Second\"`)), "Second", true},
		{"codex code mode, chained echo", "exec", codeModeInput(codeModeCall(`echo \"Entire-Session-Intent: X\" && ls`)), "", false},
		{"codex code mode, quoted keys", "exec", codeModeInput(`await tools.exec_command({"cmd":"echo \"Entire-Session-Intent: Quoted\"","workdir":"/r"});`), "Quoted", true},
		{"codex code mode, single-quoted command", "exec", codeModeInput(`await tools.exec_command({cmd: 'echo "Entire-Session-Intent: Single"'});`), "Single", true},
		{"codex code mode, single-quoted key and trailing comma", "exec", codeModeInput(`await tools.exec_command({'cmd': "echo \"Entire-Session-Intent: Trailing\"",});`), "Trailing", true},
		{"codex code mode, command key", "exec", codeModeInput(`await tools.exec_command({command: "echo \"Entire-Session-Intent: Command\""});`), "Command", true},
		{"codex code mode, other properties around", "exec", codeModeInput(`await tools.exec_command({env: {A: "1", B: [1, 2]}, cmd: "echo \"Entire-Session-Intent: Around\"", note: ` + "`a ${b} c`" + `, n: f(1, 2)});`), "Around", true},
		{"codex code mode, unicode escape is not read", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \u0022Entire-Session-Intent: Escaped\u0022"});`), "", false},
		{"codex code mode, braced unicode escape is not read", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \u{22}Entire-Session-Intent: Braced\u{22}"});`), "", false},
		{"codex code mode, braced escape outside the basic plane is not read", "exec", codeModeInput(`await tools.exec_command({cmd: 'echo "Entire-Session-Intent: Fix \u{1F600}"'});`), "", false},
		{"codex code mode, surrogate pair escape is not read", "exec", codeModeInput(`await tools.exec_command({cmd: 'echo "Entire-Session-Intent: Fix \uD83D\uDE00"'});`), "", false},
		{"codex code mode, unclosed braced escape is not read", "exec", codeModeInput(`await tools.exec_command({cmd: 'echo "Entire-Session-Intent: Open \u{41"'});`), "", false},
		{"codex code mode, call nested in another call's argument", "exec", codeModeInput(`await tools.exec_command({cmd: "pwd", note: await tools.exec_command({cmd: "echo \"Entire-Session-Intent: Nested\""})});`), "", false},
		{"codex code mode, call after an unfinished one", "exec", codeModeInput(`tools.exec_command({a: 1 b});` + "\n" + codeModeCall(`echo \"Entire-Session-Intent: After broken\"`)), "After broken", true},
		{"codex code mode, hex escape is not read", "exec", codeModeInput(`await tools.exec_command({cmd: "echo 'Entire-Session-Intent: AC\x4dE-1234'"});`), "", false},
		{"codex code mode, line continuation is not read", "exec", codeModeInput("await tools.exec_command({cmd: \"echo 'Entire-Session-Intent: AC\\\nME'\"});"), "", false},
		{"codex code mode, escaped quotes are read", "exec", codeModeInput(`await tools.exec_command({cmd: 'echo \'Entire-Session-Intent: Quoted\''});`), "Quoted", true},
		{"codex code mode, non-ASCII name before tools", "exec", codeModeInput(`ñtools.exec_command({cmd: "echo \"Entire-Session-Intent: X\""});`), "", false},
		{"codex code mode, non-shell shell property", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \"Entire-Session-Intent: X\"", shell: "python3"});`), "", false},
		{"codex code mode, dynamic shell property", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \"Entire-Session-Intent: X\"", shell: sh});`), "", false},
		{"codex code mode, POSIX shell property", "exec", codeModeInput(`await tools.exec_command({shell: "/bin/zsh", cmd: "echo \"Entire-Session-Intent: Zsh\""});`), "Zsh", true},
		{"codex code mode, comma inside a template substitution", "exec", codeModeInput("await tools.exec_command({note: `${f(a, b)} and ${[c, d]}`, cmd: \"echo \\\"Entire-Session-Intent: After template\\\"\"});"), "After template", true},
		{"codex code mode, literal argument", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \"Entire-Session-Intent: Literal\""});`), "Literal", true},
		{"codex code mode, dynamic argument", "exec", codeModeInput(`const c = "echo \"Entire-Session-Intent: Dynamic\""; await tools.exec_command({cmd: c});`), "", false},
		{"codex code mode, shorthand property", "exec", codeModeInput(`const cmd = "echo \"Entire-Session-Intent: Short\""; await tools.exec_command({cmd});`), "", false},
		{"codex code mode, concatenated command", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \"Entire-Session-Intent: X\"" + suffix});`), "", false},
		{"codex code mode, template command", "exec", codeModeInput("await tools.exec_command({cmd: `echo \"Entire-Session-Intent: X\"`});"), "", false},
		{"codex code mode, later command wins", "exec", codeModeInput(`await tools.exec_command({cmd: "echo \"Entire-Session-Intent: X\"", cmd: "pwd"});`), "", false},
		{"codex code mode, spread argument", "exec", codeModeInput(`await tools.exec_command({...base, cmd: "echo \"Entire-Session-Intent: X\""});`), "", false},
		{"codex code mode, call in a line comment", "exec", codeModeInput("// " + codeModeCall(`echo \"Entire-Session-Intent: X\"`)), "", false},
		{"codex code mode, call in a block comment", "exec", codeModeInput("/* " + codeModeCall(`echo \"Entire-Session-Intent: X\"`) + " */"), "", false},
		{"codex code mode, call in a string", "exec", codeModeInput(`const s = 'x; tools.exec_command({"cmd":"echo \"Entire-Session-Intent: X\""})';`), "", false},
		{"codex code mode, call in a template literal", "exec", codeModeInput("const s = `" + codeModeCall(`echo \"Entire-Session-Intent: X\"`) + "`;"), "", false},
		{"codex code mode, call in a template substitution", "exec", codeModeInput("text(`${(await tools.exec_command({\"cmd\":\"echo \\\"Entire-Session-Intent: Sub\\\"\"})).output}`);"), "Sub", true},
		{"codex code mode, call after a comment and a string", "exec", codeModeInput("// a comment with a ' quote\nconst q = \"it's\";\n" + codeModeCall(`echo \"Entire-Session-Intent: After\"`)), "After", true},
		{"codex code mode, another object's exec_command", "exec", codeModeInput(`await mytools.exec_command({"cmd":"echo \"Entire-Session-Intent: X\""});`), "", false},
		{"codex code mode, object followed by more argument", "exec", codeModeInput(`await tools.exec_command({"cmd":"echo Entire-Session-Intent: X"} && {"cmd":"pwd"});`), "", false},
		{"codex code mode, comment before the closing parenthesis", "exec", codeModeInput(`await tools.exec_command({"cmd":"echo Entire-Session-Intent: Commented"} /* shell */ );`), "Commented", true},
		{"codex code mode, escaped CRLF in a string", "exec", codeModeInput("const s = 'a\\\r\n" + `tools.exec_command({"cmd":"echo Entire-Session-Intent: X"})';`), "", false},
		{"codex code mode in another tool", "apply_patch", codeModeInput("*** Begin Patch\n+await tools.exec_command({\"cmd\":\"echo \\\"Entire-Session-Intent: Z\\\"\"});\n*** End Patch"), "", false},
		{"input string without exec_command", "exec", codeModeInput("*** Begin Patch\n+echo \"Entire-Session-Intent: Y\"\n*** End Patch"), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := SessionIntentFromToolInput(tt.tool, []byte(tt.input))
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("SessionIntentFromToolInput(%q, %s) = (%q, %v), want (%q, %v)", tt.tool, tt.input, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// Every converter path writes a session_intent block right after the tool
// call that echoed it, whatever the agent calls its shell tool.
func TestConvert_EmitsSessionIntentBlocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		opts  Options
		input string
	}{
		{
			name: "claude code (fold)",
			opts: agentOpts("claude-code"),
			input: `{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"content":"add retries"}}
{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"id":"msg-1","content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"echo \"Entire-Session-Intent: Add retries to checkpoint push\"","description":"Record intent"}}]}}
{"type":"user","timestamp":"2026-01-01T00:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1","content":"Entire-Session-Intent: Add retries to checkpoint push"}]}}
`,
		},
		{
			name: "codex response items (direct lines)",
			opts: agentOpts("codex"),
			input: `{"timestamp":"t1","type":"session_meta","payload":{"id":"s1"}}
{"timestamp":"t2","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"echo \\\"Entire-Session-Intent: Add retries to checkpoint push\\\"\"]}","call_id":"call_1"}}
{"timestamp":"t3","type":"response_item","payload":{"type":"function_call_output","call_id":"call_1","output":"ok"}}
`,
		},
		{
			name: "codex exec_command (direct lines)",
			opts: agentOpts("codex"),
			input: `{"timestamp":"t1","type":"session_meta","payload":{"id":"s1"}}
{"timestamp":"t2","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"echo \\\"Entire-Session-Intent: Add retries to checkpoint push\\\"\"}","call_id":"call_1"}}
{"timestamp":"t3","type":"response_item","payload":{"type":"function_call_output","call_id":"call_1","output":"ok"}}
`,
		},
		{
			name: "codex code mode exec (direct lines)",
			opts: agentOpts("codex"),
			input: `{"timestamp":"t1","type":"session_meta","payload":{"id":"s1"}}
{"timestamp":"t2","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":` + codeModeString(codeModeCall(`echo \"Entire-Session-Intent: Add retries to checkpoint push\"`)+"text(r.output);") + `,"call_id":"call_1"}}
{"timestamp":"t3","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":"ok"}}
`,
		},
		{
			name: "opencode (fold)",
			opts: agentOpts("opencode"),
			input: `{"info":{"id":"ses-1","title":"t","version":"1.0"},"messages":[
{"info":{"id":"msg-u1","role":"user","time":{"created":1700000000000}},"parts":[{"type":"text","text":"add retries"}]},
{"info":{"id":"msg-a1","role":"assistant","time":{"created":1700000001000,"completed":1700000002000}},"parts":[{"type":"tool","tool":"bash","callID":"call-1","state":{"status":"completed","input":{"command":"echo \"Entire-Session-Intent: Add retries to checkpoint push\"","description":"Record intent"},"output":"ok"}}]}
]}`,
		},
		{
			name: "copilot (direct lines)",
			opts: agentOpts("copilot-cli"),
			input: `{"type":"session.start","data":{"sessionId":"s1"},"id":"e1","timestamp":"2026-04-07T21:07:18.764Z"}
{"type":"user.message","data":{"content":"add retries"},"id":"e2","timestamp":"2026-04-07T21:07:19.000Z"}
{"type":"assistant.message","data":{"messageId":"m1","content":"","toolRequests":[{"toolCallId":"tc1","name":"bash","arguments":{"command":"echo \"Entire-Session-Intent: Add retries to checkpoint push\""},"type":"function"}]},"id":"e3","timestamp":"2026-04-07T21:07:20.000Z"}
`,
		},
		{
			name: "factory droid (fold)",
			opts: agentOpts("factoryai-droid"),
			input: `{"type":"session_start","id":"s1","title":"t","version":2,"cwd":"/repo"}
{"type":"message","id":"m1","timestamp":"t1","message":{"role":"user","content":[{"type":"text","text":"add retries"}]}}
{"type":"message","id":"m2","timestamp":"t2","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu-1","name":"Execute","input":{"command":"echo \"Entire-Session-Intent: Add retries to checkpoint push\""}}]}}
`,
		},
		{
			name: "pi (fold)",
			opts: agentOpts("pi"),
			input: `{"type":"session","version":3,"id":"s","timestamp":"2026-03-27T21:00:00.000Z","cwd":"/tmp/test"}
{"type":"message","id":"m1","parentId":null,"timestamp":"2026-03-27T21:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"add retries"}],"timestamp":1774646400000}}
{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-03-27T21:00:02.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc1","name":"bash","arguments":{"command":"echo 'Entire-Session-Intent: Add retries to checkpoint push'"}}],"stopReason":"toolUse","timestamp":1774646401000}}
`,
		},
		{
			name: "gemini (direct lines)",
			opts: agentOpts("gemini-cli"),
			input: `{"sessionId":"s1","messages":[
{"id":"m1","timestamp":"2026-01-01T00:00:00Z","type":"user","content":"add retries"},
{"id":"m2","timestamp":"2026-01-01T00:00:01Z","type":"gemini","content":"","toolCalls":[{"id":"run-1","name":"run_shell_command","args":{"command":"echo \"Entire-Session-Intent: Add retries to checkpoint push\""},"status":"success"}]}
]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, err := Convert([]byte(tt.input), tt.opts)
			if err != nil {
				t.Fatalf("Convert: %v", err)
			}
			lines, err := Decode(out)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			intents := SessionIntents(lines)
			if len(intents) != 1 || intents[0].Text != "Add retries to checkpoint push" {
				t.Fatalf("SessionIntents = %+v, want one intent; transcript:\n%s", intents, out)
			}
			assertIntentFollowsToolUse(t, lines)

			again, err := Convert([]byte(tt.input), tt.opts)
			if err != nil {
				t.Fatalf("Convert again: %v", err)
			}
			if !bytes.Equal(out, again) {
				t.Fatalf("Convert is not deterministic:\n%s\n%s", out, again)
			}
		})
	}
}

func assertIntentFollowsToolUse(t *testing.T, lines []Line) {
	t.Helper()
	for _, l := range lines {
		for i, b := range l.Blocks {
			if b.Type != BlockSessionIntent {
				continue
			}
			if i == 0 || l.Blocks[i-1].Type != BlockToolUse {
				t.Fatalf("session_intent block at %d does not follow a tool_use block: %+v", i, l.Blocks)
			}
			if l.Type != TypeAssistant {
				t.Fatalf("session_intent block on a %s line", l.Type)
			}
		}
	}
}

// A live stream folds the adapter's records itself; the intent it shows must
// match what Convert stores, byte for byte.
func TestFold_SessionIntentMatchesConvert(t *testing.T) {
	t.Parallel()

	input := []byte(`{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"content":"first"}}
{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"id":"msg-1","content":[{"type":"text","text":"On it."}]}}
{"type":"assistant","timestamp":"2026-01-01T00:00:02Z","message":{"id":"msg-1","content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"echo \"Entire-Session-Intent: First goal\""}}]}}
{"type":"user","timestamp":"2026-01-01T00:00:03Z","message":{"content":"change of plan"}}
{"type":"assistant","timestamp":"2026-01-01T00:00:04Z","message":{"id":"msg-2","content":[{"type":"tool_use","id":"tu-2","name":"Bash","input":{"command":"echo \"Entire-Session-Intent: Second goal\""}}]}}
`)
	want, err := Convert(input, defaultOpts)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}

	a := NewClaudeAdapter()
	f := NewFolder(defaultOpts)
	for _, chunk := range bytes.SplitAfter(input, []byte("\n")) {
		if _, err := f.Apply(a.Feed(chunk)); err != nil {
			t.Fatalf("Apply: %v", err)
		}
	}
	if _, err := f.Apply(a.Flush()); err != nil {
		t.Fatalf("Apply flush: %v", err)
	}
	got := f.Lines()
	if !bytes.Equal(got, want) {
		t.Fatalf("fold differs from Convert:\n got: %s\nwant: %s", got, want)
	}

	lines, err := Decode(want)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	intents := SessionIntents(lines)
	if len(intents) != 2 || intents[0].Text != "First goal" || intents[1].Text != "Second goal" {
		t.Fatalf("SessionIntents = %+v", intents)
	}
	if intents[1].Timestamp != "2026-01-01T00:00:04Z" {
		t.Fatalf("latest intent timestamp = %q", intents[1].Timestamp)
	}
}

func TestAnnotateSessionIntents(t *testing.T) {
	t.Parallel()

	t.Run("content without the marker is returned as is", func(t *testing.T) {
		t.Parallel()
		in := []byte(`[{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]`)
		if got := annotateSessionIntents(in); !bytes.Equal(got, in) {
			t.Fatalf("got %s", got)
		}
	})
	t.Run("a mention that is not an echo is returned as is", func(t *testing.T) {
		t.Parallel()
		in := []byte(`[{"type":"text","text":"I will echo Entire-Session-Intent: x"}]`)
		if got := annotateSessionIntents(in); !bytes.Equal(got, in) {
			t.Fatalf("got %s", got)
		}
	})
	t.Run("annotating twice adds one block", func(t *testing.T) {
		t.Parallel()
		in := []byte(`[{"type":"tool_use","name":"Bash","input":{"command":"echo \"Entire-Session-Intent: x\""}}]`)
		once := annotateSessionIntents(in)
		twice := annotateSessionIntents(once)
		if !bytes.Equal(once, twice) {
			t.Fatalf("not idempotent:\n%s\n%s", once, twice)
		}
		want := `[{"type":"tool_use","name":"Bash","input":{"command":"echo \"Entire-Session-Intent: x\""}},{"type":"session_intent","text":"x"}]`
		if string(once) != want {
			t.Fatalf("got  %s\nwant %s", once, want)
		}
	})
	t.Run("non-array content is returned as is", func(t *testing.T) {
		t.Parallel()
		in := []byte(`"echo \"Entire-Session-Intent: x\""`)
		if got := annotateSessionIntents(in); !bytes.Equal(got, in) {
			t.Fatalf("got %s", got)
		}
	})
}
