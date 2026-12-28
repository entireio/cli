package external

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
)

// defaultRunTimeout is the maximum time an external binary call may take when
// the caller provides a context without a deadline.
var defaultRunTimeout = 30 * time.Second //nolint:gochecknoglobals // overridable for testing

// Agent implements agent.Agent by delegating to an external binary.
// Each method invokes a subcommand on the binary and parses the JSON response.
type Agent struct {
	binaryPath string
	info       *InfoResponse
}

// New creates an Agent by calling the binary's "info" subcommand
// to cache its metadata. Returns an error if the binary cannot be invoked or returns
// invalid/incompatible protocol data. The provided context bounds the "info" call;
// pass a context with a deadline to limit how long discovery waits for each binary.
func New(ctx context.Context, binaryPath string) (*Agent, error) {
	ea := &Agent{binaryPath: binaryPath}

	stdout, err := ea.run(ctx, nil, "info")
	if err != nil {
		return nil, fmt.Errorf("info: %w", err)
	}

	var info InfoResponse
	if err := json.Unmarshal(stdout, &info); err != nil {
		return nil, fmt.Errorf("info: invalid JSON: %w", err)
	}

	if info.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("protocol version mismatch: binary reports %d, expected %d",
			info.ProtocolVersion, ProtocolVersion)
	}

	ea.info = &info
	return ea, nil
}

// Info returns the cached info response.
func (e *Agent) Info() *InfoResponse {
	return e.info
}

// --- Agent interface: Identity ---

func (e *Agent) Name() types.AgentName {
	return types.AgentName(e.info.Name)
}

func (e *Agent) Type() types.AgentType {
	return types.AgentType(e.info.Type)
}

func (e *Agent) Description() string {
	return e.info.Description
}

func (e *Agent) DetectPresence(ctx context.Context) (bool, error) {
	stdout, err := e.run(ctx, nil, "detect")
	if err != nil {
		return false, fmt.Errorf("detect: %w", err)
	}
	var resp DetectResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return false, fmt.Errorf("detect: invalid JSON: %w", err)
	}
	return resp.Present, nil
}

func (e *Agent) ProtectedDirs() []string {
	return e.info.ProtectedDirs
}

func (e *Agent) ProtectedFiles() []string {
	return e.info.ProtectedFiles
}

// --- Agent interface: Transcript Storage ---

func (e *Agent) ReadTranscript(sessionRef string) ([]byte, error) {
	return e.run(context.Background(), nil, "read-transcript", "--session-ref", sessionRef)
}

func (e *Agent) ChunkTranscript(ctx context.Context, content []byte, maxSize int) ([][]byte, error) {
	stdout, err := e.run(ctx, content, "chunk-transcript", "--max-size", strconv.Itoa(maxSize))
	if err != nil {
		return nil, fmt.Errorf("chunk-transcript: %w", err)
	}
	var resp ChunkResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("chunk-transcript: invalid JSON: %w", err)
	}
	return resp.Chunks, nil
}

func (e *Agent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	input, err := json.Marshal(ChunkResponse{Chunks: chunks})
	if err != nil {
		return nil, fmt.Errorf("reassemble-transcript: marshal: %w", err)
	}
	return e.run(context.Background(), input, "reassemble-transcript")
}

func (e *Agent) CompactTranscript(ctx context.Context, sessionRef string) (*agent.CompactedTranscript, error) {
	stdout, err := e.run(ctx, nil, "compact-transcript", "--session-ref", sessionRef)
	if err != nil {
		return nil, fmt.Errorf("compact-transcript: %w", err)
	}

	var resp CompactTranscriptResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("compact-transcript: invalid JSON: %w", err)
	}

	compacted, err := resp.toCompactedTranscript()
	if err != nil {
		return nil, err
	}
	return compacted, nil
}

// --- Agent interface: Legacy methods ---

