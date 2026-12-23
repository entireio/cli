package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// stampConfigTimeout bounds the local git-config reads/writes that mark a newly
// created checkpoint remote as skipped. They run detached from the fetch's
// context (see stampNewlyCreatedRemote), so a bound guards against a stuck
// config lock hanging the caller.
const stampConfigTimeout = 10 * time.Second

// CheckpointTokenEnvVar is the environment variable for providing an access token
// used to authenticate git push/fetch operations for checkpoint branches.
// A git credential helper scoped to the target's scheme, host and port supplies it
// as the password for user "x-access-token" (see checkpointTokenHelper). GitHub
// accepts this as a token credential, and GitLab ignores the username for
// Personal/Project Access Tokens, so it serves both checkpoint_remote providers.
// SSH remotes ignore the token (with a warning).
const CheckpointTokenEnvVar = "ENTIRE_CHECKPOINT_TOKEN"

var sshTokenWarningOnce sync.Once //nolint:gochecknoglobals // intentional per-process gate

// nonInteractiveSSHKey marks a context whose checkpoint git subprocesses must
// never block on an interactive SSH prompt (e.g. a key passphrase when no
// ssh-agent is running).
type nonInteractiveSSHKey struct{}

// WithNonInteractiveSSH marks ctx so every checkpoint git command spawned under
// it runs SSH with BatchMode=yes, failing fast instead of hanging on an
// interactive prompt. Set this at best-effort, non-interactive entry points such
// as the git pre-push hook: a blocked passphrase prompt there would hang the
// user's own `git push` until the checkpoint push budget kills it, with no way
// to type the passphrase. Foreground commands (resume, explain) leave it unset
// so they can still prompt.
//
// BatchMode tradeoffs (issue #1523):
//   - Passphrase-protected keys with no ssh-agent: fail fast (desired).
//   - Touch-only security keys (sk-, user-presence only): still work — touch is
//     not a terminal passphrase read.
//   - PIN-protected FIDO2 keys (verify-required): PIN entry goes through ssh's
//     passphrase reader, so BatchMode suppresses it and the push fails. Load the
//     key into ssh-agent beforehand, or set an explicit BatchMode=no via
//     GIT_SSH_COMMAND / core.sshCommand (respected; we do not override it).
func WithNonInteractiveSSH(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonInteractiveSSHKey{}, true)
}

// IsNonInteractiveSSH reports whether ctx was marked with WithNonInteractiveSSH.
func IsNonInteractiveSSH(ctx context.Context) bool {
	return nonInteractiveSSHFromContext(ctx)
}

func nonInteractiveSSHFromContext(ctx context.Context) bool {
	v, ok := ctx.Value(nonInteractiveSSHKey{}).(bool)
	return ok && v
}

type gitDirKey struct{}

// withGitDir makes the git commands run under ctx name their repository
// (PushOptions.GitDir), including the insteadOf lookup for a URL target.
func withGitDir(ctx context.Context, gitDir string) context.Context {
	return context.WithValue(ctx, gitDirKey{}, gitDir)
}

func gitDirFromContext(ctx context.Context) string {
	gitDir, _ := ctx.Value(gitDirKey{}).(string) //nolint:errcheck // unset means ""
	return gitDir
}

// LooksLikeSSHAuthFailure reports whether errText looks like an SSH
// authentication failure (passphrase/PIN unavailable under BatchMode, missing
// agent identity, publickey rejection, etc.). Used to print an actionable
// ssh-agent hint from the pre-push checkpoint path.
func LooksLikeSSHAuthFailure(errText string) bool {
	if errText == "" {
		return false
	}
	lower := strings.ToLower(errText)
	// Keep needles auth-specific. Do not match git's generic
	// "Could not read from remote repository" epilogue — that also appears on
	// network failures where an ssh-agent hint would be wrong. Real auth
	// failures always include a Permission denied / auth-methods line too.
	needles := []string{
		"permission denied (publickey)",
		"permission denied (keyboard-interactive",
		"permission denied (password)",
		"too many authentication failures",
		"no more authentication methods to try",
	}
	for _, n := range needles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	// Generic publickey denial without the parenthetical form.
	if strings.Contains(lower, "permission denied") && strings.Contains(lower, "publickey") {
		return true
	}
	return false
}

// unreachableRemoteNeedles are connect-phase failures printed by ssh and curl
// themselves, so they are not translated by git's locale. Deliberately absent:
// bare strerror text ("Connection refused", "Connection timed out") — curl's
// trailing strerror is localized, and a timeout or reset mid-upload means the
// host was reachable — and git's own "Could not read from remote repository"
// epilogue, which is translated and also follows auth failures.
var unreachableRemoteNeedles = []string{
	"ssh: connect to host ",
	"ssh: could not resolve hostname",
	"could not resolve host:",
	"could not resolve proxy:",
	"failed to connect to ",
	"couldn't connect to server",
	"resolving timed out",
}

// maxUnreachableLineRunes caps the cause line printed inside the user's push.
const maxUnreachableLineRunes = 200

// UnreachableRemoteLine reports whether err shows the remote could not be
// reached at all (name resolution or TCP connect failed), and returns the line
// that said so, credentials redacted and capped, for display. Lines relayed
// from the remote ("remote: ...") and push porcelain are skipped: a remote that
// printed them was reachable, even when its own hook failed to resolve a host.
func UnreachableRemoteLine(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	text := err.Error()
	var pushErr *PushError
	if errors.As(err, &pushErr) {
		text = pushErr.Output() // Line breaks preserved, unlike Error().
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "remote:") || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "=") {
			continue
		}
		lower := strings.ToLower(line)
		for _, n := range unreachableRemoteNeedles {
			if strings.Contains(lower, n) {
				return displayGitLine(line), true
			}
		}
	}
	return "", false
}

// displayGitLine makes one line of git output safe to print: no "fatal: "
// prefix, no URL credentials, no control bytes, at most maxUnreachableLineRunes.
func displayGitLine(line string) string {
	line = strings.TrimPrefix(line, "fatal: ")
	line = gitremote.RedactCredentialsInText(line)
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
	if r := []rune(line); len(r) > maxUnreachableLineRunes {
		line = string(r[:maxUnreachableLineRunes]) + "…"
	}
	return line
}

