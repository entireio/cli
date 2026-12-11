package transcript

import (
	"strings"
	"unicode/utf8"
)

// Codex's code mode runs one "exec" tool whose input is JavaScript; its shell
// commands are tools.exec_command({cmd: "..."}) calls. The functions here
// read just enough JavaScript to find those calls and their command strings.

// codexCodeModeTool is the name of Codex's code-mode tool, whose input is
// JavaScript.
const codexCodeModeTool = "exec"

const codeModeExecCall = "tools.exec_command("

// sessionIntentFromCodeMode reads the intent from Codex code mode's
// JavaScript: the object literal right after each tools.exec_command( is one
// call's input, and its cmd (or command) property, when a string literal, is
// read like a shell tool's command. Only calls in code are read: comments and
// string and template literals are skipped, though a ${...} substitution in a
// template is code. A call whose argument is not an object literal, or whose
// command is not a string literal (a variable, a template, a concatenation),
// publishes nothing. Regular expression literals are not recognized, so a
// quote inside one can hide a later call or expose one written inside a
// string; the agent writes the intent either way, so a forged one gains it
// nothing.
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
// starts at code[i]. The argument must be an object literal and the whole
// argument, followed only by space and comments before the call's closing
// parenthesis, so {...} && {...} or {...}.x is not read. It returns the
// furthest index the read reached, past the object or as far as a failed read
// got, and scanning goes on from there: each byte is read once, so the scan
// stays linear however many calls are unfinished, and a call nested in
// another call's argument is not read.
func readCodeModeCall(code string, i int) (next int, intent string, ok bool) {
	command, next, complete, found := codeModeCommand(code, skipJSSpace(code, i))
	next = max(next, i)
	if !complete || !found || !closesCall(code, next) {
		return next, "", false
	}
	intent, ok = SessionIntentFromCommand(command)
	return next, intent, ok
}