func (e *Agent) GetSessionID(input *agent.HookInput) string {
	data, err := marshalHookInput(input)
	if err != nil {
		return ""
	}
	stdout, err := e.run(context.Background(), data, "get-session-id")
	if err != nil {
		return ""
	}
	var resp SessionIDResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return ""
	}
	return resp.SessionID
}

func (e *Agent) GetSessionDir(repoPath string) (string, error) {
	return e.getSessionDir(context.Background(), repoPath)
}

func (e *Agent) getSessionDir(ctx context.Context, repoPath string) (string, error) {
	stdout, err := e.run(ctx, nil, "get-session-dir", "--repo-path", repoPath)
	if err != nil {
		return "", fmt.Errorf("get-session-dir: %w", err)
	}
	var resp SessionDirResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return "", fmt.Errorf("get-session-dir: invalid JSON: %w", err)
	}
	return resp.SessionDir, nil
}

func (e *Agent) ResolveSessionFile(sessionDir, agentSessionID string) string {
	stdout, err := e.run(context.Background(), nil, "resolve-session-file",
		"--session-dir", sessionDir, "--session-id", agentSessionID)
	if err != nil {
		return ""
	}
	var resp SessionFileResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return ""
	}
	return resp.SessionFile
}

func (e *Agent) ReadSession(input *agent.HookInput) (*agent.AgentSession, error) {
	data, err := marshalHookInput(input)
	if err != nil {
		return nil, fmt.Errorf("read-session: marshal: %w", err)
	}
	stdout, err := e.run(context.Background(), data, "read-session")
	if err != nil {
		return nil, fmt.Errorf("read-session: %w", err)
	}
	var resp AgentSessionJSON
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("read-session: invalid JSON: %w", err)
	}
	return unmarshalAgentSession(&resp)
}

func (e *Agent) WriteSession(ctx context.Context, session *agent.AgentSession) error {
	// Preflight before marshalling: a ref that is going to be refused should not
	// first be serialized into the payload it will never be sent in.
	needsStoreCheck, err := agent.ValidateExternalSessionRef(session.SessionRef)
	if err != nil {
		return fmt.Errorf("write-session: validate session reference: %w", err)
	}
	if needsStoreCheck && session.RepoPath != "" {
		// Fails closed: a filesystem-shaped reference cannot be checked for
		// containment without the directory it is supposed to be inside, and
		// this is the preflight's whole job. A plugin that cannot report its
		// session directory is told which subprocess failed.
		sessionDir, dirErr := e.getSessionDir(ctx, session.RepoPath)
		if dirErr != nil {
			return fmt.Errorf("write-session: get-session-dir: %w", dirErr)
		}
		store, storeErr := agent.OpenSessionStoreAt(e, sessionDir)
		if storeErr != nil {
			return fmt.Errorf("write-session: open session store: %w", storeErr)
		}
		if err := store.ValidateExternalWriteRef(session.SessionRef); err != nil {
			return fmt.Errorf("write-session: validate session reference: %w", err)
		}
	}

	data, err := marshalAgentSession(session)
	if err != nil {
		return fmt.Errorf("write-session: marshal: %w", err)
	}
	_, err = e.run(ctx, data, "write-session")
	if err != nil {
		return fmt.Errorf("write-session: %w", err)
	}
	return nil
}

func (e *Agent) FormatResumeCommand(sessionID string) string {
	stdout, err := e.run(context.Background(), nil, "format-resume-command", "--session-id", sessionID)
	if err != nil {
		return ""
	}
	var resp ResumeCommandResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return ""
	}
	return resp.Command
}

// --- HookSupport methods (delegated when capabilities.hooks is true) ---

func (e *Agent) HookNames() []string {
	return e.info.HookNames
}

