package checkpoint

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/go-git/go-git/v6/config"
	format "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/x/plugin"
	"github.com/go-git/x/plugin/objectsigner/auto"
	programsigner "github.com/go-git/x/plugin/objectsigner/program"
	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
)

var (
	objectSignerLoader = loadObjectSigner
	scopeName          = map[config.Scope]string{
		config.GlobalScope: "global",
		config.SystemScope: "system",
	}
)

func loadObjectSigner(ctx context.Context) (plugin.Signer, bool) {
	cfgSource, err := plugin.Get(plugin.ConfigLoader())
	if err != nil {
		// No config loader registered; signing not possible.
		return nil, false
	}

	sysCfg := loadScopedConfig(cfgSource, config.SystemScope)
	globalCfg := loadScopedConfig(cfgSource, config.GlobalScope)

	return loadObjectSignerFromConfigs(ctx, sysCfg, globalCfg)
}

func loadObjectSignerFromConfigs(ctx context.Context, sysCfg, globalCfg *config.Config) (plugin.Signer, bool) {
	// Merge system then global so that global settings take precedence.
	merged := config.Merge(sysCfg, globalCfg)

	if !merged.Commit.GpgSign.IsTrue() {
		return nil, false
	}

	if signer, ok := loadCustomProgramSigner(ctx, sysCfg, globalCfg, merged); ok {
		return signer, true
	}

	signer, err := auto.FromConfig(auto.Config{
		SigningKey: merged.User.SigningKey,
		Format:     auto.Format(merged.GPG.Format),
		SSHAgent:   connectSSHAgent(ctx),
	})
	if err != nil {
		if fallback, ok := loadAgentKeygenSigner(ctx, merged); ok {
			return fallback, true
		}

		logging.Debug(ctx, "failed to create object signer", slog.String("error", err.Error()))
		return nil, false
	}

	return signer, true
}

// loadAgentKeygenSigner signs through ssh-keygen and the SSH agent when the
// configured SSH key is of a type golang.org/x/crypto/ssh cannot parse: one
// newer than the x/crypto release in use, or OpenSSH 10.6's
// ssh-mldsa44-ed25519 in a build without ML-DSA (Go before 1.27 or FIPS 140-3
// v1.0 mode). The in-process signer has to parse
// user.signingKey to pick the agent key, so it refuses such keys even though
// the agent could sign with them. Git signs through ssh-keygen, so this does
// the same.
//
// It only ever signs through the agent: the key is passed as a key:: literal,
// which makes the program signer add -U. Without -U, ssh-keygen falls back to
// loading the private key and can prompt for its passphrase on the terminal,
// which would block a hook. Keys x/crypto can parse never reach ssh-keygen, so
// their in-process failures (e.g. a key missing from the agent) stay as they
// were.
func loadAgentKeygenSigner(ctx context.Context, merged config.Config) (plugin.Signer, bool) {
	if auto.Format(merged.GPG.Format) != auto.FormatSSH {
		return nil, false
	}

	literal, keyType, ok := agentKeyLiteral(merged.User.SigningKey)
	if !ok {
		return nil, false
	}

	//nolint:dogsled // only the error matters: whether x/crypto knows this key type
	if _, _, _, _, err := gossh.ParseAuthorizedKey([]byte(literal)); err == nil {
		return nil, false
	}

	signer, err := programsigner.New(
		programsigner.FormatSSH,
		defaultSignProgram(programsigner.FormatSSH),
		"key::"+literal,
	)
	if err != nil {
		logging.Warn(
			ctx,
			"cannot sign checkpoints: SSH key type needs ssh-keygen",
			slog.String("key_type", keyType),
			slog.String("error", err.Error()),
		)
		return nil, false
	}

	logging.Debug(ctx, "signing through ssh-keygen and the SSH agent", slog.String("key_type", keyType))

	return signer, true
}

// agentKeyLiteral returns the "<type> <base64>" form of an SSH user.signingKey
// that names a public key: a key:: literal, Git's deprecated bare "ssh-…"
// literal, or a path to a .pub file. It reports false for anything else,
// including a private key path, and for a value whose base64 blob does not
// carry the type it is labelled with.
func agentKeyLiteral(signingKey string) (literal, keyType string, ok bool) {
	var line string
	switch {
	case strings.HasPrefix(signingKey, "key::"):
		line = strings.TrimPrefix(signingKey, "key::")
	case strings.HasPrefix(signingKey, "ssh-") && strings.ContainsAny(signingKey, " \t"):
		line = signingKey
	case strings.HasSuffix(signingKey, ".pub"):
		path, err := expandHomePrefix(signingKey)
		if err != nil {
			return "", "", false
		}
		data, err := readKeyFileHead(path)
		if err != nil {
			return "", "", false
		}
		line, _, _ = strings.Cut(string(data), "\n")
	default:
		return "", "", false
	}

	// Take only the type and blob: the comment after them can be any length.
	keyType, rest, ok := cutField(line)
	if !ok {
		return "", "", false
	}
	b64, _, ok := cutField(rest)
	if !ok {
		return "", "", false
	}

	blob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", "", false
	}

	var wire struct {
		Name string
		Rest []byte `ssh:"rest"`
	}
	if err := gossh.Unmarshal(blob, &wire); err != nil || wire.Name != keyType {
		return "", "", false
	}

	return keyType + " " + b64, keyType, true
}

