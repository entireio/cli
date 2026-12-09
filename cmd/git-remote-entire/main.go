// Command git-remote-entire is the git remote helper for entire:// URLs.
//
// Git resolves `git clone entire://host/project/repo` by exec'ing a binary
// named git-remote-entire on PATH, handing it the remote-helper protocol on
// stdin and reading responses from stdout. This is a small, dedicated
// binary (no cobra command tree) that shares the protocol, transport, and
// auth packages with the main entire CLI.
//
// IMPORTANT: nothing here may write to stdout except the helper protocol
// itself — git parses stdout as a strict pkt-line stream, so a stray banner
// or log line corrupts the transfer. Diagnostics go to stderr (and the
// ENTIRE_DEBUG-gated debuglog).
//
// Authentication resolves the login context for the target cluster from the
// shared contexts.json: the cluster's cores come from the cluster_cores.json
// cache (or a live /.well-known fetch on miss), then the account is selected
// from local contexts. It uses that context's login JWT (or ENTIRE_TOKEN in
// CI) directly as the git-transport bearer.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
	"github.com/entireio/cli/internal/entireclient/clusterdiscovery"
	"github.com/entireio/cli/internal/entireclient/httpclient"
	"github.com/entireio/cli/internal/entireclient/userconfig"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/internal/remotehelper"
	"github.com/entireio/cli/internal/remotehelper/debuglog"
	"github.com/entireio/cli/internal/remotehelper/githelper"
	"github.com/entireio/cli/internal/remotehelper/httpdebug"
	"github.com/entireio/cli/internal/remotehelper/replicas"
	"github.com/entireio/cli/internal/remotehelper/transport"
	"golang.org/x/net/http/httpguts"
)

func main() {
	os.Exit(run(os.Args))
}

func run(args []string) int {
	// --version / --help only activate as the sole argument (so os.Args has
	// length 2). Git always invokes the helper as
	// `git-remote-entire <remote-name> <url>` (os.Args length 3), so these can
	// never collide with a real remote-helper invocation.
	if len(args) == 2 {
		if text, ok := infoFlagText(args[1], loadedVersion()); ok {
			fmt.Fprint(os.Stdout, text)
			return 0
		}
	}

	if len(args) < 3 {
		fmt.Fprintf(os.Stderr, "usage: %s <remote-name> <url>\n", remotehelper.BinaryName)
		return 128
	}

	// Build info drives the identifier the helper advertises upstream.
	// One default string covers both surfaces:
	//   - githelper.Agent rides in the git protocol pkt-line agent=
	//     capability appended to upload-pack / receive-pack / v2 requests.
	//   - httpUserAgent rides in the HTTP User-Agent header on every
	//     outbound request so server access logs can attribute traffic.
	// They differ only when the user overrides the HTTP header through
	// git's own GIT_HTTP_USER_AGENT (resolveHTTPUserAgent). The pkt-line
	// agent is never overridable: the protocol allows one token with no
	// whitespace, so a free-form user string would corrupt the capability.
	versioninfo.Load()
	helperAgent := remotehelper.BinaryName + "/" + versioninfo.Version
	githelper.Agent = helperAgent
	httpUserAgent, err := resolveHTTPUserAgent(helperAgent, os.LookupEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		return 128
	}
	if httpUserAgent != helperAgent {
		debuglog.Printf("http user-agent set from %s", httpUserAgentEnvVar)
	}

	rawURL := args[2]
	parsedURL, err := url.Parse(rawURL)
	switch {
	case err != nil:
		fmt.Fprint(os.Stderr, invalidURLMessage(err))
		return 128
	case parsedURL.Scheme != "entire":
		fmt.Fprintf(os.Stderr, "fatal: unsupported URL scheme %q (expected 'entire')\n", parsedURL.Scheme)
		return 128
	case parsedURL.Host == "" || gitremote.IsForgePathToken(parsedURL.Host):
		// Cluster host absent (empty, or a forge id in its slot);
		// missingClusterHostMessage renders the actionable hint.
		fmt.Fprint(os.Stderr, missingClusterHostMessage(parsedURL, rawURL))
		return 128
	}

	ctx, stop := installSignals()
	defer stop()

	skipTLS := os.Getenv("ENTIRE_TLS_SKIP_VERIFY") == "true"

	nodeCfg := replicas.Resolve(parsedURL)

	// One discovery transport serves both the auth client and the proxy's cold
	// entry probe, so the probe reuses the /.well-known connection to the
	// entry host.
	discoveryTransport := httpclient.NewDiscoveryTransport(skipTLS)
	httpClient := newAuthHTTPClient(discoveryTransport, httpUserAgent)

	creds, onUnauthorized, err := resolveCreds(ctx, parsedURL, skipTLS, httpClient)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		return 128
	}

	setAuth := setAuthWithProvider(creds)

	var onNodeFailed func(string)
	if nodeCfg.Caching() {
		onNodeFailed = func(string) { replicas.Invalidate(nodeCfg.ClusterHost, nodeCfg.RepoPath) }
	}

	proxy := transport.New(transport.Config{
		Nodes:          nodeCfg,
		Path:           parsedURL.Path,
		SkipTLS:        skipTLS,
		SetAuth:        setAuth,
		OnUnauthorized: onUnauthorized,
		OnNodeFailed:   onNodeFailed,
		UserAgent:      httpUserAgent,

		DiscoveryTransport: discoveryTransport,
	})

	protocolVersion := resolveProtocolVersion(ctx)
	debuglog.Printf("git protocol.version=%d (v2 advertises stateless-connect + push; v0/v1 advertises connect)", protocolVersion)

	helperStart := time.Now()
	if err := githelper.Run(ctx, proxy, protocolVersion, os.Stdin, os.Stdout); err != nil {
		debuglog.Printf("helper session failed: %v", err)
		_, usesEnvToken := os.LookupEnv(auth.EnvTokenVar)
		if msg := userMessage(err, parsedURL, usesEnvToken); msg != "" {
			fmt.Fprintf(os.Stderr, "fatal: %s\n", msg)
		}
		return 128
	}
	debuglog.Printf("timing: helper-session dur_ms=%d", time.Since(helperStart).Milliseconds())
	return 0
}