func (e *Agent) ParseHookEvent(ctx context.Context, hookName string, stdin io.Reader) (*agent.Event, error) {
	const maxParseHookBytes = 10 * 1024 * 1024 // 10 MB
	// Stream a single (size-bounded) JSON value rather than io.ReadAll, so the
	// hook never blocks waiting for stdin EOF that some agents don't send on
	// Windows/Git Bash (issue #1398). The external "parse-hook" contract receives
	// the host's hook payload — which is JSON — and we forward its raw bytes
	// verbatim to the subprocess, so a plain byte copy is preserved.
	raw, err := agent.ReadHookInputRawLimited(stdin, maxParseHookBytes)
	if err != nil {
		return nil, fmt.Errorf("parse-hook: read stdin: %w", err)
	}
	stdout, err := e.run(ctx, raw, "parse-hook", "--hook", hookName)
	if err != nil {
		return nil, fmt.Errorf("parse-hook: %w", err)
	}
	// null means no lifecycle significance
	if bytes.Equal(bytes.TrimSpace(stdout), []byte("null")) {
		return nil, nil //nolint:nilnil // protocol contract: null = no event
	}
	var event eventJSON
	if err := json.Unmarshal(stdout, &event); err != nil {
		return nil, fmt.Errorf("parse-hook: invalid JSON: %w", err)
	}
	return event.toEvent()
}

// InstallHooks invokes the external agent's install-hooks subcommand.
//
// The protocol's optional --local-dev flag is never sent: it asked the agent to
// point hooks at a build inside the working tree, which is exactly the shape
// that let repository content run from installed hooks. External agents may
// still accept the flag, but nothing here requests it.
func (e *Agent) InstallHooks(ctx context.Context, force bool) (int, error) {
	args := []string{"install-hooks"}
	if force {
		args = append(args, "--force")
	}
	stdout, err := e.run(ctx, nil, args...)
	if err != nil {
		return 0, fmt.Errorf("install-hooks: %w", err)
	}
	var resp HooksInstalledCountResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return 0, fmt.Errorf("install-hooks: invalid JSON: %w", err)
	}
	return resp.HooksInstalled, nil
}

func (e *Agent) UninstallHooks(ctx context.Context) error {
	// Returned unwrapped for the same reason as probeHooksInstalled below: run
	// already prefixes the subcommand, and uninstall reports this to the user.
	_, err := e.run(ctx, nil, "uninstall-hooks")
	return err
}

// AreHooksInstalled asks the plugin. A plugin that crashes, times out, or prints
// junk is not a plugin with no hooks, so that is reported as an error rather
// than collapsed into false — the caller decides what an unknown state means.
func (e *Agent) AreHooksInstalled(ctx context.Context) (bool, error) {
	stdout, err := e.run(ctx, nil, "are-hooks-installed")
	if err != nil {
		// run already names the subcommand and carries the plugin's stderr; this
		// error reaches the user verbatim, so do not prefix it again.
		return false, err
	}
	var resp AreHooksInstalledResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return false, fmt.Errorf("are-hooks-installed: invalid JSON: %w", err)
	}
	return resp.Installed, nil
}

// --- TranscriptAnalyzer methods ---

func (e *Agent) GetTranscriptPosition(path string) (int, error) {
	stdout, err := e.run(context.Background(), nil, "get-transcript-position", "--path", path)
	if err != nil {
		return 0, fmt.Errorf("get-transcript-position: %w", err)
	}
	var resp TranscriptPositionResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return 0, fmt.Errorf("get-transcript-position: invalid JSON: %w", err)
	}
	return resp.Position, nil
}

func (e *Agent) ExtractModifiedFilesFromOffset(_ context.Context, path string, startOffset int) ([]string, int, error) {
	stdout, err := e.run(context.Background(), nil, "extract-modified-files",
		"--path", path, "--offset", strconv.Itoa(startOffset))
	if err != nil {
		return nil, 0, fmt.Errorf("extract-modified-files: %w", err)
	}
	var resp ExtractFilesResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, 0, fmt.Errorf("extract-modified-files: invalid JSON: %w", err)
	}
	return resp.Files, resp.CurrentPosition, nil
}

