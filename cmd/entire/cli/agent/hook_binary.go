package agent

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// User-level hooks that `entire enable --global` writes run one pinned
// `entire` executable, named by absolute path, rather than the first `entire`
// on PATH. Global enable reaches every repository, so a bare name would be
// resolved on every agent event in every one of them, and whatever `entire`
// came first on the agent's PATH (an older install that rejects the hooks'
// flags, or one a repository's environment puts first) would run with the hook
// payload. Project hooks stay bare: they are committed and shared across
// machines. An empty binary in the functions below means the bare form, which
// project hooks, and user-level hooks an earlier global enable wrote, use.
//
// The pinned forms carry the path without quote characters, so they survive
// the agent's hook shell whatever it is: POSIX sh, Git Bash, PowerShell (which
// passes single-quoted text through as is) or cmd.exe. See "User-level hooks
// run a pinned binary" in docs/development/git-safety.md.

// ValidateHookBinary reports whether binary can be written into Entire's
// user-level hook commands: an absolute path with no single quote and no
// control character. When windowsCmd is set it must also fit the Windows
// cmd.exe form (WrapWindowsPinnedSilentHookCommand).
func ValidateHookBinary(binary string, windowsCmd bool) error {
	if !filepath.IsAbs(binary) {
		return fmt.Errorf("%q is not an absolute path", binary)
	}
	for _, r := range binary {
		switch {
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("%q contains a control character, which a hook command cannot carry", binary)
		case r == '\'':
			return fmt.Errorf("%s contains a single quote, which a hook command cannot carry", binary)
		}
	}
	if !windowsCmd {
		return nil
	}
	dir, name := windowsSplit(binary)
	if !strings.EqualFold(name, windowsPinnedBinaryName) {
		return fmt.Errorf("%s is not named %s, which Codex's Windows hooks look up by name", binary, windowsPinnedBinaryName)
	}
	if i := strings.IndexAny(dir, windowsCmdUnsafeChars); i >= 0 {
		return fmt.Errorf("%s contains %q, which a cmd.exe hook command cannot carry", binary, dir[i])
	}
	return nil
}