// batchModeOptionRe matches an explicit BatchMode ssh option (e.g.
// "-o BatchMode=yes" or "BatchMode=no"), case-insensitively. Anchored with \b
// so it doesn't false-positive on unrelated text that merely contains
// "BatchMode" as a substring of a longer token.
var batchModeOptionRe = regexp.MustCompile(`(?i)\bBatchMode\s*=\s*\S+`)

// hasExplicitBatchMode reports whether sshCmd already sets a BatchMode option,
// with any value. A user-supplied BatchMode=no is a deliberate choice and must
// be respected, not silently overridden to yes.
func hasExplicitBatchMode(sshCmd string) bool {
	return batchModeOptionRe.MatchString(sshCmd)
}

// connectTimeoutOptionRe matches an explicit ConnectTimeout ssh option, in the
// same forms batchModeOptionRe accepts.
var connectTimeoutOptionRe = regexp.MustCompile(`(?i)\bConnectTimeout\s*=\s*\S+`)

// plinkBatchArgRe matches plink's own non-interactive flag as a whole word;
// plink's flags are case-sensitive.
var plinkBatchArgRe = regexp.MustCompile(`(^|\s)-batch(\s|$)`)

// nonInteractiveSSHConnectTimeout bounds the TCP connect to an unreachable host,
// whose kernel default (~75-130s) would otherwise spend most of the pre-push
// checkpoint budget on one attempt. Generous for any reachable host, including
// one behind a slow-starting ProxyCommand, whose banner wait ssh's
// ConnectTimeout also bounds.
const nonInteractiveSSHConnectTimeout = "60"

// withBatchModeSSH returns env with GIT_SSH_COMMAND set so the ssh client git
// runs cannot prompt: OpenSSH and unrecognized clients get BatchMode=yes, plink
// gets its equivalent -batch, and OpenSSH also gets a ConnectTimeout. The base
// invocation is resolved via gitremote.ResolveSSH, so a custom ssh command
// isn't silently discarded, and only options the client accepts are added. An
// option already set explicitly is left as the user chose it — an existing
// BatchMode=no is deliberate — so the result is idempotent. env is returned
// unchanged when nothing needs adding, including when git config can't be read.
func withBatchModeSSH(ctx context.Context, env []string) []string {
	const key = "GIT_SSH_COMMAND="
	ssh, ok := gitremote.ResolveSSH(ctx, "", env)
	if !ok {
		return env
	}
	var opts string
	switch ssh.Variant {
	case gitremote.SSHVariantOpenSSH, gitremote.SSHVariantAuto:
		if !hasExplicitBatchMode(ssh.Command) {
			opts += " -o BatchMode=yes"
		}
		// Command-line -o beats ~/.ssh/config, so a ConnectTimeout set there is
		// overridden here; one set on the command itself is left alone.
		// Unrecognized clients get BatchMode only, as before: wrappers that
		// exec ssh "$@" need it, but a timeout is not ours to impose on them.
		if ssh.Variant == gitremote.SSHVariantOpenSSH && !connectTimeoutOptionRe.MatchString(ssh.Command) {
			opts += " -o ConnectTimeout=" + nonInteractiveSSHConnectTimeout
		}
	case gitremote.SSHVariantPlink:
		if !plinkBatchArgRe.MatchString(ssh.Command) {
			opts += " -batch"
		}
	case gitremote.SSHVariantNoOptions:
	}
	if opts == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if strings.HasPrefix(e, key) {
			continue
		}
		out = append(out, e)
	}
	return append(out, key+ssh.Command+opts)
}

