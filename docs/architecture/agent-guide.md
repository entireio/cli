# Agent Implementation Guide

Before implementing, read the [Agent Integration Checklist](agent-integration-checklist.md) for design principles (full transcript storage, native format preservation) and validation criteria.

## Architecture Overview

The Entire CLI uses **inversion of control** for agent integration: agents are passive data providers that translate their native hook payloads into normalized lifecycle events, and the framework handles all orchestration (state transitions, file detection, checkpoint saving, metadata generation). The flow is:

```
Agent hook invocation → ParseHookEvent() → Event → DispatchLifecycleEvent() → framework actions
```

An agent never calls strategy methods or manages session state directly. It only answers questions: "What event just happened?" and "What does the transcript say?"

## Quick Reference

### Core Interface (`Agent`)

Every agent must implement all 19 methods on the `Agent` interface:

| Group | Method | Purpose |
|-------|--------|---------|
| **Identity** | `Name()` | Registry key (e.g., `"claude-code"`) |
| | `Type()` | Display name for metadata (e.g., `"Claude Code"`) |
| | `Description()` | Human-readable description for UI |
| | `DetectPresence()` | Check if agent is configured in the repo |
| | `ProtectedDirs()` | The agent's own dirs, excluded from tracked changes and checkpoints |
| **Event Mapping** | `HookNames()` | Hook verbs that become CLI subcommands |
| | `ParseHookEvent()` | **Core contribution surface** - translate native hooks to Events |
| **Transcript** | `ReadTranscript()` | Read raw transcript bytes |
| | `ChunkTranscript()` | Split large transcripts at format-aware boundaries |
| | `ReassembleTranscript()` | Recombine chunks into a single transcript |
| **Session Management** | `GetHookConfigPath()` | Path to hook config file |
| | `SupportsHooks()` | Whether agent supports lifecycle hooks |
| | `ParseHookInput()` | Parse hook callback input from stdin |
| | `GetSessionID()` | Extract session ID from hook input |
| | `GetSessionDir()` | Where agent stores session data. If the agent has a relocation variable, honor it here so resume writes where the agent reads (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `COPILOT_HOME`, `FACTORY_HOME_OVERRIDE`, `GEMINI_HOME`, `PI_CODING_AGENT_DIR`, `PI_CODING_AGENT_SESSION_DIR`). Check what it replaces: Droid appends `.factory` under its, Claude does not, and Pi's `PI_CODING_AGENT_SESSION_DIR` is the session directory itself with no per-repo nesting (use `agent.LookupOverride` when the fallback is derived rather than a fixed path under the home). If the agent can also be relocated from its own settings files, only its CLI knows the answer: Claude Code asks `claude` through the SDK initialize reply, and only in commands that call `agent.EnableHomeProbes` (resume, trail resume, attach); hooks inherit the agent's settings env and need no probe. Cursor keeps `agent-transcripts` under `~/.cursor` even when `CURSOR_DATA_DIR` relocates its other data, so it has none to honor |
| | `ResolveSessionFile()` | Path to session transcript file |
| | `ReadSession()` | Read session data from agent's storage |
| | `WriteSession()` | Write session data for resumption |
| | `FormatResumeCommand()` | Command to resume a session |

### Optional Interfaces

