package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

// Hook names — these match Pi's native event names exactly (snake_case),
// because the embedded TypeScript extension forwards `pi.on(<event>)` events
// directly. Keeping the names identical avoids a translation layer in the
// extension.
const (
	HookNameSessionStart     = "session_start"
	HookNameBeforeAgentStart = "before_agent_start"
	HookNameAgentEnd         = "agent_end"
	HookNameSessionShutdown  = "session_shutdown"
	// HookNameSessionIntent is not a Pi event: the extension sends it from a
	// successful tool_result for a bash command that holds the session intent
	// marker, noted at its tool_call, and, at most every few minutes, from any
	// other tool_result without a command, which shows the session is still
	// running.
	HookNameSessionIntent = "session_intent"
)

// HookNames returns the verbs registered as `entire hooks pi <name>`.
func (a *PiAgent) HookNames() []string {
	return []string{
		HookNameSessionStart,
		HookNameBeforeAgentStart,
		HookNameAgentEnd,
		HookNameSessionShutdown,
		HookNameSessionIntent,
	}
}

// Compile-time assertions that Pi can inject context into the model and
// stores what it injects.
var (
	_ agent.ContextInjector    = (*PiAgent)(nil)
	_ agent.TurnAnchorInjector = (*PiAgent)(nil)
)

// StoresInjectedContext reports that Pi stores each injection in the session
// as a `custom_message` of type `entire-context`, so the per-turn anchor can be
// found again in the session log.
func (a *PiAgent) StoresInjectedContext() bool { return true }

// InjectionEvent reports that Pi injects model context at TurnStart
// (before_agent_start) — the only Pi event where the embedded extension can
// return a message that Pi stores in the session and sends to the LLM.
func (a *PiAgent) InjectionEvent() agent.EventType { return agent.TurnStart }

// RenderContextInjection emits a {"inject_context":"..."} envelope on stdout.
// The embedded extension (entire_extension.ts) reads it from the
// before_agent_start hook's stdout and returns it to Pi as a hidden persistent
// message. An empty Text renders nothing.
func (a *PiAgent) RenderContextInjection(inj agent.ContextInjection) ([]byte, error) {
	if strings.TrimSpace(inj.Text) == "" {
		return nil, nil
	}
	b, err := json.Marshal(struct {
		InjectContext string `json:"inject_context"`
	}{InjectContext: inj.Text})
	if err != nil {
		return nil, fmt.Errorf("marshal pi context injection: %w", err)
	}
	return append(b, '\n'), nil
}

// piHookPayload is the JSON the embedded TypeScript extension pipes to
// `entire hooks pi <event>` on stdin.
type piHookPayload struct {
	Type        string              `json:"type"`
	Cwd         string              `json:"cwd,omitempty"`
	SessionFile string              `json:"session_file,omitempty"`
	SessionID   string              `json:"session_id,omitempty"`
	Prompt      string              `json:"prompt,omitempty"`
	SkillEvents []piSkillEventInput `json:"skill_events,omitempty"`
	// Command is a bash call's command, on session_intent only.
	Command string `json:"command,omitempty"`
	// Reason is why Pi shut the session down, and TargetSessionFile the
	// session it switches to, on session_shutdown only.
	Reason            string `json:"reason,omitempty"`
	TargetSessionFile string `json:"target_session_file,omitempty"`
}

type piSkillEventInput struct {
	SkillName  string `json:"skill_name"`
	Invocation string `json:"invocation"`
	Timestamp  string `json:"timestamp,omitempty"`
}