// applyNonInteractiveSSH sets BatchMode SSH on cmd when ctx is marked
// non-interactive (see WithNonInteractiveSSH). No-op otherwise, so foreground
// commands keep their interactive prompt behavior.
func applyNonInteractiveSSH(ctx context.Context, cmd *exec.Cmd) {
	if !nonInteractiveSSHFromContext(ctx) {
		return
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = withBatchModeSSH(ctx, cmd.Env)
}

// FullRefDepth is the absolute --depth that fully fetches one ref's history,
// healing a prior --depth=1 shallow boundary on it. It is far above any
// realistic checkpoint history length, while staying below math.MaxInt32
// (2147483647), which git special-cases as a global unshallow that would also
// deepen an unrelated shallow source tree.
const FullRefDepth = 1_000_000_000

// FetchOptions configures a git fetch operation.
type FetchOptions struct {
	Remote   string   // remote name or URL (required)
	RefSpecs []string // one or more refspecs / object hashes
	NoTags   bool     // adds --no-tags
	NoFilter bool     // when true, skips --filter=blob:none even if filtered fetches are enabled
	// Shallow adds --depth=1 to fetch only the tip commit and its tree. Use
	// for tip-only probes (e.g. resolving the latest checkpoint metadata)
	// where ancestry isn't needed. Creates .git/shallow state — callers that
	// later require full history should opt into Unshallow on a follow-up
	// fetch.
	Shallow bool
	// Unshallow adds --unshallow when the repository is currently shallow,
	// triggering git to download the rest of the history for the fetched ref.
	// Set this on metadata-repair / reconcile paths that need complete
	// checkpoint ancestry. Do not set on generic branch fetches — it would
	// silently convert a deliberately-shallow user clone into a full one.
	Unshallow bool
	// Depth adds --depth=<Depth>, fetching the refspec to this absolute depth.
	// Unlike Unshallow (which is repo-global) this is ref-scoped: it fully
	// fetches the named branch — healing a prior shallow boundary on it — while
	// leaving an independently-shallow source-tree clone untouched, and it does
	// not introduce shallowness on a full repo when the value exceeds the
	// branch's length. Use a value above the branch's realistic length but below
	// math.MaxInt32 (2147483647), which git special-cases as a global unshallow.
	// Ignored when zero or when Shallow is set. FullRefDepth is the value to use.
	Depth     int
	Dir       string   // working directory (empty = CWD)
	ExtraArgs []string // additional flags before remote
	// RecurseSubmodules leaves submodule recursion to git's configuration
	// instead of turning it off. Set it when fetching a branch the user will
	// check out: with submodule.recurse=true the checkout needs the submodule
	// commits. Checkpoint data never does.
	RecurseSubmodules bool
	// AbortStalled kills a fetch that goes stallAbortIdle without git printing
	// anything, for callers whose transfer can legitimately take longer than a
	// fixed per-fetch deadline. It requests --progress so git reports the
	// transfer while it runs.
	AbortStalled bool
}

// Fetch runs git fetch with checkpoint token injection and optional
// filtered fetches (--filter=blob:none when settings enable it).
// GIT_TERMINAL_PROMPT=0 is always set.
//
// Callers that pass a remote name (e.g., "origin") and want filtered fetches to
// resolve the name to a URL (to avoid persisting promisor settings) should call
// ResolveFetchTarget first and pass the resolved target as opts.Remote.
func Fetch(ctx context.Context, opts FetchOptions) ([]byte, error) {
	args := []string{"fetch", "--no-auto-gc", "--no-write-fetch-head"}
	if opts.NoTags {
		args = append(args, "--no-tags")
	}
	if !opts.RecurseSubmodules {
		args = append(args, "--recurse-submodules=no")
	}
	args = append(args, opts.ExtraArgs...)
	if opts.AbortStalled {
		args = append(args, "--progress")
	}
	switch {
	case opts.Shallow:
		args = append(args, "--depth=1")
	case opts.Depth > 0:
		args = append(args, fmt.Sprintf("--depth=%d", opts.Depth))
	case opts.Unshallow && isShallowRepository(ctx, opts.Dir):
		args = append(args, "--unshallow")
	}
	filtered := !opts.NoFilter && settings.IsFilteredFetchesEnabled(ctx)
	if filtered {
		args = append(args, "--filter=blob:none")
	}
	args = append(args, opts.Remote)
	args = append(args, opts.RefSpecs...)

	// A filtered fetch from a URL makes git record a URL-keyed remote section
	// (remote.<url>.*) so it can lazy-fetch filtered-out objects later. That
	// section also turns the URL into a phantom remote that `git fetch --all`
	// and `git remote update` keep dialing. When this fetch is the one creating
	// the section, stamp skipFetchAll so bulk fetches skip our adhoc remote.
	// Remotes that already existed are left untouched so we never rewrite the
	// user's config.
	var stampURL string
	var stampCandidate, existedBefore bool
	if filtered && IsURL(opts.Remote) {
		stampCandidate = true
		stampURL = opts.Remote
		if token := strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar)); token != "" && isValidToken(token) {
			// With a checkpoint token, newCommand rewrites SSH targets to HTTPS
			// and removes URL credentials, and git records the section under the rewritten URL.
			stampURL = resolveTargetForTokenAuth(ctx, opts.Dir, stampURL, false).remote
		}
		existedBefore = gitRemoteSectionExists(ctx, opts.Dir, stampURL)
	}

	cmdCtx, cancelCmd := context.WithCancelCause(ctx)
	defer cancelCmd(nil)
	run := (*exec.Cmd).CombinedOutput
	if opts.AbortStalled {
		run = func(cmd *exec.Cmd) ([]byte, error) { return runAbortingStalls(cmd, cancelCmd) }
	}
	out, err := runCommand(cmdCtx, opts.Dir, run, args...)

	if stampCandidate && !existedBefore {
		stampNewlyCreatedRemote(ctx, opts.Dir, stampURL)
	}

	if err != nil {
		if cause := context.Cause(cmdCtx); errors.Is(cause, ErrFetchStalled) {
			err = cause
		}
		return out, errWithGitOutput(fmt.Errorf("git fetch: %w", err), out, opts.Remote)
	}
	return out, nil
}

// stampNewlyCreatedRemote stamps a URL-keyed remote section that this fetch just
// created. Git writes remote.<url>.promisor eagerly during connection setup, so
// a filtered fetch that later fails still leaves the phantom remote behind;
// stamping here — rather than only on fetch success — keeps it from lingering
// unstamped forever (the section then exists on the next attempt, so it never
// looks "new" again). Re-checking existence keeps us from inventing a section
// when the fetch died before git wrote anything.
//
// The git-config commands run on a context detached from the fetch's deadline:
// a filtered fetch that timed out leaves ctx already past its deadline, and
// inheriting it would make these local commands fail immediately and leave the
// phantom unstamped — the very miss this stamping exists to prevent.
func stampNewlyCreatedRemote(ctx context.Context, dir, url string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stampConfigTimeout)
	defer cancel()
	if gitRemoteSectionExists(ctx, dir, url) {
		markRemoteSkipped(ctx, dir, url)
	}
}

// markRemoteSkipped stamps skipFetchAll on a URL-keyed remote section so
// `git fetch --all` and `git remote update` skip it. Called only for remotes
// this fetch just created, so an adhoc checkpoint URL never lingers as a phantom
// remote that bulk fetches keep dialing.
// Best-effort: the git config write is not worth failing the fetch over, so
// failures only log.
func markRemoteSkipped(ctx context.Context, dir, url string) {
	fullKey := "remote." + url + ".skipFetchAll"
	cmd := exec.CommandContext(ctx, "git", "config", "--local", fullKey, "true")
	if dir != "" {
		cmd.Dir = dir
	}
	if out, cfgErr := cmd.CombinedOutput(); cfgErr != nil {
		redactedURL := RedactURL(url)
		// The output can echo the key, which embeds the URL — and a URL can
		// carry credentials. Redact before logging.
		msg := strings.TrimSpace(strings.ReplaceAll(string(out), url, redactedURL))
		logging.Warn(ctx, "failed to mark remote config entry as skipped for bulk fetches",
			slog.String("url", redactedURL),
			slog.String("output", msg),
			slog.String("error", cfgErr.Error()),
		)
	}
}

