package transcript

import (
	"bytes"
	"encoding/json"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Session intent is the agent's own one-line statement of what its session is
// trying to do. Entire asks agents to publish it by running a shell command
// that does nothing but print a marked line:
//
//	echo "Entire-Session-Intent: <goal>"
//
// The tool call lands in the agent's transcript like any other. Converters
// and the fold recognize it and emit a BlockSessionIntent block right after
// the tool_use block, so readers find the intent without knowing each agent's
// tool names and input shapes. The tool_use block itself is kept unchanged.
const (
	// SessionIntentMarker prefixes the intent in the echoed line.
	SessionIntentMarker = "Entire-Session-Intent:"

	// MaxSessionIntentRunes caps a stored intent; longer text is truncated.
	MaxSessionIntentRunes = 200
)

var sessionIntentMarkerBytes = []byte(SessionIntentMarker)

// SessionIntent is one intent a session published.
type SessionIntent struct {
	Text      string
	Timestamp string // the timestamp of the line that carries it, if any
}

// SessionIntents returns the session intents in lines, oldest first. The
// last one is the session's current intent.
func SessionIntents(lines []Line) []SessionIntent {
	var out []SessionIntent
	for _, l := range lines {
		for _, b := range l.Blocks {
			if b.Type == BlockSessionIntent && b.Text != "" {
				out = append(out, SessionIntent{Text: b.Text, Timestamp: l.Timestamp})
			}
		}
	}
	return out
}

// SessionIntentFromCommand returns the intent a shell command publishes. The
// command must be a single echo of the marked line and nothing else: an echo
// chained with other commands, or one whose argument the shell would expand,
// is not an intent. The returned text is normalized: control characters and
// runs of whitespace become single spaces, and it is cut to
// MaxSessionIntentRunes.
func SessionIntentFromCommand(command string) (string, bool) {
	words, ok := splitPlainShellWords(command)
	if !ok || len(words) < 2 || words[0] != "echo" {
		return "", false
	}
	return sessionIntentFromEchoArgs(words[1:])
}

// sessionIntentFromEchoArgs reads the intent from echo's arguments. Shells
// disagree on what echo does with a flag or a backslash: bash's echo takes -n
// and prints a backslash as it is, while zsh's and dash's print some flags
// and interpret backslash escapes. Only an echo that prints the same line in
// all of them is read, so the marker must come first and the text must hold
// no backslash.
func sessionIntentFromEchoArgs(args []string) (string, bool) {
	text, ok := strings.CutPrefix(strings.Join(args, " "), SessionIntentMarker)
	if !ok || strings.ContainsRune(text, '\\') {
		return "", false
	}
	return normalizeSessionIntent(text)
}

// sessionIntentFromArgv reads the intent from a command given as an argument
// vector, as some Codex shell tools record it: either a shell running a
// script (["bash", "-lc", "<script>"]) or echo run directly. Other programs
// take -c too (grep -c counts matches), so the first word must be a shell.
func sessionIntentFromArgv(argv []string) (string, bool) {
	switch {
	case len(argv) == 3 && isShell(argv[0]) && (argv[1] == "-c" || argv[1] == "-lc"):
		return SessionIntentFromCommand(argv[2])
	case len(argv) >= 2 && argv[0] == "echo":
		return sessionIntentFromEchoArgs(argv[1:])
	}
	return "", false
}

// SessionIntentFromToolInput returns the intent a tool_use block publishes,
// given the block's tool name and input, and whether it publishes one. Agents
// name their shell tools differently (Bash, bash, Execute, run_shell_command,
// shell, exec_command), but all of them put the command in a "command" or
// "cmd" field, as a string or an argument vector. Codex's code mode, its
// "exec" tool, records its shell commands as JavaScript in an "input" string
// instead, as tools.exec_command({...}) calls whose argument is a JSON object
// literal; each such call is read like a shell tool's input, and the last
// intent among them wins. Only the exec tool's input is read that way: other
// tools with an "input" string, such as Codex's apply_patch, carry text that
// is never run. Any other input, or one that isn't a JSON object, publishes
// none.
func SessionIntentFromToolInput(toolName string, input json.RawMessage) (string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) != nil {
		return "", false
	}
	_, hasCommand := fields["command"]
	_, hasCmd := fields["cmd"]
	if !hasCommand && !hasCmd {
		var code string
		if raw, ok := fields["input"]; ok && toolName == codexCodeModeTool && json.Unmarshal(raw, &code) == nil {
			return sessionIntentFromCodeMode(code)
		}
		return "", false
	}
	return sessionIntentFromCommandFields(fields)
}