// userMessage renders a failed helper session as the text after "fatal: ".
// The wrapped chain names protocol stages (stateless-connect, info/refs,
// replica failover) that mean nothing to someone running git clone, so known
// failures are restated in terms of the cluster and repository. The chain
// itself goes to the ENTIRE_DEBUG trace. The cluster is the URL's host, which
// never carries userinfo, so credentials typed into the URL are not echoed.
//
// The push-size and disk-space errors keep their own text, and so do
// request-policy rejections such as an HTTPS-to-HTTP redirect. The migrate plugin
// matches the push-too-large marker on git's stderr. Anything unrecognised
// also prints verbatim, since the chain is then the only clue to the cause.
//
// An empty message means print nothing: a push that git send-pack refused
// has already been explained by send-pack on stderr, and git follows it with
// "failed to push some refs".
//
// usesEnvToken reports that ENTIRE_TOKEN was the bearer. A rejected token then
// has to be replaced in the environment, and `entire login` would not help.
func userMessage(err error, remote *url.URL, usesEnvToken bool) string {
	cluster, repo := remote.Host, strings.Trim(remote.Path, "/")
	var tooLarge *transport.PushTooLargeError
	var lowDisk *transport.InsufficientStorageError
	var status *transport.HTTPStatusError
	switch {
	case errors.Is(err, githelper.ErrSendPackFailed):
		return ""
	case errors.As(err, &tooLarge):
		return tooLarge.Error()
	case errors.As(err, &lowDisk):
		return lowDisk.Error()
	case errors.Is(err, context.Canceled):
		return "interrupted"
	case errors.Is(err, httpclient.ErrRequestPolicy):
		// A refused unsafe hop is a security diagnostic, not a connectivity
		// or server problem. It prints in full even when another node also
		// answered with an HTTP error.
		return err.Error()
	case errors.As(err, &status):
		return statusMessage(status, cluster, repo, usesEnvToken)
	case errors.Is(err, transport.ErrNoNodeSucceeded), errors.Is(err, transport.ErrUnreachable):
		return fmt.Sprintf("could not reach any server for %s on %s. Check your connection and try again", repo, cluster)
	}
	return err.Error()
}

