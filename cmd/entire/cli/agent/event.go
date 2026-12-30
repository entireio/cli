package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"
)

// EventType represents a normalized lifecycle event from any agent.
// Agents translate their native hooks into these event types via ParseHookEvent.
type EventType int

const (
	// SessionStart indicates the agent session has begun.
	SessionStart EventType = iota + 1

	// TurnStart indicates the user submitted a prompt and the agent is about to work.
	TurnStart

	// TurnEnd indicates the agent finished responding to a prompt.
	TurnEnd

	// Compaction indicates the agent is about to compress its context window.
	// This triggers the same save logic as TurnEnd but also resets the transcript offset.
	Compaction

	// SessionEnd indicates the session has been terminated.
	SessionEnd

	// SubagentStart indicates a subagent (task) has been spawned.
	SubagentStart

	// SubagentEnd indicates a subagent (task) has completed.
	SubagentEnd

	// ModelUpdate indicates the agent reported the LLM model being used.
	// This fires on hooks that carry model info but have no other lifecycle action.
	// No built-in agent emits it today; external agents can. The framework stores the model as a hint
	// for subsequent TurnStart/TurnEnd events in the same session.
	ModelUpdate

	// ToolUse indicates the agent ran a tool mid-turn, which shows the session
	// is still running. A tool that touched files carries
	// ModifiedFiles/NewFiles/DeletedFiles so the framework can populate
	// state.FilesTouched incrementally — without this, agents like Codex that
	// commit mid-turn (before TurnEnd fires) have no per-tool file accounting,
	// and the carry-forward path falls back to whole-transcript extraction.
	ToolUse
)

// String returns a human-readable name for the event type.
func (e EventType) String() string {
	switch e {
	case SessionStart:
		return "SessionStart"
	case TurnStart:
		return "TurnStart"
	case TurnEnd:
		return "TurnEnd"
	case Compaction:
		return "Compaction"
	case SessionEnd:
		return "SessionEnd"
	case SubagentStart:
		return "SubagentStart"
	case SubagentEnd:
		return "SubagentEnd"
	case ModelUpdate:
		return "ModelUpdate"
	case ToolUse:
		return "ToolUse"
	default:
		return "Unknown"
	}
}

