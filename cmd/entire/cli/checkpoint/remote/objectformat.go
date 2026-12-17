package remote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// The two object formats git knows.
const (
	formatSHA1   = "sha1"
	formatSHA256 = "sha256"
)

// objectFormatMismatchNeedles are the messages git prints when the two sides of
// a push or fetch use different object formats. git does not translate them.
// A protocol v2 fetch prints "mismatched algorithms", a protocol v0 fetch the
// "object format" line.
var objectFormatMismatchNeedles = []string{
	"the receiving end does not support this repository's hash algorithm",
	"mismatched algorithms:",
	"Server does not support this repository's object format",
}

// IsObjectFormatMismatch reports whether err is git refusing a push or fetch
// because the remote uses another object format than this repository. Retrying
// cannot fix it.
func IsObjectFormatMismatch(err error) bool {
	if err == nil {
		return false
	}
	var mismatch *ObjectFormatMismatchError
	if errors.As(err, &mismatch) {
		return true
	}
	text := err.Error()
	var pushErr *PushError
	if errors.As(err, &pushErr) {
		text = pushErr.Output()
	}
	return mentionsObjectFormatMismatch(text)
}

// mentionsObjectFormatMismatch reports whether git itself printed a mismatch
// line. Lines the remote sent ("remote:") and ref status lines are skipped, so
// a server hook quoting the message does not count.
func mentionsObjectFormatMismatch(gitOutput string) bool {
	for line := range strings.SplitSeq(gitOutput, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "remote:") || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "=") {
			continue
		}
		for _, n := range objectFormatMismatchNeedles {
			if strings.Contains(line, n) {
				return true
			}
		}
	}
	return false
}

// ObjectFormatMismatchError is git refusing to fetch from a remote that uses
// another object format than this repository. Its message names both formats
// in place of git's own text. Unwrap gives the git error.
type ObjectFormatMismatchError struct {
	// Remote is the remote name or URL, redacted.
	Remote       string
	RemoteFormat string
	LocalFormat  string
	Err          error
}

func (e *ObjectFormatMismatchError) Error() string {
	return fmt.Sprintf("remote %s uses %s and this repository uses %s, so git cannot fetch between them",
		e.Remote, e.RemoteFormat, e.LocalFormat)
}

func (e *ObjectFormatMismatchError) Unwrap() error { return e.Err }

// fetchMismatchError is err as an *ObjectFormatMismatchError when output, from
// a fetch run in dir, shows that remote uses another object format. Otherwise
// it is err.
func fetchMismatchError(ctx context.Context, err error, output []byte, dir, remote string) error {
	if !mentionsObjectFormatMismatch(string(output)) {
		return err
	}
	local, formatErr := localObjectFormatIn(ctx, dir)
	if formatErr != nil {
		return err
	}
	return &ObjectFormatMismatchError{
		Remote:       RedactURLOrPath(remote),
		RemoteFormat: OtherObjectFormat(local),
		LocalFormat:  local,
		Err:          err,
	}
}

// ObjectFormatMismatchMessage is the one line a user sees when a checkpoint
// destination and the repository use different object formats.
func ObjectFormatMismatchMessage(destination, remoteFormat, localFormat string) string {
	return fmt.Sprintf("checkpoint remote %s uses %s and this repository uses %s, so git cannot push between them",
		RedactURLOrPath(destination), remoteFormat, localFormat)
}

// OtherObjectFormat is the format a remote must use when git refused it for
// not matching local. Git has two object formats.
func OtherObjectFormat(local string) string {
	if local == formatSHA256 {
		return formatSHA1
	}
	return formatSHA256
}

// LocalObjectFormat is the object format of the repository the process runs in:
// "sha1" or "sha256".
func LocalObjectFormat(ctx context.Context) (string, error) {
	return localObjectFormatIn(ctx, "")
}

// localObjectFormatIn is LocalObjectFormat for the repository at dir. An empty
// dir is the current directory.
func localObjectFormatIn(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-object-format")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-object-format: %w", formatGitCommandError(ctx, err, ""))
	}
	return strings.TrimSpace(string(out)), nil
}