func statusMessage(status *transport.HTTPStatusError, cluster, repo string, usesEnvToken bool) string {
	reason := ""
	if status.ServerMsg != "" {
		reason = " (" + status.ServerMsg + ")"
	}
	switch code := status.StatusCode; {
	case code == http.StatusUnauthorized && usesEnvToken:
		return fmt.Sprintf("%s rejected %s%s", cluster, auth.EnvTokenVar, reason)
	case code == http.StatusUnauthorized:
		return fmt.Sprintf("%s rejected your login%s. Run `entire login`, then try again", cluster, reason)
	case code == http.StatusForbidden:
		return fmt.Sprintf("you do not have access to %s on %s%s", repo, cluster, reason)
	case code == http.StatusNotFound:
		return fmt.Sprintf("repository %s not found on %s%s", repo, cluster, reason)
	case code >= 500 && status.ServerMsg != "":
		return fmt.Sprintf("%s could not handle the request (HTTP %d: %s). Try again later", cluster, code, status.ServerMsg)
	case code >= 500:
		return fmt.Sprintf("%s could not handle the request (HTTP %d). Try again later", cluster, code)
	case status.ServerMsg != "":
		return fmt.Sprintf("%s rejected the request (HTTP %d): %s", cluster, code, status.ServerMsg)
	default:
		return fmt.Sprintf("%s rejected the request (HTTP %d)", cluster, code)
	}
}

type credentialProvider func(context.Context) (string, error)

type refreshableCredential interface {
	Token(ctx context.Context) (string, error)
	ForceRefresh(ctx context.Context, staleToken string) (string, error)
}

// refreshingProvider defers reactive refresh work until the transport rebuilds
// a request after a 401, so the network call uses that request's context. The
// observer only records the bearer that the server rejected. The provider
// force-refreshes while the credential still returns that bearer. Requests
// run concurrently, so several can get a 401 for the same bearer: each of
// their retries gets the refreshed token, and the token-conditional
// ForceRefresh mints it once.
func refreshingProvider(credential refreshableCredential) (credentialProvider, func(string)) {
	var mu sync.Mutex
	var rejectedToken string

	provider := func(ctx context.Context) (string, error) {
		token, err := credential.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("resolve login credential: %w", err)
		}
		mu.Lock()
		rejected := rejectedToken
		mu.Unlock()
		if rejected == "" || token != rejected {
			return token, nil
		}
		token, err = credential.ForceRefresh(ctx, rejected)
		if err != nil {
			return "", fmt.Errorf("resolve login credential: %w", err)
		}
		return token, nil
	}

	onUnauthorized := func(bearer string) {
		if bearer == "" {
			return
		}
		mu.Lock()
		rejectedToken = bearer
		mu.Unlock()
		debuglog.Printf("data plane rejected login bearer; marked it stale for the transport's retry")
	}
	return provider, onUnauthorized
}

