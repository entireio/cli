package gitremote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/logging"
)

// Repository identifies one repository on a known forge, whichever URL
// reaches it: `git@github.com:o/r`, `https://github.com/o/r.git`, and the
// Entire mirror `entire://<cluster>/gh/o/r` all yield the same value. Owner
// and Repo are lowercased: the only known forge is GitHub, which resolves both
// case-insensitively.
type Repository struct {
	Forge, Owner, Repo string
}

// Repository returns the known-forge repository this URL names. ok is false
// when the forge is unknown — an unrecognized host, an Entire-native repo, or
// an SSH host alias (see ResolveRepository for the alias case) — and when the
// transport is neither a direct one (NamesGitHost) nor entire://. A remote
// helper scheme such as `bogus+ssh://github.com/o/r` parses with github.com as
// its host, but git hands the push to git-remote-bogus, which can send it
// anywhere; the host proves nothing about where the data goes.
func (i *Info) Repository() (Repository, bool) {
	if i.Protocol != ProtocolEntire && !NamesGitHost(i.Protocol) {
		return Repository{}, false
	}
	if _, known := i.UpstreamHost(); !known {
		return Repository{}, false
	}
	return Repository{Forge: i.Forge, Owner: strings.ToLower(i.Owner), Repo: strings.ToLower(i.Repo)}, true
}

// NamesGitHost reports whether a URL on this protocol is served by its host
// directly, so the host is where git sends the data: ssh, https, http, and
// git. Every other scheme fails closed — entire:// names a cluster rather than
// a git host, file:// names no host, and any other scheme is a remote helper
// git runs instead of connecting. git's git+ssh:// and ssh+git:// spellings
// arrive here as ProtocolSSH (see normalizeProtocol).
func NamesGitHost(protocol string) bool {
	switch protocol {
	case ProtocolSSH, ProtocolHTTPS, ProtocolHTTP, ProtocolGit:
		return true
	default:
		return false
	}
}

// sshConfigTimeout bounds the complete optional discovery attempt, including
// git config. Keep this generous for checkpoint push matching: a timeout skips
// synchronization. Session hooks supply their own shorter outer deadline.
const sshConfigTimeout = 5 * time.Second

// ResolveRepository resolves a known-forge identity for checkpoint matching.
// It preserves Repository's normalization and transport restrictions and fails
// closed on discovery errors. ResolveInfo documents the SSH support boundary.
func ResolveRepository(ctx context.Context, dir string, env []string, rawURL string) (Repository, bool) {
	info, err := ResolveInfo(ctx, dir, env, rawURL)
	if err != nil {
		return Repository{}, false
	}
	return info.Repository()
}

// discoveryOutput bounds cleanup too: Match exec descendants may retain pipes.
// Unix kills the process group; Windows currently kills only the direct child.
// Escaped descendants cannot extend the wait by execx's default ten seconds.
func discoveryOutput(cmd *exec.Cmd) ([]byte, error) {
	execx.TerminateOnCancel(cmd)
	cmd.WaitDelay = 25 * time.Millisecond
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The command succeeded; only a descendant's inherited pipe remains.
		// Keep the captured output and leave that unrelated helper running.
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("SSH discovery subprocess: %w", err)
	}
	return out, nil
}

// defaultSSHCommand is what git runs when no ssh command is configured.
const defaultSSHCommand = "ssh"

// SSHVariant is the kind of ssh client git will run, which decides the options
// it accepts. Mirrors git's own variants (connect.c, determine_ssh_variant).
type SSHVariant int

const (
	SSHVariantAuto      SSHVariant = iota // unrecognized client
	SSHVariantOpenSSH                     // takes -o options
	SSHVariantPlink                       // plink/putty: rejects -o; -batch is its BatchMode
	SSHVariantNoOptions                   // "simple", and TortoisePlink, to which git passes -batch itself
)

// SSHInvocation is the ssh client git itself would run for a remote operation.
type SSHInvocation struct {
	// Command is a shell command line, ready to extend and set as
	// GIT_SSH_COMMAND; a GIT_SSH program path is already shell-quoted.
	Command string
	Variant SSHVariant
}

// ResolveSSH resolves the ssh invocation git itself would use, in git's own
// precedence order: the GIT_SSH_COMMAND environment variable, then the
// core.sshCommand git config value (read in dir when non-empty), then the
// GIT_SSH environment variable, falling back to plain "ssh" when none are set.
// The variant is GIT_SSH_VARIANT, else ssh.variant, else (and for "auto")
// detected from the program name. A nil env reads the process environment.
//
// ok is false when the command would come from git config that could not be
// read (as opposed to holding nothing): a caller that would replace the
// user's command must not trust it.
func ResolveSSH(ctx context.Context, dir string, env []string) (SSHInvocation, bool) {
	inv, err := resolveSSH(ctx, dir, env)
	return inv, err == nil
}

