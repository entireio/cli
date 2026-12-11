package strategy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/redact"
)

// These tests set the user config directory, chdir, and reconfigure the
// process-wide redact package, so none of them call t.Parallel.

const (
	copyUserSecret = "acmetok_abcdefghijkl"
	copyRepoSecret = "repoonly_123456"
)

// setupHomelessCopy makes a repository whose settings redact copyRepoSecret,
// a user settings file whose user_redaction.all redacts copyUserSecret, and a
// transcript holding
// both secrets. It returns the source to copy.
func setupHomelessCopy(t *testing.T) *crossRepoSource {
	t.Helper()
	user := `{"global_enable": true, "user_redaction": {"all": {"custom_redactions": {"ACME": "acmetok_[a-z]{12}"}}}}`
	setupUserRedaction(t, `{"enabled": true, "redaction": {"custom_redactions": {"REPO": "repoonly_[0-9]{6}"}}}`, user)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	line := `{"type":"user","uuid":"u1","message":{"role":"user","content":"` + copyUserSecret + ` ` + copyRepoSecret + `"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return &crossRepoSource{SessionID: "homeless-s1", Agent: agent.AgentTypeClaudeCode, TranscriptPath: transcript}
}

func copyFiles(t *testing.T, sessionID string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(os.Getenv(userdirs.EnvConfigDir), homelessCopiesDir, sessionID, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The copy applies user_redaction.all and ignores the committing
// repository's own rules, and the repository's rules are back in force
// afterwards.
func TestLocalCopy_IgnoresRepoRulesAppliesUserAll(t *testing.T) {
	src := setupHomelessCopy(t)
	ctx := context.Background()
	if err := writeHomelessCopy(ctx, nil, src, id.MustCheckpointID("aaaaaaaaaaaa"), t0); err != nil {
		t.Fatal(err)
	}
	files := copyFiles(t, src.SessionID)
	if len(files) != 1 {
		t.Fatalf("copies = %v", files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), copyUserSecret) {
		t.Errorf("user_redaction.all not applied: %s", data)
	}
	if !strings.Contains(string(data), copyRepoSecret) {
		t.Errorf("the repository's own rule was applied: %s", data)
	}
	if got := redact.String(copyRepoSecret); strings.Contains(got, copyRepoSecret) {
		t.Errorf("the repository's rules were not restored: %q", got)
	}
	var meta homelessCopyMeta
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(files[0]), homelessCopyMetaName))
	if err != nil || json.Unmarshal(raw, &meta) != nil {
		t.Fatalf("meta.json: %v\n%s", err, raw)
	}
	r := meta.Revisions[0]
	if meta.Schema != 1 || meta.EntireSessionID != src.SessionID || len(meta.CheckpointIDs) != 1 ||
		r.LogRevision != 1 || r.TranscriptLines != [2]int{0, 1} || r.RedactionRuleSet != homelessCopyRuleSet || r.RedactionFingerprint == "" {
		t.Errorf("meta.json = %s", raw)
	}
}

// A redaction error writes no copy (fail closed).
func TestLocalCopy_FailClosedOnRedactionError(t *testing.T) {
	src := setupHomelessCopy(t)
	orig := redactSessionJSONLBytes
	redactSessionJSONLBytes = func(context.Context, []byte) (redact.RedactedBytes, error) {
		// Partial output with the error: none of it may be written.
		return redact.AlreadyRedacted([]byte(copyUserSecret + "\n")), errors.New("forced redaction failure")
	}
	t.Cleanup(func() { redactSessionJSONLBytes = orig })
	if err := writeHomelessCopy(context.Background(), nil, src, id.MustCheckpointID("aaaaaaaaaaaa"), t0); err == nil {
		t.Fatal("want an error")
	}
	if files := copyFiles(t, src.SessionID); len(files) != 0 {
		t.Fatalf("copy written despite a redaction error: %v", files)
	}
}

// A user rule that cannot be applied fails the copy closed too.
func TestLocalCopy_FailClosedOnUnloadedUserRule(t *testing.T) {
	src := setupHomelessCopy(t)
	// Replace the user file with one whose user_redaction.all is invalid.
	user := `{"global_enable": true, "user_redaction": {"all": {"custom_redactions": {"BAD": "("}}}}`
	if err := os.WriteFile(filepath.Join(os.Getenv(userdirs.EnvConfigDir), "settings.json"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeHomelessCopy(context.Background(), nil, src, id.MustCheckpointID("aaaaaaaaaaaa"), t0); err == nil {
		t.Fatal("want an error")
	}
	if files := copyFiles(t, src.SessionID); len(files) != 0 {
		t.Fatalf("copy written with a user rule unapplied: %v", files)
	}
}

// Copies are private: directories 0700, files 0600.
func TestLocalCopy_Permissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix permissions")
	}
	src := setupHomelessCopy(t)
	ctx := context.Background()
	for _, cp := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb"} {
		if err := writeHomelessCopy(ctx, nil, src, id.MustCheckpointID(cp), t0); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(os.Getenv(userdirs.EnvConfigDir), homelessCopiesDir)
	for _, dir := range []string{base, filepath.Join(base, src.SessionID)} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want 0700", dir, info, err)
		}
	}
	files := append(copyFiles(t, src.SessionID), filepath.Join(base, src.SessionID, homelessCopyMetaName))
	if len(files) != 3 {
		t.Fatalf("files = %v; want two revisions and meta.json", files)
	}
	for _, f := range files {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v; want 0600", f, info, err)
		}
	}
}

// `entire doctor` reports the copies' size and `entire clean --all` removes
// them.
func TestLocalCopy_UsageAndClean(t *testing.T) {
	src := setupHomelessCopy(t)
	if sessions, size, err := HomelessCopiesUsage(); err != nil || sessions != 0 || size != 0 {
		t.Fatalf("usage before any copy = %d, %d, %v", sessions, size, err)
	}
	if err := writeHomelessCopy(context.Background(), nil, src, id.MustCheckpointID("aaaaaaaaaaaa"), t0); err != nil {
		t.Fatal(err)
	}
	sessions, size, err := HomelessCopiesUsage()
	if err != nil || sessions != 1 || size == 0 {
		t.Fatalf("usage = %d, %d, %v", sessions, size, err)
	}
	paths.ClearWorktreeRootCache()
	items, err := ListAllItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range items {
		found = found || (it.Type == CleanupTypeHomelessCopy && it.ID == src.SessionID)
	}
	if !found {
		t.Fatalf("clean does not list the copy: %+v", items)
	}
	result, err := DeleteAllCleanupItems(context.Background(), items)
	if err != nil || len(result.HomelessCopies) != 1 {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	if sessions, _, _ := HomelessCopiesUsage(); sessions != 0 { //nolint:errcheck // checked above
		t.Fatal("copy survived clean")
	}
}