// gitRemoteSectionExists reports whether a remote.<url>.* config section already
// exists in the local git config. Used to tell whether a filtered URL fetch is
// about to create a new URL-keyed remote, so we only stamp remotes we create and
// never rewrite ones the user already has.
func gitRemoteSectionExists(ctx context.Context, dir, url string) bool {
	cmd := exec.CommandContext(ctx, "git", "config", "--local", "--list", "--name-only")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	// Each name is "remote.<url>.<key>". Git config keys carry no dots, so the
	// final dotted component is the key and everything between "remote." and it
	// is the subsection (the URL, whose case git preserves). Compare the
	// subsection exactly so a longer URL that shares a prefix (e.g. a
	// ".../repo.git" section vs a ".../repo" fetch) is not a false match.
	for line := range strings.SplitSeq(string(out), "\n") {
		rest, ok := strings.CutPrefix(line, "remote.")
		if !ok {
			continue
		}
		lastDot := strings.LastIndexByte(rest, '.')
		if lastDot < 0 {
			continue
		}
		if rest[:lastDot] == url {
			return true
		}
	}
	return false
}

// FetchBlobs fetches specific objects (typically blobs) by hash from a remote.
// Uses `git fetch-pack` rather than `git fetch` because the high-level
// porcelain enforces partial-clone integrity checks that reject blob-only
// responses with "did not send all necessary objects". Plumbing skips those
// checks — it just downloads the requested objects into .git/objects/pack
// and exits — which is exactly what we want when grabbing individual blobs
// by SHA. Works against GitHub for any reachable object, including blobs.
//
// The remote should be a URL (not a remote name) to avoid persisting promisor
// settings onto the named remote. Use FetchURL to obtain the URL.
func FetchBlobs(ctx context.Context, remote string, hashes []string) error {
	args := []string{"fetch-pack", remote}
	args = append(args, hashes...)

	output, err := runCommand(ctx, "", (*exec.Cmd).CombinedOutput, args...)
	if err != nil {
		redactedURL := RedactURL(remote)
		msg := strings.TrimSpace(strings.ReplaceAll(string(output), remote, redactedURL))
		if msg != "" {
			return fmt.Errorf("git fetch-pack from %s: %s: %w", redactedURL, msg, err)
		}
		return fmt.Errorf("git fetch-pack from %s: %w", redactedURL, err)
	}
	return nil
}

// PushResult holds raw porcelain output from git push.
type PushResult struct {
	Output string
}

// PushOptions configures a git push operation.
type PushOptions struct {
	Remote    string
	RefSpecs  []string
	ExtraArgs []string // additional flags before remote
	Dir       string
	// GitDir names the repository with --git-dir, for a bare repository the
	// caller owns, which safe.bareRepository=explicit would refuse to
	// discover from Dir.
	GitDir string
}

// Push runs git push --no-verify --porcelain with token injection.
// GIT_TERMINAL_PROMPT=0 is always set.
func Push(ctx context.Context, remote, refSpec string) (PushResult, error) {
	return PushWithOptions(ctx, PushOptions{
		Remote:   remote,
		RefSpecs: []string{refSpec},
	})
}

// PushWithOptions runs git push --no-verify --porcelain with token injection.
// GIT_TERMINAL_PROMPT=0 is always set.
func PushWithOptions(ctx context.Context, opts PushOptions) (PushResult, error) {
	pushTarget, err := resolvePushCommandTarget(ctx, opts.Remote)
	if err != nil {
		return PushResult{}, fmt.Errorf("resolve push target: %w", err)
	}

	args := []string{"push", "--no-verify", "--porcelain", "--recurse-submodules=no"}
	args = append(args, opts.ExtraArgs...)
	args = append(args, pushTarget)
	args = append(args, opts.RefSpecs...)

	if opts.GitDir != "" {
		ctx = withGitDir(ctx, opts.GitDir)
	}
	output, err := runCommand(ctx, opts.Dir, (*exec.Cmd).CombinedOutput, args...)
	if err != nil {
		return PushResult{Output: string(output)}, fmt.Errorf("git push: %w", formatGitPushError(ctx, err, output, pushTarget))
	}
	return PushResult{Output: string(output)}, nil
}

// PushError retains bounded Git diagnostics in two forms: a single-line Error
// for logging and Output with the original line breaks for terminal display.
// Both mask the push target's embedded credentials; neither scans remote text
// for secrets, which would destroy actionable push-protection unblock URLs.
type PushError struct {
	cause  error
	detail string
	output string
}

func (e *PushError) Error() string {
	return fmt.Sprintf("%v (%s)", e.cause, e.detail)
}

func (e *PushError) Unwrap() error { return e.cause }

// Output returns Git's bounded diagnostics without error wrappers, preserving
// line breaks and indentation. It is not the unbounded raw PushResult.Output.
func (e *PushError) Output() string { return e.output }

// formatGitPushError enriches a failed push with git's own output, so a caller
// that logs only the error still learns why the remote said no.
//
// formatGitCommandError cannot do this job: it reads exitErr.Stderr, which the
// os/exec contract populates only for Output(), and Push uses CombinedOutput().
// The remote's reason — "push declined due to repository rule violations" from a
// secret-scanning or ruleset block, "non-fast-forward", "repository not found",
// an auth failure — therefore lives in the combined output, and dropping it
// leaves the caller with a bare "git push: exit status 1". That is not enough to
// act on: a checkpoint ref rejected for its content retries on every push and
// stays queued forever, and the only way to see the cause was to reproduce the
// push by hand.
//
// Error output is collapsed to one line and capped for log attributes; PushError
// also retains capped multiline output for the terminal. A URL-shaped target is
// redacted first in both forms because git echoes the
// remote back into its messages and a URL may carry credentials (same reasoning
// as formatGitCommandError and FetchBlobs).
func formatGitPushError(ctx context.Context, err error, output []byte, remote string) error {
	if err == nil {
		return nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("deadline exceeded: %w", err)
	}
	detail := gitOutputDetail(output, remote)
	if detail == "" {
		return err
	}
	return &PushError{
		cause:  err,
		detail: elideMiddle(strings.Join(strings.Fields(detail), " "), maxPushErrorDetail),
		output: elideMiddle(detail, maxPushErrorDetail),
	}
}