func setAuthWithProvider(provider credentialProvider) transport.SetAuthFunc {
	return func(req *http.Request) error {
		// Refuse to attach credentials to a request we can't classify as a
		// known git smart-HTTP endpoint. Sending a bearer to an unexpected
		// endpoint is never right.
		if gitActionFromRequest(req) == "" {
			return fmt.Errorf("refusing to attach credentials: %s %s is not a recognised git smart-HTTP endpoint", req.Method, req.URL.Path)
		}
		token, err := provider(req.Context())
		if err != nil {
			return fmt.Errorf("resolve git credential: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
}

// missingClusterHostMessage renders the stderr "fatal: …" line for an entire://
// URL that omits its cluster host. Two shapes reach here: a forge id typed
// where the host belongs (entire://gh/owner/repo, Host="gh") and an empty host
// (entire:///gh/owner/repo, Host=""). When the reconstructed shorthand is a
// complete forge/owner/repo triple that `entire repo clone` can resolve, it
// points at that command; a partial path (entire://gh, entire://gh/owner) or a
// non-forge segment falls back to the plain missing-host error rather than
// suggesting a clone command that would reject the ref. Kept pure so it's
// unit-testable.
//
// The trailing segments are labelled per forge (gitremote.ForgePathLabels), so
// a native path reads <project>/<repo> rather than a mirror's <owner>/<repo>.
// The suggestion stays neutral about what `repo clone` will then do — on
// either forge it resolves the repo's readable clusters and prompts when there
// is more than one — because describing that flow here would just drift.
func missingClusterHostMessage(parsedURL *url.URL, rawURL string) string {
	// Reconstruct the forge/owner/repo shorthand the user likely intended: a
	// forge id in the host slot sits in front of the path; an empty host
	// already has it there.
	shorthand := strings.TrimPrefix(parsedURL.Path, "/")
	if parsedURL.Host != "" {
		shorthand = parsedURL.Host + "/" + shorthand
	}
	// Only point at `entire repo clone` for a complete forge/owner/repo triple
	// (the shape parseMirrorCloneRef accepts); anything shorter would relocate
	// the failure into a clone command that rejects the ref.
	seg := strings.Split(strings.Trim(shorthand, "/"), "/")
	if len(seg) != 3 || seg[0] == "" || seg[1] == "" || seg[2] == "" || !gitremote.IsForgePathToken(seg[0]) {
		shown := rawURL
		if parsedURL.User != nil {
			// url.Redacted masks only the password. The username can be a
			// token too, so each part is masked separately. The shape still
			// shows whether a username, a password, or both were given.
			// Re-serialising only when userinfo is present keeps every other
			// URL exactly as typed. String() would turn "entire://" into
			// "entire:".
			redacted := *parsedURL
			redacted.User = url.User("xxxxx")
			if _, hasPassword := parsedURL.User.Password(); hasPassword {
				redacted.User = url.UserPassword("xxxxx", "xxxxx")
			}
			shown = redacted.String()
		}
		return fmt.Sprintf("fatal: missing host in URL %q\n", shown)
	}
	return fmt.Sprintf(
		"fatal: entire:// URL is missing its cluster host (%q is a forge id, not a host).\n"+
			"The full form is entire://<cluster-host>/%s/%s.\n"+
			"To clone it, run:\n\n    entire repo clone /%s\n",
		seg[0], seg[0], gitremote.ForgePathLabels(seg[0]), strings.Join(seg, "/"))
}

// invalidURLMessage renders the stderr line for a URL url.Parse rejected. It
// prints only the parser's reason, because the *url.Error text quotes the raw
// URL and with it any password typed into the userinfo.
func invalidURLMessage(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return fmt.Sprintf("fatal: invalid URL: %v\n", err)
}

// loadedVersion populates the build info and returns the resolved version.
func loadedVersion() string {
	versioninfo.Load()
	return versioninfo.Version
}

// infoFlagText renders the output for the standalone --version / --help flags,
// returning false for anything else. Kept pure (version passed in, no globals)
// so it's unit-testable.
func infoFlagText(flag, version string) (string, bool) {
	switch flag {
	case "--version":
		return fmt.Sprintf("%s %s\nGo version: %s\nOS/Arch: %s/%s\n",
			remotehelper.BinaryName, version, runtime.Version(), runtime.GOOS, runtime.GOARCH), true
	case "--help":
		return fmt.Sprintf("%s %s\n\n"+
			"This is a helper which Git calls when encountering entire://... URLs.  "+
			"For more information see https://github.com/entireio/cli.\n",
			remotehelper.BinaryName, version), true
	}
	return "", false
}

// httpUserAgentEnvVar is git's own override for the HTTP User-Agent
// header (git-config(1), http.userAgent: "Can be overridden by the
// GIT_HTTP_USER_AGENT environment variable"). Git passes its environment
// through to remote helpers, so the same knob reaches us.
const httpUserAgentEnvVar = "GIT_HTTP_USER_AGENT"

// newAuthHTTPClient builds the client that drives the auth path only:
// cluster /.well-known discovery and the token exchange. Both talk to a
// single control-plane host with no failover to fall back on, so they get
// the patient discovery dial budget (DiscoveryDialTimeout, i.e.
// DefaultDiscoveryDialTimeout unless ENTIRE_CONNECT_TIMEOUT_SECONDS
// overrides it) rather than the short failover one — a slow cold connect
// here would otherwise fail the whole clone/fetch. Split out of run() so
// tests exercise the same chain the helper ships.
func newAuthHTTPClient(base http.RoundTripper, ua string) *http.Client {
	return httpclient.New(httpclient.Options{
		Timeout: 30 * time.Second,
		Transport: &httpclient.UserAgentTransport{
			Next: &httpdebug.TimingRoundTripper{
				Next:  base,
				Label: "auth",
			},
			UA: ua,
		},
	})
}

// resolveHTTPUserAgent returns the HTTP User-Agent to send, matching
// git's handling of GIT_HTTP_USER_AGENT: a set value replaces defaultUA
// verbatim, and a set-but-empty value sends no User-Agent header at all
// (verified against git 2.55.0: curl drops the header for an empty
// CURLOPT_USERAGENT; Go's net/http does the same for an empty header
// value). Unset keeps defaultUA. The http.userAgent config key is not
// read — the helper never shells out to `git config`, and git only
// forwards -c values, not .gitconfig, in GIT_CONFIG_PARAMETERS.
//
// A value net/http would refuse (CR, LF, NUL, …) fails here, naming the
// variable; otherwise every request dies later with an error that doesn't.
//
// lookup is os.LookupEnv in production; injected so tests stay parallel.
func resolveHTTPUserAgent(defaultUA string, lookup func(string) (string, bool)) (string, error) {
	ua, ok := lookup(httpUserAgentEnvVar)
	if !ok {
		return defaultUA, nil
	}
	if !httpguts.ValidHeaderFieldValue(ua) {
		return "", fmt.Errorf("%s holds an invalid header character", httpUserAgentEnvVar)
	}
	return ua, nil
}

// resolveProtocolVersion reads protocol.version, then GIT_PROTOCOL.
func resolveProtocolVersion(ctx context.Context) int {
	out, err := exec.CommandContext(ctx, "git", "config", "--get", "protocol.version").Output()
	if err == nil {
		return parseProtocolVersion("version=" + strings.TrimSpace(string(out)))
	}
	return parseProtocolVersion(os.Getenv("GIT_PROTOCOL"))
}

func parseProtocolVersion(raw string) int {
	const defaultVersion = 2
	for kv := range strings.SplitSeq(raw, ":") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k != "version" {
			continue
		}
		switch v {
		case "0":
			return 0
		case "1":
			return 1
		case "2":
			return 2
		}
		debuglog.Printf("ignoring unrecognised protocol.version=%q; defaulting to %d", v, defaultVersion)
		return defaultVersion
	}
	return defaultVersion
}

// resolveCreds returns the credential provider used by the git transport:
//
//   - ENTIRE_TOKEN set: use the env JWT verbatim. Skips contexts.json and the
//     keyring entirely — the CI / workload path. A non-URL aud is a hard error,
//     never a silent fallback to context resolution.
//   - otherwise: resolve the login context for this cluster from contexts.json
//     and use its refreshed login JWT.
func resolveCreds(ctx context.Context, parsedURL *url.URL, skipTLS bool, httpClient *http.Client) (credentialProvider, func(string), error) {
	// Fail before any network call.
	if err := userconfig.Check(); err != nil {
		return nil, nil, err //nolint:wrapcheck // already names the file
	}
	// Presence of ENTIRE_TOKEN is the signal: if it's set at all (LookupEnv,
	// not Getenv, so we can tell set-empty from unset), we commit to the
	// env-token path and any failure to use it is fatal — never a silent
	// fallback to context auth, which would mask a misconfigured CI runner.
	// Read and trim once here, the only place we touch it, so every downstream
	// consumer (aud derivation and the exchanged subject_token) sees the
	// cleaned value; a trailing newline from $(cat token) is common. An empty
	// or whitespace-only value fails closed.
	if raw, ok := os.LookupEnv(auth.EnvTokenVar); ok {
		envToken, err := auth.ResolveEnvTokenContext(ctx, raw)
		if err != nil {
			return nil, nil, err //nolint:wrapcheck // ResolveEnvToken names ENTIRE_TOKEN
		}
		provider, onUnauthorized, err := resolveEnvTokenCreds(ctx, envToken, parsedURL.Host, userdirs.Cache(), httpClient)
		if err != nil || !auth.IsServiceAccountSecret(strings.TrimSpace(raw)) {
			return provider, onUnauthorized, err
		}
		return secretCreds(raw, onUnauthorized)
	}

	// Resolve which login context authenticates this cluster: the cluster's
	// login servers are taken from the cluster_cores.json cache (or a live
	// /.well-known fetch on miss/expiry), and the ACTIVE context must be issued
	// by one of them. No other saved login is substituted, so which identity
	// pushed or fetched is always readable from current_context.
	cfgDir := userdirs.Config()
	clusterCtx, err := clusterdiscovery.ResolveContextForCluster(ctx, cfgDir, userdirs.Cache(), parsedURL.Host, httpClient, debuglog.Printf)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // ResolveContextForCluster already returns a user-facing error; preserved verbatim for the "fatal: <msg>" surface
	}

	// The login-JWT provider transparently refreshes an expired login JWT
	// from the stored refresh token (serialised across processes, rotated
	// tokens persisted) before the git transport uses it as the bearer.
	loginCredential, err := auth.NewRefreshingLoginCredential(clusterCtx, httpClient.Transport, skipTLS)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // NewRefreshingLoginCredential already returns a user-facing error
	}

	debuglog.Printf("auth: login token bearer (core=%s)", clusterCtx.CoreURL)
	provider, onUnauthorized := refreshingProvider(loginCredential)
	return provider, onUnauthorized, nil
}