// piSkillEvents converts the Pi extension's live skill-invocation reports into
// agent.SkillEvents. This is Pi's only skill-capture path. PiAgent intentionally
// does NOT implement agent.SkillEventExtractor: a transcript extractor would
// double-count these live events at condensation (see
// TestPiAgent_UsesLiveSkillCaptureNotTranscriptExtraction).
func piSkillEvents(in []piSkillEventInput) []agent.SkillEvent {
	if len(in) == 0 {
		return nil
	}
	out := make([]agent.SkillEvent, 0, len(in))
	for i, ev := range in {
		skillName := strings.TrimSpace(ev.SkillName)
		if skillName == "" {
			continue
		}
		invocation := strings.TrimSpace(ev.Invocation)
		if invocation == "" {
			invocation = "/skill:" + skillName
		}
		id := ""
		if ev.Timestamp != "" {
			id = fmt.Sprintf("pi-skill-%s-%s-%d", skillName, ev.Timestamp, i)
		}
		out = append(out, agent.SkillEvent{
			ID:        id,
			EventType: agent.SkillEventTypePromptInvocation,
			Skill: agent.SkillEventSkill{
				Name: skillName,
			},
			Source: agent.SkillEventSource{
				Agent:      string(agent.AgentNamePi),
				Signal:     agent.SkillSignalPiInputSlashCommand,
				Confidence: agent.SkillConfidenceExplicit,
			},
			Timestamp: ev.Timestamp,
			Native: map[string]string{
				"command": invocation,
			},
			Collapse: agent.SkillEventCollapse{
				Target:           agent.SkillCollapseTargetUserMessage,
				Label:            invocation,
				DefaultCollapsed: true,
			},
		})
	}
	return out
}

// ParseHookEvent translates a Pi hook invocation into a normalised lifecycle
// event. Implements agent.HookSupport.
func (a *PiAgent) ParseHookEvent(ctx context.Context, hookName string, stdin io.Reader) (*agent.Event, error) {
	// Stream one JSON value rather than io.ReadAll so the hook never blocks
	// waiting for stdin EOF that some agents don't send on Windows (issue #1398).
	parsed, err := agent.ReadAndParseHookInput[piHookPayload](stdin)
	if err != nil {
		return nil, err
	}
	payload := *parsed

	sessionID := payloadSessionID(payload)

	now := time.Now()

	// A sessionless payload names no session we can track. It must not borrow a
	// repo-global session identity — see docs/architecture/agent-guide.md for how
	// a nested `pi --no-session` subagent thereby claimed its parent's session.
	// Extensions older than session_shutdown's session_file land here too.
	if sessionID == "" {
		logging.Debug(ctx, "pi: skipping lifecycle event for sessionless (nested) Pi invocation",
			slog.String("hook", hookName))
		return nil, nil //nolint:nilnil // Sessionless/nested Pi — no session to track.
	}

	switch hookName {
	case HookNameSessionStart:
		return &agent.Event{
			Type:      agent.SessionStart,
			SessionID: sessionID,
			Timestamp: now,
		}, nil

	case HookNameBeforeAgentStart:
		// Provide the session file as SessionRef so state.TranscriptPath is
		// populated before any mid-turn commits. Without this, the
		// post-commit hook cannot condense before the first turn end.
		sessionRef, refused := turnStartSessionRef(ctx, sessionID, payload.SessionFile)
		return &agent.Event{
			Type:              agent.TurnStart,
			SessionID:         sessionID,
			SessionRef:        sessionRef,
			TranscriptRefused: refused,
			Prompt:            payload.Prompt,
			Timestamp:         now,
			SkillEvents:       piSkillEvents(payload.SkillEvents),
		}, nil

	case HookNameAgentEnd:
		// Capture the Pi JSONL into <repo>/.entire/tmp/pi/<id>.json so the
		// strategy has a stable transcript reference even if the user later
		// deletes Pi sessions. The pi/ subdir avoids colliding with paths
		// other agents (or test harnesses) stage under .entire/tmp/.
		// Outside a repository nothing is staged, so there is no reference
		// and the model is not read.
		sessionRef, refused := captureTranscript(ctx, sessionID, payload.SessionFile)
		return &agent.Event{
			Type:              agent.TurnEnd,
			SessionID:         sessionID,
			SessionRef:        sessionRef,
			TranscriptRefused: refused,
			Model:             extractModelFromPiSessionFile(sessionRef),
			Timestamp:         now,
		}, nil

	case HookNameSessionIntent:
		return agent.SessionIntentOrActivity(sessionID, payload.Command), nil

	case HookNameSessionShutdown:
		// session_shutdown is never a SessionEnd. Pi fires it and agent_end on
		// session teardown, and the TypeScript extension dispatches each via
		// its own `entire hooks pi …` child process. If session_shutdown
		// reached the lifecycle dispatcher first, a SessionEnd would move the
		// session to "ended" before agent_end could save the linkable
		// checkpoint, leaving prepare-commit-msg with no session to attach a
		// trailer to and the user's commit unlinked.
		//
		// agent_end is the source of truth for "turn complete" (and, for Pi,
		// effectively "session over" for any single-turn `pi -p` invocation).
		// SessionEnd is left for the framework to derive from idle timeout or
		// the next SessionStart's stale-state cleanup.
		//
		// Ending the session's intent touches no checkpoint state, so a
		// session that really closes ends its intent here. A reload, or a
		// switch back to the same session, keeps the session open.
		if !piShutdownClosesSession(payload, sessionID) {
			return nil, nil //nolint:nilnil // the session stays open
		}
		return agent.SessionIntentEnd(sessionID), nil

	default:
		// Unknown / future hooks have no lifecycle significance.
		return nil, nil //nolint:nilnil // unknown hook = no lifecycle event (acceptable)
	}
}