// gitOutputDetail trims git's combined output and redacts a URL-shaped target
// out of it, because git echoes the remote back into its messages and a URL may
// carry credentials (same reasoning as formatGitCommandError and FetchBlobs).
// Returns "" when git produced no output — which is what a process killed by a
// cancelled context or an exhausted budget does.
func gitOutputDetail(output []byte, remote string) string {
	detail := strings.TrimSpace(finalProgressText(string(output)))
	if detail == "" || remote == "" {
		return detail
	}
	return strings.ReplaceAll(detail, remote, RedactURLOrPath(remote))
}

// finalProgressText keeps, for each line, only what a terminal would end up
// showing: git's progress meters redraw a line in place with \r, so everything
// before a line's last \r was overwritten. A trailing \r is a CRLF line ending,
// not a redraw.
func finalProgressText(output string) string {
	if !strings.Contains(output, "\r") {
		return output
	}
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if j := strings.LastIndexByte(line, '\r'); j >= 0 {
			line = line[j+1:]
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// errWithGitOutput annotates err with git's own output, or returns err unchanged
// when git produced none.
//
// The output annotates the error, it never replaces it: substituting the output
// yielded an empty message precisely when git was killed, leaving no cause and
// nothing for errors.Is to match.
//
// Deliberately not a *PushError, though it shares the folding: that type is how
// checkpointRefRejectionReason recognises a push the remote refused, so handing
// one back for a failed fetch would let a fetch failure be read as a rejection.
func errWithGitOutput(err error, output []byte, remote string) error {
	detail := gitOutputDetail(output, remote)
	if detail == "" {
		return err
	}
	return fmt.Errorf("%w (%s)", err, elideMiddle(strings.Join(strings.Fields(detail), " "), maxPushErrorDetail))
}

// elideMiddle shortens s to at most limit runes by dropping the middle, keeping
// both ends.
//
// Truncating the tail would be wrong here, which is the whole reason this is not
// a plain slice: git prints the remote's banner first and its own verdict last,
// so the decisive lines — "! <ref> [remote rejected] (<reason>)", "error: failed
// to push some refs" — are at the END of the output. A head-only cut discards
// exactly what the caller needs, and does so precisely when the output is long,
// which is when a remote has the most to say. GitHub's push-protection block is
// the worked example: several hundred characters of banner and unblock URLs per
// offending secret, and only then "(push declined due to repository rule
// violations)".
//
// The tail gets the larger share for that reason. The cut is rune-aware because
// git's own output carries multi-byte characters (em dashes in GitHub banners,
// its own "…"), and slicing bytes through one would put invalid UTF-8 into a log
// record.
func elideMiddle(s string, limit int) string {
	if limit <= 0 || len([]rune(s)) <= limit {
		return s
	}
	const marker = " […] "
	budget := limit - len([]rune(marker))
	if budget < 2 {
		return string([]rune(s)[:limit])
	}
	head := budget / 3
	tail := budget - head
	r := []rune(s)
	return string(r[:head]) + marker + string(r[len(r)-tail:])
}

// maxPushErrorDetail bounds the git output folded into a push or fetch error, in runes.
// Push output carries per-secret push-protection banners and progress lines and
// can run to several KB; this keeps the error usable as a log attribute while
// leaving room for both ends of a long rejection.
const maxPushErrorDetail = 2000

// LsRemoteInDir is like LsRemote but runs in a specific directory.
func LsRemoteInDir(ctx context.Context, dir, remote string, patterns ...string) ([]byte, error) {
	return lsRemote(ctx, dir, remote, patterns...)
}

func lsRemote(ctx context.Context, dir, remote string, patterns ...string) ([]byte, error) {
	args := append([]string{"ls-remote", remote}, patterns...)
	out, err := runCommand(ctx, dir, (*exec.Cmd).Output, args...)
	if err != nil {
		return out, fmt.Errorf("git ls-remote: %w", formatGitCommandError(ctx, err, remote))
	}
	return out, nil
}

// formatGitCommandError enriches an exec error from git Output() so callers see
// useful detail: context deadline expiry by name, and git's stderr (auth denied,
// repository not found, DNS) which ExitError otherwise hides behind "exit status N".
// When remote is a URL it may carry credentials that git echoes into stderr;
// those are redacted before the error is returned (same pattern as FetchBlobs).
func formatGitCommandError(ctx context.Context, err error, remote string) error {
	if err == nil {
		return nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("deadline exceeded: %w", err)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
			if remote != "" {
				stderr = strings.ReplaceAll(stderr, remote, RedactURLOrPath(remote))
			}
			// Collapse whitespace so multi-line git stderr stays one log/attr value.
			stderr = strings.Join(strings.Fields(stderr), " ")
			return fmt.Errorf("%w (%s)", err, stderr)
		}
	}
	return err
}

// IsURL returns true if the target looks like a URL rather than a git remote name.
func IsURL(target string) bool {
	return strings.Contains(target, "://") || strings.Contains(target, "@")
}

// ResolveFetchTarget returns the git fetch target to use. When filtered
// fetches are enabled, configured remotes are resolved to their URL so git does
// not persist promisor settings onto the remote name.
func ResolveFetchTarget(ctx context.Context, target string) (string, error) {
	if IsURL(target) || isLocalPath(target) || !settings.IsFilteredFetchesEnabled(ctx) {
		return target, nil
	}
	url, err := GetRemoteURL(ctx, target)
	if err != nil {
		return "", fmt.Errorf("get remote URL: %w", err)
	}
	return url, nil
}

// isShallowRepository returns true when the git repository at dir is shallow.
// An empty dir inherits the parent process's working directory, matching the
// semantics callers use when invoking Fetch with empty FetchOptions.Dir.
func isShallowRepository(ctx context.Context, dir string) bool {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--is-shallow-repository")
	cmd.Dir = dir
	disableTerminalPrompt(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// runCommand builds a checkpoint git command (see newCommand) and executes it
// with run, one of exec.Cmd's output methods. GIT_TERMINAL_PROMPT=0 is always set.
func runCommand(ctx context.Context, dir string, run func(*exec.Cmd) ([]byte, error), args ...string) ([]byte, error) {
	cmd := newCommand(ctx, dir, args...)
	disableTerminalPrompt(cmd)
	out, err := run(cmd)
	if err != nil && slices.ContainsFunc(cmd.Args, isTokenHelperArg) && looksLikeTokenAuthFailure(out, err) {
		err = fmt.Errorf("%w; if %s has access, check for a .netrc entry or http.extraHeader for this host, which git may use instead (actions/checkout sets one unless persist-credentials is false)", err, CheckpointTokenEnvVar)
	}
	return out, err
}

// tokenAuthFailureRe matches git's messages for a rejected login and for one
// without access: servers answer 403, or 404 to hide the repository.
var tokenAuthFailureRe = regexp.MustCompile(`(?i)authentication failed for|returned error: 403|repository '.*' not found`)

func looksLikeTokenAuthFailure(out []byte, err error) bool {
	var exitErr *exec.ExitError
	return tokenAuthFailureRe.Match(out) || errors.As(err, &exitErr) && tokenAuthFailureRe.Match(exitErr.Stderr)
}

// newCommand creates an exec.Cmd for a git operation in dir (empty = CWD) that may
// need checkpoint token authentication. If ENTIRE_CHECKPOINT_TOKEN is set:
//   - an SSH target is replaced by the equivalent HTTPS URL so git uses HTTP
//     transport and asks for credentials: a URL in the args, a remote name through
//     insteadOf config, which keeps the name;
//   - credentials in the target's URLs are removed, because git would use them
//     instead of the token;
//   - a credential helper that answers with the token is then configured with
//     "git -c", scoped to the target's origin.
//
// If rewriting fails (unparseable URL, missing owner/repo) the command runs
// unmodified and a one-shot warning is printed.
// For empty/unset tokens, the command is returned unmodified.
//
// The remote is extracted from args by skipping the git subcommand and any flags
// (arguments starting with "-"). For example, in
// ["push", "--no-verify", "origin", "main"], the remote is "origin".
func newCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	token := strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar))

	mkCmd := func(finalArgs []string) *exec.Cmd {
		if gitDir := gitDirFromContext(ctx); gitDir != "" {
			finalArgs = append([]string{"--git-dir", gitDir}, finalArgs...)
		}
		c := exec.CommandContext(ctx, "git", finalArgs...)
		c.Dir = dir
		c.Stdin = nil // Disconnect stdin to prevent hanging in hook context
		terminateOnCancel(c)
		// Fail fast on interactive SSH prompts (e.g. a key passphrase with no
		// ssh-agent) when the caller marked ctx non-interactive.
		applyNonInteractiveSSH(ctx, c)
		return c
	}

	if token == "" {
		return mkCmd(args)
	}

	if !isValidToken(token) {
		fmt.Fprintf(os.Stderr, "[entire] Warning: %s contains invalid characters (CR, LF, or other control chars) — token ignored\n", CheckpointTokenEnvVar)
		return mkCmd(args)
	}

	target := extractRemoteFromArgs(args)
	if target == "" {
		return mkCmd(args)
	}

	resolved := resolveTargetForTokenAuth(ctx, dir, target, args[0] == "push")
	if resolved.remote != target {
		args = replaceFirstPositional(args, resolved.remote)
	}
	origins := tokenOrigins(resolved.httpsURLs)
	if len(origins) == 0 {
		if resolved.protocol == ProtocolSSH {
			sshTokenWarningOnce.Do(func() {
				fmt.Fprintf(os.Stderr, "[entire] Warning: %s is set but remote uses SSH — token ignored for SSH remotes\n", CheckpointTokenEnvVar)
			})
		}
		// Otherwise a local path, or resolution failed — don't inject.
		return mkCmd(args)
	}

	cmd := mkCmd(append(checkpointTokenArgs(origins), args...))
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(appendGitConfigEnv(cmd.Env, resolved.rewrites), CheckpointTokenEnvVar+"="+token)
	return cmd
}