// probeObjectFormat asks target, a remote name or URL, which object format it
// uses.
//
// git has no command that prints a remote's capabilities. So this runs
// ls-remote with a packet trace and reads the object-format capability from the
// packets git received. A server that advertises none uses sha1, as
// gitprotocol-capabilities(5) says. The result is empty when git received no
// packet, as with a remote helper that lists refs itself. Then the format is
// unknown.
func probeObjectFormat(ctx context.Context, target string) (string, error) {
	trace, err := os.CreateTemp("", "entire-ls-remote-trace-*")
	if err != nil {
		return "", fmt.Errorf("create packet trace file: %w", err)
	}
	defer func() { _ = os.Remove(trace.Name()) }()
	if err := trace.Close(); err != nil {
		return "", fmt.Errorf("create packet trace file: %w", err)
	}

	cmd := newCommand(ctx, "ls-remote", target, "HEAD")
	disableTerminalPrompt(cmd)
	cmd.Env = append(cmd.Env, "GIT_TRACE_PACKET="+trace.Name())
	if _, err := cmd.Output(); err != nil {
		return "", fmt.Errorf("git ls-remote: %w", formatGitCommandError(ctx, err, target))
	}
	data, err := os.ReadFile(trace.Name())
	if err != nil {
		return "", fmt.Errorf("read packet trace: %w", err)
	}
	return advertisedObjectFormat(string(data)), nil
}

// advertisedObjectFormat is the object-format capability in a packet trace,
// read only from packets git received. It is empty when git received no packet.
func advertisedObjectFormat(trace string) string {
	received := false
	for line := range strings.Lines(trace) {
		if !receivedPacket.MatchString(line) {
			continue
		}
		received = true
		if m := objectFormatCapability.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	if !received {
		return ""
	}
	return formatSHA1
}

// receivedPacket matches a packet git received. git traces one as
// "<program>< <payload>".
var receivedPacket = regexp.MustCompile(`packet:\s+\S+< `)

var objectFormatCapability = regexp.MustCompile(`\bobject-format=([a-z0-9]+)`)

// DestinationObjectFormat is the object format of target, a remote name or URL.
//
// A remote name is asked through its first push URL, because a checkpoint push
// goes there. Its fetch URL can name another repository. Every host is asked,
// github.com too, because one host can serve repositories in both formats.
func DestinationObjectFormat(ctx context.Context, target string) (string, error) {
	url := target
	if !IsURL(target) && !isLocalPath(target) {
		urls, err := GetPushURLs(ctx, target)
		if err != nil {
			return "", err
		}
		url = urls[0]
	}
	ctx, cancel := context.WithTimeout(ctx, destinationProbeTimeout)
	defer cancel()
	return probeObjectFormat(ctx, url)
}

// destinationProbeTimeout bounds the network call a setup check makes, so an
// unreachable destination delays setup rather than stalling it.
const destinationProbeTimeout = 20 * time.Second

// CheckpointRemoteURL is the URL a push sends checkpoints to for the dedicated
// checkpoint remote that config names. It is empty when no URL can be derived.
//
// Like PushURL, it takes the transport and host from origin's push URL, so a
// GitHub Enterprise origin names the checkpoint repository on that host, and
// ENTIRE_CHECKPOINT_TOKEN switches it to HTTPS. The provider's public host is
// the fallback when origin gives none, and for an entire:// origin with a
// token.
func CheckpointRemoteURL(ctx context.Context, config *settings.CheckpointRemoteConfig) string {
	if url, ok := checkpointURLFromOrigin(ctx, config); ok {
		return url
	}
	url, ok := resolveProviderCheckpointURL(ctx, config, "")
	if !ok {
		return ""
	}
	return url
}

// checkpointURLFromOrigin derives the checkpoint URL from origin's first push
// URL, the way PushURL derives it from the push remote.
func checkpointURLFromOrigin(ctx context.Context, config *settings.CheckpointRemoteConfig) (string, bool) {
	urls, err := GetPushURLs(ctx, originRemote)
	if err != nil {
		return "", false
	}
	info, err := ParseURL(urls[0])
	if err != nil || (checkpointTokenSet() && info.Protocol == ProtocolEntire) {
		return "", false
	}
	url, err := deriveCheckpointURLFromInfo(withTokenTransport(info), config)
	if err != nil {
		return "", false
	}
	return url, true
}