func (e *Agent) ExtractPrompts(sessionRef string, fromOffset int) ([]string, error) {
	stdout, err := e.run(context.Background(), nil, "extract-prompts",
		"--session-ref", sessionRef, "--offset", strconv.Itoa(fromOffset))
	if err != nil {
		return nil, fmt.Errorf("extract-prompts: %w", err)
	}
	var resp ExtractPromptsResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("extract-prompts: invalid JSON: %w", err)
	}
	return resp.Prompts, nil
}

// --- TranscriptPreparer methods ---

func (e *Agent) PrepareTranscript(ctx context.Context, sessionRef string) error {
	_, err := e.run(ctx, nil, "prepare-transcript", "--session-ref", sessionRef)
	if err != nil {
		return fmt.Errorf("prepare-transcript: %w", err)
	}
	return nil
}

// --- TranscriptFetcher methods ---

// FetchTranscript asks the plugin for a session that its hooks did not report.
// Its reason for failing is shown to the user as it is.
func (e *Agent) FetchTranscript(ctx context.Context, sessionID string) (string, error) {
	stdout, err := e.run(ctx, nil, "fetch-transcript", "--session-id", sessionID)
	if err != nil {
		return "", err
	}
	var resp SessionFileResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return "", fmt.Errorf("fetch-transcript: invalid JSON: %w", err)
	}
	if resp.SessionFile == "" {
		return "", errors.New("fetch-transcript: the agent returned no transcript")
	}
	return resp.SessionFile, nil
}

// --- SessionImporter methods ---

// importTimeout bounds how long a plugin may take to read a month of sessions.
const importTimeout = 10 * time.Minute

// ImportSessions asks the plugin for past sessions. The files it names must be
// in the directory it was given, and the turns within them.
func (e *Agent) ImportSessions(ctx context.Context, req agent.ImportSessionsRequest) (*agent.ImportSessionsResponse, error) {
	stdin, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("import-sessions: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, importTimeout)
	defer cancel()
	stdout, err := e.runWith(ctx, req.Env, "", stdin, "import-sessions")
	if err != nil {
		return nil, err
	}
	var resp agent.ImportSessionsResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("import-sessions: invalid JSON: %w", err)
	}
	if req.Cloud && len(req.SessionIDs) == 0 && len(resp.Sessions) > 0 {
		return nil, errors.New("import-sessions: it wrote cloud sessions that nobody named")
	}
	for _, s := range resp.Sessions {
		if err := checkImportedSession(s, req); err != nil {
			return nil, fmt.Errorf("import-sessions: session %q: %w", s.SessionID, err)
		}
	}
	return &resp, nil
}

func checkImportedSession(s agent.ImportedSession, req agent.ImportSessionsRequest) error {
	if err := validation.ValidateSessionID(s.SessionID); err != nil {
		return err //nolint:wrapcheck // the caller names the session
	}
	if len(req.SessionIDs) > 0 && !slices.Contains(req.SessionIDs, s.SessionID) {
		return errors.New("it was not asked for")
	}
	if filepath.Dir(s.SessionFile) != filepath.Clean(req.OutputDir) {
		return errors.New("its file is not in the given directory")
	}
	if info, err := os.Lstat(s.SessionFile); err != nil || !info.Mode().IsRegular() {
		return errors.New("its file is missing or not a regular file")
	}
	end := 0
	for _, turn := range s.Turns {
		if turn.ID == "" || turn.LineStart < end || turn.LineEnd <= turn.LineStart {
			return fmt.Errorf("turn %q has no ID, or its lines %d to %d are out of order", turn.ID, turn.LineStart, turn.LineEnd)
		}
		end = turn.LineEnd
	}
	return nil
}

// --- TokenCalculator methods ---

func (e *Agent) CalculateTokenUsage(transcriptData []byte, fromOffset int) (*agent.TokenUsage, error) {
	stdout, err := e.run(context.Background(), transcriptData,
		"calculate-tokens", "--offset", strconv.Itoa(fromOffset))
	if err != nil {
		return nil, fmt.Errorf("calculate-tokens: %w", err)
	}
	var resp TokenUsageResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("calculate-tokens: invalid JSON: %w", err)
	}
	return convertTokenUsage(&resp), nil
}