// maxPublicKeyFileRead bounds how much of a .pub file agentKeyLiteral reads.
// Only the first line matters, and the largest OpenSSH public key line is a
// few KiB, so a key line never reaches it.
const maxPublicKeyFileRead = 64 << 10

// readKeyFileHead reads at most maxPublicKeyFileRead bytes of path.
func readKeyFileHead(path string) ([]byte, error) {
	// The path comes from global or system git config only, and the
	// in-process signer has just read the same file.
	f, err := os.Open(path) //nolint:gosec // user's own signing key path
	if err != nil {
		return nil, fmt.Errorf("opening signing key: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxPublicKeyFileRead))
	if err != nil {
		return nil, fmt.Errorf("reading signing key: %w", err)
	}

	return data, nil
}

// cutField returns the first whitespace-separated field of s and what follows
// it. Unlike strings.Fields it does not split the rest of s.
func cutField(s string) (field, rest string, ok bool) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	if s == "" {
		return "", "", false
	}
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], s[i:], true
	}

	return s, "", true
}

// expandHomePrefix expands a leading ~/ the way the in-process signer does.
func expandHomePrefix(path string) (string, error) {
	rest, ok := strings.CutPrefix(path, "~/")
	if !ok {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expanding ~/ in signing key path: %w", err)
	}

	return filepath.Join(home, rest), nil
}

func loadCustomProgramSigner(ctx context.Context, sysCfg, globalCfg *config.Config, merged config.Config) (plugin.Signer, bool) {
	signFormat := normalizeProgramFormat(merged.GPG.Format)

	// TODO: Replace with merged.GPG.Program once that is surfaced by go-git.
	programName, ok := customSignProgram(signFormat, rawConfig(sysCfg), rawConfig(globalCfg))
	if !ok {
		return nil, false
	}

	signer, err := programsigner.New(signFormat, programName, merged.User.SigningKey)
	if err != nil {
		logging.Debug(ctx, "failed to create object signer from custom program", slog.String("error", err.Error()))
		return nil, false
	}

	logging.Debug(
		ctx,
		"using custom object signer program",
		slog.String("format", string(signFormat)),
		slog.String("program", programName),
	)

	return signer, true
}

func rawConfig(cfg *config.Config) *format.Config {
	if cfg == nil {
		return nil
	}

	return cfg.Raw
}

func normalizeProgramFormat(gitFormat string) programsigner.Format {
	switch auto.Format(gitFormat) {
	case "", auto.FormatOpenPGP:
		return programsigner.FormatOpenPGP
	case auto.FormatSSH:
		return programsigner.FormatSSH
	case auto.Format("x509"):
		return programsigner.FormatX509
	default:
		return programsigner.Format(gitFormat)
	}
}

// customSignProgram returns the effective custom signer program for signFormat.
// Git supports both legacy OpenPGP gpg.program and format-specific
// gpg.<format>.program settings; format-specific values override gpg.program
// within the same scope, and later scopes override earlier scopes.
func customSignProgram(signFormat programsigner.Format, raws ...*format.Config) (string, bool) {
	var programName string
	for _, raw := range raws {
		if raw == nil {
			continue
		}

		if scopedProgram := signProgramFromRaw(signFormat, raw); scopedProgram != "" {
			programName = scopedProgram
		}
	}

	if programName == "" || programName == defaultSignProgram(signFormat) {
		return "", false
	}

	return programName, true
}

func signProgramFromRaw(signFormat programsigner.Format, raw *format.Config) string {
	if raw == nil {
		return ""
	}

	gpgSection := raw.Section("gpg")
	var programName string
	if signFormat == programsigner.FormatOpenPGP {
		programName = gpgSection.Option("program")
	}
	if formatProgram := gpgSection.Subsection(string(signFormat)).Option("program"); formatProgram != "" {
		programName = formatProgram
	}

	return programName
}

func defaultSignProgram(signFormat programsigner.Format) string {
	switch signFormat {
	case programsigner.FormatOpenPGP:
		return "gpg"
	case programsigner.FormatSSH:
		return "ssh-keygen"
	case programsigner.FormatX509:
		return "gpgsm"
	default:
		return ""
	}
}

// connectSSHAgent connects to the SSH agent via SSH_AUTH_SOCK.
// Returns nil if the agent is unavailable.
func connectSSHAgent(ctx context.Context) sshagent.Agent {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil
	}

	return sshagent.NewClient(conn)
}

func loadScopedConfig(source plugin.ConfigSource, scope config.Scope) *config.Config {
	name := scopeName[scope]

	storer, err := source.Load(scope)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to load %s git config: %v\n", name, err)
		return config.NewConfig()
	}

	cfg, err := storer.Config()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to parse %s git config: %v\n", name, err)
		return config.NewConfig()
	}

	return cfg
}