// closesCall reports whether code[i:] is space and comments up to a closing
// parenthesis.
func closesCall(code string, i int) bool {
	i = skipJSSpace(code, i)
	return i < len(code) && code[i] == ')'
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
// access or identifier, so that mytools.exec_command(, x.tools.exec_command(
// or ñtools.exec_command( isn't taken for a call of tools.exec_command. Any
// byte of a non-ASCII character counts, since such characters can be part of
// a JavaScript name.
func isJSNameChar(c byte) bool {
	return c == '_' || c == '$' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= utf8.RuneSelf
}

// codeModeCommand reads the object literal that starts at code[i] and returns
// its cmd or command property, when that is a string literal, and the index
// just past the object; complete is false when no whole object literal starts
// there, and next is then as far as the read got. Keys may be bare or quoted,
// and a trailing comma is allowed. A later cmd or command property replaces
// an earlier one, as in JavaScript; one whose value is not a string literal,
// or a shorthand {cmd}, leaves no command. A shell property must name a POSIX
// shell (sh, bash, zsh, dash or ksh) as a string literal, else the command
// runs somewhere the echo may not print and there is none.
func codeModeCommand(code string, i int) (command string, next int, complete, found bool) {
	if i >= len(code) || code[i] != '{' {
		return "", i, false, false
	}
	i = skipJSSpace(code, i+1)
	posixShell := true
	for i < len(code) && code[i] != '}' {
		key, after, ok := readJSKey(code, i)
		if !ok {
			return "", i, false, false
		}
		var value string
		i = skipJSSpace(code, after)
		if i < len(code) && code[i] == ':' {
			i, value, ok = readJSValue(code, skipJSSpace(code, i+1))
		} else {
			ok = false // a shorthand property's value is a variable
		}
		switch key {
		case "cmd", "command":
			command, found = value, ok
		case "shell":
			posixShell = ok && isShell(value)
		}
		i = skipJSSpace(code, i)
		if i < len(code) && code[i] == ',' {
			i = skipJSSpace(code, i+1)
		} else if i >= len(code) || code[i] != '}' {
			return "", i, false, false
		}
	}
	if i >= len(code) {
		return "", i, false, false
	}
	return command, i + 1, true, found && posixShell
}

// readJSKey reads the property key that starts at code[i]: a name, a number,
// or a quoted string.
func readJSKey(code string, i int) (key string, next int, ok bool) {
	if i < len(code) && (code[i] == '"' || code[i] == '\'') {
		return readJSString(code, i)
	}
	j := i
	for j < len(code) && code[j] != '.' && isJSNameChar(code[j]) {
		j++
	}
	return code[i:j], j, j > i
}

// readJSValue skips the property value that starts at code[i] and returns the
// index just past it, and the value when it is a string literal and nothing
// more ("a" + b is an expression, not a string literal).
func readJSValue(code string, i int) (next int, value string, isString bool) {
	if s, after, ok := readJSString(code, i); ok {
		if j := skipJSSpace(code, after); j < len(code) && (code[j] == ',' || code[j] == '}') {
			return after, s, true
		}
	}
	return skipJSExpression(code, i), "", false
}

// maxJSNesting bounds how many template substitutions a skipped property
// value may nest; deeper input fails the read, so hostile input can't grow
// the scan's state without limit.
const maxJSNesting = 256

// skipJSExpression returns the index of the comma or closing bracket that
// ends the property value starting at code[i], skipping strings, comments,
// bracketed code and template literals with their ${...} substitutions. It
// keeps its state in a slice, never recursing, and returns len(code) when the
// value never ends or nests deeper than maxJSNesting.
func skipJSExpression(code string, i int) int {
	depth := 0          // open brackets in the current code
	var outer []int     // for each open ${...}, the depth around it
	inTemplate := false // in a template literal's text
	for i < len(code) {
		if inTemplate {
			next, substitution := skipTemplateText(code, i)
			i, inTemplate = next, substitution
			if substitution {
				if len(outer) == maxJSNesting {
					return len(code)
				}
				outer = append(outer, depth)
				depth, inTemplate = 0, false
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
			continue
		case c == '`':
			inTemplate = true
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == '}' && depth == 0 && len(outer) > 0:
			depth, outer, inTemplate = outer[len(outer)-1], outer[:len(outer)-1], true
		case c == ')' || c == ']' || c == '}':
			if depth == 0 && len(outer) == 0 {
				return i
			}
			depth = max(depth-1, 0)
		case c == ',' && depth == 0 && len(outer) == 0:
			return i
		}
		i++
	}
	return i
}

// readJSString reads the single- or double-quoted string literal that starts
// at code[i] and returns its value and the index just past it. The only
// escapes read are a backslash before a quote or another backslash; any other
// escape (\x41, \u0041, a line continuation, \n) fails the read, like an
// unclosed string, so a published intent's words appear whole in the code
// that redaction saw, as the shell reader requires of a command.
func readJSString(code string, i int) (value string, next int, ok bool) {
	if i >= len(code) || (code[i] != '"' && code[i] != '\'') {
		return "", i, false
	}
	quote := code[i]
	var b strings.Builder
	for j := i + 1; j < len(code); j++ {
		switch c := code[j]; c {
		case quote:
			return b.String(), j + 1, true
		case '\n', '\r':
			return "", i, false
		case '\\':
			if j+1 >= len(code) || (code[j+1] != '"' && code[j+1] != '\'' && code[j+1] != '\\') {
				return "", i, false
			}
			j++
			b.WriteByte(code[j])
		default:
			b.WriteByte(c)
		}
	}
	return "", i, false
}

// skipJSSpace returns the index of the first byte at or after i that is
// neither whitespace nor part of a comment.
func skipJSSpace(code string, i int) int {
	for i < len(code) {
		if next, ok := skipJSComment(code, i); ok {
			i = next
			continue
		}
		switch code[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}