| Interface | Methods | When to implement |
|-----------|---------|-------------------|
| `HookSupport` | `InstallHooks`, `UninstallHooks`, `AreHooksInstalled` | Agent uses a config file for hook registration (e.g., `settings.json`) |
| `HookFreshness` | `CheckHookConfig` | Agent can tell whether its installed hook config still matches what this CLI writes (read-only). `entire status` points drift at `entire doctor`, which names the fix: `entire agent add <agent>`, then `--force` if that does not fix it. When doctor's own repairs (see `MissingHookInstaller` and `HookTimeoutRepairer`) were reported but not applied, it points at those first, since other drift may sit behind them. When the add-only hook install ran and the config still drifts, it says the hooks doctor kept may be a newer CLI's, which this CLI cannot tell from stale ones, before naming the rewrite. Only the missing-hooks check (`RequiredHooksReporter`, Claude Code only) reaches Claude Code's SessionStart banner, which points at doctor; stale commands, missing timeouts and every other agent's check (Codex, OpenCode, Pi, Copilot, Cursor, Factory Droid, Antigravity) stay out of the banner because they also fire when a teammate's newer CLI wrote the config. |
| `MissingHookInstaller` | `InstallMissingHooks` | Built-in only. Agent can add the hooks `RequiredHooksReporter` demands that are absent, writing back only the hook types it added to and refusing one that does not parse. `entire doctor` uses it, with the user's yes or `--force`, when `RequiredHooksReporter` says hooks this CLI needs are missing, together with `HookTimeoutRepairer` (`HasMissingHookTimeouts`, `RepairHookTimeouts`) and the retired deny rule (`PermissionConfigOwner`): one answer per agent covers every repair to Entire's own entries. A full install would also drop every Entire hook it does not know, which includes hooks a teammate's newer CLI wrote; this one never removes or rewrites a hook. |
| `UserHookInstaller` | `EnsureUserHooks`, `RemoveUserHooks`, `InspectUserHooks`, `ProjectHooksSupersede` | Built-in only. Entire's hooks can also live in the agent's user-level config, where global enable (`entire enable --global`) installs them so sessions in never-enabled repositories reach Entire. A project install must win: if the agent loads both copies, the user-level entry point steps aside (a `--scope=user/v<N>` hook command answered by `ProjectHooksSupersede`, as Codex does, or a check at extension/plugin load, as Pi and OpenCode do); Claude Code dedups identical commands itself. Stamp an Entire hook version on the user-level entry point, or set `MergedUserFile.Stamp` to have Entire record it when the command must stay identical. Use `agent.MergedUserFile` for a config file the user also edits (the agent supplies merge/strip) or `agent.GeneratedUserFile` (embed `agent.GeneratedUserHooks`) for a generated extension or plugin; `Merge` and `Render` receive the pinned `entire` binary (`agent.UserHookBinary`, "" for the bare form) and must write it with the `agent.WrapSilentHookCommand` family, never a hand-quoted path (see "User-level hooks run a pinned binary" in [Git and subprocess safety](../development/git-safety.md)); both give the read-only fast path (no lock or write when the hooks are already current), lock, re-checked `wanted` and symlink handling of `agent.UserConfigFile`. Never create the agent's home. |
| `HookHandler` | `GetHookNames` | **Required for CLI hook registration** — `entire hooks <agent> <verb>` subcommands are only created for agents implementing this interface. Typically delegates to `HookNames()`. |
| `TranscriptAnalyzer` | `GetTranscriptPosition`, `ExtractModifiedFilesFromOffset` | You want richer checkpoints with transcript-derived file lists |
| `TranscriptPreparer` | `PrepareTranscript` | Agent writes transcripts asynchronously and needs a flush/sync step |
| `TokenCalculator` | `CalculateTokenUsage` | Agent's transcript contains token usage data |
| `UsageCounterSource` | `NewUsageCounter` | Agent records token usage in files Entire can read (transcript, files beside it). Sessions of such agents count tokens with the token ledger; see below. Built-in agents only |
| `OutOfBandTokenSource` | `SnapshotTokenBaseline`, `CalculateTokenUsageSince` | Agent keeps token usage only outside its transcript, as a running total: the lifecycle snapshots it at turn start and records the difference at turn end, falling back to it when the transcript reports no usage (Antigravity's title tee, Factory AI Droid's per-session `.settings.json`). Built-in agents only |
| `SubagentAwareExtractor` | `ExtractAllModifiedFiles`, `CalculateTotalTokenUsage` | Agent spawns subagents (like Claude Code's Task tool) |
| `SubagentSessionResolver` | `ResolveSubagentSession` | Agent runs subagents as **detached sessions of their own** rather than as a blocking tool call (Factory AI Droid's Workers) |
| `HookResponseWriter` | `WriteHookResponse` | Agent can display messages from hook responses (e.g., session start banner). Claude Code uses JSON `systemMessage` on stdout; Factory AI Droid uses plain text on stdout. |
| `ContextInjector` | `InjectionEvent`, `RenderContextInjection` | Agent can inject text into the **model's** context window (distinct from `HookResponseWriter`, which targets the *user*). The agent declares which lifecycle event it injects at and renders a native stdout payload. A hook writes one payload, so the dispatcher (`emitContextInjection`) joins everything due on a turn into one text: the turn anchor first (see `TurnAnchorInjector`), then the pointer text, then the overlap check. The overlap check (`overlapCheckInjection`; opt-in, Claude Code and Codex, normal sessions) hands over the other sessions' intents fetched at SessionStart once per session, on the first turn that finds the fetch's cache, recorded in `session.State.OverlapCheckDone`. The pointer text skips review/investigate sessions. It is the base text (agent-help pointer, checkpoint and setup/destructive rules, repo line) once per normal session on the first turn, recorded in `session.State.ContextInjectionBaseDone`, and adds the trails paragraph once fresh clone-local preferences say trails are enabled for the current repo/API/auth target, recorded in `session.State.ContextInjectionDecided`. The API check happens before the prompt path (`entire enable`, successful `entire trail ...` commands, and stale/missing cache refresh on SessionStart all refresh `ClonePreferences.TrailsEnabled` using `api.Client.TrailsEnabled`); TurnStart performs no auth/network work and leaves unknown/stale caches undecided, so when a later refresh says enabled the trails paragraph follows on its own on that turn. Claude Code / Codex inject at `TurnStart` using `hookSpecificOutput.additionalContext` (UserPromptSubmit); Pi and OpenCode emit a `{"inject_context":...}` envelope that their embedded extension applies (Pi via a `before_agent_start` message, OpenCode via `experimental.chat.system.transform`). |
| `TranscriptFormatChecker` | `CheckTranscriptFormat` | Built-in only. The agent's hooks can name a session file that is not in its own format (a tool hosting Pi reported a SQLite database). `ParseHookEvent` leaves `SessionRef` empty and sets `Event.TranscriptRefused`; condensation applies the check to the live file and to the stored copy, for sessions recorded before the hooks did. |
| `TurnAnchorInjector` | `StoresInjectedContext` | `ContextInjector` whose injected text the agent stores in its own transcript as a separate entry on every turn, and keeps through resume, fork and compaction. Only these agents get the per-turn anchor described in [Turn anchors](sessions-and-checkpoints.md#turn-anchors). Claude Code (`hook_additional_context` attachment), Codex (developer message) and Pi (`custom_message` of type `entire-context`) implement it; OpenCode does not, because its injection goes to the system prompt, which it does not store. Implement it only after checking a real transcript, and check that the agent's `TranscriptSanitizer` keeps that entry. Built-in agents only |
| `FileWatcher` | `GetWatchPaths`, `OnFileChange` | Agent doesn't support hooks; uses file-based detection instead |
| `HomeLayoutProvider` | `SessionHome`, `HomeLayout` | Built-in agent keeps transcripts in one or more stores beneath a relocatable home (e.g. Codex's `sessions` and `archived_sessions` beneath `CODEX_HOME`). Transcript discovery for `attach` then searches every store, session initialization and turn start record the home in `State.AgentHome` and the per-user registry, and a test checks that `GetSessionDir` lies in the first one |
| `HomeScopedInventoryExtractor` | `ExtractWithSubagentInventoryUnderHome` | Agent keeps a child-session inventory (`InventoryAwareExtractor`) and can look up child transcripts beneath a session's recorded home rather than the active one (Codex) |
| `SessionFileCandidatesProvider` | `ResolveSessionFileCandidates` | One session can live in more than one file (dated restores, nested and flat layouts). Discovery takes the first candidate that is a regular file; include the path `ResolveSessionFile` returns. That path must stay inside the session directory, which `SessionStore` enforces, so a file in a sibling store such as Codex's `archived_sessions` is listed only here |

### Declaring a subagent transcript

Not an interface — a field. On `SubagentEnd`, set `Event.SubagentTranscriptPath` when
the agent's hook payload names the subagent's own transcript (Codex and Cursor both
send `agent_transcript_path`; for OpenCode the framework's capture runs `opencode export` for the child and declares
that file). Leave it empty and the framework probes the layout
Claude Code and Factory AI Droid share, which finds nothing for any other agent and
fails silently — the task checkpoint simply stores no subagent transcript. See the
field's doc comment in `cmd/entire/cli/agent/event.go`.

## Step-by-Step Implementation Guide

### Step 1: Create Package

Create a new directory under `cmd/entire/cli/agent/`:

```
cmd/entire/cli/agent/youragent/
├── youragent.go          # Core Agent implementation + init()
├── lifecycle.go          # ParseHookEvent + compile-time assertions
├── types.go              # Hook input structs, transcript types, tool constants
├── hooks.go              # HookSupport implementation (if applicable)
├── transcript.go         # TranscriptAnalyzer implementation (if applicable)
├── lifecycle_test.go     # Tests for ParseHookEvent
├── hooks_test.go         # Tests for hook installation
└── transcript_test.go    # Tests for transcript analysis
```

### Step 2: Define Types (`types.go`)

Define structs matching your agent's native hook JSON payloads:

```go
package youragent

// Settings file structure (for HookSupport)
type YourAgentSettings struct {
    Hooks YourAgentHooks `json:"hooks"`
}

type YourAgentHooks struct {
    SessionStart []HookMatcher `json:"SessionStart,omitempty"`
    SessionEnd   []HookMatcher `json:"SessionEnd,omitempty"`
    // ... other hook types your agent supports
}

type HookMatcher struct {
    Matcher string      `json:"matcher,omitempty"`
    Hooks   []HookEntry `json:"hooks"`
}

type HookEntry struct {
    Type    string `json:"type"`
    Command string `json:"command"`
}

// Hook input structs - match your agent's JSON payloads

type sessionInfoRaw struct {
    SessionID      string `json:"session_id"`
    TranscriptPath string `json:"transcript_path"`
}

type promptInputRaw struct {
    SessionID      string `json:"session_id"`
    TranscriptPath string `json:"transcript_path"`
    Prompt         string `json:"prompt"`
}

// Tool constants - tools in your agent that modify files
const (
    ToolWrite = "write_file"
    ToolEdit  = "edit_file"
)

var FileModificationTools = []string{ToolWrite, ToolEdit}
```

### Step 3: Implement Core Agent Interface (`youragent.go`)

```go
package youragent

import (
    "errors"
    "fmt"
    "io"
    "os"
    "path/filepath"

    "github.com/entireio/cli/cmd/entire/cli/agent"
    "github.com/entireio/cli/cmd/entire/cli/paths"
)

//nolint:gochecknoinits // Agent self-registration is the intended pattern
func init() {
    agent.Register("your-agent", NewYourAgent)
}

type YourAgent struct{}

func NewYourAgent() agent.Agent {
    return &YourAgent{}
}

// --- Identity ---

func (a *YourAgent) Name() agent.AgentName    { return "your-agent" }
func (a *YourAgent) Type() agent.AgentType     { return "Your Agent" }
func (a *YourAgent) Description() string       { return "Your Agent - description here" }
func (a *YourAgent) ProtectedDirs() []string   { return []string{".youragent"} }

func (a *YourAgent) DetectPresence() (bool, error) {
    repoRoot, err := paths.RepoRoot()
    if err != nil {
        repoRoot = "."
    }
    _, err = os.Stat(filepath.Join(repoRoot, ".youragent"))
    if err == nil {
        return true, nil
    }
    return false, nil
}

// --- Transcript Storage ---

func (a *YourAgent) ReadTranscript(sessionRef string) ([]byte, error) {
    data, err := os.ReadFile(sessionRef)
    if err != nil {
        return nil, fmt.Errorf("failed to read transcript: %w", err)
    }
    return data, nil
}

func (a *YourAgent) ChunkTranscript(content []byte, maxSize int) ([][]byte, error) {
    // Use JSONL chunking for line-based formats
    return agent.ChunkJSONL(content, maxSize)
    // Or implement format-specific chunking (see opencode for a JSON example)
}

func (a *YourAgent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
    return agent.ReassembleJSONL(chunks), nil
}

// --- Session Management ---

func (a *YourAgent) GetHookConfigPath() string                     { return ".youragent/settings.json" }
func (a *YourAgent) SupportsHooks() bool                           { return true }
func (a *YourAgent) GetSessionID(input *agent.HookInput) string    { return input.SessionID }
func (a *YourAgent) FormatResumeCommand(sessionID string) string   { return "youragent --resume " + sessionID }

// ParseHookInput is part of the Agent interface and is called by integration tests.
// Provide a real implementation that populates at least SessionID and SessionRef.
func (a *YourAgent) ParseHookInput(hookType agent.HookType, r io.Reader) (*agent.HookInput, error) {
    raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](r)
    if err != nil {
        return nil, err
    }
    return &agent.HookInput{
        SessionID:  raw.SessionID,
        SessionRef: raw.TranscriptPath,
    }, nil
}

func (a *YourAgent) GetSessionDir(_ string) (string, error) {
    return "", errors.New("not implemented")
}

func (a *YourAgent) ResolveSessionFile(sessionDir, agentSessionID string) string {
    return filepath.Join(sessionDir, agentSessionID+".jsonl")
}

func (a *YourAgent) ReadSession(_ *agent.HookInput) (*agent.AgentSession, error) {
    return nil, errors.New("not implemented")
}

func (a *YourAgent) WriteSession(_ *agent.AgentSession) error {
    return errors.New("not implemented")
}
```

### Step 4: Implement `ParseHookEvent` (`lifecycle.go`)

This is the **main contribution surface** for new agents. Map each of your agent's native hook names to the normalized `EventType`:

```go
package youragent

import (
    "io"
    "time"

    "github.com/entireio/cli/cmd/entire/cli/agent"
)

// Hook name constants - these become CLI subcommands
const (
    HookNameSessionStart = "session-start"
    HookNameSessionEnd   = "session-end"
    HookNamePromptSubmit = "prompt-submit"
    HookNameResponse     = "response"
)

func (a *YourAgent) HookNames() []string {
    return []string{
        HookNameSessionStart,
        HookNameSessionEnd,
        HookNamePromptSubmit,
        HookNameResponse,
    }
}

func (a *YourAgent) ParseHookEvent(hookName string, stdin io.Reader) (*agent.Event, error) {
    switch hookName {
    case HookNameSessionStart:
        raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](stdin)
        if err != nil {
            return nil, err
        }
        return &agent.Event{
            Type:       agent.SessionStart,
            SessionID:  raw.SessionID,
            SessionRef: raw.TranscriptPath,
            Timestamp:  time.Now(),
        }, nil

    case HookNamePromptSubmit:
        raw, err := agent.ReadAndParseHookInput[promptInputRaw](stdin)
        if err != nil {
            return nil, err
        }
        return &agent.Event{
            Type:       agent.TurnStart,
            SessionID:  raw.SessionID,
            SessionRef: raw.TranscriptPath,
            Prompt:     raw.Prompt,
            Timestamp:  time.Now(),
        }, nil

    case HookNameResponse:
        raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](stdin)
        if err != nil {
            return nil, err
        }
        return &agent.Event{
            Type:       agent.TurnEnd,
            SessionID:  raw.SessionID,
            SessionRef: raw.TranscriptPath,
            Timestamp:  time.Now(),
        }, nil

    case HookNameSessionEnd:
        raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](stdin)
        if err != nil {
            return nil, err
        }
        return &agent.Event{
            Type:       agent.SessionEnd,
            SessionID:  raw.SessionID,
            SessionRef: raw.TranscriptPath,
            Timestamp:  time.Now(),
        }, nil

    default:
        // Unknown hooks have no lifecycle significance
        return nil, nil //nolint:nilnil
    }
}
```

Key decisions in `ParseHookEvent`:

- **Return `nil, nil`** for hooks with no lifecycle significance (pass-through hooks). This is not an error - it tells the framework to do nothing.
- **Every event should include the fields listed in the [Event Field Requirements](#event-field-requirements) table.** `SessionID` should always be populated (the framework falls back to `"unknown"` for `TurnEnd` if missing, but this degrades checkpoint quality). `SessionRef` is required for `TurnStart` and `TurnEnd` but optional for `Compaction` and `SessionEnd`.
- **`TurnStart` should include `Prompt`** if available - it's used for commit message generation.
- **Use `agent.ReadAndParseHookInput[T]`** - the generic helper reads stdin and unmarshals JSON in one step.
- **Set `Timestamp` to `time.Now()`** - the framework uses this for ordering.

### Step 5: Choose and Implement Optional Interfaces

See the [Optional Interface Decision Tree](#optional-interface-decision-tree) section below.

### Step 6: Register via `init()`

Registration happens in `init()` in your main agent file. The import side-effect pattern ensures your agent is available when the CLI starts:

```go
//nolint:gochecknoinits // Agent self-registration is the intended pattern
func init() {
    agent.Register("your-agent", NewYourAgent)
}
```

Then add a blank import in the CLI's command setup to ensure the package is loaded:

```go
// In cmd/entire/cli/commands/ or wherever agents are imported
import (
    _ "github.com/entireio/cli/cmd/entire/cli/agent/youragent"
)
```

### Step 7: Add Compile-Time Interface Assertions

In `lifecycle.go` (or whichever file implements the optional interfaces), add compile-time checks:

```go
// Compile-time interface assertions
var (
    _ agent.TranscriptAnalyzer = (*YourAgent)(nil)
    _ agent.TokenCalculator    = (*YourAgent)(nil)
    // Add one line per optional interface you implement
)
```

Also add assertions for `HookSupport` and `HookHandler` in `hooks.go` if applicable:

```go
var (
    _ agent.HookSupport = (*YourAgent)(nil)
    _ agent.HookHandler = (*YourAgent)(nil)
)
```

### Step 8: Implement Hook Installation (if `HookSupport`)

If your agent uses a JSON config file for hooks (like Claude Code's `.claude/settings.json`, Cursor's `.cursor/hooks.json`, Factory AI Droid's `.factory/settings.json`, or Copilot CLI's `.github/hooks/entire.json`), implement `HookSupport`:

```go
// HookConfigRelPath implements agent.HookConfigLocator: the same
// worktree-relative, slash-separated path passed to OpenHookConfig. Callers
// that reason about the path without doing I/O on it (doctor's symlink
// diagnosis) read it from here.
func (a *YourAgent) HookConfigRelPath() string { return ".youragent/settings.json" }

func (a *YourAgent) InstallHooks(ctx context.Context, force bool) (int, error) {
    // 1. Open the config file through its root. Never filepath.Join the path
    // and hand the result to os.ReadFile/os.WriteFile: an agent's hook config
    // is one of the trees CLAUDE.md's "Root Anchors" gives an owner, because a
    // symlinked `.youragent` supplied by the checkout would otherwise be
    // resolved before any boundary exists — and this file names the command
    // Entire executes on every agent turn.
    repoRoot, err := paths.WorktreeRoot(ctx)
    if err != nil {
        return 0, err
    }
    cfg, err := agent.OpenHookConfig(repoRoot, a.HookConfigRelPath())
    if err != nil {
        return 0, err
    }

    // 2. Read existing settings (preserve unknown fields). A missing file comes
    // back unwrapped, so os.IsNotExist picks "write fresh" over "merge".
    existing, err := cfg.Read()
    // ... parse into map[string]json.RawMessage, or start empty if absent ...

    // 3. Build hook commands.
    // Always name the "entire" binary, resolved through PATH. Never build a
    // hook command from a path inside the working tree: the hook would then run
    // whatever the checked-out branch contains, on every agent turn. Wrap it so
    // a missing binary exits cleanly instead of failing the agent's operation.
    //
    // Pick the wrapper per host — see "Choosing the hook wrapper" below.
    const cmdPrefix = "entire hooks your-agent "
    useWindowsHooks := agent.UseWindowsProductionHooks(ctx)
    hookCmd := agent.WrapProductionSilentHookCommandForOS(cmdPrefix+"stop", useWindowsHooks)

    // Drop Entire-owned hooks carrying any other command before adding this
    // one, even without force — otherwise a hook written by an older version
    // survives alongside it and both fire. agent.LegacyLocalDevHookScript is
    // matched for exactly this reason; see entireHookPrefixes in any agent.

    // 4. Add hooks if they don't exist (idempotent)
    // 5. Write settings back through the same handle, preserving unknown fields.
    // Write creates the parent directories, refusing a symlinked one.
    // if err := cfg.Write(output, 0o600); err != nil { return 0, err }

    return count, nil
}

func (a *YourAgent) UninstallHooks() error         { /* reverse of install */ }
func (a *YourAgent) AreHooksInstalled() bool        { /* check settings file */ }
```

#### Choosing the hook wrapper

The sh-based wrappers carry `>` and `&`. On Windows, an agent that hands the
stored command to `cmd.exe` has those read as its own redirection and separator,
so the command is cut apart and `entire` never runs — at **exit code 0**, so
nothing reports a problem. Never install an unconditional
`WrapProductionSilentHookCommand`; choose per host with the `*ForOS` selectors
(`WrapProductionSilentHookCommandForOS`,
`WrapProductionPlainTextWarningHookCommandForOS`), passing one of two gates.
There is no Windows JSON-warning form: JSON's quotes cannot sit inside the
nested `cmd.exe` block a PowerShell hook shell needs, so codex's SessionStart
uses the silent nested wrapper on native Windows (see
`codex.jsonWarningHookCommand`):

| Gate | Use it when | Adopters |
| --- | --- | --- |
| `agent.UseWindowsProductionHooks(ctx)` | The agent may genuinely reach a POSIX sh on Windows. Probes whether `sh -c 'exit 0'` runs and keeps the sh wrapper if it does. | codex, cursor |
| `agent.HookHostIsWindows()` | The agent hands every hook to `cmd.exe` on Windows whatever else is installed. No probe. | factoryai-droid |

**Establish which by reading the agent's runner, not by assuming.** The probe is
not the safe default: it only proves that a command carrying *no* cmd.exe
metacharacters runs, so a Windows host with Git Bash reports success while the
real wrapper is still cut apart. That is exactly how droid shipped broken on
Windows — see `agent.HookHostIsWindows`'s doc comment for how its runner was
read out of the shipped binaries, and for why codex and cursor are on the other
gate for reasons of evidence rather than mechanism.

Pick the silent selector by how the agent runs the line on Windows: factoryai-droid uses `WrapProductionSilentHookCommandForCmdHostOS`, codex and cursor use `WrapProductionSilentHookCommandForOS`, and antigravity uses `WrapWindowsProductionSilentHookCommandDirect`. The rules are in the comment above `WrapWindowsProductionSilentHookCommand`, and why every Windows wrapper sets `NoDefaultCurrentDirectoryInExePath` is in "Hook Commands Resolve Programs from PATH" in [Git and subprocess safety](../development/git-safety.md).

Put a warning wrapper on one hook that fires every session (usually session
start) so a broken install is visible. The sh-based warning wrappers warn both
when `entire` is missing from PATH and when it is on PATH but `entire --version`
fails, such as a version-manager shim with no version selected, and exit 0
either way. Otherwise they `exec` the hook, so an agent's timeout signal reaches
`entire` itself and the hook's exit code and output pass through unchanged. The
silent and Windows wrappers still check only that `entire` is on PATH.

Both gates are overridable in tests via `agent.SetWindowsHookProbeForTesting`;
key install-test expectations to the host rather than hardcoding one wrapper, or
they assert a command `InstallHooks` does not write on the other platform.

Also implement `HookHandler` — this is required for the CLI to register `entire hooks <agent> <verb>` subcommands:

```go
func (a *YourAgent) GetHookNames() []string {
    return a.HookNames() // delegate to the core interface method
}
```

### Step 9: Write Tests

Test `ParseHookEvent` for every hook name your agent supports. See [Testing Patterns](#testing-patterns) below.

## Event Mapping Reference

The framework dispatcher (`DispatchLifecycleEvent` in `lifecycle.go`) handles each event type as follows:

| Event Type | Framework Actions | Claude Code Hook | Cursor Hook | OpenCode Hook | Factory AI Droid Hook | Copilot CLI Hook  | Antigravity Hook |
|------------|-------------------|------------------|-----------------|---------------|----------------------|----------------- |------------------|
| `SessionStart` | Shows banner, checks concurrent sessions, fires state machine transition | `session-start` | `session-start` | `session-start` | `session-start` | `session-start`  | `session-start` |
| `TurnStart` | Captures pre-prompt state (git status, transcript position), ensures strategy setup, initializes session | `user-prompt-submit` | `before-submit-prompt` | `turn-start` | `user-prompt-submit` | `user-prompt-submitted`  | `pre-invocation` (`invocationNum == 0`; conditional for `> 0`) |
| `TurnEnd` | Validates transcript, extracts metadata (prompts, summary, files), detects file changes via git status, saves step + checkpoint, transitions phase to IDLE | `stop`, `stop-failure` | `stop` | `turn-end` | `stop` | `agent-stop`  | `stop` (`fullyIdle: true`) |
| `Compaction` | Fires compaction transition (stays ACTIVE), resets transcript offset | *(not used)* | `pre-compact` | `compaction` | `pre-compact` | *(not used)*  | *(not used)* |
| `SessionEnd` | Marks session as ENDED in state machine | `session-end` | `session-end` | `session-end` | `session-end` | `session-end`  | *(not used)* |
| `SubagentStart` | Captures pre-task state (git status snapshot) — or, for a `DeferredCompletion` start (OpenCode), records an in-flight task record and skips the snapshot | `pre-task` (PreToolUse[Task]) | `subagent-start` | `subagent-start` (plugin: parent task part `running` with `metadata.sessionId`; `DeferredCompletion`) | `pre-tool-use` (config-level `matcher: Task`) | `subagent-start` (observed pass-through; no child identity)  | *(not used)* |
| `SubagentEnd` | Extracts subagent modified files and completes the task record (see the "Task Records (Subagent Work)" section of [Sessions and Checkpoints](sessions-and-checkpoints.md) for the launch-stub vs. `Final` split) | `post-task` (PostToolUse[Agent] and PostToolUse[Skill] for a `context: fork` skill's agent, `Final: false`) + `subagent-start` (SubagentStart, matcher `workflow-subagent`: a Workflow agent's background launch, keyed by its agent ID, `Final: false`) + `subagent-stop` (SubagentStop, `Final: true`) | `subagent-stop` | `subagent-stop` (plugin: `tool.execute.after` for `task`, or the child's own idle for a background task; `Final` + `CompletionWithoutLaunch`, child exported and declared) | `post-tool-use` (config-level `matcher: Task`) | `subagent-stop` (`agentId` joined to parent `subagent.started.toolCallId`)  | *(not used)* |

A `ToolUse` event whose `SessionIntent` is set records the session intent the agent just stated and starts the detached sender (see "Session intent" in [Security and privacy](../security-and-privacy.md)). Build it with `agent.SessionIntentToolUse`, and only for a top-level shell call. Every `ToolUse` event, with or without files or an intent, also shows the session is still running: the handler starts a sender when a "still here" is due, after a lock-free read of the session state. Return `agent.ToolActivity` for a call that has neither, a subagent's call included, rather than nil; `agent.SessionIntentOrActivity` does both for a command. Claude Code uses its own `session-intent` hook (PostToolUse with an empty matcher, every tool, `async: true`), Codex its `post-tool-use` hook, OpenCode `session-intent` and Pi `session_intent` from the plugin and extension, which call it without a command at most every 5 minutes per session for other tool calls. If Claude Code's hook did not catch an echo, turn end records it from the transcript through `agent.TurnSessionIntentReader`, and never over an intent a tool hook recorded. Implement the reader only for an agent whose raw transcript proves exactly what its tool hook would have recorded, and return nothing when any of that proof is missing: the checks Claude Code makes are listed on `TurnSessionIntent` in `claudecode/session_intent_turn.go`. External agents cannot implement it.

### Event Field Requirements

| Event Type | Required Fields | Optional Fields |
|------------|----------------|-----------------|
| `SessionStart` | `SessionID` | `SessionRef`, `ResponseMessage`, `Metadata` |
| `TurnStart` | `SessionID`, `SessionRef` | `TranscriptRefused` (replaces `SessionRef`), `Prompt`, `PreviousSessionID`, `Metadata` |
| `TurnEnd` | `SessionRef` | `TranscriptRefused` (replaces `SessionRef`: the turn's files are still recorded; with neither, the turn only ends), `SessionID` (falls back to `"unknown"`), `Metadata` |
| `Compaction` | `SessionID` | `SessionRef`, `Metadata` |
| `SessionEnd` | `SessionID` | `SessionRef`, `Metadata` |
| `SubagentStart` | `SessionID`, `SessionRef`, `ToolUseID` | `ToolInput`, `Metadata` |
| `SubagentEnd` | `SessionID`, `SessionRef`, and `ToolUseID` or `SubagentID` | `ToolInput`, `Metadata`, `SubagentTranscript` (authoritative subagent transcript path when the hook payload supplies one), `Final` (only for agents with a two-signal subagent model — a launch-time stub plus a separate true-completion signal, e.g. Claude Code's `SubagentStop`: the stub sets false, the completion signal sets true; single-signal agents leave it false), `SubagentLaunch` (launch-time events only: `Foreground`/`Background` when the agent's tool result says how the subagent ran, which wins over `run_in_background` in `ToolInput`), `SubagentLaunchIdempotent` (background launches keyed by the subagent itself rather than a fresh tool call: keep an existing record instead of replacing it) |

A launch-time `SubagentEnd` needs `ToolUseID`, and should carry `SubagentID` whenever the agent reports one: a `Final` event that has only `SubagentID` (Claude Code's `SubagentStop` has no `tool_use_id`) is matched to the launch record by it. A subagent launched without a tool call of its own (a Claude Code Workflow agent: the Workflow's tool result names a run, not its agents) uses its agent ID as `ToolUseID`, so its task record lands under `tasks/<agent_id>/`.

`Metadata` (`map[string]string`) holds agent-specific state that the framework stores and makes available on subsequent events. Use it for agent-internal tracking (e.g., cursor positions, background agent flags) that doesn't map to a dedicated Event field.

## Optional Interface Decision Tree

### `TranscriptAnalyzer`

**What it enables:** Transcript-derived file lists (more accurate than git-status-only), extracted user prompts in checkpoint metadata, session summaries.

**Without it:** The framework still creates checkpoints using git-status-based file detection and stores the raw transcript. Prompts and summary fields will be empty.

**Implement when:** Your agent writes a parseable transcript (JSONL, JSON, or any structured format) and you can extract which files were modified and what the user asked.

**Methods:**
- `GetTranscriptPosition(path) (int, error)` - Return current position. For JSONL: line count. For JSON with messages array: message count.
- `ExtractModifiedFilesFromOffset(path, startOffset) (files, currentPosition, error)` - Parse transcript from offset and return files touched by write/edit tools.

### `TranscriptPreparer`

**What it enables:** A pre-read synchronization step before the framework reads the transcript.

**Without it:** The framework reads the transcript immediately, which may be incomplete if the agent writes asynchronously.

**Implement when:** Your agent writes transcripts asynchronously (e.g., Claude Code uses an async writer and needs to wait for a flush sentinel before reading).

**Method:**
- `PrepareTranscript(sessionRef) error` - Wait until the transcript is fully written. Called before `ReadTranscript`.

### `TokenCalculator`

**What it enables:** Token usage metrics in checkpoint metadata (input, output, cache tokens, API call count).

**Without it:** Token usage fields are empty in checkpoint metadata.

**Implement when:** Your agent's transcript contains token/usage data per message.

**Method:**
- `CalculateTokenUsage(sessionRef, fromOffset) (*TokenUsage, error)` - Sum token usage from offset to end of transcript.

### `UsageCounterSource`

**What it enables:** The token ledger (`session.TokenLedger`, `strategy.ObserveTokenLedger`): the session's token usage is the agent's own running total, and each checkpoint stores what it grew by since the last checkpoint, instead of re-scoping each read to a transcript offset. Readings happen under the session lock at turn start, every Stop and every condensation, so a repeated Stop or a commit in the middle of a turn cannot count a call twice.

**Implement when:** Your agent records usage in files Entire can read.

**How:** `agent.ReadCumulativeUsage` owns the files: it reads only the bytes appended since the last reading, hands over complete lines, detects a rewritten transcript (and reports `Restarted`, which is how the ledger tells a rewrite from a stale copy), and refuses a symlink or FIFO beside the transcript. The agent supplies a `UsageCounter`, saved between readings as JSON:
- `Files(in)` - the transcript first, then files beside it (subagent transcripts, a settings file). Mark a file rewritten rather than appended (`Whole`), such as an export, so it is re-read whole and never reported as a restart. It is called again after its files were read, so it can name files their lines revealed.
- `Add(path, lines)` / `Reset(path)` - fold appended lines in; forget a file being read again.
- `Totals(ctx, in)` - the main agent's total (no `SubagentTokens`) and each child's, keyed by a stable child ID; nil means no data.

Build it from the shared parts in `agent/usage_counting.go`: `KeyedUsage` counts per-call records once per key, with the agent's rule for a repeated record (`KeepFirst` for replays, `KeepLast` for records re-written in place, `KeepMostOutput` for streamed messages) and per-child sums; `RunningTotal` sums running totals across counter restarts; `KeyedUsage.CoveredBy` combines the two where an agent writes both. Report `InputTokens` without cache shares and include reasoning in `OutputTokens`. Add a fixture to `cmd/entire/cli/testdata/usage/<agent>/`: `TestUsageCounters_Conformance` fails without one, and checks that reading it whole, in pieces cut anywhere, and after a rewrite all give its totals.

### `SubagentAwareExtractor`

**What it enables:** Includes files modified by spawned subagents in the checkpoint file list and aggregates subagent token usage.

**Without it:** Only the main agent's transcript is analyzed. Subagent modifications are still captured by git status but not attributed to the subagent.

**Implement when:** Your agent spawns subagents (task workers) that have their own transcripts.

**Methods:**
- `ExtractAllModifiedFiles(sessionRef, fromOffset, subagentsDir) ([]string, error)` - Deduplicated file list from main + subagent transcripts.
- `CalculateTotalTokenUsage(sessionRef, fromOffset, subagentsDir) (*TokenUsage, error)` - Aggregated usage including subagents.

### `SubagentSessionResolver`

**What it enables:** Attributing a detached subagent session's turn to the parent
task invocation, as a task record on the parent session that condensation
materializes into the parent's checkpoint under `tasks/<tool-use-id>/`.

**Without it:** Turn-end treats the subagent's session as an ordinary top-level
session and records a turn end for it — the subagent's files are tracked under a
session the user never drove, and no task record exists.

**Implement when:** Your agent dispatches subagents as sessions of their own,
firing a full SessionStart/UserPromptSubmit/Stop cycle for each. Factory AI
Droid does this for Workers: its `PostToolUse` fires when the Worker is
*dispatched*, not when it finishes, so the worktree is still untouched at
`SubagentEnd` and only the Worker's own session boundary delimits its work.
A background Worker (Droid 1.29+) can fire `SessionEnd` without a `Stop`;
SessionEnd then runs the still-active turn's turn end first.

**Do NOT implement** when subagents block the parent's turn (Claude Code's Task
tool) — the `SubagentEnd` path already bounds that work correctly.

**Method:**
- `ResolveSubagentSession(sessionRef) (SubagentSessionLink, bool)` — returns the
  parent session ID, the parent's tool-use ID, and (optionally) the parent's
  transcript path. Must return `false` for ordinary sessions and whenever the
  link cannot be read; the caller then keeps the session on the normal path.

Resolve the link from data the agent itself persists (Droid records
`callingSessionId`/`callingToolUseId` on its transcript's `session_start` line)
rather than from hook ordering, so it survives asynchronous dispatch.

### `HookSupport`

**What it enables:** `entire enable` automatically installs hooks into the agent's config file.

**Without it:** Users must manually configure hooks to call `entire hooks <agent> <verb>`.

**Implement when:** Your agent supports a config file with hook definitions (e.g., `.claude/settings.json`, `.cursor/hooks.json`).

### `HookResponseWriter`

**What it enables:** Displaying messages to the user during hook execution (e.g., the "Entire CLI will link this conversation..." banner on session start).

**Without it:** No message is shown to the user on session start. The framework silently skips the output.

**Implement when:** Your agent displays hook stdout to the user. The output format is agent-specific:
- Claude Code: JSON `{"systemMessage":"..."}` to stdout (parsed by Claude Code's UI)
- Factory AI Droid: Plain text to stdout (displayed directly in terminal)

**Methods:**
- `WriteHookResponse(message string) error` - Output a message via the agent's hook response protocol.

### `FileWatcher`

**What it enables:** Detecting session activity by watching file changes instead of hooks.

**Without it:** The agent must support hooks for the framework to receive events.

**Implement when:** Your agent doesn't support lifecycle hooks but writes session data to predictable file paths.

## Transcript Format Guide

### JSONL Format (Claude Code pattern)

One JSON object per line. Each line is a transcript entry (user message, assistant message, tool use, etc.):

```
{"type":"user","message":{"role":"user","content":"Fix the bug"},"timestamp":"..."}
{"type":"assistant","message":{"role":"assistant","content":[...]},"timestamp":"..."}
```

**Chunking:** Use `agent.ChunkJSONL(content, maxSize)` - splits at newline boundaries.
**Reassembly:** Use `agent.ReassembleJSONL(chunks)` - concatenates with newlines.
**Position:** Line count (`bufio.Reader` + count `\n`).
**Offset:** Start parsing at line N (skip first N lines).

### JSON Format (OpenCode pattern)

Single JSON object with `info` and `messages` array. Messages contain `parts` (text, tool calls with state):

```json
{"info": {"id": "...", "title": "..."}, "messages": [{"info": {"role": "user"}, "parts": [{"type": "text", "text": "..."}]}]}
```

Key difference: OpenCode stores transcripts in a database, not files. The transcript is fetched via `opencode export <sessionID>` (OpenCode 2: `opencode session export --standalone <sessionID>`, converted to the 1.x shape) at turn-end and cached to `.entire/tmp/<sessionID>.json`.

**Chunking:** Parse JSON, distribute messages across chunks (each chunk is complete JSON with `info` + subset of `messages`).
**Reassembly:** Merge message arrays from all chunks, preserve `info` from first chunk.
**Position:** Message count (`len(session.Messages)`).
**Offset:** Start iterating messages at index N.

### JSONL Format (Codex rollout)

Codex implements `ModelExtractor`: manual attachment and missing-model
backfill use the latest non-empty `turn_context.payload.model`, skipping malformed
records. Its compact transcript reader accepts desktop `agent_message` assistant
response items and custom-tool text-block arrays; event mirrors and encrypted
reasoning are excluded. Only explicitly typed text blocks are included from
object or array tool outputs. The readable condensed view shows custom-tool
`input` as a fallback detail.

### JSONL Format (Pi pattern)

Pi uses JSONL (one JSON object per line) with a tree-shaped entry model. Every entry has `id` and optional `parentId`, enabling Pi's `/fork` and `/clone` branching. Each entry has `type` (`"message"` for conversational entries), `timestamp`, and (for message entries) a `message` object with `role`, `content`, and optional `usage`:

```
{"type":"message","id":"abc123","parentId":"xyz789","timestamp":"...","message":{"role":"user","content":"Fix the bug"}}
{"type":"message","id":"def456","parentId":"abc123","timestamp":"...","message":{"role":"assistant","content":[...],"usage":{"input":100,"output":200,"cacheRead":0,"cacheWrite":50}}}
```

User `content` can be a plain string or an array of content blocks (text, toolCall, toolResult). `usage` carries `input`, `output`, `cacheRead`, and `cacheWrite` token counts on assistant messages. Assistant messages also carry `model` (e.g. `"gpt-5.5"`) and `provider` (e.g. `"openai-codex"`).

**Model backfill**: Pi's hook events (`session_start`, `before_agent_start`, `agent_end`) carry no model field, so the model never reaches `Event.Model` and `state.ModelName` would otherwise stay empty. Pi instead implements the optional `agent.ModelExtractor` interface (`ExtractModel`), which reads `message.model` from the most recent active-branch assistant message. Condensation calls `sessionStateBackfillModel` to fill `state.ModelName` when it's empty, so checkpoint metadata records the model just like token usage is backfilled from the transcript.

**Active branch resolution**: Because Pi sessions form a tree, the transcript accumulates entries from both active and abandoned branches. Entire's `pijsonl.ResolveActiveBranch()` walks the `parentId` chain from the last message to the root. Only entries on the active branch contribute to token counts, file lists, extracted prompts, and the extracted model.

**Chunking:** Use `agent.ChunkJSONL(content, maxSize)` — splits at newline boundaries.
**Reassembly:** Use `agent.ReassembleJSONL(chunks)` — concatenates with newlines.
**Position:** Line count (via `pijsonl.CountLines`).
**Offset:** Start parsing at line N (via `pijsonl.SkipLines`).

### JSONL Format (Factory AI Droid pattern)

Similar to Claude Code's JSONL format (one JSON object per line), but with a different envelope structure. Factory AI Droid wraps messages as:

```
{"type":"message","id":"...","message":{"role":"assistant","content":[...]}}
{"type":"message","id":"...","message":{"role":"user","content":"Fix the bug"}}
```

Unlike Claude Code's `{"type":"assistant",...}`, Droid uses `type: "message"` with the role inside the `message` object. The `content` field can be either a plain string or an array of content blocks (text, tool_result, etc.). Non-message entries (e.g., `session_start`) are skipped during parsing.

**Chunking:** Same as Claude Code - `agent.ChunkJSONL(content, maxSize)` splits at newline boundaries.
**Reassembly:** Same as Claude Code - `agent.ReassembleJSONL(chunks)` concatenates with newlines.
**Position:** Line count (same as Claude Code).
**Offset:** Start parsing at line N (skip first N lines).

### Using Chunking Helpers

The `agent` package provides format-agnostic entry points:

```go
// These dispatch to the agent's ChunkTranscript/ReassembleTranscript methods
agent.ChunkTranscript(content, agentType)     // agentType → agent lookup → format-aware chunking
agent.ReassembleTranscript(chunks, agentType)  // agentType → agent lookup → format-aware reassembly

// Direct JSONL helpers (usable without an agent)
agent.ChunkJSONL(content, maxSize)
agent.ReassembleJSONL(chunks)

// Chunk file naming
agent.ChunkFileName("full.jsonl", 0)  // "full.jsonl"
agent.ChunkFileName("full.jsonl", 1)  // "full.jsonl.001"
agent.ParseChunkIndex("full.jsonl.002", "full.jsonl")  // 2
agent.SortChunkFiles(files, "full.jsonl")  // sorted by chunk index
```

## Hook Installation Patterns

### JSON Config File Pattern

Claude Code, Cursor, Factory AI Droid, and Copilot CLI use a JSON settings file in their config directory. The installation pattern is:

1. **Read existing settings** as `map[string]json.RawMessage` to preserve unknown fields
2. **Parse only the hook types you modify** into typed slices
3. **Remove existing Entire hooks** (for `force` mode or mode-switching)
4. **Add new hooks** idempotently (check if command already exists)
5. **Marshal modified types back** to the raw map
6. **Write the file** with pretty-printing

Key principles:
- **Preserve unknown fields** - don't destroy user's custom hooks or settings
- **Idempotent installs** - running `entire enable` twice doesn't duplicate hooks
- **Never point a hook at repository content** - hook commands must name the `entire` binary (via PATH), not a path inside the working tree. Recognize the legacy shapes in `entireHookPrefixes` (including `agent.LegacyLocalDevHookScript`) so hooks written by older versions are replaced rather than left in place
- **Identify Entire hooks** by command prefix (e.g., `"entire "` or `go run "$(git rev-parse --show-toplevel)"/...`)

### Example: Claude Code Hook Config

```json
{
  "hooks": {
    "SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code session-start"}]}],
    "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}],
    "PreToolUse": [{"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code pre-task"}]}]
  }
}
```

### Example: Cursor Hook Config

```json
{
  "version": 1,
  "hooks": {
    "sessionStart": [{"command": "entire hooks cursor session-start"}],
    "beforeSubmitPrompt": [{"command": "entire hooks cursor before-submit-prompt"}],
    "stop": [{"command": "entire hooks cursor stop"}],
    "sessionEnd": [{"command": "entire hooks cursor session-end"}],
    "preCompact": [{"command": "entire hooks cursor pre-compact"}],
    "subagentStart": [{"command": "entire hooks cursor subagent-start"}],
    "subagentStop": [{"command": "entire hooks cursor subagent-stop"}]
  }
}
```

Note: Cursor uses camelCase hook names in `.cursor/hooks.json` and provides a `conversation_id` field as the session identifier.

### Example: Factory AI Droid Hook Config

```json
{
  "hooks": {
    "SessionStart": [
      {"matcher": "", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid session-start"}]},
      {"matcher": "", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid user-prompt-submit"}]}
    ],
    "SessionEnd": [
      {"matcher": "", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid session-end"}]}
    ],
    "UserPromptSubmit": [
      {"matcher": "", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid user-prompt-submit"}]}
    ],
    "Stop": [
      {"matcher": "", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid stop"}]}
    ],
    "PreToolUse": [
      {"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid pre-tool-use"}]}
    ],
    "PostToolUse": [
      {"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid post-tool-use"}]}
    ],
    "PreCompact": [
      {"matcher": "", "hooks": [{"type": "command", "command": "entire hooks factoryai-droid pre-compact"}]}
    ]
  }
}
```

Note: Factory AI Droid uses PascalCase hook names in `.factory/settings.json` with a nested `matcher`/`hooks` structure. The `matcher` field scopes which tool triggers the hook (empty string = all tools). `SessionStart` includes a second `user-prompt-submit` entry to ensure `TurnStart` fires in droid exec mode where `UserPromptSubmit` doesn't fire. `PreToolUse`/`PostToolUse` use `"matcher": "Task"` to scope to subagent tracking.

### Plugin File Pattern (Pi)

Pi uses a TypeScript extension file (`.pi/extensions/entire/index.ts`) instead of a JSON config. The extension is embedded in the Go binary via `//go:embed` and installed by `entire enable --agent pi`.

Pi extension hooks fire via `execFile` (non-blocking) to avoid blocking the agent. The extension listens for Pi lifecycle events (`session_start`, `before_agent_start`, `agent_end`, `session_shutdown`) and dispatches each to `entire hooks pi <event>` with a JSON payload containing `type`, `cwd`, `session_file`, `session_id`, and (for `before_agent_start`) `prompt`.

Key differences from JSON config agents:
- Extension file is written/removed entirely (not partial JSON edits)
- Uses `node:child_process.execFile` for all hook invocations
- On `agent_end`, the Pi JSONL transcript is captured to `.entire/tmp/pi/<id>.json` for stable reference even if native Pi sessions are deleted
- A `session_file` that is not Pi JSONL (a SQLite database, or a first line that is not a `"type":"session"` header) is refused at `before_agent_start` and `agent_end`: the event has no `SessionRef` and sets `Event.TranscriptRefused`, and the session's checkpoints are written without a transcript. A missing or empty file is accepted unless its extension is a database's, because Pi creates the file lazily
- `session_shutdown` does not emit `SessionEnd`, avoiding a race with `agent_end`'s checkpoint save. When it closes the session (reason `quit`, or `new`, `resume` or `fork` to another session file), it ends only the session's intent, so the session leaves `entire session intents`. A `reload` ends nothing
- Idempotency via marker string check: `"Auto-generated by \`entire enable --agent pi\`"`
- **Nested Pi processes do not forward session lifecycle.** Pi has no subagent
  events; subagents come from an extension (Pi's `subagent/` example) that spawns
  `pi --mode json -p --no-session` with cwd inside the project — where Pi
  auto-discovers this same extension, so the child would otherwise forward its own
  lifecycle as the user's session. Two independent guards:

  1. **Extension**: sets `ENTIRE_PI_NESTED` to its own PID on its process
     (inherited by any Pi it spawns) and, when it is already set to a different
     value, registers only the `tool_call` bash hardening and skips the lifecycle
     handlers. Comparing against the PID keeps a top-level Pi forwarding after
     `/reload`, `/new` or `/resume`, which build a new extension instance in the
     same process; a nested Pi never overwrites the marker. The hardening stays on
     purpose — a nested Pi is non-interactive while inheriting the parent's TTY, and
     Entire's git hooks fire from `.git/hooks` regardless of this extension. The
     marker is read
     **only** here: Entire's own hook subprocesses inherit it from the parent, so
     treating it as a skip signal in Go would disable tracking for everyone.
  2. **CLI**: `ParseHookEvent` skips any hook whose payload carries no resolvable
     session ID. There is no per-repo identity fallback: the former single-slot
     cache handed a sessionless child its *parent's* ID, letting the nested turn
     overwrite the parent's prompt and turn window. `session_shutdown` goes
     through the same guard: it names the closing session by its file, and a
     shutdown without one ends nothing. Same shape as Copilot CLI's
     subordinate-session guard.

See `cmd/entire/cli/agent/pi/entire_extension.ts` for the full extension source.

### Plugin File Pattern (OpenCode)

OpenCode uses a TypeScript plugin file (`.opencode/plugin/entire.ts`) instead of a JSON config. The plugin is auto-generated by `entire enable --agent opencode`. One file serves OpenCode 1 (`server`) and OpenCode 2 (`setup`); see `cmd/entire/cli/agent/opencode/AGENT.md`.

Key differences from JSON config agents:
- Plugin file is written/removed entirely (not partial JSON edits)
- Uses `node:child_process` `spawn`/`spawnSync` for hooks so both Bun (CLI/TUI) and Node (Desktop Electron sidecar) work — do not call Bun globals (#2014)
- Sync `spawnSync` for hooks that must finish before mid-turn commits or process exit (`turn-start`, `turn-end`, `session-end`); async `spawn` for non-critical hooks (`session-start`, `compaction`)
- Calls `opencode export <sessionID>` on turn-end to fetch transcript (not file-based)
- Idempotency via marker string check: `"Auto-generated by \`entire enable --agent opencode\`"`

## Testing Patterns

### Testing `ParseHookEvent`

Test every hook name, including pass-through hooks that return nil:

```go
func TestParseHookEvent_TurnStart(t *testing.T) {
    t.Parallel()

    ag := &YourAgent{}
    input := `{"session_id": "sess-123", "transcript_path": "/tmp/t.jsonl", "prompt": "Fix the bug"}`

    event, err := ag.ParseHookEvent(HookNamePromptSubmit, strings.NewReader(input))

    if err != nil {
        t.Fatalf("unexpected error: %v", err)
    }
    if event == nil {
        t.Fatal("expected event, got nil")
    }
    if event.Type != agent.TurnStart {
        t.Errorf("expected TurnStart, got %v", event.Type)
    }
    if event.Prompt != "Fix the bug" {
        t.Errorf("expected prompt 'Fix the bug', got %q", event.Prompt)
    }
}
```

### Testing Nil Returns

Hooks with no lifecycle action must return `nil, nil`:

```go
func TestParseHookEvent_PassThrough_ReturnsNil(t *testing.T) {
    t.Parallel()

    ag := &YourAgent{}
    event, err := ag.ParseHookEvent("some-pass-through-hook", strings.NewReader(`{}`))

    if err != nil {
        t.Fatalf("unexpected error: %v", err)
    }
    if event != nil {
        t.Errorf("expected nil event, got %+v", event)
    }
}
```

### Testing Error Cases

```go
func TestParseHookEvent_EmptyInput(t *testing.T) {
    t.Parallel()

    ag := &YourAgent{}
    _, err := ag.ParseHookEvent(HookNameSessionStart, strings.NewReader(""))

    if err == nil {
        t.Fatal("expected error for empty input")
    }
    if !strings.Contains(err.Error(), "empty hook input") {
        t.Errorf("expected 'empty hook input' error, got: %v", err)
    }
}

func TestParseHookEvent_MalformedJSON(t *testing.T) {
    t.Parallel()

    ag := &YourAgent{}
    _, err := ag.ParseHookEvent(HookNameSessionStart, strings.NewReader("not json"))

    if err == nil {
        t.Fatal("expected error for malformed JSON")
    }
}
```

### Testing Hook Installation

```go
func TestInstallHooks_CreatesSettingsFile(t *testing.T) {
    t.Parallel()

    dir := t.TempDir()
    // ... set up test repo, create .youragent/ directory ...

    ag := &YourAgent{}
    count, err := ag.InstallHooks(false, false)

    if err != nil {
        t.Fatalf("unexpected error: %v", err)
    }
    if count == 0 {
        t.Error("expected hooks to be installed")
    }

    // Verify settings file was created and contains hooks
    data, err := os.ReadFile(filepath.Join(dir, ".youragent", "settings.json"))
    // ... assert hooks are present ...
}

func TestInstallHooks_Idempotent(t *testing.T) {
    t.Parallel()

    // Install twice, second call should return count=0
    ag := &YourAgent{}
    ag.InstallHooks(false, false)
    count, _ := ag.InstallHooks(false, false)
    if count != 0 {
        t.Errorf("expected 0 new hooks on second install, got %d", count)
    }
}
```

### Test file references

- Claude Code lifecycle tests: `cmd/entire/cli/agent/claudecode/lifecycle_test.go`
- Claude Code hooks tests: `cmd/entire/cli/agent/claudecode/hooks_test.go`
- Claude Code transcript tests: `cmd/entire/cli/agent/claudecode/transcript_test.go`
- Cursor IDE & CLI lifecycle tests: `cmd/entire/cli/agent/cursor/lifecycle_test.go`
- Cursor IDE & CLI hooks tests: `cmd/entire/cli/agent/cursor/hooks_test.go`
- Cursor IDE & CLI session tests: `cmd/entire/cli/agent/cursor/cursor_test.go`
- OpenCode lifecycle tests: `cmd/entire/cli/agent/opencode/lifecycle_test.go`
- OpenCode hooks tests: `cmd/entire/cli/agent/opencode/hooks_test.go`
- OpenCode transcript tests: `cmd/entire/cli/agent/opencode/transcript_test.go`
- Factory AI Droid lifecycle tests: `cmd/entire/cli/agent/factoryaidroid/lifecycle_test.go`
- Factory AI Droid hooks tests: `cmd/entire/cli/agent/factoryaidroid/hooks_test.go`
- Factory AI Droid transcript tests: `cmd/entire/cli/agent/factoryaidroid/transcript_test.go`

## Common Pitfalls

### go-git v5 Bugs

**Do NOT use go-git v5 for `checkout` or `reset --hard` operations.** go-git v5 has a bug where `worktree.Reset()` with `HardReset` and `worktree.Checkout()` incorrectly delete untracked directories even when listed in `.gitignore`. This would destroy `.entire/` and agent config directories. Use the git CLI instead. See [Git and subprocess safety](../development/git-safety.md) for details.

### Repo Root vs Current Working Directory

Git commands return paths relative to the **repository root**, not the current working directory. When your code runs from a subdirectory, `os.Getwd()` gives wrong results for path construction. Always use `paths.RepoRoot()`:

```go
// WRONG
cwd, _ := os.Getwd()
absPath := filepath.Join(cwd, file) // Breaks from subdirectory

// CORRECT
repoRoot, _ := paths.RepoRoot()
absPath := filepath.Join(repoRoot, file)
```

### Transcript Flush Timing

Some agents write transcripts asynchronously. If `ReadTranscript` is called before the write completes, the transcript will be incomplete. Implement `TranscriptPreparer` if your agent has this behavior. Claude Code solves this by writing a sentinel entry and polling for it (see `waitForTranscriptFlush` in `claudecode/lifecycle.go`).

### Antigravity (agy) Wire-Format Quirks

Captured from real agy stdin (1.0.x); all enforced by tests in `agent/antigravity/`:

- **`invocationNum` is 0-indexed** — the first model invocation of a conversation is `0`. PreInvocation fires per *model invocation*, not per user prompt, so only `invocationNum == 0` maps directly to TurnStart; `invocationNum > 0` emits a TurnStart with `Event.SuppressIfSessionActive` and the dispatcher drops it when a turn is genuinely mid-flight (resumes via `agy --conversation` start at `> 0` and must still be tracked).
- **Transcript is written AFTER the Stop hook** — `PrepareTranscript` briefly waits, then materialises an empty placeholder; condensation degrades to a files/prompt-only checkpoint and re-extracts prompts late (`resolvePromptsFromLateFlushedTranscript`). The hook payload's `transcriptPath` points at `transcript_full.jsonl` under `~/.gemini/antigravity-cli/brain/<conversation-id>/.system_generated/logs/`.
- **Tool args can be double-encoded** — `toolCall.args` values sometimes arrive as JSON strings containing JSON; see `decodeAgyString`/`decodeAgyBool`.
- **Token usage has exactly one surface** — the statusline/title JSON payload (`context_window`). The integration tees it to disk via the global settings.json `title` slot (`entire hooks antigravity title-tee`) and implements `OutOfBandTokenSource`.
- **SessionStart is installed but silent** — `session-start` (agy 1.1.1+) fires once per new conversation, not on `agy --conversation` resumes, and maps to `SessionStart` for the model hint and the zombie-session sweep. `AntigravityAgent` is not a `HookResponseWriter`, so no banner is written and agy tracks silently like Cursor/OpenCode/Copilot/Pi. Only SessionStart, PreToolUse, PreInvocation, and Stop are installed — agy's PostToolUse/PostInvocation have no lifecycle mapping and are deliberately not installed.

#### Antigravity status: Preview

The integration is preview status. That is a documentation statement, not a
code flag: `agent.IsPreview` was removed from the Agent interface (#2554), so
nothing in the CLI renders a label. Known limitations while in preview:

- **No in-agy banner**: tracking is silent inside the agy UI (SessionStart is
  installed but writes no banner). `entire status` is the visibility surface.
- **Mid-turn commit token scoping is coarse**: a checkpoint created by a
  mid-turn agy commit records zero tokens; the turn's delta lands on the next
  condensation. Session totals stay correct.
- **First-turn mid-turn commits may checkpoint without transcript content**
  (files + prompt only): agy writes its transcript after the Stop hook, so the
  condensation can run against the empty placeholder. Prompts are recovered on
  the next condensation via the late-flush fallback.
- **Token capture depends on the global title slot**: `entire hooks antigravity
  title-tee` must own (or wrap) agy's `title` command in the global
  settings.json. `entire doctor` checks this and setup repairs it.
- **Live E2E / CI runs in agy's Gemini API-key mode** (≥ 1.1.13 for auth,
  ≥ 1.1.25 for hooks to execute on that route — earlier releases loaded them
  and never ran them, upstream #893). CI installs the latest agy. The default
  `cloudcode-pa` backend (OAuth/ADC) remains entitlement-gated. See
  `e2e/README.md` → "Antigravity credentials".
- **Wire format captured on agy 1.0.14/1.0.15, re-verified unchanged on agy
  1.1.1** (2026-07-13, docs + binary + live run): hook payloads, hooks.json
  shape, and the statusline/title schema are stable so far, but agy is
  fast-moving — skill directories already moved in 1.1 (now
  `<workspace>/.agents/skills` and `~/.gemini/config/skills`; discovery scans
  new and legacy roots). Re-verify the contract when agy versions bump.

### Nil Event Return Pattern

`ParseHookEvent` returning `(nil, nil)` is **not an error** - it means the hook has no lifecycle significance. The framework (in `hook_registry.go`) checks:

```go
event, parseErr := ag.ParseHookEvent(hookName, stdin)
if event != nil {
    hookErr = DispatchLifecycleEvent(ag, event)
}
// nil event → no-op (hook is silently acknowledged)
```

Use `//nolint:nilnil` to suppress the linter warning on intentional nil returns.

### Agent Name vs Agent Type

- `AgentName` is the **registry key** used in code (`"claude-code"`, `"codex"`, `"opencode"`, `"cursor"`, `"factoryai-droid"`, `"copilot-cli"`, `"antigravity"`). It appears in CLI commands: `entire hooks cursor stop`.
- `AgentType` is the **display name** stored in metadata and commit trailers (`"Claude Code"`, `"Codex"`, `"OpenCode"`, `"Cursor"`, `"Factory AI Droid"`, `"Copilot CLI"`, `"Antigravity"`). It's what users see.

Register constants for both in `cmd/entire/cli/agent/registry.go` when adding a new agent.

### Hook Names as CLI Subcommands

The strings returned by `HookNames()` become literal CLI subcommands under `entire hooks <agent>`. For example, if `HookNames()` returns `["session-start", "stop"]`, the CLI creates:
- `entire hooks your-agent session-start`
- `entire hooks your-agent stop`

These commands read JSON from stdin and dispatch to `ParseHookEvent`. The agent's hook config should invoke these commands.

## Complete Code Template

A minimal but functional agent skeleton. Copy this directory structure and fill in agent-specific details:

<details>
<summary>youragent/types.go</summary>

```go
package youragent

// sessionInfoRaw matches your agent's session hook JSON payload.
type sessionInfoRaw struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
}

// promptInputRaw matches your agent's prompt-submit hook JSON payload.
type promptInputRaw struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Prompt         string `json:"prompt"`
}
```

</details>

<details>
<summary>youragent/youragent.go</summary>

```go
package youragent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

//nolint:gochecknoinits // Agent self-registration is the intended pattern
func init() {
	agent.Register("your-agent", NewYourAgent)
}

type YourAgent struct{}

func NewYourAgent() agent.Agent { return &YourAgent{} }

func (a *YourAgent) Name() agent.AgentName  { return "your-agent" }
func (a *YourAgent) Type() agent.AgentType   { return "Your Agent" }
func (a *YourAgent) Description() string     { return "Your Agent - brief description" }
func (a *YourAgent) ProtectedDirs() []string { return []string{".youragent"} }

func (a *YourAgent) DetectPresence() (bool, error) {
	repoRoot, err := paths.RepoRoot()
	if err != nil {
		repoRoot = "."
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".youragent")); err == nil {
		return true, nil
	}
	return false, nil
}

func (a *YourAgent) ReadTranscript(sessionRef string) ([]byte, error) {
	data, err := os.ReadFile(sessionRef) //nolint:gosec // Path from agent hook
	if err != nil {
		return nil, fmt.Errorf("failed to read transcript: %w", err)
	}
	return data, nil
}

func (a *YourAgent) ChunkTranscript(content []byte, maxSize int) ([][]byte, error) {
	return agent.ChunkJSONL(content, maxSize)
}

func (a *YourAgent) ReassembleTranscript(chunks [][]byte) ([]byte, error) {
	return agent.ReassembleJSONL(chunks), nil
}

// --- Session Management ---
func (a *YourAgent) GetHookConfigPath() string                                          { return "" }
func (a *YourAgent) SupportsHooks() bool                                                { return true }
func (a *YourAgent) ParseHookInput(_ agent.HookType, r io.Reader) (*agent.HookInput, error) {
	raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](r)
	if err != nil {
		return nil, err
	}
	return &agent.HookInput{SessionID: raw.SessionID, SessionRef: raw.TranscriptPath}, nil
}
func (a *YourAgent) GetSessionID(input *agent.HookInput) string                         { return input.SessionID }
func (a *YourAgent) GetSessionDir(_ string) (string, error)                             { return "", errors.New("not implemented") }
func (a *YourAgent) ResolveSessionFile(dir, id string) string                           { return filepath.Join(dir, id+".jsonl") }
func (a *YourAgent) ReadSession(_ *agent.HookInput) (*agent.AgentSession, error)        { return nil, errors.New("not implemented") }
func (a *YourAgent) WriteSession(_ *agent.AgentSession) error                           { return errors.New("not implemented") }
func (a *YourAgent) FormatResumeCommand(id string) string                               { return "youragent --resume " + id }
```

</details>

<details>
<summary>youragent/lifecycle.go</summary>

```go
package youragent

import (
	"io"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

const (
	HookNameSessionStart = "session-start"
	HookNameSessionEnd   = "session-end"
	HookNamePromptSubmit = "prompt-submit"
	HookNameResponse     = "response"
)

func (a *YourAgent) HookNames() []string {
	return []string{
		HookNameSessionStart,
		HookNameSessionEnd,
		HookNamePromptSubmit,
		HookNameResponse,
	}
}

func (a *YourAgent) ParseHookEvent(hookName string, stdin io.Reader) (*agent.Event, error) {
	switch hookName {
	case HookNameSessionStart:
		raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](stdin)
		if err != nil {
			return nil, err
		}
		return &agent.Event{
			Type:       agent.SessionStart,
			SessionID:  raw.SessionID,
			SessionRef: raw.TranscriptPath,
			Timestamp:  time.Now(),
		}, nil

	case HookNamePromptSubmit:
		raw, err := agent.ReadAndParseHookInput[promptInputRaw](stdin)
		if err != nil {
			return nil, err
		}
		return &agent.Event{
			Type:       agent.TurnStart,
			SessionID:  raw.SessionID,
			SessionRef: raw.TranscriptPath,
			Prompt:     raw.Prompt,
			Timestamp:  time.Now(),
		}, nil

	case HookNameResponse:
		raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](stdin)
		if err != nil {
			return nil, err
		}
		return &agent.Event{
			Type:       agent.TurnEnd,
			SessionID:  raw.SessionID,
			SessionRef: raw.TranscriptPath,
			Timestamp:  time.Now(),
		}, nil

	case HookNameSessionEnd:
		raw, err := agent.ReadAndParseHookInput[sessionInfoRaw](stdin)
		if err != nil {
			return nil, err
		}
		return &agent.Event{
			Type:       agent.SessionEnd,
			SessionID:  raw.SessionID,
			SessionRef: raw.TranscriptPath,
			Timestamp:  time.Now(),
		}, nil

	default:
		return nil, nil //nolint:nilnil // nil event = no lifecycle action
	}
}
```

</details>

<details>
<summary>youragent/lifecycle_test.go</summary>

```go
package youragent

import (
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

func TestParseHookEvent_SessionStart(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	input := `{"session_id": "test-session", "transcript_path": "/tmp/transcript.jsonl"}`

	event, err := ag.ParseHookEvent(HookNameSessionStart, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event == nil {
		t.Fatal("expected event, got nil")
	}
	if event.Type != agent.SessionStart {
		t.Errorf("expected SessionStart, got %v", event.Type)
	}
	if event.SessionID != "test-session" {
		t.Errorf("expected session_id 'test-session', got %q", event.SessionID)
	}
}

func TestParseHookEvent_TurnStart(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	input := `{"session_id": "sess-1", "transcript_path": "/tmp/t.jsonl", "prompt": "Hello"}`

	event, err := ag.ParseHookEvent(HookNamePromptSubmit, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Type != agent.TurnStart {
		t.Errorf("expected TurnStart, got %v", event.Type)
	}
	if event.Prompt != "Hello" {
		t.Errorf("expected prompt 'Hello', got %q", event.Prompt)
	}
}

func TestParseHookEvent_TurnEnd(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	input := `{"session_id": "sess-2", "transcript_path": "/tmp/t.jsonl"}`

	event, err := ag.ParseHookEvent(HookNameResponse, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Type != agent.TurnEnd {
		t.Errorf("expected TurnEnd, got %v", event.Type)
	}
}

func TestParseHookEvent_SessionEnd(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	input := `{"session_id": "sess-3", "transcript_path": "/tmp/t.jsonl"}`

	event, err := ag.ParseHookEvent(HookNameSessionEnd, strings.NewReader(input))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Type != agent.SessionEnd {
		t.Errorf("expected SessionEnd, got %v", event.Type)
	}
}

func TestParseHookEvent_UnknownHook(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	event, err := ag.ParseHookEvent("unknown", strings.NewReader(`{}`))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event != nil {
		t.Errorf("expected nil event, got %+v", event)
	}
}

func TestParseHookEvent_EmptyInput(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	_, err := ag.ParseHookEvent(HookNameSessionStart, strings.NewReader(""))

	if err == nil {
		t.Fatal("expected error for empty input")
	}
}

func TestParseHookEvent_MalformedJSON(t *testing.T) {
	t.Parallel()

	ag := &YourAgent{}
	_, err := ag.ParseHookEvent(HookNameSessionStart, strings.NewReader("not json"))

	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}
```

</details>

## Codex Cloud history import

The [experimental history importer](../../tools/codex-cloud/main.go) converts completed Cloud turns into explicitly partial Codex rollouts. During session attachment, only completed file-change events from the matching imported session and current checkpoint window contribute to file metadata. Ordinary local rollouts and review attachments keep their existing behavior.

The opt-in [`entire-cloud` launcher](../../tools/codex-cloud/launcher.py) runs locally and saves a private snapshot of the selected thread. It requires a dedicated reader built from a [prepared copy of Codex 0.179.0](../../tools/codex-cloud/prepare.py). The [preview package](../../tools/codex-cloud/package.py) and [installer](../../tools/codex-cloud/install.py) are separate from the plugin.

[Cloud orchestration](https://learn.chatgpt.com/docs/hooks#hooks-with-cloud-orchestration) does not run plugin or project command hooks. CLI login alone cannot record a session. The launcher can capture `run` and `resume` tasks or follow a thread selected through `browser` or `watch`. A snapshot can outlive its watcher. Checkpoint forwarding requires separate opt-in and a matching local commit. It does not update commits made in the VM.
