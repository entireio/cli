// Package gitremote provides general-purpose git remote URL utilities:
// parsing, resolving, and redacting remote URLs. It has no dependency on
// checkpoint, strategy, or settings packages.
package gitremote

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	// ProtocolSSH is the ssh transport, whichever of git's three spellings
	// named it: ssh://, git+ssh://, or ssh+git:// (see normalizeProtocol).
	ProtocolSSH   = "ssh"
	ProtocolHTTPS = "https"
	// ProtocolHTTP and ProtocolGit are the remaining schemes whose host is the
	// git host itself. ParseURL returns them for http:// and git:// remotes;
	// nothing derives such a URL, so they exist to be recognized.
	ProtocolHTTP = "http"
	ProtocolGit  = "git"
	// ProtocolEntire is the scheme of Entire's git remote helper (entire://).
	// These URLs carry a forge/namespace prefix before owner/repo.
	ProtocolEntire = "entire"
)

// Info holds the parsed components of a git remote URL.
// Host is the hostname only (never includes a port). Port is empty unless the
// source URL specified an explicit non-default port. Callers that need the
// combined "host[:port]" form should use HostPort.
//
// Forge is the short identifier of the upstream forge ("gh", "et", ...) used
// by the Entire trails API. It is populated from the path prefix on entire://
// URLs (entire://host/<forge>/owner/repo) and from a hostname lookup on
// direct git URLs (github.com → "gh"). It is empty for direct git URLs to
// unrecognized hosts, and for entire:// URLs without a forge segment.
type Info struct {
	Protocol string
	Host     string
	Port     string
	Forge    string
	Owner    string
	Repo     string
}

// hostToForge maps direct git hostnames to their forge identifier on the
// trails API. entire:// URLs carry the forge in the path instead and bypass
// this map.
var hostToForge = map[string]string{
	"github.com": ForgeGitHub,
}

// forgeToHost is the reverse of hostToForge: it maps a forge identifier back to
// its canonical public host. Used to recover the real forge host from an
// entire:// remote, whose Host is the Entire cluster rather than the forge.
var forgeToHost = func() map[string]string {
	m := make(map[string]string, len(hostToForge))
	for host, forge := range hostToForge {
		m[forge] = host
	}
	return m
}()

const (
	// ForgeGitHub is the entire:// path token for a GitHub mirror.
	ForgeGitHub = "gh"

	// ForgeNative is the entire:// path token for an Entire-native repo.
	// Exported so callers holding a parsed forge can ask the question without a
	// bare "et" literal.
	ForgeNative = "et"
)

// GitDirSuffix is the suffix git tools habitually append to a repo path. It is
// never part of a repo name Entire stores — see CutGitDirSuffix, and
// cli.gitDirSuffix for why names have to stay free of it.
const GitDirSuffix = ".git"

// CutGitDirSuffix removes a trailing GitDirSuffix in ANY case, reporting
// whether one was there. Every place in the CLI that asks Entire's `.git`
// question goes through it, so the answer cannot vary by call site — which it
// did, in five separate hand-rolled spellings, until this existed.
//
// Case-insensitive is the deliberate half of the choice, and it is not what
// canonical git does everywhere. Git draws the line by PURPOSE. When it is
// merely guessing a local directory name out of a URL the user pasted, it cuts
// case-sensitively (git_url_basename in dir.c: `strncmp(end - 4, ".git", 4)`,
// then one strip_suffix_mem). When the question is instead whether a path IS
// the reserved `.git` — a safety question, where a miss is a vulnerability —
// it matches with aggressive case-insensitivity and then some: is_hfs_dotgit
// (utf8.c) skips Unicode codepoints HFS+ ignores, and is_ntfs_dotgit (path.c)
// also admits `git~1`, trailing dots and spaces, and NTFS stream suffixes.
//
// Entire's uses fall on the reserved-spelling side of that line. `repo create`
// asks whether a name collides with a spelling git tooling reserves. The ref
// parsers ask which repository a path names — and the answer belongs to the
// server, not to a local directory heuristic. Entire's transport accepts the
// suffix on a repo path whatever its case, so a case-sensitive client
// disagrees with the server it is dialing:
// `git clone entire://…/et/acme/widgets.GIT` resolves while
// `entire repo clone /et/acme/widgets.GIT` reports no such repo.
//
// That reasoning is Entire's alone. GitHub's transport cuts the suffix
// case-sensitively (`github.com/git/git.GIT` is not found), so a URL a forge
// serves directly must not come through here — see splitOwnerRepo.
//
// The cut happens exactly once, as git's single strip_suffix_mem does, so
// "widgets.git.git" yields "widgets.git" rather than collapsing every dotted
// segment. Slicing the last four bytes is safe against a multi-byte final
// rune: a split rune decodes to RuneError, which never folds equal to ASCII.
func CutGitDirSuffix(name string) (string, bool) {
	if len(name) < len(GitDirSuffix) {
		return name, false
	}
	cut := len(name) - len(GitDirSuffix)
	if !strings.EqualFold(name[cut:], GitDirSuffix) {
		return name, false
	}
	return name[:cut], true
}