// tokenTarget is a git target prepared for token auth.
type tokenTarget struct {
	remote   string // target to pass to git, possibly rewritten
	protocol string // "" when resolution fails (local path, nonexistent remote, unparseable URL)
	// httpsURLs are the URLs the token is meant for.
	httpsURLs []string
	// rewrites are url.<base>.insteadOf config entries (key, value). They can
	// contain credentials, so pass them through the environment.
	rewrites [][2]string
}

// resolveTargetForTokenAuth resolves a git target (remote name or URL) for token
// auth: SSH URLs are rewritten to the equivalent HTTPS URL, and credentials in
// HTTPS URLs are removed.
//
// A remote name resolves to the URLs git contacts for it, after insteadOf: its
// fetch URL, or with push every push URL. An SSH push URL stays as it is unless
// the fetch URL is SSH too: that host may be set up for SSH only. A URL stands for
// itself, so if git rewrites it to another host, that host is not covered.
//
// This is only meaningful when ENTIRE_CHECKPOINT_TOKEN is set; callers gate on
// that themselves.
func resolveTargetForTokenAuth(ctx context.Context, dir, target string, push bool) tokenTarget {
	res := tokenTarget{remote: target}
	if target == "" || isLocalPath(target) {
		return res
	}
	if IsURL(target) {
		return resolveURLForTokenAuth(ctx, dir, target)
	}

	urls, err := remoteURLs(ctx, dir, target, push)
	if err != nil {
		return res
	}
	wanted := slices.Clone(urls)
	for i, rawURL := range urls {
		info, err := ParseURL(rawURL)
		if err != nil {
			continue
		}
		protocol := info.Protocol
		if protocol == ProtocolSSH && (!push || isSSHRemote(ctx, dir, target)) {
			if httpsURL, ok := deriveTokenOriginURL(rawURL); ok {
				wanted[i], protocol = httpsURL, ProtocolHTTPS
			}
		}
		if protocol == ProtocolHTTPS {
			wanted[i] = stripURLUserinfo(wanted[i])
			res.httpsURLs = append(res.httpsURLs, wanted[i])
		}
		if res.protocol != ProtocolHTTPS {
			res.protocol = protocol
		}
	}
	if !slices.Equal(urls, wanted) {
		res.rewrites = remoteURLRewrites(ctx, dir, target, push, wanted)
	}
	return res
}