// piShutdownClosesSession reports whether a session_shutdown closes
// sessionID, the session it names. Pi's reasons are quit, reload, new, resume
// and fork; an unknown reason closes nothing. The target is compared by
// session ID and file name, not path: Pi can name the same file relative to
// its working directory on one side and absolute on the other, and custom
// file names such as alpha_notes.jsonl and beta_notes.jsonl share an ID.
func piShutdownClosesSession(p piHookPayload, sessionID string) bool {
	switch p.Reason {
	case "quit":
		return true
	case "new", "resume", "fork":
		if extractSessionIDFromPath(p.TargetSessionFile) != sessionID {
			return true
		}
		return p.SessionFile != "" && filepath.Base(p.TargetSessionFile) != filepath.Base(p.SessionFile)
	default:
		return false
	}
}

// piHookCacheSubdir is the subdirectory under .entire/tmp/ where hook
// flow caches the agent_end transcript snapshot. Agent-specific (not just
// .entire/tmp/) so other agents'
// integration tests and tooling don't shadow each other under the cache
// root.
const piHookCacheSubdir = "pi"

// resolveSessionDir returns the per-repo hook cache directory used by
// captureTranscript.
//
// This is intentionally distinct from PiAgent.GetSessionDir, which
// points at Pi's native session store (~/.pi/agent/sessions/...) so
// cold attach can resolve transcripts that were never hook-captured.
// The cache here is hook-internal and only reachable via Pi hooks
// firing; the framework records the cached path as SessionRef in
// checkpoint metadata, so subsequent operations on hooked sessions go
// through the recorded path rather than re-resolving via GetSessionDir.
//
// Outside a repository it reports false: there is no .entire to stage in,
// and the current directory is the user's, so nothing is written there.
func resolveSessionDir(ctx context.Context) (worktreeRoot string, ok bool) {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return "", false
	}
	return root, true
}

// sessionCacheDir is .entire/tmp/pi relative to the .entire root.
var sessionCacheDir = entiredir.MustName(paths.EntireTmpDir) + "/" + piHookCacheSubdir

func extractModelFromPiSessionFile(path string) string {
	if path == "" {
		return ""
	}
	data, err := agent.ReadTranscriptFile(path)
	if err != nil {
		return ""
	}
	model, err := (&PiAgent{}).ExtractModel(data)
	if err != nil {
		return ""
	}
	return model
}

// turnStartSessionRef is a turn start's SessionRef: the live Pi session file,
// so a mid-turn commit reads the turn as far as it has got. A pi-durable
// session database is captured as Pi JSONL instead (captureTranscript), since
// nothing downstream may read the database itself; a mid-turn commit then
// gets the transcript as of this turn's start, and turn end's finalize
// rewrites its checkpoint with the full turn. A file that exists but cannot be
// read is not recorded, since nothing has checked what it holds; it is not
// refused either. refused as captureTranscript.
func turnStartSessionRef(ctx context.Context, sessionID, sessionFile string) (ref string, refused bool) {
	if sessionFile == "" {
		return "", false
	}
	err := checkSessionFile(sessionFile)
	switch {
	case err == nil:
		return sessionFile, false
	case errors.Is(err, errSessionFileSQLite):
		return captureTranscript(ctx, sessionID, sessionFile)
	case isSessionFileRefusal(err):
		logSessionFileRefusal(ctx, sessionID, sessionFile, err)
		return "", true
	default:
		logging.Warn(ctx, "pi: session file unreadable at turn start",
			slog.String("session_id", sessionID), slog.String("err", err.Error()))
		return "", false
	}
}

