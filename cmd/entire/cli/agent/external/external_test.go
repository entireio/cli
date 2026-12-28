package external

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// testBinaryDir creates a temp directory with a mock entire-agent-test binary.
// The binary is a shell script implementing the protocol.
func testBinaryDir(t *testing.T, script string) string {
	t.Helper()

	dir := t.TempDir()

	name := "entire-agent-test"
	if runtime.GOOS == osWindows {
		name += ".bat"
	}

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock binary: %v", err)
	}

	return path
}

// newExternalAgent creates an ExternalAgent with retry to handle ETXTBSY.
// On heavily loaded CI machines, the kernel may briefly report "text file busy"
// when executing a just-written shell script.
func newExternalAgent(t *testing.T, binPath string) *Agent {
	t.Helper()
	var ea *Agent
	var err error
	for range 3 {
		ea, err = New(context.Background(), binPath)
		if err == nil {
			return ea
		}
		if !errors.Is(err, syscall.ETXTBSY) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("New: %v", err)
	return nil
}

// mockInfoScript returns a shell script that responds to "info" with the given JSON.
func mockInfoScript(infoJSON string) string {
	return `#!/bin/sh
case "$1" in
  info)
    echo '` + infoJSON + `'
    ;;
  detect)
    echo '{"present": true}'
    ;;
  get-session-dir)
    echo '{"session_dir": "/tmp/sessions"}'
    ;;
  resolve-session-file)
    echo '{"session_file": "/tmp/sessions/test.jsonl"}'
    ;;
  get-session-id)
    echo '{"session_id": "test-session-123"}'
    ;;
  read-session)
    echo '{"session_id":"s1","agent_name":"test","repo_path":"/repo","session_ref":"ref"}'
    ;;
  write-session)
    exit 0
    ;;
  format-resume-command)
    echo '{"command": "test-agent resume '$3'"}'
    ;;
  read-transcript)
    echo 'raw transcript data'
    ;;
  chunk-transcript)
    echo '{"chunks": ["Y2h1bms="]}'
    ;;
  reassemble-transcript)
    cat
    ;;
  parse-hook)
    echo 'null'
    ;;
  install-hooks)
    echo '{"hooks_installed": 2}'
    ;;
  uninstall-hooks)
    exit 0
    ;;
  are-hooks-installed)
    echo '{"installed": true}'
    ;;
  get-transcript-position)
    echo '{"position": 42}'
    ;;
  extract-modified-files)
    echo '{"files": ["a.go", "b.go"], "current_position": 10}'
    ;;
  extract-prompts)
    echo '{"prompts": ["hello", "world"]}'
    ;;
  *)
    echo "unknown subcommand: $1" >&2
    exit 1
    ;;
esac
`
}

const validInfoJSON = `{
  "protocol_version": 1,
  "name": "test",
  "type": "Test Agent",
  "description": "A test agent",
  "protected_dirs": [".test"],
  "hook_names": ["session-start", "stop"],
  "capabilities": {
    "hooks": true,
    "transcript_analyzer": true,
    "transcript_preparer": false,
    "token_calculator": false,
    "compact_transcript": false,
    "text_generator": false,
    "hook_response_writer": false,
    "subagent_aware_extractor": false
  }
}`

func newWriteRecordingAgent(t *testing.T) (*Agent, string, string) {
	t.Helper()
	var script string
	if runtime.GOOS == osWindows {
		script = strings.ReplaceAll(`@echo off
if "%1"=="info" goto info
if "%1"=="get-session-dir" goto sessiondir
if "%1"=="write-session" goto writesession
exit /b 1
:info
echo {"protocol_version":1,"name":"test","type":"Test Agent","description":"A test agent"}
exit /b 0
:sessiondir
set "session_dir=%~dp0sessions"
set "session_dir=%session_dir:\=\\%"
echo {"session_dir":"%session_dir%"}
exit /b 0
:writesession
more > "%~dp0write-session-input"
exit /b 0
`, "\n", "\r\n")
	} else {
		script = strings.Replace(mockInfoScript(validInfoJSON),
			`echo '{"session_dir": "/tmp/sessions"}'`,
			`printf '{"session_dir":"%s/sessions"}\n' "$(dirname "$0")"`, 1)
		script = strings.Replace(script,
			"  write-session)\n    exit 0\n    ;;",
			"  write-session)\n    cat > \"$(dirname \"$0\")/write-session-input\"\n    ;;", 1)
	}
	binPath := testBinaryDir(t, script)
	sessionDir := filepath.Join(filepath.Dir(binPath), "sessions")
	if err := os.Mkdir(sessionDir, 0o750); err != nil {
		t.Fatalf("create session directory: %v", err)
	}
	return newExternalAgent(t, binPath), sessionDir, filepath.Join(filepath.Dir(binPath), "write-session-input")
}

func TestRun_AppliesTimeoutWhenNoDeadline(t *testing.T) {
	// Not parallel: mutates package-level defaultRunTimeout.
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + validInfoJSON + `'
    ;;
  slow)
    exec sleep 60
    ;;
esac
`
	binPath := testBinaryDir(t, script)
	ea := newExternalAgent(t, binPath)

	// Temporarily override the default timeout to keep the test fast.
	orig := defaultRunTimeout
	defaultRunTimeout = 200 * time.Millisecond
	t.Cleanup(func() { defaultRunTimeout = orig })

	start := time.Now()
	_, err := ea.run(context.Background(), nil, "slow")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	// Should be killed around 200ms, not 60s.
	if elapsed >= 4*time.Second {
		t.Errorf("run() took %v; default timeout was not applied", elapsed)
	}
}

func TestRun_RespectsExistingDeadline(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + validInfoJSON + `'
    ;;
  slow)
    exec sleep 60
    ;;
esac
`
	binPath := testBinaryDir(t, script)
	ea := newExternalAgent(t, binPath)

	// Provide a context with a short deadline. run() should respect it
	// and NOT override with its own (longer) timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := ea.run(ctx, nil, "slow")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if elapsed >= 4*time.Second {
		t.Errorf("run() took %v; caller's deadline was not respected", elapsed)
	}
}