// --- TextGenerator methods ---

// GenerateText runs generate-text outside the repository. Its stdin is a
// summary prompt carrying untrusted transcript content, so the plugin gets
// what the built-in generators get (agent.RunIsolatedTextGeneratorCLI): a
// fresh empty working directory, no ENTIRE_REPO_ROOT, and no GIT_* variables.
// Whatever tools the plugin's own model has, the repository is not where it
// starts.
func (e *Agent) GenerateText(ctx context.Context, prompt string, model string) (string, error) {
	dir, cleanup, err := agent.NewTextGenerationDir()
	if err != nil {
		return "", fmt.Errorf("generate-text: %w", err)
	}
	defer cleanup()
	stdout, err := e.runIn(ctx, dir, []byte(prompt), "generate-text", "--model", model)
	if err != nil {
		return "", fmt.Errorf("generate-text: %w", err)
	}
	var resp GenerateTextResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return "", fmt.Errorf("generate-text: invalid JSON: %w", err)
	}
	return resp.Text, nil
}

// --- HookResponseWriter methods ---

func (e *Agent) WriteHookResponse(message string) error {
	_, err := e.run(context.Background(), nil, "write-hook-response", "--message", message)
	if err != nil {
		return fmt.Errorf("write-hook-response: %w", err)
	}
	return nil
}

// --- SubagentAwareExtractor methods ---

func (e *Agent) ExtractAllModifiedFiles(transcriptData []byte, fromOffset int, subagentsDir string) ([]string, error) {
	stdout, err := e.run(context.Background(), transcriptData,
		"extract-all-modified-files", "--offset", strconv.Itoa(fromOffset), "--subagents-dir", subagentsDir)
	if err != nil {
		return nil, fmt.Errorf("extract-all-modified-files: %w", err)
	}
	var resp ExtractFilesResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("extract-all-modified-files: invalid JSON: %w", err)
	}
	return resp.Files, nil
}

func (e *Agent) CalculateTotalTokenUsage(transcriptData []byte, fromOffset int, subagentsDir string) (*agent.TokenUsage, error) {
	stdout, err := e.run(context.Background(), transcriptData,
		"calculate-total-tokens", "--offset", strconv.Itoa(fromOffset), "--subagents-dir", subagentsDir)
	if err != nil {
		return nil, fmt.Errorf("calculate-total-tokens: %w", err)
	}
	var resp TokenUsageResponse
	if err := json.Unmarshal(stdout, &resp); err != nil {
		return nil, fmt.Errorf("calculate-total-tokens: invalid JSON: %w", err)
	}
	return convertTokenUsage(&resp), nil
}

// run executes a subcommand on the external binary and returns stdout bytes.
// If stdin is non-nil it is piped to the process. On non-zero exit, stderr is
// included in the returned error.
func (e *Agent) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	return e.runIn(ctx, "", stdin, args...)
}

// runIn is run with a choice of working directory. An empty isolatedDir runs
// from the repository root with ENTIRE_REPO_ROOT set, as the protocol
// documents for every subcommand. A non-empty one runs there instead, with
// ENTIRE_REPO_ROOT, GIT_*, and the caller's PWD removed from the environment
// (agent.TextGenerationEnv): the repository is neither the working directory
// nor named to the plugin.
func (e *Agent) runIn(ctx context.Context, isolatedDir string, stdin []byte, args ...string) ([]byte, error) {
	return e.runWith(ctx, nil, isolatedDir, stdin, args...)
}

// cloudKeyEnvVars hold keys to agents' clouds. A plugin only gets one for a call
// that needs it, in runWith's env.
var cloudKeyEnvVars = []string{"DEVIN_API_KEY"}

