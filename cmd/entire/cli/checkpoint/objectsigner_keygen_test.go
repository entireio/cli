package checkpoint

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/config"
	gossh "golang.org/x/crypto/ssh"
)

// unknownKeyType stands in for an SSH key type x/crypto cannot parse. It is
// not a real type, so no x/crypto release will start accepting it. A real one
// such as ssh-mldsa44-ed25519 parses in some builds and not in others.
const unknownKeyType = "ssh-unknown-test@example.com"

// unknownKeyLiteral returns "<type> <base64>" for a public key blob labelled
// as unknownKeyType. x/crypto rejects it on the type name, so the bytes after
// it do not need to be a real key.
func unknownKeyLiteral(t *testing.T) string {
	t.Helper()

	pk := make([]byte, 1312+ed25519.PublicKeySize)
	if _, err := rand.Read(pk); err != nil {
		t.Fatal(err)
	}
	blob := gossh.Marshal(struct {
		Name string
		Key  []byte
	}{unknownKeyType, pk})

	return unknownKeyType + " " + base64.StdEncoding.EncodeToString(blob)
}

func ed25519KeyLiteral(t *testing.T) string {
	t.Helper()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sshPub)))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAgentKeyLiteral(t *testing.T) {
	t.Parallel()

	unknown := unknownKeyLiteral(t)
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "id_unknown.pub")
	writeTestFile(t, pubPath, unknown+" me@laptop\n")
	privPath := filepath.Join(dir, "id_unknown")
	writeTestFile(t, privPath, "-----BEGIN OPENSSH PRIVATE KEY-----\n")
	// A comment that runs past the read cap: only the key line is needed.
	longCommentPath := filepath.Join(dir, "long_comment.pub")
	writeTestFile(t, longCommentPath, unknown+strings.Repeat(" w", maxPublicKeyFileRead)+"\n")

	typeName, b64, _ := strings.Cut(unknown, " ")
	mislabelled := "ssh-ed25519 " + b64

	tests := []struct {
		name       string
		signingKey string
		want       string
	}{
		{"key:: literal with comment", "key::" + unknown + " me@laptop", unknown},
		{"bare ssh- literal", unknown + " me@laptop", unknown},
		{".pub path", pubPath, unknown},
		{".pub with a comment longer than the read cap", longCommentPath, unknown},
		{"tab-separated key:: literal", "key::\t" + typeName + "\t" + b64 + "\tme@laptop", unknown},
		{"private key path", privPath, ""},
		{"missing .pub file", filepath.Join(dir, "missing.pub"), ""},
		{"empty", "", ""},
		{"key:: without blob", "key::" + typeName, ""},
		{"invalid base64", "key::" + typeName + " !!!", ""},
		{"blob type differs from label", "key::" + mislabelled, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, gotType, ok := agentKeyLiteral(tc.signingKey)
			if tc.want == "" {
				if ok {
					t.Fatalf("agentKeyLiteral() = %q, true; want false", got)
				}
				return
			}
			if !ok || got != tc.want || gotType != typeName {
				t.Fatalf("agentKeyLiteral() = %q, %q, %v; want %q, %q, true", got, gotType, ok, tc.want, typeName)
			}
		})
	}
}

func TestCutField(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in, field, rest string
		ok              bool
	}{
		{"a b c", "a", " b c", true},
		{"  \ta\tb", "a", "\tb", true},
		{"a", "a", "", true},
		{"", "", "", false},
		{" \t ", "", "", false},
	}
	for _, tc := range tests {
		field, rest, ok := cutField(tc.in)
		if field != tc.field || rest != tc.rest || ok != tc.ok {
			t.Errorf("cutField(%q) = %q, %q, %v; want %q, %q, %v", tc.in, field, rest, ok, tc.field, tc.rest, tc.ok)
		}
	}
}

// stubSSHKeygen makes a fake ssh-keygen the only program on PATH and hides
// any SSH agent. The stub records its arguments and the first line of its -f
// key file in outDir, and writes a placeholder signature where ssh-keygen
// would. It uses shell builtins only, as PATH holds nothing else.
func stubSSHKeygen(t *testing.T) (outDir string) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("stub ssh-keygen is a POSIX shell script")
	}

	binDir := t.TempDir()
	outDir = t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