// pathForges are the forge tokens Entire uses in an entire:// URL path
// (`entire://<cluster-host>/<forge>/…`), mapped to the placeholder spelling of
// the two segments that follow — a mirror is addressed by owner, a native repo
// by project.
//
// Deliberately NOT derived from forgeToHost, which answers a different
// question: that map is upstream git hosts, and a native repo has no upstream
// host at all, which is exactly why "et" is absent there and present here.
// Conflating the two is what made `entire://et/<project>/<repo>` try to dial a
// cluster named "et" while `entire://gh/…` got an actionable message.
//
// The legacy "/git/" prefix is excluded on purpose: rows stamped with it are
// addressed internally by ULID and `entire repo clone` does not accept a /git/
// ref, so admitting it would have callers suggest a command that then fails.
var pathForges = map[string]string{
	ForgeGitHub: "<owner>/<repo>",
	ForgeNative: "<project>/<repo>",
}

// IsForgePathToken reports whether forge is one of the forge tokens Entire uses
// in an entire:// path ("gh", "et"). It rejects forge hostnames ("github.com")
// and any other unrecognized value, so a caller parsing a bare
// forge/owner/repo triple can fail clearly instead of forwarding a malformed
// forge, and a caller holding a URL can tell a forge id typed in the
// cluster-host slot apart from a real host.
//
// The name says syntax deliberately: this is NOT a capability check, and it
// once was one (it read the upstream-host map, so it answered `{gh}`). Widening
// it to the real path tokens is what a URL needs, but it means a caller after a
// capability still has to resolve it afterwards. Repository Changes, for
// example, require a resolved processing-placement ID for both GitHub and
// native repositories; accepting the forge token alone cannot address them.
func IsForgePathToken(forge string) bool {
	_, ok := pathForges[forge]
	return ok
}

// ForgePathLabels returns the placeholder spelling of the two path segments
// that follow forge in an entire:// URL, for error messages. Empty for a forge
// IsForgePathToken rejects.
func ForgePathLabels(forge string) string {
	return pathForges[forge]
}

// CanonicalHost returns the canonical public host of the upstream forge.
//
// For direct git URLs this is just Host. For entire:// remotes — whose Host is
// the Entire cluster (e.g. aws-us-east-2.entire.io) rather than the forge — it
// maps the forge prefix back to the forge's host (gh → github.com). Falls back
// to Host when the forge is unknown (e.g. a self-hosted GitHub Enterprise),
// preserving the only host we know for it.
func (i *Info) CanonicalHost() string {
	if host, ok := i.UpstreamHost(); ok {
		return host
	}
	return i.Host
}

// UpstreamHost is CanonicalHost without the fallback: it returns the forge's
// canonical public host and whether one is known at all.
//
// The distinction matters for an entire:// remote, and only there. Host is a
// cluster rather than a git host, so when the forge maps to nothing there is no
// upstream host to fall back TO — CanonicalHost answers the cluster, which is
// the right answer for "where do I reach this" and the wrong one for "which
// forge backs this". ParseURL preserves any non-empty forge token it finds in
// the path, so an unrecognized one reaches callers looking exactly like a
// mirror. A caller that needs a real forge host must ask this instead and
// handle the false.
func (i *Info) UpstreamHost() (string, bool) {
	host, ok := forgeToHost[i.Forge]
	return host, ok
}

// HostPort returns Host, or "Host:Port" when Port is non-empty.
func (i *Info) HostPort() string {
	if i.Port == "" {
		return i.Host
	}
	return i.Host + ":" + i.Port
}

// GetRemoteURL returns the URL configured for the named git remote.
func GetRemoteURL(ctx context.Context, remoteName string) (string, error) {
	return GetRemoteURLInDir(ctx, "", remoteName)
}

// GetRemoteURLInDir returns the URL configured for the named git remote in dir.
func GetRemoteURLInDir(ctx context.Context, dir, remoteName string) (string, error) {
	return GetRemoteURLInDirEnv(ctx, dir, nil, remoteName)
}