func resolveURLForTokenAuth(ctx context.Context, dir, target string) tokenTarget {
	info, err := ParseURL(target)
	if err != nil {
		return tokenTarget{remote: target}
	}
	if info.Protocol == ProtocolSSH {
		httpsURL, ok := deriveTokenOriginURL(target)
		if !ok {
			return tokenTarget{remote: target, protocol: ProtocolSSH}
		}
		target = httpsURL
	} else if info.Protocol != ProtocolHTTPS {
		return tokenTarget{remote: target, protocol: info.Protocol}
	}

	target = stripURLUserinfo(target)
	res := tokenTarget{remote: target, protocol: ProtocolHTTPS, httpsURLs: []string{target}}
	// insteadOf can add credentials for the same host.
	if out, err := gitOutput(ctx, dir, "ls-remote", "--get-url", target); err == nil {
		effective := strings.TrimSpace(out)
		clean := stripURLUserinfo(effective)
		if clean != effective && slices.Equal(tokenOrigins([]string{clean}), tokenOrigins(res.httpsURLs)) {
			res.rewrites = [][2]string{{"url." + clean + ".insteadOf", target}}
		}
	}
	return res
}

// remoteURLs returns the URLs git contacts for a remote name, after insteadOf.
func remoteURLs(ctx context.Context, dir, name string, push bool) ([]string, error) {
	if push {
		return gitremote.GetPushURLsInDir(ctx, dir, nil, name) //nolint:wrapcheck // callers only check for failure
	}
	fetchURL, err := gitremote.GetRemoteURLInDir(ctx, dir, name)
	return []string{fetchURL}, err //nolint:wrapcheck // callers only check for failure
}

// isSSHRemote reports whether the fetch URL of a remote name is SSH.
func isSSHRemote(ctx context.Context, dir, name string) bool {
	fetchURL, err := gitremote.GetRemoteURLInDir(ctx, dir, name)
	if err != nil {
		return false
	}
	info, err := ParseURL(fetchURL)
	return err == nil && info.Protocol == ProtocolSSH
}

// remoteURLRewrites returns config entries that make git contact wanted instead of
// the URLs of a remote name, keeping the name so git still updates its tracking
// refs. Git applies the longest matching insteadOf, once, so an entry for the
// complete configured URL replaces any shorter rule. Returns nil if the configured
// URLs cannot be matched up.
func remoteURLRewrites(ctx context.Context, dir, name string, push bool, wanted []string) [][2]string {
	var configured []string
	key := "insteadOf"
	if push {
		configured = configuredURLs(ctx, dir, "remote."+name+".pushurl")
	}
	if len(configured) == 0 {
		configured = configuredURLs(ctx, dir, "remote."+name+".url")
		if push {
			key = "pushInsteadOf" // git ignores it for an explicit pushurl
		} else if len(configured) > 1 {
			configured = configured[:1]
		}
	}
	if len(configured) != len(wanted) {
		return nil
	}
	var rewrites [][2]string
	for i, u := range configured {
		rewrites = append(rewrites, [2]string{"url." + wanted[i] + "." + key, u})
	}
	return rewrites
}

// configuredURLs returns the values of a remote's url or pushurl key as written in
// the config. An empty value clears the ones before it.
func configuredURLs(ctx context.Context, dir, key string) []string {
	out, err := gitOutput(ctx, dir, "config", "-z", "--get-all", key)
	if err != nil {
		return nil
	}
	var urls []string
	for value := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if value == "" {
			urls = nil
			continue
		}
		urls = append(urls, value)
	}
	return urls
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if gitDir := gitDirFromContext(ctx); gitDir != "" {
		cmd.Env = append(os.Environ(), "GIT_DIR="+gitDir)
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

// stripURLUserinfo removes "user:password@" from an HTTPS URL, leaving the rest
// as written.
func stripURLUserinfo(rawURL string) string {
	scheme, rest, ok := strings.Cut(rawURL, "://")
	if !ok {
		return rawURL
	}
	authority := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority = rest[:i]
	}
	return scheme + "://" + rest[strings.LastIndexByte(authority, '@')+1:]
}

// tokenHostRe matches a host name or IP address with an optional port. Other
// characters url.Parse accepts have a meaning in checkpointTokenArgs' config keys:
// git splits "-c key=value" at the first "=", and "*" matches other hosts.
var tokenHostRe = regexp.MustCompile(`^([A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(:[0-9]+)?$`)

// tokenOrigins returns the distinct origins ("https://host:port") of urls, without
// those whose host does not match tokenHostRe.
func tokenOrigins(urls []string) []string {
	var origins []string
	for _, rawURL := range urls {
		u, err := url.Parse(rawURL)
		if err != nil || !tokenHostRe.MatchString(u.Host) {
			continue
		}
		if origin := u.Scheme + "://" + u.Host; !slices.Contains(origins, origin) {
			origins = append(origins, origin)
		}
	}
	return origins
}

// replaceFirstPositional returns a copy of args with the first non-flag
// argument after args[0] (the git subcommand) replaced by newTarget. Callers
// use this to rewrite a remote name/URL after resolution without mutating the
// original slice.
func replaceFirstPositional(args []string, newTarget string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 1; i < len(out); i++ {
		if !strings.HasPrefix(out[i], "-") {
			out[i] = newTarget
			return out
		}
	}
	return out
}