// resolveEnvTokenCreds returns a fixed ENTIRE_TOKEN provider after validating
// its control-plane audience against the target cluster. Split out of
// resolveCreds with explicit clusterHost/cacheDir params (no os.Getenv /
// userdirs.Cache globals) so the trust gate below is unit-testable against a
// fake well-known server.
//
// SECURITY: coreURL is derived from the env token's *unverified* aud claim, and
// we confirm the core is one the target cluster actually advertises — anchored
// to the clone URL's host the user typed (TLS to its
// /.well-known/entire-cluster.json), not to the token's own claims.
//
// The gate is only as strong as that TLS verification: with
// ENTIRE_TLS_SKIP_VERIFY=true (a local-dev escape hatch) the well-known fetch
// is no longer authenticated, so a MITM could advertise an attacker host as a
// trusted core. Do not combine ENTIRE_TOKEN with ENTIRE_TLS_SKIP_VERIFY in
// CI / workload environments.
func resolveEnvTokenCreds(ctx context.Context, envToken, clusterHost, cacheDir string, httpClient *http.Client) (credentialProvider, func(string), error) {
	coreURL, err := auth.CoreURLFromEnvToken(envToken)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // CoreURLFromEnvToken already returns a user-facing, ENTIRE_TOKEN-prefixed error
	}
	cluster, err := clusterdiscovery.ResolveClusterCores(ctx, cacheDir, clusterHost, httpClient, debuglog.Printf)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // ResolveClusterCores returns a user-facing discovery error
	}
	if !coreTrusted(coreURL, cluster.CoreURLs) {
		return nil, nil, fmt.Errorf("%s aud %q is not a trusted login server for cluster %s (advertised: %s); the token belongs to a different cluster",
			auth.EnvTokenVar, coreURL, clusterHost, strings.Join(cluster.CoreURLs, ", "))
	}
	debuglog.Printf("auth: %s bearer (core=%s)", auth.EnvTokenVar, coreURL)
	provider := func(context.Context) (string, error) { return envToken, nil }
	onUnauthorized := func(string) {
		debuglog.Printf("data plane rejected static %s bearer; transport will retry once with the configured token", auth.EnvTokenVar)
	}
	return provider, onUnauthorized, nil
}