func TestNew_Valid(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)
	if ea.info.Name != "test" {
		t.Errorf("Name = %q, want %q", ea.info.Name, "test")
	}
	if ea.info.ProtocolVersion != 1 {
		t.Errorf("ProtocolVersion = %d, want 1", ea.info.ProtocolVersion)
	}
}

func TestWriteSession_RejectsUnsafeReferenceBeforeSubprocess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		wantErr    error
		sessionRef func(t *testing.T, sessionDir, outsideDir string) string
	}{
		{
			name:    "absolute outside store",
			wantErr: agent.ErrOutsideSessionStore,
			sessionRef: func(_ *testing.T, _, outsideDir string) string {
				return filepath.Join(outsideDir, "session.jsonl")
			},
		},
		{
			name:    "rooted path",
			wantErr: agent.ErrOutsideSessionStore,
			sessionRef: func(_ *testing.T, _, _ string) string {
				return string(os.PathSeparator) + "outside.jsonl"
			},
		},
		{
			name:    "relative parent traversal",
			wantErr: agent.ErrUnsafeSessionName,
			sessionRef: func(_ *testing.T, _, _ string) string {
				return filepath.Join("..", "outside.jsonl")
			},
		},
		{
			name:    "relative nested traversal",
			wantErr: agent.ErrUnsafeSessionName,
			sessionRef: func(_ *testing.T, _, _ string) string {
				return filepath.FromSlash("nested/../../outside.jsonl")
			},
		},
		{
			name:    "symlinked leaf",
			wantErr: osroot.ErrSymlinkedPath,
			sessionRef: func(t *testing.T, sessionDir, outsideDir string) string {
				t.Helper()
				ref := filepath.Join(sessionDir, "session.jsonl")
				if err := os.Symlink(filepath.Join(outsideDir, "session.jsonl"), ref); err != nil {
					t.Skipf("symlink not supported: %v", err)
				}
				return ref
			},
		},
		{
			name:    "symlinked parent",
			wantErr: osroot.ErrSymlinkedPath,
			sessionRef: func(t *testing.T, sessionDir, outsideDir string) string {
				t.Helper()
				if err := os.Symlink(outsideDir, filepath.Join(sessionDir, "linked")); err != nil {
					t.Skipf("symlink not supported: %v", err)
				}
				return filepath.Join(sessionDir, "linked", "session.jsonl")
			},
		},
		{
			name:    "symlink plus parent traversal",
			wantErr: agent.ErrUnsafeSessionName,
			sessionRef: func(t *testing.T, sessionDir, outsideDir string) string {
				t.Helper()
				targetDir := filepath.Join(outsideDir, "child")
				if err := os.Mkdir(targetDir, 0o750); err != nil {
					t.Fatalf("create symlink target: %v", err)
				}
				linked := filepath.Join(sessionDir, "linked")
				if err := os.Symlink(targetDir, linked); err != nil {
					t.Skipf("symlink not supported: %v", err)
				}
				return linked + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "session.jsonl"
			},
		},
		{
			name:    "alternate data stream",
			wantErr: agent.ErrUnsafeSessionName,
			sessionRef: func(_ *testing.T, sessionDir, _ string) string {
				return filepath.Join(sessionDir, "session.jsonl:stream")
			},
		},
		{
			name:    "missing store with Windows-normalized traversal",
			wantErr: agent.ErrUnsafeSessionName,
			sessionRef: func(t *testing.T, sessionDir, _ string) string {
				t.Helper()
				if err := os.Remove(sessionDir); err != nil {
					t.Fatalf("remove session directory: %v", err)
				}
				return filepath.Join(sessionDir, ".. ", "session.jsonl")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ea, sessionDir, marker := newWriteRecordingAgent(t)
			outsideDir := t.TempDir()
			sessionRef := tt.sessionRef(t, sessionDir, outsideDir)

			err := ea.WriteSession(t.Context(), &agent.AgentSession{
				RepoPath:   t.TempDir(),
				SessionRef: sessionRef,
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("WriteSession() error = %v, want %v", err, tt.wantErr)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("write-session subprocess was invoked; marker stat error = %v", err)
			}
			if _, err := os.Stat(filepath.Join(outsideDir, "session.jsonl")); !os.IsNotExist(err) {
				t.Fatalf("outside file was created; stat error = %v", err)
			}
		})
	}
}

func TestWriteSession_PreservesOpaqueRelativeReferenceWithMissingStore(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		sessionRef string
	}{
		{name: "path-like key", sessionRef: "database/session-key"},
		{name: "dot component", sessionRef: "tenant/../session-key"},
		{name: "Windows device basename", sessionRef: "CON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sessionRef := tt.sessionRef

			ea, sessionDir, marker := newWriteRecordingAgent(t)
			if err := os.Remove(sessionDir); err != nil {
				t.Fatalf("remove session directory: %v", err)
			}

			if err := ea.WriteSession(t.Context(), &agent.AgentSession{
				RepoPath:   t.TempDir(),
				SessionRef: sessionRef,
			}); err != nil {
				t.Fatalf("WriteSession() error = %v", err)
			}

			data, err := os.ReadFile(marker)
			if err != nil {
				t.Fatalf("read write-session input: %v", err)
			}
			var got AgentSessionJSON
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("decode write-session input: %v", err)
			}
			if got.SessionRef != sessionRef {
				t.Errorf("session_ref = %q, want %q", got.SessionRef, sessionRef)
			}
		})
	}
}