// GetRemoteURLInDirEnv is GetRemoteURLInDir with an explicit child environment,
// the fetch-side counterpart of GetPushURLsInDir's env parameter — see there
// for when to pass one, including why an empty dir takes nil. Both halves of
// an ownership vote must make the same choice, or they reach git differently
// and can describe different repositories.
func GetRemoteURLInDirEnv(ctx context.Context, dir string, env []string, remoteName string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "remote", "get-url", remoteName)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("remote %q not found", remoteName)
	}
	return strings.TrimSpace(string(output)), nil
}

// GetPushURLs returns every URL a push to remoteName delivers to, in the order
// git will use them.
//
// A remote's push destinations are remote.<name>.pushurl when any is set and its
// remote.<name>.url otherwise (git's push_url_of_remote), and BOTH may repeat —
// git pushes to all of them, in config order. So this, not GetRemoteURL,
// describes where a push actually goes; GetRemoteURL reports the FETCH URL,
// which can name a different repository entirely.
//
// Returns at least one entry on success.
func GetPushURLs(ctx context.Context, remoteName string) ([]string, error) {
	return GetPushURLsInDir(ctx, "", nil, remoteName)
}

// GetPushURLsInDir is GetPushURLs against a specific worktree, the push-side
// counterpart of GetRemoteURLInDir.
//
// env, when non-nil, replaces the child's environment. Pass
// gitrepo.EnvWithoutRepoOverrides() when dir names the target and the caller
// can run inside a git hook: git exports GIT_DIR and GIT_WORK_TREE to its
// hooks and they outrank cmd.Dir. Pass nil when dir is empty — there the
// ambient environment is what names the repository, and filtering it would
// silently retarget the child at the process working directory.
//
// Filtered by the caller, because this package depends on nothing beyond the
// standard library while gitrepo pulls in go-git.
func GetPushURLsInDir(ctx context.Context, dir string, env []string, remoteName string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "remote", "get-url", "--push", "--all", remoteName)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("remote %q not found", remoteName)
	}
	var urls []string
	for _, line := range strings.Split(string(output), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			urls = append(urls, trimmed)
		}
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("remote %q has no push URL", remoteName)
	}
	return urls, nil
}

// ParseURL parses a git remote URL (SSH SCP-style or HTTPS) into its components.
func ParseURL(rawURL string) (*Info, error) {
	rawURL = strings.TrimSpace(rawURL)

	if strings.Contains(rawURL, ":") && !strings.Contains(rawURL, "://") {
		parts := strings.SplitN(rawURL, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid SSH URL: %s", RedactURL(rawURL))
		}

		hostPart := parts[0]
		_, host, found := strings.Cut(hostPart, "@")
		if !found {
			host = hostPart
		}

		// SCP syntax is never entire://, so a forge serves this path.
		owner, repo, err := splitOwnerRepo(parts[1], false)
		if err != nil {
			return nil, err
		}

		return &Info{Protocol: ProtocolSSH, Host: host, Forge: hostToForge[strings.ToLower(host)], Owner: owner, Repo: repo}, nil
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %s", RedactURL(rawURL))
	}
	if u.Scheme == "" {
		return nil, fmt.Errorf("no protocol in URL: %s", RedactURL(rawURL))
	}

	pathPart := strings.TrimPrefix(u.Path, "/")
	forge := hostToForge[strings.ToLower(u.Hostname())]
	if u.Scheme == ProtocolEntire {
		// entire:// URLs encode the forge as the first path segment.
		forge, pathPart = splitForgePrefix(pathPart)
	}
	owner, repo, err := splitOwnerRepo(pathPart, u.Scheme == ProtocolEntire)
	if err != nil {
		return nil, err
	}

	return &Info{Protocol: normalizeProtocol(u.Scheme), Host: u.Hostname(), Port: u.Port(), Forge: forge, Owner: owner, Repo: repo}, nil
}

// normalizeProtocol returns the transport git dials for scheme.
//
// Protocol answers how a remote is reached, not how it is spelled. git accepts
// git+ssh:// and ssh+git:// as aliases of ssh:// and dispatches all three to
// ssh, so a caller switching on Protocol must never see an alias as a scheme
// of its own: it would take a default branch, or refuse a remote it admits
// under another name.
//
// Every other scheme is returned unchanged. An unrecognized "<x>+ssh" is a
// remote helper to git, not a transport, and must keep failing closed. ftps://
// is absent deliberately: git accepts it, but it is read-only and cannot carry
// a push.
func normalizeProtocol(scheme string) string {
	switch scheme {
	case "git+ssh", "ssh+git":
		return ProtocolSSH
	default:
		return scheme
	}
}