// secretCreds re-resolves a service account secret on every request, so a long
// clone or push renews its token from the cache or a fresh exchange instead
// of holding one token for the whole session. A 401 drops the cached token
// through the same token-conditional path as every other client
// (auth.EnvTokenSource), so the transport's one retry exchanges again unless
// another process already replaced it. The trust gate in resolveEnvTokenCreds
// already checked the exchange Core, and every re-exchange goes to that same
// Core.
func secretCreds(raw string, onUnauthorized func(string)) (credentialProvider, func(string), error) {
	source := auth.EnvTokenSource(raw)
	if source == nil {
		return nil, nil, fmt.Errorf("%s does not hold a service account secret", auth.EnvTokenVar)
	}
	provider := func(ctx context.Context) (string, error) {
		token, err := source.Token(ctx)
		if err != nil {
			return "", err //nolint:wrapcheck // ResolveEnvToken names ENTIRE_TOKEN
		}
		return token, nil
	}
	evict := func(rejected string) {
		if rejected != "" {
			source.Unauthorized(rejected)
		}
		onUnauthorized(rejected)
	}
	return provider, evict, nil
}

// coreTrusted reports whether coreURL is in the cluster's advertised core
// set, comparing on trailing-slash-insensitive equality to match how core
// URLs are compared elsewhere (contexts.ContextsForIssuer, auth.sameIssuer).
func coreTrusted(coreURL string, trusted []string) bool {
	want := strings.TrimRight(coreURL, "/")
	for _, t := range trusted {
		if strings.TrimRight(t, "/") == want {
			return true
		}
	}
	return false
}