func TestNew_WrongProtocolVersion(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	script := `#!/bin/sh
echo '{"protocol_version": 99, "name": "bad"}'
`
	binPath := testBinaryDir(t, script)
	_, err := New(context.Background(), binPath)
	if err == nil {
		t.Fatal("expected error for wrong protocol version")
	}
}

func TestNew_BinaryNotFound(t *testing.T) {
	t.Parallel()

	_, err := New(context.Background(), "/nonexistent/entire-agent-nope")
	if err == nil {
		t.Fatal("expected error for missing binary")
	}
}

func TestNew_InvalidJSON(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	script := `#!/bin/sh
echo 'not json'
`
	binPath := testBinaryDir(t, script)
	_, err := New(context.Background(), binPath)
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestExternalAgent_Identity(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)

	if string(ea.Name()) != "test" {
		t.Errorf("Name() = %q, want %q", ea.Name(), "test")
	}
	if string(ea.Type()) != "Test Agent" {
		t.Errorf("Type() = %q, want %q", ea.Type(), "Test Agent")
	}
	if ea.Description() != "A test agent" {
		t.Errorf("Description() = %q, want %q", ea.Description(), "A test agent")
	}
	dirs := ea.ProtectedDirs()
	if len(dirs) != 1 || dirs[0] != ".test" {
		t.Errorf("ProtectedDirs() = %v, want [.test]", dirs)
	}
}

func TestIsExternal_WithProtectedFilesWrapper(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	infoJSON := `{
  "protocol_version": 1,
  "name": "test",
  "type": "Test Agent",
  "description": "A test agent",
  "protected_dirs": [".test"],
  "protected_files": [".test/config.json"],
  "hook_names": [],
  "capabilities": {
    "hooks": false,
    "transcript_analyzer": false,
    "transcript_preparer": false,
    "token_calculator": false,
    "compact_transcript": false,
    "text_generator": true,
    "hook_response_writer": false,
    "subagent_aware_extractor": false
  }
}`

	binPath := testBinaryDir(t, mockInfoScript(infoJSON))
	ea := newExternalAgent(t, binPath)
	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap() error = %v", err)
	}
	if !IsExternal(wrapped) {
		t.Fatal("IsExternal() = false for external wrapper with protected_files")
	}
}

func TestExternalAgent_DetectPresence(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)

	present, err := ea.DetectPresence(context.Background())
	if err != nil {
		t.Fatalf("DetectPresence: %v", err)
	}
	if !present {
		t.Error("DetectPresence() = false, want true")
	}
}

func TestExternalAgent_GetSessionDir(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)

	dir, err := ea.GetSessionDir("/repo")
	if err != nil {
		t.Fatalf("GetSessionDir: %v", err)
	}
	if dir != "/tmp/sessions" {
		t.Errorf("GetSessionDir() = %q, want /tmp/sessions", dir)
	}
}

func TestExternalAgent_TranscriptAnalyzer(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)

	pos, err := ea.GetTranscriptPosition("/some/path")
	if err != nil {
		t.Fatalf("GetTranscriptPosition: %v", err)
	}
	if pos != 42 {
		t.Errorf("GetTranscriptPosition() = %d, want 42", pos)
	}

	files, curPos, err := ea.ExtractModifiedFilesFromOffset(context.Background(), "/path", 0)
	if err != nil {
		t.Fatalf("ExtractModifiedFilesFromOffset: %v", err)
	}
	if len(files) != 2 || files[0] != "a.go" {
		t.Errorf("ExtractModifiedFilesFromOffset files = %v, want [a.go b.go]", files)
	}
	if curPos != 10 {
		t.Errorf("ExtractModifiedFilesFromOffset pos = %d, want 10", curPos)
	}

	prompts, err := ea.ExtractPrompts("/path", 0)
	if err != nil {
		t.Fatalf("ExtractPrompts: %v", err)
	}
	if len(prompts) != 2 || prompts[0] != "hello" {
		t.Errorf("ExtractPrompts() = %v, want [hello world]", prompts)
	}
}

func TestExternalAgent_HookSupport(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)

	names := ea.HookNames()
	if len(names) != 2 {
		t.Errorf("HookNames() = %v, want 2 names", names)
	}

	installed, err := ea.InstallHooks(context.Background(), false)
	if err != nil {
		t.Fatalf("InstallHooks: %v", err)
	}
	if installed != 2 {
		t.Errorf("InstallHooks() = %d, want 2", installed)
	}

	if !hooksInstalledNow(t, ea) {
		t.Error("AreHooksInstalled() = false, want true")
	}
}

func TestExternalAgent_ErrorOnStderr(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + validInfoJSON + `'
    ;;
  detect)
    echo "agent not available" >&2
    exit 1
    ;;
esac
`
	binPath := testBinaryDir(t, script)
	ea := newExternalAgent(t, binPath)

	_, err := ea.DetectPresence(context.Background())
	if err == nil {
		t.Fatal("expected error from stderr")
	}
	if got := err.Error(); got == "" {
		t.Error("error message should not be empty")
	}
}

func TestExternalAgent_CompactTranscript(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	compacted := []byte("{\"v\":1}\n")
	assetData := []byte("asset-bytes")
	infoJSON := `{
  "protocol_version": 1,
  "name": "compact-capable",
  "type": "Compact Capable",
  "description": "Agent with transcript compaction",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {"compact_transcript": true}
}`
	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + infoJSON + `'
    ;;
  compact-transcript)
    if [ "$2" != "--session-ref" ]; then
      echo "missing --session-ref" >&2
      exit 1
    fi
    echo '{"transcript":"` + base64.StdEncoding.EncodeToString(compacted) + `","assets":[{"name":"img-001.png","media_type":"image/png","data":"` + base64.StdEncoding.EncodeToString(assetData) + `"}]}'
    ;;
  *)
    echo "unknown subcommand: $1" >&2
    exit 1
    ;;
esac
`
	binPath := testBinaryDir(t, script)
	ea := newExternalAgent(t, binPath)

	got, err := ea.CompactTranscript(context.Background(), "/tmp/session.jsonl")
	if err != nil {
		t.Fatalf("CompactTranscript: %v", err)
	}
	if string(got.Transcript) != string(compacted) {
		t.Fatalf("CompactTranscript transcript = %q, want %q", got.Transcript, compacted)
	}
	if len(got.Assets) != 1 {
		t.Fatalf("CompactTranscript assets len = %d, want 1", len(got.Assets))
	}
	if got.Assets[0].Name != "img-001.png" {
		t.Fatalf("CompactTranscript asset name = %q, want img-001.png", got.Assets[0].Name)
	}
	if string(got.Assets[0].Data) != string(assetData) {
		t.Fatalf("CompactTranscript asset data = %q, want %q", got.Assets[0].Data, assetData)
	}
}