// captureTranscript copies the Pi session file, as Pi JSONL (loadSessionFile:
// a pi-durable database is converted), to <repo>/.entire/tmp/pi/<id>.json so
// Entire has a stable transcript reference. Returns the path to the cached
// file, or "" if either input is missing or nothing was captured; refused
// reports that the file is not a Pi session Entire can read
// (isSessionFileRefusal). The pi/ namespace under .entire/tmp/ is
// intentional — see GetSessionDir / piHookCacheSubdir for the rationale.
func captureTranscript(ctx context.Context, sessionID, piSessionFile string) (ref string, refused bool) {
	if sessionID == "" || piSessionFile == "" {
		return "", false
	}
	// sessionID comes from the hook payload and is used to build dst below,
	// before the lifecycle dispatcher validates it. Validate here at the choke
	// point so an unsafe ID cannot write the transcript outside the cache
	// directory; "" signals no capture.
	if err := validation.ValidateSessionID(sessionID); err != nil {
		logging.Warn(ctx, "pi: refusing to capture transcript for unsafe session ID",
			slog.String("session_id", sessionID), slog.String("err", err.Error()))
		return "", false
	}
	// Read (and refuse) before resolving the repository, so whether a file is
	// refused does not depend on where the hook runs.
	data, err := loadSessionFile(ctx, sessionID, piSessionFile)
	if err != nil {
		if isSessionFileRefusal(err) {
			logSessionFileRefusal(ctx, sessionID, piSessionFile, err)
			return "", true
		}
		logging.Warn(ctx, "pi: capture transcript read failed",
			slog.String("src", piSessionFile), slog.String("err", err.Error()))
		return "", false
	}
	worktreeRoot, ok := resolveSessionDir(ctx)
	if !ok {
		return "", false
	}
	root, err := entiredir.OpenAt(worktreeRoot)
	if err != nil {
		return "", false
	}
	if err := osroot.MkdirAllNoSymlink(root, sessionCacheDir, 0o750); err != nil {
		logging.Debug(ctx, "pi: session cache mkdir", slog.String("err", err.Error()))
		return "", false
	}
	name := sessionCacheDir + "/" + sessionID + ".json"
	if err := entiredir.WriteFile(root, name, data, 0o600); err != nil {
		logging.Warn(ctx, "pi: capture transcript write failed",
			slog.String("dst", name), slog.String("err", err.Error()))
		return "", false
	}
	// Absolute on purpose: the framework records this as the session's
	// SessionRef, which travels into checkpoint metadata and back out to
	// callers that resolve it from anywhere in the repo.
	return filepath.Join(worktreeRoot, paths.EntireDir, filepath.FromSlash(name)), false
}

// logSessionFileRefusal logs why path is not used as sessionID's transcript.
func logSessionFileRefusal(ctx context.Context, sessionID, path string, reason error) {
	logging.Warn(ctx, "pi: refusing session file; continuing without a transcript",
		slog.String("session_id", sessionID),
		slog.String("path", path),
		slog.String("reason", reason.Error()))
}

// payloadSessionID is the session a payload names: its session_id, else the
// one in its session file's name (the extension sends only the file).
func payloadSessionID(payload piHookPayload) string {
	if payload.SessionID != "" {
		return payload.SessionID
	}
	return extractSessionIDFromPath(payload.SessionFile)
}

// HookSessionID returns the session a raw hook payload names: its
// session_id, else the one in its session file's name.
func (*PiAgent) HookSessionID(raw []byte) string {
	var payload piHookPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payloadSessionID(payload)
}

// extractSessionIDFromPath extracts the UUID from a Pi session filename.
// Pattern: <timestamp>_<uuid>.jsonl → returns <uuid>
// Falls back to the basename without extension if the pattern doesn't match.
func extractSessionIDFromPath(p string) string {
	if p == "" {
		return ""
	}
	base := filepath.Base(p)
	base = strings.TrimSuffix(base, ".jsonl")
	if i := strings.LastIndex(base, "_"); i >= 0 {
		return base[i+1:]
	}
	return base
}