func resolveSSH(ctx context.Context, dir string, env []string) (inv SSHInvocation, err error) {
	if env == nil {
		env = os.Environ()
	}
	configCmd, variant, hasVariant, err := gitConfigSSH(ctx, dir, env)
	envCmd, _ := envLookup(env, "GIT_SSH_COMMAND")
	gitSSH, _ := envLookup(env, "GIT_SSH")
	switch {
	case strings.TrimSpace(envCmd) != "":
		inv.Command = strings.TrimSpace(envCmd)
		err = nil
	case configCmd != "":
		inv.Command = configCmd
	case strings.TrimSpace(gitSSH) != "":
		inv.Command = shellQuoteProgram(strings.TrimSpace(gitSSH))
	default:
		inv.Command = defaultSSHCommand
	}
	if v, found := envLookup(env, "GIT_SSH_VARIANT"); found {
		variant, hasVariant = v, true
	}
	if hasVariant {
		inv.Variant = overrideSSHVariant(variant)
	}
	if inv.Variant == SSHVariantAuto {
		if prog, found := firstCmdlineWord(inv.Command); found {
			inv.Variant = sshVariantForProgram(prog)
		}
	}
	return inv, err
}

// overrideSSHVariant maps an explicit GIT_SSH_VARIANT / ssh.variant value the
// way git does: "auto" defers to detection, unknown values mean OpenSSH.
func overrideSSHVariant(v string) SSHVariant {
	switch v {
	case "auto":
		return SSHVariantAuto
	case "plink", "putty":
		return SSHVariantPlink
	case "tortoiseplink", "simple":
		return SSHVariantNoOptions
	}
	return SSHVariantOpenSSH
}

// sshVariantForProgram detects the variant from a program path's basename,
// case-insensitively and with either path separator, as git does.
func sshVariantForProgram(prog string) SSHVariant {
	switch strings.ToLower(prog[strings.LastIndexAny(prog, `/\`)+1:]) {
	case "ssh", "ssh.exe":
		return SSHVariantOpenSSH
	case "plink", "plink.exe":
		return SSHVariantPlink
	case "tortoiseplink", "tortoiseplink.exe":
		return SSHVariantNoOptions
	}
	return SSHVariantAuto
}

// firstCmdlineWord returns the program of a shell-style command line, unquoted
// the way git's split_cmdline does it: single and double quotes group, and a
// backslash outside single quotes escapes the next character. ok is false for
// an empty or unterminated command line.
func firstCmdlineWord(cmdline string) (string, bool) {
	var word strings.Builder
	var quote rune
	started, escaped := false, false
	for _, c := range strings.TrimLeftFunc(cmdline, unicode.IsSpace) {
		switch {
		case escaped:
			word.WriteRune(c)
			escaped = false
		case c == '\\' && quote != '\'':
			escaped, started = true, true
		case quote == 0 && unicode.IsSpace(c):
			return word.String(), true
		case quote == 0 && (c == '\'' || c == '"'):
			quote, started = c, true
		case c == quote:
			quote = 0
		default:
			word.WriteRune(c)
			started = true
		}
	}
	if quote != 0 || escaped || !started {
		return "", false
	}
	return word.String(), true
}

// EffectiveSSHCommand is ResolveSSH's command line. git runs GIT_SSH as a bare
// program path but GIT_SSH_COMMAND through sh, so a GIT_SSH path is
// shell-quoted when sh would otherwise mangle it, such as the backslashes in a
// Windows path. Config that cannot be read is treated as unset.
func EffectiveSSHCommand(ctx context.Context, dir string, env []string) string {
	command, err := effectiveSSHCommand(ctx, dir, env)
	if err != nil {
		logging.Debug(ctx, "SSH command configuration unavailable; using transport fallback", "error", err.Error())
	}
	return command
}

// Discovery must distinguish an absent setting from a failed config lookup.
func effectiveSSHCommand(ctx context.Context, dir string, env []string) (string, error) {
	inv, err := resolveSSH(ctx, dir, env)
	return inv.Command, err
}

// shellQuoteProgram single-quotes path for sh unless every rune is safe bare.
// Unlike a display quoter, a backslash always needs quoting: git for Windows
// also runs GIT_SSH_COMMAND through sh.
func shellQuoteProgram(path string) string {
	if !strings.ContainsFunc(path, func(r rune) bool {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return false
		}
		return !strings.ContainsRune(`_@%+=:,./-`, r)
	}) {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// envLookup returns the value of the last occurrence of key in env (matching
// exec.Cmd's last-wins semantics for duplicate entries) and whether it was
// found.
func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], prefix); ok {
			return v, true
		}
	}
	return "", false
}

// gitConfigSSH looks up core.sshCommand and ssh.variant in one `git config`
// call, run with env so the lookup honors any HOME/GIT_CONFIG_* overrides
// present in env (e.g. in tests). Unset values are "" with no error; other
// lookup failures preserve their error for strict identity discovery.
func gitConfigSSH(ctx context.Context, dir string, env []string) (sshCommand, variant string, hasVariant bool, err error) {
	cmd := exec.CommandContext(ctx, "git", "config", "-z", "--get-regexp", `^(core\.sshcommand|ssh\.variant)$`)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	out, err := discoveryOutput(cmd)
	if ctx.Err() != nil {
		return "", "", false, fmt.Errorf("read SSH command configuration: %w", ctx.Err())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	// Last entry wins, as for git's own single-valued lookups. With -z each
	// entry is "key\nvalue\x00", so a multi-line value stays whole. A key with
	// no value has no newline; git rejects such config outright ("missing
	// value"), so nothing it runs depends on our reading, which only has to
	// avoid taking the key for a value.
	for _, entry := range strings.Split(string(out), "\x00") {
		key, value, hasValue := strings.Cut(entry, "\n")
		switch key {
		case "core.sshcommand":
			sshCommand = strings.TrimSpace(value)
		case "ssh.variant":
			variant, hasVariant = value, hasValue
		}
	}
	return sshCommand, variant, hasVariant, nil
}