// runWith is runIn with more environment variables.
func (e *Agent) runWith(ctx context.Context, env []string, isolatedDir string, stdin []byte, args ...string) ([]byte, error) {
	// Every error below labels its message with the subcommand, args[0], so an
	// empty slice panics on the way to reporting the real failure rather than
	// returning it. run is variadic and New is exported, so the callers are not
	// only this package's own.
	if len(args) == 0 {
		return nil, fmt.Errorf("refusing to run external agent binary %q: no subcommand given", e.binaryPath)
	}

	// binaryPath must be absolute, and the check belongs here rather than at
	// the caller. run sets cmd.Dir to the worktree root below, and os/exec
	// resolves a relative Path against Dir — so the file registerExternalAgent
	// statted (relative to ITS working directory) is not necessarily the file
	// that executes. Anchoring on an absolute path makes validation and
	// execution name the same file.
	//
	// Go refuses only part of this on its own: exec.Command re-checks a
	// separator-free name through LookPath and reports ErrDot, but a relative
	// path WITH a separator ("./x", "sub/x") gets no such treatment. New is
	// exported, so this is also the only guarantee a caller outside the
	// scanner has.
	if !filepath.IsAbs(e.binaryPath) {
		return nil, fmt.Errorf("%s: refusing to run external agent binary %q: path is not absolute", args[0], e.binaryPath)
	}

	// Apply a default timeout when the caller hasn't set a deadline, so a hung
	// external binary can't block the CLI (or git hooks) indefinitely.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRunTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, e.binaryPath, args...)
	// Ensure I/O goroutines are released shortly after the process is killed,
	// so cmd.Run() doesn't block waiting for pipe reads.
	cmd.WaitDelay = 3 * time.Second

	cmd.Env = append(cmd.Environ(),
		"ENTIRE_PROTOCOL_VERSION="+strconv.Itoa(ProtocolVersion),
		"ENTIRE_CLI_VERSION="+versioninfo.Version,
		maxTranscriptEnvVar+"="+strconv.Itoa(agent.MaxChunkSize),
	)
	if isolatedDir != "" {
		cmd.Dir = isolatedDir
		// EqualFold: Windows environment names are case-insensitive.
		cmd.Env = slices.DeleteFunc(agent.TextGenerationEnv(isolatedDir, cmd.Env), func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			return strings.EqualFold(name, repoRootEnvVar)
		})
	} else if repoRoot, err := paths.WorktreeRoot(ctx); err == nil {
		cmd.Env = append(cmd.Env, repoRootEnvVar+"="+repoRoot)
		cmd.Dir = repoRoot
	}

	cmd.Env = append(slices.DeleteFunc(cmd.Env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(cloudKeyEnvVars, func(key string) bool { return strings.EqualFold(name, key) })
	}), env...)

	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	maxOutputBytes := defaultMaxOutputBytes
	switch args[0] {
	case "read-transcript", "read-session", "chunk-transcript", "reassemble-transcript", "compact-transcript", "import-sessions":
		// Room for a base64 transcript up to the chunk size, plus JSON.
		maxOutputBytes = base64.StdEncoding.EncodedLen(agent.MaxChunkSize) + 1024*1024
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	stdoutLW := &limitedWriter{buf: &stdoutBuf, limit: maxOutputBytes}
	stderrLW := &limitedWriter{buf: &stderrBuf, limit: maxOutputBytes}
	cmd.Stdout = stdoutLW
	cmd.Stderr = stderrLW

	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderrBuf.String())
		if errMsg != "" {
			return nil, fmt.Errorf("%s: %s", args[0], errMsg)
		}
		return nil, fmt.Errorf("%s: %w", args[0], err)
	}

	if stdoutLW.truncated {
		if maxOutputBytes != defaultMaxOutputBytes {
			return nil, fmt.Errorf("%s: the session's transcript is over the limit of %d MB", args[0], agent.MaxChunkSize/(1024*1024))
		}
		return nil, fmt.Errorf("%s: output exceeded %d byte limit", args[0], maxOutputBytes)
	}

	return stdoutBuf.Bytes(), nil
}