// splitForgePrefix returns the leading forge/namespace segment of an entire://
// URL path and the remainder (e.g. "gh/owner/repo" -> "gh", "owner/repo").
// Paths without a separator are returned with an empty forge.
func splitForgePrefix(path string) (forge, rest string) {
	if forge, rest, found := strings.Cut(path, "/"); found {
		return forge, rest
	}
	return "", path
}

// RedactURL removes credentials and query parameters from a URL for safe logging.
// SCP-style SSH URLs (e.g., git@github.com:org/repo.git) are returned as-is
// since they contain no embedded credentials.
func RedactURL(rawURL string) string {
	// SCP-style SSH: user@host:path — no credentials to redact.
	if strings.Contains(rawURL, ":") && !strings.Contains(rawURL, "://") {
		return rawURL
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return "<unparseable>"
	}
	u.User = nil
	u.RawQuery = ""
	return u.Scheme + "://" + u.Host + u.Path
}

// credentialInURL matches the scheme and userinfo of a URL embedded in text.
var credentialInURL = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@\s]*@`)

// RedactCredentialsInText removes userinfo from any URL appearing in free text,
// for git's output where we do not know which URL was echoed.
func RedactCredentialsInText(text string) string {
	return credentialInURL.ReplaceAllString(text, "${1}")
}

// RedactURLOrPath renders a remote for display with any credentials removed,
// accepting values that are not URLs at all.
//
// RedactURL cannot be applied blanket-fashion: it round-trips through url.Parse
// and rebuilds "scheme://host/path", so a bare filesystem path like
// /srv/repo.git comes back as ":///srv/repo.git" and a bare word like "origin"
// as "://origin". Those inputs carry no credentials, so they pass through
// unchanged. Use this wherever the value may be a remote name, a local path, or
// a URL — i.e. anywhere a push/fetch target is shown to a user.
func RedactURLOrPath(remote string) string {
	if strings.Contains(remote, "://") || strings.Contains(remote, "@") {
		return RedactURL(remote)
	}
	return remote
}

// ResolveRemoteRepo returns the forge identifier, owner, and repo name for the
// given git remote. The forge is the short id used by the trails API ("gh",
// "et", ...); it is derived from the hostname for direct git URLs or from the
// path prefix on entire:// URLs. It is empty for unrecognized hosts.
// For example, git@github.com:org/my-repo.git returns ("gh", "org", "my-repo").
func ResolveRemoteRepo(ctx context.Context, remoteName string) (forge, owner, repo string, err error) {
	rawURL, err := GetRemoteURL(ctx, remoteName)
	if err != nil {
		return "", "", "", fmt.Errorf("get remote URL for %q: %w", remoteName, err)
	}
	info, err := ParseURL(rawURL)
	if err != nil {
		return "", "", "", fmt.Errorf("parse remote URL: %w", err)
	}
	return info.Forge, info.Owner, info.Repo, nil
}

// splitOwnerRepo splits a remote path into owner and repo.
//
// A trailing `.git` is decoration on every forge and is dropped unconditionally:
// it is what git tools append to a clone path, never part of the name Entire
// stores. This is the only place the suffix is dropped, so it goes exactly once
// — trimming again in ParseURL's SCP branch collapsed "repo.git.git" to "repo".
// git strips it exactly once too (one strip_suffix_mem in git_url_basename), so
// "repo.git.git" names "repo.git" here and clones into "repo.git" there.
//
// Case follows whoever serves the URL, because the question is which
// repository a remote names and the authority on that is the server it
// dials. entireServed is true for entire:// remotes: Entire's transport
// accepts the suffix whatever its case, so the cut does too (see
// CutGitDirSuffix). Every other URL is dialed straight at its forge, and
// those cut case-sensitively — git's own strncmp, and GitHub's transport,
// which does not find `git/git.GIT` — so "repo.GIT" there is a repo named
// "repo.GIT", not "repo".
//
// Trailing separators go FIRST, which is also git's order. Trimming the suffix
// first leaves "p/foo.git/" spelled with the suffix intact — a trailing slash is
// exactly what a pasted URL carries — and lets "o/../" reach the dot-only guard
// below still wearing a slash, where it no longer reads as dot-only.
//
// Separators only, not whitespace: git strips both, but ParseURL has already
// trimmed the raw URL, and stripping a percent-encoded trailing newline here
// would turn the control-character rejection below into a silent accept.
func splitOwnerRepo(path string, entireServed bool) (string, string, error) {
	path = strings.TrimRight(path, "/")
	if entireServed {
		path, _ = CutGitDirSuffix(path)
	} else {
		path = strings.TrimSuffix(path, GitDirSuffix)
	}
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("cannot parse owner/repo from path: %s", path)
	}
	// Reject control characters (newlines, ANSI escapes, ...). The SCP-style
	// branch in ParseURL bypasses net/url.Parse's built-in control-char
	// rejection, so a crafted origin URL could otherwise smuggle a newline or
	// escape into owner/repo and, via plain-text consumers like `entire
	// agent-help`, into an agent's context or a user's terminal. This shared
	// chokepoint protects every caller; the tainted bytes are not echoed back.
	if strings.IndexFunc(parts[0]+"/"+parts[1], unicode.IsControl) >= 0 {
		return "", "", errors.New("invalid control character in remote owner/repo")
	}
	// A dot-only segment names nothing, and the trim above can MANUFACTURE one:
	// "..git" becomes "." and "...git" becomes "..". Neither addresses a repo,
	// and both are path-traversal shapes for any caller that joins them. The
	// /gh/ ref grammar already refuses this (parseMirrorCloneRef); refuse it on
	// the URL path too, which is what ResolveRemoteRepo reads.
	if isDotOnly(parts[0]) || isDotOnly(parts[1]) {
		return "", "", fmt.Errorf("owner and repo cannot be dot-only: %s", path)
	}
	return parts[0], parts[1], nil
}