// sessionIntentFromCommandFields reads the intent from the "command" or "cmd"
// field of a shell tool's input object.
func sessionIntentFromCommandFields(fields map[string]json.RawMessage) (string, bool) {
	for _, key := range []string{"command", "cmd"} {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var command string
		if json.Unmarshal(raw, &command) == nil {
			return SessionIntentFromCommand(command)
		}
		var argv []string
		if json.Unmarshal(raw, &argv) == nil {
			return sessionIntentFromArgv(argv)
		}
	}
	return "", false
}

// codexCodeModeTool is the name of Codex's code-mode tool, whose input is
// JavaScript.
const codexCodeModeTool = "exec"

const codeModeExecCall = "tools.exec_command("

// sessionIntentFromCodeMode reads the intent from Codex code mode's
// JavaScript: the JSON object right after each tools.exec_command( is one
// call's input. Only calls in code are read: comments and string and template
// literals are skipped, though a ${...} substitution in a template is code.
// A call whose argument is not a JSON object (a variable, a template string)
// is skipped; nothing else of the JavaScript is read. Regular expression
// literals are not recognized, so a quote inside one can hide later calls.
func sessionIntentFromCodeMode(code string) (string, bool) {
	var intent string
	found := false
	// substitutions holds, for each open ${...} in a template literal, how
	// many braces inside it are open.
	var substitutions []int
	inTemplate := false
	for i := 0; i < len(code); {
		if inTemplate {
			var substitution bool
			i, substitution = skipTemplateText(code, i)
			inTemplate = false
			if substitution {
				substitutions = append(substitutions, 0)
			}
			continue
		}
		if next, ok := skipJSComment(code, i); ok {
			i = next
			continue
		}
		switch c := code[i]; {
		case c == '\'' || c == '"':
			i = skipJSQuoted(code, i)
		case c == '`':
			inTemplate = true
			i++
		case c == '{':
			if n := len(substitutions); n > 0 {
				substitutions[n-1]++
			}
			i++
		case c == '}':
			n := len(substitutions)
			switch {
			case n > 0 && substitutions[n-1] == 0:
				substitutions = substitutions[:n-1]
				inTemplate = true
			case n > 0:
				substitutions[n-1]--
			}
			i++
		case strings.HasPrefix(code[i:], codeModeExecCall) && (i == 0 || !isJSNameChar(code[i-1])):
			var text string
			var ok bool
			i, text, ok = readCodeModeCall(code, i+len(codeModeExecCall))
			if ok {
				intent, found = text, true
			}
		default:
			i++
		}
	}
	return intent, found
}

// readCodeModeCall reads the intent from the exec_command call whose argument
// starts at code[i], and returns the index just past a JSON object argument,
// or i when the argument is not one. The object must be the whole argument,
// followed only by space and comments before the call's closing parenthesis,
// so {...} && {...} or {...}.x is not read.
func readCodeModeCall(code string, i int) (next int, intent string, ok bool) {
	dec := json.NewDecoder(strings.NewReader(code[i:]))
	var fields map[string]json.RawMessage
	if dec.Decode(&fields) != nil {
		return i, "", false
	}
	end := i + int(dec.InputOffset())
	if !closesCall(code, end) {
		return i, "", false
	}
	intent, ok = sessionIntentFromCommandFields(fields)
	return end, intent, ok
}

// closesCall reports whether code[i:] is space and comments up to a closing
// parenthesis.
func closesCall(code string, i int) bool {
	for i < len(code) {
		if next, ok := skipJSComment(code, i); ok {
			i = next
			continue
		}
		switch code[i] {
		case ' ', '\t', '\n', '\r':
			i++
		case ')':
			return true
		default:
			return false
		}
	}
	return false
}

// skipJSComment returns the index just past the JavaScript comment that
// starts at code[i], and whether one starts there.
func skipJSComment(code string, i int) (int, bool) {
	switch {
	case strings.HasPrefix(code[i:], "//"):
		if n := strings.IndexByte(code[i:], '\n'); n >= 0 {
			return i + n + 1, true
		}
		return len(code), true
	case strings.HasPrefix(code[i:], "/*"):
		if n := strings.Index(code[i+2:], "*/"); n >= 0 {
			return i + 2 + n + 2, true
		}
		return len(code), true
	}
	return i, false
}

// skipTemplateText returns the index just past the template literal text
// that starts at code[i]: past its closing backquote, or past a ${ that opens
// a substitution, as substitution reports.
func skipTemplateText(code string, i int) (next int, substitution bool) {
	for j := i; j < len(code); j++ {
		switch {
		case code[j] == '\\':
			j++
		case code[j] == '`':
			return j + 1, false
		case strings.HasPrefix(code[j:], "${"):
			return j + 2, true
		}
	}
	return len(code), false
}

// skipJSQuoted returns the index just past the JavaScript string literal that
// starts at code[i], a quote, or past the end of its line if it is unclosed.
func skipJSQuoted(code string, i int) int {
	quote := code[i]
	for j := i + 1; j < len(code); j++ {
		switch code[j] {
		case '\\':
			// An escaped CRLF continues the string, like an escaped LF.
			if strings.HasPrefix(code[j+1:], "\r\n") {
				j++
			}
			j++
		case quote, '\n':
			return j + 1
		}
	}
	return len(code)
}