const defaultMaxOutputBytes = 10 * 1024 * 1024 // 10 MB

// repoRootEnvVar names the repository root to a plugin subcommand.
const repoRootEnvVar = "ENTIRE_REPO_ROOT"

// maxTranscriptEnvVar tells a plugin how large a transcript may be, so that one
// that has to shorten its own does not do so for no reason.
const maxTranscriptEnvVar = "ENTIRE_MAX_TRANSCRIPT_BYTES"

// --- Helpers ---

// limitedWriter wraps a bytes.Buffer and stops writing after limit bytes,
// preventing unbounded memory growth from external process output.
type limitedWriter struct {
	buf       *bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.buf.Len()
	if remaining <= 0 {
		w.truncated = true
		return len(p), nil // discard, but report success so the process isn't killed
	}
	written := len(p)
	if len(p) > remaining {
		p = p[:remaining]
		w.truncated = true
	}
	if n, err := w.buf.Write(p); err != nil {
		return n, fmt.Errorf("writing to limited buffer: %w", err)
	}
	// All of p, as above: a short count would close the pipe, and the process
	// would die of that instead of the caller reporting the limit.
	return written, nil
}

func marshalHookInput(input *agent.HookInput) ([]byte, error) {
	if input == nil {
		return []byte("{}"), nil
	}
	j := HookInputJSON{
		HookType:   string(input.HookType),
		SessionID:  input.SessionID,
		SessionRef: input.SessionRef,
		Timestamp:  input.Timestamp.Format(time.RFC3339),
		UserPrompt: input.UserPrompt,
		ToolName:   input.ToolName,
		ToolUseID:  input.ToolUseID,
		ToolInput:  input.ToolInput,
		RawData:    input.RawData,
	}
	data, err := json.Marshal(j)
	if err != nil {
		return nil, fmt.Errorf("marshal hook input: %w", err)
	}
	return data, nil
}

func marshalAgentSession(s *agent.AgentSession) ([]byte, error) {
	j := AgentSessionJSON{
		SessionID:     s.SessionID,
		AgentName:     string(s.AgentName),
		RepoPath:      s.RepoPath,
		SessionRef:    s.SessionRef,
		StartTime:     s.StartTime.Format(time.RFC3339),
		NativeData:    s.NativeData,
		ModifiedFiles: s.ModifiedFiles,
		NewFiles:      s.NewFiles,
		DeletedFiles:  s.DeletedFiles,
	}
	data, err := json.Marshal(j)
	if err != nil {
		return nil, fmt.Errorf("marshal agent session: %w", err)
	}
	return data, nil
}

func unmarshalAgentSession(j *AgentSessionJSON) (*agent.AgentSession, error) {
	var startTime time.Time
	if j.StartTime != "" {
		var err error
		startTime, err = time.Parse(time.RFC3339, j.StartTime)
		if err != nil {
			return nil, fmt.Errorf("invalid start_time: %w", err)
		}
	}
	return &agent.AgentSession{
		SessionID:     j.SessionID,
		AgentName:     types.AgentName(j.AgentName),
		RepoPath:      j.RepoPath,
		SessionRef:    j.SessionRef,
		StartTime:     startTime,
		NativeData:    j.NativeData,
		ModifiedFiles: j.ModifiedFiles,
		NewFiles:      j.NewFiles,
		DeletedFiles:  j.DeletedFiles,
	}, nil
}

func convertTokenUsage(r *TokenUsageResponse) *agent.TokenUsage {
	if r == nil {
		return nil
	}
	usage := &agent.TokenUsage{
		InputTokens:         r.InputTokens,
		CacheCreationTokens: r.CacheCreationTokens,
		CacheReadTokens:     r.CacheReadTokens,
		OutputTokens:        r.OutputTokens,
		APICallCount:        r.APICallCount,
	}
	if r.SubagentTokens != nil {
		usage.SubagentTokens = convertTokenUsage(r.SubagentTokens)
	}
	return usage
}