// isDotOnly reports whether s is non-empty and made only of '.' characters.
func isDotOnly(s string) bool {
	return s != "" && strings.Trim(s, ".") == ""
}

// gitNoSuchRemoteExitCode is what `git remote get-url` exits with when the
// remote is not configured. Every other non-zero exit means git could not
// answer the question at all — not a repository, no git on $PATH, an
// unreadable config — which is a different fact and must not read as absence.
const gitNoSuchRemoteExitCode = 2

// GetRemoteURLsInDirIfSet returns every FETCH URL configured for remoteName in
// dir, reporting found=false when the remote simply is not configured.
//
// The distinction from GetRemoteURLInDir is the point: that function collapses
// "no such remote" and "git could not run" into one error, which is right for
// a caller that needs a URL and cannot proceed without one. A caller deciding
// whether a per-repository configuration entry applies needs them apart — an
// unreadable config must not read as "this repository has no origin" and
// silently drop the entry.
// env, when non-nil, replaces the child's environment. Pass
// gitrepo.EnvWithoutRepoOverrides() when dir names the target and the caller
// can run inside a git hook: git exports GIT_DIR and GIT_WORK_TREE to its
// hooks and they OUTRANK cmd.Dir, so an unscrubbed child reads the hook's
// repository instead of the one named here — which for a per-repository
// settings lookup means applying another repository's configuration.
func GetRemoteURLsInDirIfSet(ctx context.Context, dir string, env []string, remoteName string) (urls []string, found bool, err error) {
	return remoteURLsIfSet(ctx, dir, env, remoteName, false)
}

// GetRemotePushURLsInDirIfSet is GetRemoteURLsInDirIfSet for push URLs, which
// are remote.<name>.pushurl when any is set and remote.<name>.url otherwise.
func GetRemotePushURLsInDirIfSet(ctx context.Context, dir string, env []string, remoteName string) (urls []string, found bool, err error) {
	return remoteURLsIfSet(ctx, dir, env, remoteName, true)
}

func remoteURLsIfSet(ctx context.Context, dir string, env []string, remoteName string, push bool) (urls []string, found bool, err error) {
	args := []string{"remote", "get-url", "--all"}
	if push {
		args = append(args, "--push")
	}
	args = append(args, remoteName)

	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == gitNoSuchRemoteExitCode {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading remote %q in %q: %w", remoteName, dir, err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			urls = append(urls, trimmed)
		}
	}
	// git exited 0, so the remote exists. No URL is a malformed config rather
	// than an absent remote, and reporting it as absent would hide it.
	if len(urls) == 0 {
		return nil, true, fmt.Errorf("remote %q has no URL", remoteName)
	}
	return urls, true, nil
}