// extractRemoteFromArgs finds the remote URL or name from git command args.
// It skips the subcommand (first arg) and any flags (args starting with "-"),
// returning the first positional argument, which is the remote for push/fetch/ls-remote.
func extractRemoteFromArgs(args []string) string {
	if len(args) < 2 {
		return ""
	}
	// Skip subcommand (e.g., "push", "fetch", "ls-remote").
	for _, arg := range args[1:] {
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
	}
	return ""
}

// checkpointTokenHelper is a git credential helper that answers with the token
// from the environment. Git runs it with sh on every platform.
const checkpointTokenHelper = `!f() { test "$1" = get && printf 'username=x-access-token\npassword=%s\n' "$` + CheckpointTokenEnvVar + `"; }; f`

// checkpointTokenArgs returns the "git -c" options that configure
// checkpointTokenHelper for origins. Git asks it when a server wants credentials,
// and asks again for the host it ends up on after a redirect, so the token stays
// with origins; an http.extraHeader would not.
//
// Options rather than GIT_CONFIG_* variables: git applies them after the "git -c"
// options of the user's own push, which a hook inherits in GIT_CONFIG_PARAMETERS.
// They name the token's variable, not its value.
//
// Other helpers are cleared for origins, so none stores the token or drops its own
// entry when the token is rejected. As for any helper, a matching .netrc entry and
// a configured Authorization header take precedence.
func checkpointTokenArgs(origins []string) []string {
	var args []string
	for _, origin := range origins {
		key := "credential." + origin + ".helper="
		args = append(args, "-c", key, "-c", key+checkpointTokenHelper)
	}
	return args
}

func isTokenHelperArg(arg string) bool {
	return strings.HasSuffix(arg, ".helper="+checkpointTokenHelper)
}

// appendGitConfigEnv appends config entries (key, value) as GIT_CONFIG_* env vars.
//
// Existing GIT_CONFIG_KEY_*/GIT_CONFIG_VALUE_* entries are preserved; the new
// ones are appended from the next free index and GIT_CONFIG_COUNT is updated
// accordingly. This keeps caller-injected git config (e.g., safe.directory,
// custom CA settings) intact.
func appendGitConfigEnv(baseEnv []string, entries [][2]string) []string {
	if len(entries) == 0 {
		return baseEnv
	}
	existingCount := 0
	for _, e := range baseEnv {
		rest, ok := strings.CutPrefix(e, "GIT_CONFIG_COUNT=")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(rest); err == nil && n > 0 {
			existingCount = n
		}
	}

	// Strip the old GIT_CONFIG_COUNT entry (we'll emit a new one) but keep
	// GIT_CONFIG_KEY_*/GIT_CONFIG_VALUE_* entries in place.
	env := make([]string, 0, len(baseEnv)+1+2*len(entries))
	for _, e := range baseEnv {
		if strings.HasPrefix(e, "GIT_CONFIG_COUNT=") {
			continue
		}
		env = append(env, e)
	}

	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", existingCount+len(entries)))
	for i, entry := range entries {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", existingCount+i, entry[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", existingCount+i, entry[1]),
		)
	}
	return env
}

// isValidToken returns false if the token contains control characters (bytes < 0x20
// or 0x7F). This prevents HTTP header injection via CR/LF or other control chars
// embedded in the token value.
func isValidToken(token string) bool {
	for _, b := range []byte(token) {
		if b < 0x20 || b == 0x7F {
			return false
		}
	}
	return true
}

// resolvePushCommandTarget returns the target to pass to git push. When a
// dedicated checkpoint_remote is configured, the checkpoint URL is returned so
// the push is routed to the separate checkpoint repo. Otherwise the remote
// name is returned unchanged so git uses its own config, updates the
// refs/remotes/<name>/<branch> tracking ref, and subsequent calls can use that
// tracking ref to skip redundant pushes.
//
// SSH→HTTPS coercion for token auth is handled by newCommand, which rewrites
// the command args or injects per-host config, rather than being baked into
// the target here.
func resolvePushCommandTarget(ctx context.Context, target string) (string, error) {
	if target == "" || IsURL(target) || isLocalPath(target) {
		return target, nil
	}

	pushTarget, enabled, err := PushURL(ctx, target)
	if err != nil {
		return "", err
	}
	if !enabled || pushTarget == "" {
		return target, nil
	}
	return pushTarget, nil
}

func isLocalPath(target string) bool {
	return filepath.IsAbs(target) || strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../")
}

// disableTerminalPrompt sets GIT_TERMINAL_PROMPT=0 on the command,
// initializing cmd.Env from os.Environ() if nil.
func disableTerminalPrompt(cmd *exec.Cmd) {
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
}

// stallAbortIdle is how long an AbortStalled fetch may print nothing before it
// is killed. A pack that goes through index-pack redraws its receive progress
// about once a second, but a fetch of fewer than fetch.unpackLimit objects (100
// by default) is unpacked without progress and prints nothing until it is done.
// The window must outlast such a fetch on a slow link; callers bound the total
// time separately.
var stallAbortIdle = 10 * time.Minute

// ErrFetchStalled is the cause of a fetch AbortStalled killed.
var ErrFetchStalled = errors.New("fetch stalled")

// runAbortingStalls runs cmd like CombinedOutput, but calls cancel, which must
// cancel cmd's context, once cmd has printed nothing for stallAbortIdle.
func runAbortingStalls(cmd *exec.Cmd, cancel context.CancelCauseFunc) ([]byte, error) {
	w := &activityWriter{last: time.Now()}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		return nil, err //nolint:wrapcheck // Fetch wraps the error
	}
	idle := stallAbortIdle
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(idle / 10)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if time.Since(w.lastWrite()) >= idle {
					cancel(fmt.Errorf("%w: no progress for %s", ErrFetchStalled, idle))
					return
				}
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	<-stopped
	return w.output(), err
}

// activityWriter collects a command's output and when it last wrote.
type activityWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	last time.Time
}

func (w *activityWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.last = time.Now()
	return w.buf.Write(p) //nolint:wrapcheck // bytes.Buffer never fails
}

func (w *activityWriter) lastWrite() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last
}

func (w *activityWriter) output() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Bytes()
}