// Event is a normalized lifecycle event produced by an agent's ParseHookEvent method.
// The framework dispatcher uses these events to drive checkpoint/session lifecycle actions.
type Event struct {
	// Type is the kind of lifecycle event.
	Type EventType

	// SessionID identifies the agent session.
	SessionID string

	// PreviousSessionID is non-empty when this event represents a session continuation
	// or handoff (e.g., Claude starting a new session ID after exiting plan mode).
	PreviousSessionID string

	// SessionRef is an agent-specific reference to the transcript (typically a file path).
	SessionRef string

	// TranscriptRefused, on TurnStart and TurnEnd, means the agent named a
	// session file that is not in its transcript format, so SessionRef is
	// empty. Unlike an event that simply has no transcript, the turn's files
	// are still recorded and its commits still get checkpoints, without a
	// transcript.
	TranscriptRefused bool

	// Prompt is the user's prompt text (populated on TurnStart events).
	Prompt string

	// Model is the LLM model identifier (e.g., "claude-sonnet-4-20250514").
	// Populated on SessionStart (Claude Code), ModelUpdate,
	// and TurnStart/TurnEnd events when the agent provides model info.
	Model string

	// Client is the allow-listed app the session runs inside (see client.go),
	// when the agent's own session data names one — e.g. Codex's
	// session_meta.originator. Empty when unknown.
	Client string

	// ClientFromSession reports that this agent names its client through its
	// own session data (Codex: session_meta.originator), so the environment is
	// never consulted, on this or any other event. An empty Client then means
	// "not a known client" or "not known yet", never "ask the environment": a
	// Codex CLI started from a terminal inside T3 Code inherits T3's variables
	// but is not a T3 Code session.
	ClientFromSession bool

	// Timestamp is when the event occurred.
	Timestamp time.Time

	// ToolUseID identifies the tool invocation (for SubagentStart/SubagentEnd events).
	ToolUseID string

	// TurnID identifies the agent turn that produced the event.
	TurnID string

	// SubagentID identifies the subagent instance (for SubagentEnd events).
	SubagentID string

	// ProvisionalSubagentStop is true when a subagent-stop event may arrive
	// before the root rollout has reached its final state.
	ProvisionalSubagentStop bool

	// Final is true only for events that represent true completion of a
	// subagent (for example Claude Code or Copilot CLI's SubagentStop), never
	// for the launch-time
	// PostToolUse SubagentEnd, which fires at the background launch stub
	// seconds after launch. Downstream lifecycle branching keys off this flag,
	// not any payload sentinel. Final is the disambiguator for agents with a
	// two-signal model (a launch-time stub plus a separate completion hook,
	// like Claude Code's background tasks); agents whose single subagent-end
	// event already fires at true completion normally leaves it false so the
	// existing pipeline handles it unchanged. CompletionWithoutLaunch marks the
	// narrow final-event shape whose identity becomes available only at stop.
	Final bool

	// SubagentLaunch is how the agent reports it ran the subagent, on a
	// launch-time (non-Final) SubagentEnd. Unknown means the agent did not say,
	// and the lifecycle falls back to tool_input.run_in_background.
	SubagentLaunch SubagentLaunchMode

	// SubagentLaunchIdempotent, on a launch-time background SubagentEnd, keeps
	// an existing task record for ToolUseID instead of replacing it. Set when
	// the launch signal is keyed by the subagent itself rather than by a fresh
	// tool call (Claude Code's SubagentStart for Workflow agents), so a
	// repeated or late launch signal cannot reset a record still held in
	// session state (one condensation has not yet materialized and removed).
	SubagentLaunchIdempotent bool

	// SubagentFilesFromTranscript, on a launch-time foreground SubagentEnd,
	// takes the task's files from its transcript only. Set when no pre-task
	// baseline was captured at launch (Claude Code's Skill call, which has no
	// PreToolUse hook), so a worktree diff would credit the task with every
	// uncommitted change in the worktree.
	SubagentFilesFromTranscript bool

	// SubagentRunID, on a Final SubagentEnd, names the run this execution of
	// SubagentID belonged to, for agents that reuse a subagent ID across runs
	// (Claude Code resumes a Workflow run with its agents' IDs). The adapter
	// sets it only together with a SubagentTranscriptPath it verified is that
	// run's transcript for this agent. The lifecycle uses it to tell a later
	// run's stop from a repeated stop of a run it already completed.
	SubagentRunID string

	// CompletionWithoutLaunch marks a true completion whose stable identity was
	// learned at completion time rather than from a correlated start hook.
	// Shared lifecycle may create the task record only when the parent session
	// is still active; it must never create parent state for this path.
	CompletionWithoutLaunch bool

	// DeferredCompletion marks a SubagentStart whose completion arrives as a
	// separate Final SubagentEnd rather than at the launch hook. The framework
	// records an in-flight task record (so the task is listed as running and
	// swept at SessionEnd if the agent dies) and skips the worktree pre-task
	// baseline, which the analyzer-only final capture never reads. OpenCode sets
	// it: its task part binds the tool call to the child session ID before the
	// child does any work, and completion comes from tool.execute.after.
	DeferredCompletion bool

	// SubagentStartedAt is when the agent says the task call began, for
	// SubagentStart/SubagentEnd. It becomes the task record's StartedAt; zero
	// means unknown and the framework uses the hook's own clock. OpenCode sets
	// it so a resumed child's export can be cut to the call that produced it.
	SubagentStartedAt time.Time

	// SessionEndSweep marks the Final SubagentEnd the SessionEnd sweep
	// synthesizes for a task still in flight. Its SubagentStartedAt is the
	// record's start, which may be the hook's own clock rather than the
	// agent's, so a child-session credit (agent.ChildSessionSubagents) records
	// the call's start as unknown.
	SessionEndSweep bool

	// SubagentTranscriptUnavailable records that no child transcript is
	// obtainable for this completion — either by contract (Copilot CLI) or
	// because the fetch failed (OpenCode). It prevents later generic layout
	// probing from mistaking an unrelated agent-<id>.jsonl file for this
	// child's transcript.
	SubagentTranscriptUnavailable bool

	// SubagentTranscriptPath is the agent-declared path to the subagent's own
	// transcript (SubagentEnd). Set it whenever the hook payload names the file;
	// Codex and Cursor both send agent_transcript_path, as does Claude Code's
	// SubagentStop.
	//
	// When empty the framework probes the layout Claude Code and Factory AI Droid
	// share (cli.ResolveAgentTranscriptPath). For any other agent that probe finds
	// nothing and yields "" silently, so the only symptom is a task checkpoint with
	// no subagent transcript plus file extraction falling back to the main
	// transcript — where a subagent's edits never appear. Declaring the path is how
	// an agent opts out of that guess.
	SubagentTranscriptPath string

	// ToolInput is the raw tool input JSON (for subagent type/description extraction).
	// Used when both SubagentType and TaskDescription are empty (agents that don't provide
	// these fields directly parse them from ToolInput).
	ToolInput json.RawMessage

	// SessionIntent is the intent a ToolUse event's shell call published
	// (transcript.SessionIntentFromCommand), already normalized but not yet
	// redacted. Empty when the call published none.
	SessionIntent string

	// EndsSessionIntent marks a ToolUse event that ends the session's intent
	// without ending the session: an agent whose close signal cannot safely
	// be a SessionEnd still removes its session from the intents list. The
	// handler then ignores every other ToolUse field.
	EndsSessionIntent bool

	// SubagentType is the kind of subagent (for SubagentStart/SubagentEnd events).
	// Used with TaskDescription instead of ToolInput
	SubagentType    string
	TaskDescription string

	// ModifiedFiles is the list of file paths modified by a subagent (SubagentEnd)
	// or a tool call (ToolUse). Paths may be absolute, cwd-relative, or
	// repo-relative; lifecycle handlers normalize against the worktree root.
	ModifiedFiles []string

	// NewFiles and DeletedFiles carry create/delete paths for ToolUse events,
	// kept separate from ModifiedFiles so consumers can reason about agent intent.
	NewFiles     []string
	DeletedFiles []string

	// CWD is the working directory the agent was running in when the event fired.
	// Set on ToolUse so cwd-relative payload paths can be resolved before
	// repo-root normalization.
	CWD string

	// ResponseMessage is an optional message to display to the user via the agent.
	ResponseMessage string

	// Hook-provided session metrics (populated by agents that report these via hooks).
	DurationMs        int64 // Session duration from agent hook (e.g., Cursor SessionEnd)
	TurnCount         int   // Number of agent turns/loops (e.g., Cursor Stop hook)
	ContextTokens     int   // Context window tokens used (e.g., Cursor PreCompact hook)
	ContextWindowSize int   // Total context window size (e.g., Cursor PreCompact hook)

	// TokenUsage carries per-turn token accounting reported by an agent hook
	// directly (e.g., Cursor's Stop hook). Set when the hook payload contains
	// authoritative token data that the JSONL transcript does not. Lifecycle
	// handlers prefer this over transcript-based calculation when populated.
	TokenUsage *TokenUsage

	// SkillEvents records native agent skill signals surfaced by hooks.
	// The lifecycle layer persists these to session state and later checkpoint metadata.
	SkillEvents []SkillEvent

	// Metadata holds agent-specific state that the framework stores and makes available
	// on subsequent events. Examples: Pi's activeLeafId, Cursor's is_background_agent.
	Metadata map[string]string

	// SuppressIfSessionActive marks a TurnStart the dispatcher should drop when
	// an active (mid-turn) session already exists for SessionID. It exists for
	// agents whose per-invocation hooks can't distinguish a follow-up model call
	// from the first call of a resumed turn (e.g. Antigravity's PreInvocation,
	// which fires per model invocation): the parser emits a conditional TurnStart
	// and the dispatcher resolves it against session state (which agent packages
	// may not read directly).
	SuppressIfSessionActive bool
}