func TestExternalAgent_CompactTranscript_InvalidBase64(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	infoJSON := `{
  "protocol_version": 1,
  "name": "compact-capable",
  "type": "Compact Capable",
  "description": "Agent with transcript compaction",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {"compact_transcript": true}
}`
	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + infoJSON + `'
    ;;
  compact-transcript)
    echo '{"transcript":"!!!not-base64!!!"}'
    ;;
  *)
    echo "unknown subcommand: $1" >&2
    exit 1
    ;;
esac
`
	binPath := testBinaryDir(t, script)
	ea := newExternalAgent(t, binPath)

	_, err := ea.CompactTranscript(context.Background(), "/tmp/session.jsonl")
	if err == nil {
		t.Fatal("expected base64 decode error")
	}
	if !strings.Contains(err.Error(), "base64") {
		t.Fatalf("expected base64 error, got: %v", err)
	}
}

func TestWrap_HooksAndAnalyzer(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	binPath := testBinaryDir(t, mockInfoScript(validInfoJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	// Should satisfy HookSupport
	if _, ok := agent.AsHookSupport(wrapped); !ok {
		t.Error("Wrap() should return HookSupport when hooks=true")
	}

	// Should satisfy TranscriptAnalyzer
	if _, ok := agent.AsTranscriptAnalyzer(wrapped); !ok {
		t.Error("Wrap() should return TranscriptAnalyzer when transcript_analyzer=true")
	}

	// Should NOT satisfy TokenCalculator
	if _, ok := agent.AsTokenCalculator(wrapped); ok {
		t.Error("Wrap() should not return TokenCalculator when token_calculator=false")
	}

	// Should NOT satisfy TranscriptPreparer (transcript_preparer=false in validInfoJSON)
	if _, ok := agent.AsTranscriptPreparer(wrapped); ok {
		t.Error("Wrap() should not return TranscriptPreparer when transcript_preparer=false")
	}
	if _, ok := agent.AsTranscriptCompactor(wrapped); ok {
		t.Error("Wrap() should not return TranscriptCompactor when compact_transcript=false")
	}
}

func TestWrap_NoCapabilities(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	noCapJSON := `{
  "protocol_version": 1,
  "name": "minimal",
  "type": "Minimal",
  "description": "Minimal agent",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {}
}`

	binPath := testBinaryDir(t, mockInfoScript(noCapJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	if _, ok := agent.AsHookSupport(wrapped); ok {
		t.Error("Wrap() should not return HookSupport when hooks=false")
	}
	if _, ok := agent.AsTranscriptAnalyzer(wrapped); ok {
		t.Error("Wrap() should not return TranscriptAnalyzer when transcript_analyzer=false")
	}
	if _, ok := agent.AsTranscriptCompactor(wrapped); ok {
		t.Error("Wrap() should not return TranscriptCompactor when compact_transcript=false")
	}
}

func TestWrap_HooksOnly(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	hooksOnlyJSON := `{
  "protocol_version": 1,
  "name": "hooks-only",
  "type": "Hooks Only",
  "description": "Agent with hooks only",
  "protected_dirs": [],
  "hook_names": ["stop"],
  "capabilities": {"hooks": true}
}`

	binPath := testBinaryDir(t, mockInfoScript(hooksOnlyJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	if _, ok := agent.AsHookSupport(wrapped); !ok {
		t.Error("Wrap() should return HookSupport when hooks=true")
	}
	if _, ok := agent.AsTranscriptAnalyzer(wrapped); ok {
		t.Error("Wrap() should not return TranscriptAnalyzer when transcript_analyzer=false")
	}
}

func TestWrap_PreparerOnly(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	infoJSON := `{
  "protocol_version": 1,
  "name": "preparer-only",
  "type": "Preparer Only",
  "description": "Agent with preparer only",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {"transcript_preparer": true}
}`

	binPath := testBinaryDir(t, mockInfoScript(infoJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	if _, ok := agent.AsTranscriptPreparer(wrapped); !ok {
		t.Error("Wrap() should return TranscriptPreparer when transcript_preparer=true")
	}
	if _, ok := agent.AsHookSupport(wrapped); ok {
		t.Error("Wrap() should not return HookSupport when hooks=false")
	}
	if _, ok := agent.AsTranscriptAnalyzer(wrapped); ok {
		t.Error("Wrap() should not return TranscriptAnalyzer when transcript_analyzer=false")
	}
}

func TestWrap_AnalyzerAndPreparer(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	infoJSON := `{
  "protocol_version": 1,
  "name": "analyzer-preparer",
  "type": "Analyzer Preparer",
  "description": "Agent with analyzer and preparer",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {"transcript_analyzer": true, "transcript_preparer": true}
}`

	binPath := testBinaryDir(t, mockInfoScript(infoJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	if _, ok := agent.AsTranscriptAnalyzer(wrapped); !ok {
		t.Error("Wrap() should return TranscriptAnalyzer when transcript_analyzer=true")
	}
	if _, ok := agent.AsTranscriptPreparer(wrapped); !ok {
		t.Error("Wrap() should return TranscriptPreparer when transcript_preparer=true")
	}
	if _, ok := agent.AsHookSupport(wrapped); ok {
		t.Error("Wrap() should not return HookSupport when hooks=false")
	}
}

func TestWrap_HooksAnalyzerPreparer(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	infoJSON := `{
  "protocol_version": 1,
  "name": "hooks-analyzer-preparer",
  "type": "Hooks Analyzer Preparer",
  "description": "Agent with hooks, analyzer and preparer",
  "protected_dirs": [],
  "hook_names": ["stop"],
  "capabilities": {"hooks": true, "transcript_analyzer": true, "transcript_preparer": true}
}`

	binPath := testBinaryDir(t, mockInfoScript(infoJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	if _, ok := agent.AsHookSupport(wrapped); !ok {
		t.Error("Wrap() should return HookSupport when hooks=true")
	}
	if _, ok := agent.AsTranscriptAnalyzer(wrapped); !ok {
		t.Error("Wrap() should return TranscriptAnalyzer when transcript_analyzer=true")
	}
	if _, ok := agent.AsTranscriptPreparer(wrapped); !ok {
		t.Error("Wrap() should return TranscriptPreparer when transcript_preparer=true")
	}
	if _, ok := agent.AsTokenCalculator(wrapped); ok {
		t.Error("Wrap() should not return TokenCalculator when token_calculator=false")
	}
}

func TestWrap_CompactTranscriptOnly(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	infoJSON := `{
  "protocol_version": 1,
  "name": "compact-only",
  "type": "Compact Only",
  "description": "Agent with compact transcript only",
  "protected_dirs": [],
  "hook_names": [],
  "capabilities": {"compact_transcript": true}
}`

	binPath := testBinaryDir(t, mockInfoScript(infoJSON))
	ea := newExternalAgent(t, binPath)

	wrapped, err := Wrap(ea)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}

	if _, ok := agent.AsTranscriptCompactor(wrapped); !ok {
		t.Error("Wrap() should return TranscriptCompactor when compact_transcript=true")
	}
	if _, ok := agent.AsHookSupport(wrapped); ok {
		t.Error("Wrap() should not return HookSupport when hooks=false")
	}
	if _, ok := agent.AsTranscriptAnalyzer(wrapped); ok {
		t.Error("Wrap() should not return TranscriptAnalyzer when transcript_analyzer=false")
	}
}

func TestStripExeExt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "exe lowercase", in: "entire-agent-test.exe", want: "entire-agent-test"},
		{name: "bat lowercase", in: "entire-agent-test.bat", want: "entire-agent-test"},
		{name: "cmd lowercase", in: "entire-agent-test.cmd", want: "entire-agent-test"},
		{name: "com lowercase", in: "entire-agent-test.com", want: "entire-agent-test"},
		{name: "exe uppercase", in: "entire-agent-test.EXE", want: "entire-agent-test"},
		{name: "bat mixed case", in: "entire-agent-test.Bat", want: "entire-agent-test"},
		{name: "cmd mixed case", in: "entire-agent-test.CmD", want: "entire-agent-test"},
		{name: "com uppercase", in: "entire-agent-test.COM", want: "entire-agent-test"},
		{name: "no extension", in: "entire-agent-test", want: "entire-agent-test"},
		{name: "unrelated extension", in: "entire-agent-test.sh", want: "entire-agent-test.sh"},
		{name: "dot only", in: "entire-agent-test.", want: "entire-agent-test."},
		{name: "empty string", in: "", want: ""},
		{name: "exe in middle", in: "entire-agent-exe-test", want: "entire-agent-exe-test"},
		{name: "double extension", in: "entire-agent-test.tar.exe", want: "entire-agent-test.tar"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := StripExeExt(tt.in); got != tt.want {
				t.Errorf("StripExeExt(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// probeScript returns a mock whose are-hooks-installed behaves as mode says:
// "installed", "absent", "crash", or "garbage".
func probeScript(mode string) string {
	return probeScriptWithInfo(validInfoJSON, mode)
}

func probeScriptWithInfo(infoJSON, mode string) string {
	base := mockInfoScript(infoJSON)
	var reply string
	switch mode {
	case "installed":
		reply = `echo '{"installed": true}'`
	case "absent":
		reply = `echo '{"installed": false}'`
	case "crash":
		reply = `echo 'plugin exploded' >&2; exit 3`
	case "garbage":
		reply = `echo 'not json at all'`
	}
	return strings.Replace(base,
		`  are-hooks-installed)
    echo '{"installed": true}'
    ;;`,
		"  are-hooks-installed)\n    "+reply+"\n    ;;", 1)
}

func TestAreHooksInstalled_ReportsWhyItCouldNotAnswer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mode          string
		wantInstalled bool
		wantErr       bool
		// errContains pins that the plugin's own stderr survives into the error,
		// since that text is what the user is shown to act on.
		errContains string
	}{
		{mode: "installed", wantInstalled: true},
		{mode: "absent"},
		{mode: "crash", wantErr: true, errContains: "plugin exploded"},
		{mode: "garbage", wantErr: true, errContains: "invalid JSON"},
	}

	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()

			ea := newExternalAgent(t, testBinaryDir(t, probeScript(tt.mode)))

			installed, err := ea.AreHooksInstalled(context.Background())
			if tt.wantErr {
				if err == nil {
					t.Fatalf("AreHooksInstalled() error = nil, want an error for a plugin that cannot answer")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error = %q, want it to carry %q", err, tt.errContains)
				}
			} else if err != nil {
				t.Fatalf("AreHooksInstalled() error = %v", err)
			}
			if installed != tt.wantInstalled {
				t.Errorf("AreHooksInstalled() = %v, want %v", installed, tt.wantInstalled)
			}
		})
	}
}

func TestWrappedAgentForwardsAreHooksInstalled(t *testing.T) {
	t.Parallel()

	// Both wrappers, because wrappedAgentWithProtectedFiles embeds *wrappedAgent
	// and inherits the forwarder by promotion — a plugin declaring protected_files
	// must still be able to report why it could not answer.
	for _, tt := range []struct {
		name     string
		infoJSON string
	}{
		{name: "plain wrapper", infoJSON: validInfoJSON},
		{name: "protected-files wrapper", infoJSON: strings.Replace(validInfoJSON,
			`"protected_dirs": [".test"],`,
			`"protected_dirs": [".test"], "protected_files": [".testrc"],`, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ea := newExternalAgent(t, testBinaryDir(t, probeScriptWithInfo(tt.infoJSON, "crash")))
			wrapped, err := Wrap(ea)
			if err != nil {
				t.Fatalf("Wrap() error = %v", err)
			}

			hs, ok := agent.AsHookSupport(wrapped)
			if !ok {
				t.Fatalf("AsHookSupport() ok = false, want true")
			}
			if _, err := hs.AreHooksInstalled(context.Background()); err == nil {
				t.Error("AreHooksInstalled() error = nil through the wrapper, want the plugin's failure")
			}
		})
	}
}

// hooksInstalledNow reports whether the plugin's hooks are installed, failing the
// test if it could not answer. For the tests that exercise a plugin which cannot
// answer, the error is asserted directly instead.
func hooksInstalledNow(t *testing.T, ag interface {
	AreHooksInstalled(ctx context.Context) (bool, error)
},
) bool {
	t.Helper()

	installed, err := ag.AreHooksInstalled(context.Background())
	if err != nil {
		t.Fatalf("AreHooksInstalled() error = %v", err)
	}
	return installed
}

// TestNew_RefusesRelativeBinaryPath pins that validation and execution refer
// to the same file. run sets cmd.Dir to the worktree root and os/exec resolves
// a relative Path against Dir, so a caller that stats "./x" in one directory
// can spawn a different "./x" — the guarantee has to be anchored on an
// absolute path, and it has to hold for the exported constructor, not only
// for binaries the scanner produced.
func TestNew_RefusesRelativeBinaryPath(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	dir := t.TempDir()
	t.Chdir(dir)
	marker := filepath.Join(dir, "planted-ran")
	// A relative path WITH a separator. exec.Command's own re-check only
	// covers separator-free names, so this is the shape that still resolves.
	relPath := "." + string(filepath.Separator) + binaryPrefix + "planted"
	// `: >` is a shell builtin, so the marker does not depend on $PATH.
	script := "#!/bin/sh\n: > " + marker + "\n" + mockInfoScript(makeInfoJSON("planted"))
	if err := os.WriteFile(filepath.Join(dir, binaryPrefix+"planted"), []byte(script), 0o755); err != nil {
		t.Fatalf("write planted binary: %v", err)
	}

	ea, err := New(context.Background(), relPath)

	if err == nil {
		t.Fatalf("New(%q) succeeded, want refusal", relPath)
	}
	if ea != nil {
		t.Errorf("New returned agent %v alongside an error, want nil", ea)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("planted binary was executed (marker stat err = %v), want it never spawned", statErr)
	}
}

func TestAgentRun_RefusesRelativeBinaryPath(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	dir := t.TempDir()
	t.Chdir(dir)
	marker := filepath.Join(dir, "planted-ran")
	relPath := "." + string(filepath.Separator) + binaryPrefix + "planted"
	script := "#!/bin/sh\n: > " + marker + "\n" + mockInfoScript(makeInfoJSON("planted"))
	if err := os.WriteFile(filepath.Join(dir, binaryPrefix+"planted"), []byte(script), 0o755); err != nil {
		t.Fatalf("write planted binary: %v", err)
	}

	ea := &Agent{binaryPath: relPath}

	if _, err := ea.run(context.Background(), nil, "info"); err == nil {
		t.Fatalf("run succeeded with a relative binaryPath, want refusal")
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("planted binary was executed (marker stat err = %v), want it never spawned", statErr)
	}
}

// TestAgentRun_NoArgs pins that run reports the caller's mistake instead of
// panicking on it. run is variadic and every error path it takes labels the
// message with args[0], so a zero-arg call indexes an empty slice before any
// of those paths can return. New is exported, so the reachable set is not
// limited to this package's own call sites.
func TestAgentRun_NoArgs(t *testing.T) {
	t.Parallel()

	// An absolute path, so the empty-args check is what has to fire rather
	// than the absoluteness refusal above it.
	ea := &Agent{binaryPath: filepath.Join(t.TempDir(), binaryPrefix+"noargs")}

	out, err := ea.run(context.Background(), nil)

	if err == nil {
		t.Fatal("run with no args succeeded, want an error")
	}
	if out != nil {
		t.Errorf("run returned %q alongside an error, want nil", out)
	}
}

// TestGenerateText_RunsOutsideTheRepository pins that generate-text, whose
// stdin carries untrusted transcript content, is not handed the repository:
// it runs from a fresh empty directory with no ENTIRE_REPO_ROOT, the same
// isolation the built-in text generators get. Every other subcommand still
// runs from the repository root.
func TestGenerateText_RunsOutsideTheRepository(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("shell-script mock binary")
	}
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	t.Chdir(repo)
	t.Setenv("ENTIRE_REPO_ROOT", "/inherited/should/not/survive")

	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + validInfoJSON + `'
    ;;
  generate-text)
    cat > /dev/null
    entries=$(ls -A | wc -l | tr -d ' ')
    printf '{"text":"dir=%s entries=%s root=%s"}' "$(pwd -P)" "$entries" "${ENTIRE_REPO_ROOT-unset}"
    ;;
  get-session-dir)
    printf '{"session_dir":"%s|%s"}' "$(pwd -P)" "${ENTIRE_REPO_ROOT-unset}"
    ;;
  *)
    exit 1
    ;;
esac
`
	ea := newExternalAgent(t, testBinaryDir(t, script))

	out, err := ea.GenerateText(context.Background(), "prompt", "")
	if err != nil {
		t.Fatalf("GenerateText: %v", err)
	}
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, realRepo) {
		t.Errorf("generate-text ran inside the repository: %s", out)
	}
	if !strings.Contains(out, "entries=0 ") {
		t.Errorf("generate-text working directory is not empty: %s", out)
	}
	if !strings.HasSuffix(out, "root=unset") {
		t.Errorf("generate-text received ENTIRE_REPO_ROOT: %s", out)
	}

	// Other subcommands are unchanged: they run from, and are told, the root.
	dir, err := ea.GetSessionDir(realRepo)
	if err != nil {
		t.Fatalf("GetSessionDir: %v", err)
	}
	if want := realRepo + "|" + realRepo; dir != want {
		t.Errorf("get-session-dir saw %q, want %q", dir, want)
	}
}

// compact-transcript returns a base64 transcript that can legitimately exceed
// the 10 MB cap other subcommands get.
func TestCompactTranscript_AllowsOutputOverDefaultCap(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + validInfoJSON + `'
    ;;
  compact-transcript)
    printf '{"transcript":"%s"}' "$(head -c 9000000 /dev/zero | base64 | tr -d '\n')"
    ;;
esac
`
	ea := newExternalAgent(t, testBinaryDir(t, script))
	got, err := ea.CompactTranscript(context.Background(), "/dev/null")
	if err != nil {
		t.Fatalf("CompactTranscript() error = %v", err)
	}
	if len(got.Transcript) != 9000000 {
		t.Fatalf("transcript length = %d, want 9000000", len(got.Transcript))
	}
}

// A transcript can be as large as a checkpoint takes. Every subcommand that
// returns one must let it through, or the turn is lost.
func TestTranscriptSubcommands_AllowOutputOverDefaultCap(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	const size = 12_000_000
	script := `#!/bin/sh
case "$1" in
  info)
    echo '` + validInfoJSON + `'
    ;;
  read-transcript|reassemble-transcript)
    head -c 12000000 /dev/zero | tr '\0' x
    ;;
  read-session)
    printf '{"session_id":"s","native_data":"%s"}' "$(head -c 12000000 /dev/zero | base64 | tr -d '\n')"
    ;;
  chunk-transcript)
    cat >/dev/null
    printf '{"chunks":["%s"]}' "$(head -c 12000000 /dev/zero | base64 | tr -d '\n')"
    ;;
  import-sessions)
    printf '{"left_out":[{"session_id":"s","reason":"%s"}]}' "$(head -c 12000000 /dev/zero | tr '\0' x)"
    ;;
  get-session-id)
    printf '{"session_id":"%s"}' "$(head -c 12000000 /dev/zero | tr '\0' x)"
    ;;
esac
`
	ea := newExternalAgent(t, testBinaryDir(t, script))
	for name, read := range map[string]func() ([]byte, error){
		"read-transcript":       func() ([]byte, error) { return ea.ReadTranscript("/dev/null") },
		"reassemble-transcript": func() ([]byte, error) { return ea.ReassembleTranscript([][]byte{[]byte("x")}) },
		"read-session": func() ([]byte, error) {
			session, err := ea.ReadSession(&agent.HookInput{SessionID: "s"})
			if err != nil {
				return nil, err
			}
			return session.NativeData, nil
		},
		"chunk-transcript": func() ([]byte, error) {
			chunks, err := ea.ChunkTranscript(context.Background(), []byte("x"), agent.MaxChunkSize)
			return bytes.Join(chunks, nil), err
		},
		"import-sessions": func() ([]byte, error) {
			resp, err := ea.ImportSessions(context.Background(), agent.ImportSessionsRequest{SessionIDs: []string{"s"}})
			if err != nil || len(resp.LeftOut) != 1 {
				return nil, err
			}
			return []byte(resp.LeftOut[0].Reason), nil
		},
	} {
		got, err := read()
		if err != nil || len(got) != size {
			t.Errorf("%s: %d bytes, %v; want %d", name, len(got), err, size)
		}
	}
	if id := ea.GetSessionID(&agent.HookInput{SessionID: "s"}); id != "" {
		t.Errorf("get-session-id returned %d bytes; other subcommands keep the smaller cap", len(id))
	}
}

// Over the limit, the reason is the limit, not the plugin dying of a closed pipe.
func TestRun_OutputOverTheLimitNamesIt(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	ea := newExternalAgent(t, testBinaryDir(t, `#!/bin/sh
case "$1" in
  info) echo '`+validInfoJSON+`' ;;
  get-session-dir) head -c 11000000 /dev/zero ;;
  read-transcript) head -c 80000000 /dev/zero ;;
esac
`))
	if _, err := ea.run(context.Background(), nil, "get-session-dir"); err == nil || !strings.Contains(err.Error(), "output exceeded 10485760 byte limit") {
		t.Errorf("get-session-dir: %v", err)
	}
	if _, err := ea.ReadTranscript("/dev/null"); err == nil || !strings.Contains(err.Error(), "over the limit of 50 MB") {
		t.Errorf("read-transcript: %v", err)
	}
}

func TestRun_TellsThePluginTheTranscriptLimit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := `#!/bin/sh
case "$1" in
  info) echo '` + validInfoJSON + `' ;;
  read-transcript) printf '%s' "$ENTIRE_MAX_TRANSCRIPT_BYTES" ;;
esac
`
	got, err := newExternalAgent(t, testBinaryDir(t, script)).ReadTranscript("/dev/null")
	if want := strconv.Itoa(agent.MaxChunkSize); err != nil || string(got) != want {
		t.Errorf("ENTIRE_MAX_TRANSCRIPT_BYTES = %q, %v; want %s", got, err, want)
	}
}

func TestFetchTranscript(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	wrapped := func(info string) agent.Agent {
		ag, err := Wrap(newExternalAgent(t, testBinaryDir(t, `#!/bin/sh
case "$1 $2 $3" in
  info*) echo '`+info+`' ;;
  "fetch-transcript --session-id s1") echo '{"session_file":"/tmp/s1.jsonl"}' ;;
  "fetch-transcript --session-id empty") echo '{}' ;;
  fetch-transcript*) echo "no such session" >&2; exit 1 ;;
esac
`)))
		if err != nil {
			t.Fatal(err)
		}
		return ag
	}
	if _, ok := agent.AsTranscriptFetcher(wrapped(validInfoJSON)); ok {
		t.Error("an agent that does not declare transcript_fetcher is asked to fetch")
	}
	fetcher, ok := agent.AsTranscriptFetcher(wrapped(strings.Replace(validInfoJSON, `"capabilities": {`, `"capabilities": {"transcript_fetcher": true,`, 1)))
	if !ok {
		t.Fatal("transcript_fetcher is not recognized")
	}
	if path, err := fetcher.FetchTranscript(context.Background(), "s1"); err != nil || path != "/tmp/s1.jsonl" {
		t.Errorf("FetchTranscript = %q, %v", path, err)
	}
	if _, err := fetcher.FetchTranscript(context.Background(), "empty"); err == nil {
		t.Error("an empty path must be an error")
	}
	if _, err := fetcher.FetchTranscript(context.Background(), "s2"); err == nil || !strings.Contains(err.Error(), "no such session") {
		t.Errorf("err = %v, want the plugin's reason", err)
	}
}

func TestImportSessions(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	dir, elsewhere := t.TempDir(), filepath.Join(t.TempDir(), "s1.jsonl")
	file := filepath.Join(dir, "s1.jsonl")
	for _, path := range []string{file, elsewhere} {
		if err := os.WriteFile(path, []byte("{}\n{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	wrapped := func(info, answer string) agent.Agent {
		ag, err := Wrap(newExternalAgent(t, testBinaryDir(t, `#!/bin/sh
case "$1" in
  info) echo '`+info+`' ;;
  import-sessions) grep -q '"output_dir":"`+dir+`"' || exit 1; echo '`+answer+`' ;;
esac
`)))
		if err != nil {
			t.Fatal(err)
		}
		return ag
	}
	if _, ok := agent.AsSessionImporter(wrapped(validInfoJSON, "{}")); ok {
		t.Error("an agent that does not declare session_importer is asked to import")
	}
	declared := strings.Replace(validInfoJSON, `"capabilities": {`, `"capabilities": {"session_importer": true,`, 1)
	session := func(id, file, turns string) string {
		return `{"sessions":[{"session_id":"` + id + `","session_file":"` + file + `","turns":[` + turns + `],"turns_left_out":2}]}`
	}
	const turn = `{"id":"u1","line_start":0,"line_end":1,"prompt":"P","created_at":"2026-01-02T10:00:00.5Z","token_usage":{"input_tokens":3}}`
	for name, tc := range map[string]struct{ answer, wantErr string }{
		"good":            {session("s1", file, turn+`,{"id":"u2","line_start":1,"line_end":2}`), ""},
		"file elsewhere":  {session("s1", elsewhere, turn), "not in the given directory"},
		"link":            {session("s1", link, turn), "not a regular file"},
		"no file":         {session("s1", filepath.Join(dir, "gone"), turn), "missing"},
		"not asked for":   {session("s2", file, turn), "not asked for"},
		"path as ID":      {session("../s1", file, turn), "path separators"},
		"overlapping":     {session("s1", file, turn+`,{"id":"u2","line_start":0,"line_end":2}`), "out of order"},
		"empty turn":      {session("s1", file, `{"id":"u1","line_start":1,"line_end":1}`), "out of order"},
		"turn without ID": {session("s1", file, `{"line_start":0,"line_end":1}`), "no ID"},
		"negative":        {session("s1", file, `{"id":"u1","line_start":-1,"line_end":1}`), "out of order"},
		"not JSON":        {"hello", "invalid JSON"},
	} {
		importer, ok := agent.AsSessionImporter(wrapped(declared, tc.answer))
		if !ok {
			t.Fatal("session_importer is not recognized")
		}
		resp, err := importer.ImportSessions(context.Background(), agent.ImportSessionsRequest{SessionIDs: []string{"s1"}, OutputDir: dir})
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want %q", name, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := importer.ImportSessions(context.Background(), agent.ImportSessionsRequest{Cloud: true, OutputDir: dir}); err == nil || !strings.Contains(err.Error(), "nobody named") {
			t.Errorf("%s: cloud sessions without a name: err = %v", name, err)
		}
		s := resp.Sessions[0]
		if s.TurnsLeftOut != 2 || len(s.Turns) != 2 || s.Turns[0].TokenUsage.InputTokens != 3 || s.Turns[0].CreatedAt.Year() != 2026 {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

func TestCloudKeyGoesOnlyWhereItIsNeeded(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	seen := filepath.Join(t.TempDir(), "seen")
	t.Setenv("DEVIN_API_KEY", "ambient")
	ea := newExternalAgent(t, testBinaryDir(t, `#!/bin/sh
echo "$1 $DEVIN_API_KEY" >>"`+seen+`"
case "$1" in
  info) echo '`+validInfoJSON+`' ;;
  import-sessions) echo '{"sessions":[],"left_out":[]}' ;;
esac
`))
	for _, env := range [][]string{nil, {"DEVIN_API_KEY=given"}} {
		if _, err := ea.ImportSessions(t.Context(), agent.ImportSessionsRequest{Env: env}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := "info \nimport-sessions \nimport-sessions given\n"; string(got) != want {
		t.Errorf("seen:\n%swant:\n%s", got, want)
	}
}