// RemotesInConfigOrderInDir lists the remote names with a fetch URL in dir's
// local config and its includes, in traversal order (approximates "first
// remote added"; `git remote` output is alphabetical). Remotes configured with
// only pushurl are deliberately invisible. "No remotes" (nil, nil) is kept
// apart from "the read failed": `git config --get-regexp` exits 1 for no match,
// so that exit code alone is the empty answer; anything else (a fork failure, a
// cancelled context, a locked config) is an error. env, when non-nil, replaces
// the child's environment, as for GetRemoteURLsInDirIfSet.
func RemotesInConfigOrderInDir(ctx context.Context, dir string, env []string) ([]string, error) {
	return remotesInConfig(ctx, dir, env, "--local", "--includes", "--get-regexp", `^remote\..*\.url$`)
}

// RemoteURLsInEffectiveConfigInDir returns the URLs of every remote across
// every config scope git reads (system, global and its includes, local, and
// the worktree's config.worktree), for rules that ask whether a repository
// belongs somewhere. `git remote get-url` ignores remotes defined outside the
// repository's own config, so the values are read from config and rewritten
// the way git rewrites them: url.<base>.insteadOf for every value (via `git
// ls-remote --get-url`, which does not touch the network), plus
// url.<base>.pushInsteadOf for a remote.<name>.url, which git also pushes to.
// The sync path keeps the local-only enumerator.
func RemoteURLsInEffectiveConfigInDir(ctx context.Context, dir string, env []string) ([]string, error) {
	lines, err := configRegexp(ctx, dir, env, `^remote\..*\.(url|pushurl)$`)
	if err != nil {
		return nil, fmt.Errorf("list configured remote URLs: %w", err)
	}
	pushRewrites, err := configRegexp(ctx, dir, env, `^url\..*\.pushinsteadof$`)
	if err != nil {
		return nil, fmt.Errorf("list pushInsteadOf rewrites: %w", err)
	}
	var urls []string
	add := func(u string) {
		if u != "" && !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	for _, line := range lines {
		key, raw, ok := strings.Cut(line, "\n")
		raw = strings.TrimSpace(raw)
		if !ok || raw == "" || strings.HasPrefix(raw, "-") {
			continue
		}
		rewritten, err := lsRemoteGetURL(ctx, dir, env, raw)
		if err != nil {
			return nil, err
		}
		add(rewritten)
		if strings.HasSuffix(key, ".url") {
			add(applyLongestPrefixRewrite(raw, pushRewrites))
		}
	}
	return urls, nil
}

// configRegexp runs `git config --includes --get-regexp pattern` and returns
// its entries as "key\nvalue" (from -z output, so a subsection with spaces
// cannot be split wrongly); no match is an empty answer, not an error.
func configRegexp(ctx context.Context, dir string, env []string, pattern string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "config", "-z", "--includes", "--get-regexp", pattern)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err //nolint:wrapcheck // callers name the command
	}
	var lines []string
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry != "" {
			lines = append(lines, entry)
		}
	}
	return lines, nil
}

// lsRemoteGetURL applies url.<base>.insteadOf to raw as git does for fetch.
func lsRemoteGetURL(ctx context.Context, dir string, env []string, raw string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "--get-url", "--", raw)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve remote URL: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// applyLongestPrefixRewrite applies the longest matching
// "url.<base>.pushinsteadof\n<prefix>" entry to raw, or returns "" when none
// matches (the fetch rewrite already covers that URL).
func applyLongestPrefixRewrite(raw string, rewrites []string) string {
	best, bestPrefix := "", ""
	for _, line := range rewrites {
		key, prefix, ok := strings.Cut(line, "\n")
		if !ok || prefix == "" || !strings.HasPrefix(raw, prefix) || len(prefix) <= len(bestPrefix) {
			continue
		}
		const head, tail = "url.", ".pushinsteadof"
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, head) || !strings.HasSuffix(lower, tail) || len(key) <= len(head)+len(tail) {
			continue
		}
		base := key[len(head) : len(key)-len(tail)]
		best, bestPrefix = base+strings.TrimPrefix(raw, prefix), prefix
	}
	return best
}

func remotesInConfig(ctx context.Context, dir string, env []string, args ...string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"config"}, args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil // no matching keys: a real, cacheable answer
		}
		return nil, fmt.Errorf("list configured remotes: %w", err)
	}
	var names []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		// line: "remote.<name>.url <url>"; <name> may contain dots, so trim
		// the fixed prefix and the ".url <value>" suffix instead of splitting.
		key, value, ok := strings.Cut(line, " ")
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		if name == "" || name == key || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, nil
}