out='%s'
printf '%%s\n' "$@" > "$out/args"
prev=""
for a; do
	if [ "$prev" = "-f" ]; then IFS= read -r key < "$a"; printf '%%s\n' "$key" > "$out/key"; fi
	prev=$a
	last=$a
done
printf -- '-----BEGIN SSH SIGNATURE-----\nstub\n-----END SSH SIGNATURE-----\n' > "$last.sig"
`, outDir)
	if err := os.WriteFile(filepath.Join(binDir, "ssh-keygen"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)
	t.Setenv("SSH_AUTH_SOCK", "")

	return outDir
}

func sshSigningConfig(t *testing.T, signingKey string) *config.Config {
	t.Helper()

	return readSignerTestConfig(t, fmt.Sprintf(`[user]
	signingKey = %q
[commit]
	gpgSign = true
[gpg]
	format = ssh
`, signingKey))
}

func TestLoadObjectSignerFromConfigs_UnparsableSSHKeySignsThroughAgent(t *testing.T) { //nolint:paralleltest // t.Setenv requires non-parallel
	unknown := unknownKeyLiteral(t)
	pubPath := filepath.Join(t.TempDir(), "id_unknown.pub")
	writeTestFile(t, pubPath, unknown+" me@laptop\n")

	tests := []struct {
		name       string
		signingKey string
	}{
		{"key:: literal", "key::" + unknown},
		{".pub path", pubPath},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outDir := stubSSHKeygen(t)

			signer, ok := loadObjectSignerFromConfigs(context.Background(), config.NewConfig(), sshSigningConfig(t, tc.signingKey))
			if !ok || signer == nil {
				t.Fatalf("loadObjectSignerFromConfigs() = %v, %v; want a signer", signer, ok)
			}

			sig, err := signer.Sign(context.Background(), strings.NewReader("tree 0000\n"))
			if err != nil {
				t.Fatalf("Sign() error = %v", err)
			}
			if !strings.Contains(string(sig), "BEGIN SSH SIGNATURE") {
				t.Fatalf("Sign() = %q, want the stub's signature", sig)
			}

			args, err := os.ReadFile(filepath.Join(outDir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains("\n"+string(args), "\n-U\n") {
				t.Errorf("ssh-keygen args = %q, want -U so it signs only through the agent", args)
			}
			key, err := os.ReadFile(filepath.Join(outDir, "key"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(key)) != unknown {
				t.Errorf("ssh-keygen key file = %q, want %q", key, unknown)
			}
		})
	}
}

func TestLoadObjectSignerFromConfigs_NoKeygenFallback(t *testing.T) { //nolint:paralleltest // t.Setenv requires non-parallel
	dir := t.TempDir()
	edPub := filepath.Join(dir, "id_ed25519.pub")
	writeTestFile(t, edPub, ed25519KeyLiteral(t)+"\n")
	unknownPriv := filepath.Join(dir, "id_unknown")
	writeTestFile(t, unknownPriv, "-----BEGIN OPENSSH PRIVATE KEY-----\n")

	tests := []struct {
		name       string
		signingKey string
	}{
		// x/crypto parses it, so its in-process failure (no agent) stands.
		{"parsable key without agent", edPub},
		// Only public keys can be forced through the agent.
		{"private key path", unknownPriv},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outDir := stubSSHKeygen(t)

			if signer, ok := loadObjectSignerFromConfigs(context.Background(), config.NewConfig(), sshSigningConfig(t, tc.signingKey)); ok {
				t.Fatalf("loadObjectSignerFromConfigs() = %v, true; want no signer", signer)
			}
			if _, err := os.Stat(filepath.Join(outDir, "args")); !os.IsNotExist(err) {
				t.Errorf("ssh-keygen ran, want it untouched (stat err %v)", err)
			}
		})
	}
}

func TestLoadObjectSignerFromConfigs_UnparsableSSHKeyWithoutKeygen(t *testing.T) { //nolint:paralleltest // t.Setenv requires non-parallel
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "")

	signingKey := "key::" + unknownKeyLiteral(t)
	if signer, ok := loadObjectSignerFromConfigs(context.Background(), config.NewConfig(), sshSigningConfig(t, signingKey)); ok {
		t.Fatalf("loadObjectSignerFromConfigs() = %v, true; want no signer without ssh-keygen", signer)
	}
}