// SubagentLaunchMode is how an agent ran a subagent, as reported by the agent
// itself when the launching tool returns.
type SubagentLaunchMode int

const (
	// SubagentLaunchUnknown means the agent did not report a mode.
	SubagentLaunchUnknown SubagentLaunchMode = iota
	// SubagentLaunchForeground means the launching tool returned after the
	// subagent finished.
	SubagentLaunchForeground
	// SubagentLaunchBackground means the launching tool returned while the
	// subagent keeps running; its completion arrives as a later Final event.
	SubagentLaunchBackground
)

// ReadAndParseHookInput decodes a single JSON hook payload from stdin into the
// given type. This is a shared helper for agent ParseHookEvent implementations.
//
// It deliberately does NOT use io.ReadAll, which waits for stdin to reach EOF.
// Agents drive hooks by piping a JSON payload to the hook process, but some
// keep the write end of that pipe open for the hook's lifetime rather than
// closing it after writing — notably on Windows/Git Bash, where a full payload
// arrives but EOF never does. io.ReadAll then blocked indefinitely and the hook
// hung forever (issue #1398). A streaming
// json.Decoder returns as soon as one complete JSON value has been read,
// independent of when — or whether — stdin is closed.
func ReadAndParseHookInput[T any](stdin io.Reader) (*T, error) {
	raw, err := ReadHookInputRaw(stdin)
	if err != nil {
		return nil, err
	}
	var result T
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("failed to parse hook input: %w", err)
	}
	return &result, nil
}

// ReadHookInputRaw returns the raw bytes of a single JSON hook payload read from
// stdin, without waiting for EOF. It is the shared primitive behind every
// agent's hook-input read (issue #1398); callers that need custom parsing
// (e.g. key-name fallbacks, or forwarding the bytes to a subprocess) use this
// directly, while the common case uses ReadAndParseHookInput.
func ReadHookInputRaw(stdin io.Reader) (json.RawMessage, error) {
	return ReadHookInputRawLimited(stdin, -1)
}

// ReadHookInputRawLimited is ReadHookInputRaw with a ceiling of limit bytes on
// the JSON value (limit < 0 means unlimited). It is used at the external/plugin
// boundary to bound an untrusted payload — without reintroducing the EOF-wait
// hang, since the streaming decoder still returns on the first complete value.
func ReadHookInputRawLimited(stdin io.Reader, limit int64) (json.RawMessage, error) {
	// If stdin is an interactive terminal there is no payload coming at all: the
	// command was run by hand, or the agent left the console attached instead of
	// wiring up a pipe. Decoding would block waiting for input that never comes,
	// so treat it as empty and return promptly.
	if StdinLooksInteractive(stdin) {
		return nil, errors.New("empty hook input")
	}

	r := stdin
	if limit >= 0 {
		r = io.LimitReader(stdin, limit)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty hook input")
		}
		return nil, fmt.Errorf("failed to parse hook input: %w", err)
	}
	return raw, nil
}

// StdinLooksInteractive reports whether r is an interactive terminal, i.e. no
// piped hook payload is on its way. Hook readers use it to bail out promptly
// instead of blocking on a read that will never complete (issue #1398).
func StdinLooksInteractive(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}