// Actions of gitActionFromRequest.
const (
	actionPull = "pull"
	actionPush = "push"
)

// gitActionFromRequest classifies a smart-HTTP request as "pull" or "push".
// The bearer doesn't vary by action, but the classification still gates
// which endpoints may carry credentials (and labels the timing logs).
// Returns "" when the endpoint isn't a recognised git smart-HTTP route or
// BB endpoint.
func gitActionFromRequest(req *http.Request) string {
	path := req.URL.Path
	switch req.Method {
	case http.MethodPost:
		switch {
		case strings.HasSuffix(path, "/git-receive-pack"):
			return actionPush
		case strings.HasSuffix(path, "/git-upload-pack"):
			return actionPull
		case isBBDedup(req):
			return actionPush
		}
	case http.MethodPut:
		if isBBXorbUpload(req) {
			return actionPush
		}
	case http.MethodGet:
		if strings.HasSuffix(path, "/info/refs") {
			switch req.URL.Query().Get("service") {
			case "git-receive-pack":
				return actionPush
			case "git-upload-pack":
				return actionPull
			}
		}
	}
	return ""
}

// isBBDedup reports whether req addresses exactly <repo path>/bb/dedup, the
// BB dedup query of entiredb's client-chunked push.
func isBBDedup(req *http.Request) bool {
	repo, ok := strings.CutSuffix(req.URL.Path, "/bb/dedup")
	return ok && isPlainRepoPath(req, repo)
}

// isBBXorbUpload reports whether req addresses exactly
// <repo path>/bb/xorbs/<xorb hash>, the BB xorb upload of entiredb's
// client-chunked push.
func isBBXorbUpload(req *http.Request) bool {
	const infix = "/bb/xorbs/"
	i := strings.LastIndex(req.URL.Path, infix)
	return i >= 0 && isXetHashText(req.URL.Path[i+len(infix):]) && isPlainRepoPath(req, req.URL.Path[:i])
}

// isPlainRepoPath reports whether repo, the part of req's path before a BB
// endpoint, is a plain repo path. The credential gate needs an exact shape,
// not a suffix match: req holds no escaped path bytes, no query and no
// fragment, and repo is not empty and has no empty, "." or ".." segment.
func isPlainRepoPath(req *http.Request, repo string) bool {
	u := req.URL
	if u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	rest, ok := strings.CutPrefix(repo, "/")
	if !ok || rest == "" {
		return false
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// isXetHashText reports whether s is a Xet hash in its text form: 64
// lowercase hex digits.
func isXetHashText(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// installSignals ties HTTP request lifetimes to the parent git process.
// Ctrl-C delivers SIGINT to the whole foreground process group (us
// included); cancelling ctx aborts in-flight transfers instead of waiting
// out the read timeout. After the first signal we unhook so a second
// Ctrl-C hits the runtime default and hard-exits.
func installSignals() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
		time.Sleep(2 * time.Second)
		fmt.Fprintln(os.Stderr, "git-remote-entire: shutdown taking longer than expected; press Ctrl-C again to force-quit")
	}()
	return ctx, stop
}