// HookBinaryShellWord is binary as one POSIX sh word, without quotes. On
// Windows its separators become slashes, which Git Bash and MSYS sh accept, so
// no backslash is left to escape. Every other ASCII character that is not a
// letter, digit or one of `/._-:+,@%` is backslash-escaped; sh removes the
// backslash. Non-ASCII characters are not special to sh and are kept. The
// result holds no quote character, so it can sit inside the single-quoted
// `sh -c '…'` Entire writes and inside a generated file's string literal.
// binary must have passed ValidateHookBinary.
func HookBinaryShellWord(binary string) string {
	if hookCommandOS == hookWrapperOSWindows {
		binary = strings.ReplaceAll(binary, `\`, "/")
	}
	var b strings.Builder
	for _, r := range binary {
		if r < 0x80 && !shellWordSafe(r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func shellWordSafe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-:+,@%", r)
}

// unescapeShellWord reverses HookBinaryShellWord's escaping.
func unescapeShellWord(word string) string {
	var b strings.Builder
	escaped := false
	for _, r := range word {
		if r == '\\' && !escaped {
			escaped = true
			continue
		}
		escaped = false
		b.WriteRune(r)
	}
	return b.String()
}

// pinnedShellWord matches a word HookBinaryShellWord produced for an absolute
// path: a leading slash or drive, then escaped or plain non-space characters.
var pinnedShellWord = regexp.MustCompile(`^(?:/|[A-Za-z]:/)(?:\\.|[^\s\\'"])*$`)

// pinnedHookWrapperPrefix starts every pinned sh wrapper: the check that the
// pinned binary is there, which a bare wrapper does with `command -v entire`.
const pinnedHookWrapperPrefix = `sh -c 'if ! [ -x `

// pinCommand replaces the leading `entire` of command with word.
func pinCommand(command, word string) string {
	return word + strings.TrimPrefix(command, entireBinaryName)
}

// entireBinaryName is the program every bare hook command starts with.
const entireBinaryName = "entire"

// WrapSilentHookCommand is WrapProductionSilentHookCommand for the given
// binary: the bare form when binary is "", else the pinned form, which exits
// 0 without output when the pinned file is missing. command starts with
// `entire `.
func WrapSilentHookCommand(binary, command string) string {
	return "sh -c '" + SilentHookScript(binary, command) + "'"
}

// SilentHookScript is the sh script inside WrapSilentHookCommand, for a
// generated file that starts sh itself (OpenCode's plugin).
func SilentHookScript(binary, command string) string {
	if binary == "" {
		return "if ! command -v entire >/dev/null 2>&1; then exit 0; fi; exec " + command
	}
	word := HookBinaryShellWord(binary)
	return "if ! [ -x " + word + " ]; then exit 0; fi; exec " + pinCommand(command, word)
}

// WrapJSONWarningHookCommand is WrapProductionJSONWarningHookCommand for the
// given binary (see WrapSilentHookCommand). The pinned form's warnings say
// the pinned binary is missing or fails to run, and how to pin another.
func WrapJSONWarningHookCommand(binary, command string, format WarningFormat) string {
	if binary == "" {
		return WrapProductionJSONWarningHookCommand(command, format)
	}
	missing, missingErr := systemMessageJSON(MissingPinnedEntireWarning(format))
	failed, failedErr := systemMessageJSON(FailedPinnedEntireWarning(format))
	if missingErr != nil || failedErr != nil {
		return WrapSilentHookCommand(binary, command)
	}
	word := HookBinaryShellWord(binary)
	return fmt.Sprintf(
		`%s%s ]; then printf "%%s\n" %q; exit 0; fi; if ! %s --version </dev/null >/dev/null 2>&1; then printf "%%s\n" %q; exit 0; fi; exec %s'`,
		pinnedHookWrapperPrefix, word, missing, word, failed, pinCommand(command, word),
	)
}

// MissingPinnedEntireWarning is the session-start warning of a pinned
// user-level hook whose binary is gone. Like FailedEntireWarning it is spliced
// into a single-quoted sh -c string, so it must not contain a single quote,
// backtick, or dollar sign.
func MissingPinnedEntireWarning(format WarningFormat) string {
	const (
		what = "Entire is enabled in every repository, but the entire binary its user-level hooks run is missing, so this session is not captured."
		fix  = "Run entire enable --global from the entire you use."
	)
	if format == WarningFormatMultiLine {
		return "\n\n" + what + "\n" + fix
	}
	return what + " " + fix
}

// FailedPinnedEntireWarning is MissingPinnedEntireWarning for a pinned binary
// that is there but fails to run.
func FailedPinnedEntireWarning(format WarningFormat) string {
	const (
		what = "Entire is enabled in every repository, but the entire binary its user-level hooks run failed to start, so this session may not be captured."
		fix  = "Run entire doctor to see which binary that is."
	)
	if format == WarningFormatMultiLine {
		return "\n\n" + what + "\n" + fix
	}
	return what + " " + fix
}

// windowsPinnedBinaryName is the only file name the Windows cmd.exe form can
// pin: it runs the binary by name, `entire`, with its directory first on PATH.
const windowsPinnedBinaryName = "entire.exe"

// windowsCmdUnsafeChars are the characters the Windows form cannot carry in the
// pinned directory: cmd.exe metacharacters it would act on even inside `set`,
// percent signs it would expand, the `$` and backtick PowerShell expands in
// the double-quoted block it hands to cmd.exe, and the semicolon that would
// split the directory into two PATH entries.
const windowsCmdUnsafeChars = "&|<>^%\"$`;"

// WrapWindowsSilentHookCommand is WrapWindowsProductionSilentHookCommand for
// the given binary. The pinned form cannot quote a path, because PowerShell
// and cmd.exe hosts need different quoting inside its block, so instead of
// naming the file it puts the pinned directory first on PATH (`set PATH=<dir>;
// %PATH%`, which takes spaces and parentheses unquoted) and keeps the PATH
// guard and the bare `entire`. The pinned binary therefore wins over every
// other `entire` on PATH while it is there; when it is missing, the hook runs
// the next one, as a bare hook would. binary must have passed
// ValidateHookBinary with windowsCmd set.
func WrapWindowsSilentHookCommand(binary, command string) string {
	if binary == "" {
		return WrapWindowsProductionSilentHookCommand(command)
	}
	return windowsBareCmdLauncher + windowsPathOnlyLookup + windowsPinnedPathSegment(binary) +
		strings.TrimPrefix(windowsSilentBody(command), windowsPathOnlyLookup) + `"`
}

// windowsPinnedPathSegment is the `set PATH=…& ` segment that puts binary's
// directory first on PATH.
func windowsPinnedPathSegment(binary string) string {
	dir, _ := windowsSplit(binary)
	return windowsPinnedPathSet + dir + windowsPinnedPathRest
}

// windowsSplit splits a Windows path into its directory and file name, on
// either separator and whatever OS this runs on. A drive's root keeps its
// backslash: a bare `C:` on PATH means that drive's current directory.
func windowsSplit(path string) (dir, name string) {
	i := strings.LastIndexAny(path, `\/`)
	if i < 0 {
		return "", path
	}
	dir, name = path[:i], path[i+1:]
	if strings.HasSuffix(dir, ":") || dir == "" {
		dir += `\`
	}
	return dir, name
}

const (
	windowsPinnedPathSet  = "set PATH="
	windowsPinnedPathRest = ";%PATH%& "
)

// SilentHookCommandForOS is WrapProductionSilentHookCommandForOS for the
// given binary.
func SilentHookCommandForOS(binary, command string, useWindows bool) string {
	if useWindows {
		return WrapWindowsSilentHookCommand(binary, command)
	}
	return WrapSilentHookCommand(binary, command)
}

// PinnedHookBinary returns the binary a pinned hook command runs, and false
// for any other command, including a bare Entire hook.
func PinnedHookBinary(command string) (string, bool) {
	if binary, ok := pinnedShBinary(command); ok {
		return binary, true
	}
	if !isWindowsProductionHookWrapper(command) || !IsManagedHookCommand(command) {
		return "", false
	}
	_, rest, found := strings.Cut(command, windowsPathOnlyLookup+windowsPinnedPathSet)
	if !found {
		return "", false
	}
	dir, _, found := strings.Cut(rest, windowsPinnedPathRest)
	if !found || dir == "" {
		return "", false
	}
	return strings.TrimSuffix(dir, `\`) + `\` + windowsPinnedBinaryName, true
}

// pinnedShBinary is PinnedHookBinary for the sh form: the pinned guard, then
// an exec of the same word followed by `hooks `.
func pinnedShBinary(command string) (string, bool) {
	rest, ok := strings.CutPrefix(command, pinnedHookWrapperPrefix)
	if !ok {
		return "", false
	}
	word, _, found := strings.Cut(rest, " ]; then ")
	if !found || !pinnedShellWord.MatchString(word) {
		return "", false
	}
	idx := strings.LastIndex(rest, "; fi; exec ")
	if idx < 0 || !strings.HasPrefix(rest[idx+len("; fi; exec "):], word+" "+hooksSubcommand) {
		return "", false
	}
	binary := unescapeShellWord(word)
	if hookCommandOS == hookWrapperOSWindows {
		binary = filepath.FromSlash(binary)
	}
	return binary, true
}

// hooksSubcommand follows the program in every hook command Entire writes.
const hooksSubcommand = "hooks "

// errNoHookBinary is returned for a pin record that names no absolute path.
var errNoHookBinary = errors.New("names no absolute path")