// isJSNameChar reports whether c can come right before a name in a property
// access or identifier, so that mytools.exec_command( or
// x.tools.exec_command( isn't taken for a call of tools.exec_command.
func isJSNameChar(c byte) bool {
	return c == '_' || c == '$' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// isShell reports whether program, a bare name or a path, is a POSIX shell.
func isShell(program string) bool {
	switch path.Base(program) {
	case "sh", "bash", "zsh", "dash", "ksh":
		return true
	}
	return false
}

func normalizeSessionIntent(text string) (string, bool) {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if text == "" {
		return "", false
	}
	if utf8.RuneCountInString(text) > MaxSessionIntentRunes {
		text = strings.TrimSpace(string([]rune(text)[:MaxSessionIntentRunes]))
	}
	return text, true
}

// splitPlainShellWords splits a command into words the way a POSIX shell
// would, for commands made of literal words only. It returns false for
// anything the shell would do more with: an unquoted operator or redirection
// (; & | < > ( ) or a newline), an expansion ($ or a backtick outside single
// quotes), an unquoted glob, brace or tilde (* ? [ { } ~), an unquoted # or ^
// (a comment, or a glob operator under zsh's extendedglob), an unquoted =
// (zsh expands =cmd to the command's path, inside a word too under
// magicequalsubst), or an unterminated quote.
//
// A word must also be one piece: all unquoted, or one quoted string. A
// backslash escape or a word joined from several pieces (ACME-""1234) would
// yield text that never appears whole in the command, so a redactor that
// scanned the command would not have seen it.
func splitPlainShellWords(command string) ([]string, bool) {
	var (
		words   []string
		word    strings.Builder
		inWord  bool
		quoted  bool
		runes   = []rune(strings.TrimSpace(command))
		endWord = func() {
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord, quoted = false, false
			}
		}
	)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == ' ' || r == '\t':
			endWord()
		case strings.ContainsRune(";&|<>()\n$`*?[{}~#^=\\", r):
			return nil, false
		case r == '\'':
			end := indexRune(runes, i+1, '\'')
			if inWord || end < 0 {
				return nil, false
			}
			word.WriteString(string(runes[i+1 : end]))
			i, inWord, quoted = end, true, true
		case r == '"':
			if inWord {
				return nil, false
			}
			end, ok := readDoubleQuoted(runes, i+1, &word)
			if !ok {
				return nil, false
			}
			i, inWord, quoted = end, true, true
		default:
			if quoted {
				return nil, false
			}
			word.WriteRune(r)
			inWord = true
		}
	}
	endWord()
	return words, true
}

// readDoubleQuoted appends the double-quoted text starting at runes[start] to
// word and returns the index of the closing quote. An unescaped $ or backtick
// would expand, and a backslash would drop itself or a newline and leave text
// that is not in the command, so all three fail.
func readDoubleQuoted(runes []rune, start int, word *strings.Builder) (int, bool) {
	for i := start; i < len(runes); i++ {
		switch r := runes[i]; r {
		case '"':
			return i, true
		case '$', '`', '\\':
			return 0, false
		default:
			word.WriteRune(r)
		}
	}
	return 0, false
}

func indexRune(runes []rune, start int, target rune) int {
	for i := start; i < len(runes); i++ {
		if runes[i] == target {
			return i
		}
	}
	return -1
}

// annotateSessionIntents returns content, a line's content array, with a
// BlockSessionIntent block after each tool_use block that publishes an
// intent. Content without the marker, or that is not an array, is returned
// unchanged, as is a tool_use block already followed by its intent block, so
// annotating twice changes nothing.
func annotateSessionIntents(content json.RawMessage) json.RawMessage {
	if !bytes.Contains(content, sessionIntentMarkerBytes) {
		return content
	}
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		return content
	}
	out := make([]json.RawMessage, 0, len(blocks))
	added := false
	for i, raw := range blocks {
		out = append(out, raw)
		var b struct {
			Type  string          `json:"type"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(raw, &b) != nil || b.Type != ContentTypeToolUse || len(b.Input) == 0 {
			continue
		}
		intent, ok := SessionIntentFromToolInput(b.Name, b.Input)
		if !ok || (i+1 < len(blocks) && blockTypeOf(blocks[i+1]) == BlockSessionIntent) {
			continue
		}
		enc, err := json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{BlockSessionIntent, intent})
		if err != nil {
			continue
		}
		out = append(out, enc)
		added = true
	}
	if !added {
		return content
	}
	data, err := json.Marshal(out)
	if err != nil {
		return content
	}
	return data
}

func blockTypeOf(raw json.RawMessage) string {
	var b struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return ""
	}
	return b.Type
}
