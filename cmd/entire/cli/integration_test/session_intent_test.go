//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	transcriptlib "github.com/entireio/cli/transcript"
	"github.com/stretchr/testify/require"
)

const (
	sessionIntentPostPrefix = "/api/v0/repos/placement-primary/session-intents/"
	sessionIntentListPath   = "/api/v0/repos/placement-primary/session-intents"
)

// sessionIntentServer is a fake core and its one cell, shaped like entire-api's
// session intent routes: POST sets, with a strict body; GET lists in pages.
type sessionIntentServer struct {
	*httptest.Server

	mu         sync.Mutex
	posts      []recordedIntentPost
	postStatus int
	listCode   int
	rows       []map[string]any
	pageSize   int
	// pages, when set, are served as is: page i+1 is at cursor "i". A cursor
	// in rejectCursors gets a 400 invalid cursor that many times.
	pages         [][]map[string]any
	rejectCursors map[string]int
	listCursors   []string
	onboarded     bool
	// accepted maps each Idempotency-Key a write succeeded under to its body.
	accepted map[string]string
	// onPost, when set, runs while a POST is being handled, before it is
	// answered: what a hook does while a send is in flight.
	onPost func()
}

type recordedIntentPost struct {
	Path string
	Key  string
	Body map[string]any
}

// sessionIntentBodyFields are the only fields entire-api accepts on a set.
var sessionIntentBodyFields = map[string]bool{"intent": true, "intent_at": true, "branch": true, "ended_at": true}

func newSessionIntentServer(t *testing.T) *sessionIntentServer {
	t.Helper()
	s := &sessionIntentServer{postStatus: http.StatusOK, listCode: http.StatusOK, onboarded: true, accepted: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		onboarded, postStatus, listCode, rows, pageSize, onPost := s.onboarded, s.postStatus, s.listCode, s.rows, s.pageSize, s.onPost
		s.mu.Unlock()
		if serveIntegrationCellCatalog(t, w, r, onboarded) {
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, sessionIntentPostPrefix):
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read POST body: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(data, &body); err != nil || body == nil {
				t.Errorf("POST body is not a JSON object: %q", data)
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			key := r.Header.Get("Idempotency-Key")
			if key == "" || len(key) > 255 {
				t.Errorf("entire-api needs an Idempotency-Key of 1 to 255 characters, got %q", key)
				http.Error(w, "missing idempotency key", http.StatusUnprocessableEntity)
				return
			}
			if status := checkSessionIntentBody(body); status != 0 {
				t.Errorf("entire-api would refuse this body (%d): %s", status, data)
				http.Error(w, "invalid body", status)
				return
			}
			canonical, err := json.Marshal(body)
			if err != nil {
				t.Errorf("marshal POST body: %v", err)
			}
			s.mu.Lock()
			s.posts = append(s.posts, recordedIntentPost{Path: r.URL.Path, Key: key, Body: body})
			prior, replay := s.accepted[key]
			if !replay && postStatus >= 200 && postStatus < 300 {
				s.accepted[key] = string(canonical)
			}
			s.mu.Unlock()
			if onPost != nil {
				onPost()
			}
			switch {
			case replay && prior != string(canonical):
				http.Error(w, `{"title":"idempotency key reused with a different body"}`, http.StatusConflict)
				return
			case replay:
				w.Header().Set("Idempotency-Replayed", "true")
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(postStatus)
			}
			_, _ = w.Write([]byte("{}")) //nolint:errcheck // test server
		case r.Method == http.MethodGet && r.URL.Path == sessionIntentListPath:
			if listCode != http.StatusOK {
				http.Error(w, `{"error":"not found"}`, listCode)
				return
			}
			cursor := r.URL.Query().Get("cursor")
			s.mu.Lock()
			s.listCursors = append(s.listCursors, cursor)
			pages, reject := s.pages, s.rejectCursors[cursor] > 0
			if reject {
				s.rejectCursors[cursor]--
			}
			s.mu.Unlock()
			switch {
			case reject:
				http.Error(w, `{"title":"invalid cursor"}`, http.StatusBadRequest)
			case pages != nil:
				writeTrailResumeIntegrationJSON(t, w, sessionIntentFixedPage(t, pages, cursor))
			default:
				writeTrailResumeIntegrationJSON(t, w, sessionIntentPage(t, rows, pageSize, cursor))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// checkSessionIntentBody returns the status entire-api answers a body it
// refuses with, or 0.
func checkSessionIntentBody(body map[string]any) int {
	for k := range body {
		if !sessionIntentBodyFields[k] {
			return http.StatusUnprocessableEntity
		}
	}
	intent, hasIntent := body["intent"].(string)
	_, hasIntentAt := body["intent_at"]
	_, hasBranch := body["branch"]
	switch {
	case hasIntent && (!hasIntentAt || intent == "" || len([]rune(intent)) > 200):
		return http.StatusUnprocessableEntity
	case hasBranch && !hasIntent:
		return http.StatusUnprocessableEntity
	}
	return 0
}

func sessionIntentPage(t *testing.T, rows []map[string]any, pageSize int, cursor string) map[string]any {
	t.Helper()
	if rows == nil {
		rows = []map[string]any{}
	}
	if pageSize <= 0 {
		return map[string]any{"session_intents": rows}
	}
	start := 0
	if cursor != "" {
		var err error
		start, err = strconv.Atoi(cursor)
		require.NoError(t, err, "cursor %q", cursor)
	}
	end := min(start+pageSize, len(rows))
	page := map[string]any{"session_intents": rows[start:end]}
	if end < len(rows) {
		page["next_cursor"] = strconv.Itoa(end)
	}
	return page
}

func sessionIntentFixedPage(t *testing.T, pages [][]map[string]any, cursor string) map[string]any {
	t.Helper()
	i := 0
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		require.NoError(t, err, "cursor %q", cursor)
		i = n + 1
	}
	require.Less(t, i, len(pages), "no page at cursor %q", cursor)
	page := map[string]any{"session_intents": pages[i]}
	if i+1 < len(pages) {
		page["next_cursor"] = strconv.Itoa(i)
	}
	return page
}

func (s *sessionIntentServer) listCursorsSeen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.listCursors...)
}

func (s *sessionIntentServer) recordedPosts() []recordedIntentPost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedIntentPost(nil), s.posts...)
}

func (s *sessionIntentServer) set(fn func(*sessionIntentServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// newSessionIntentEnv is a repo on a feature branch with origin
// entireio/cli, logged in to a fake core, with session intent on (the
// default). Every API URL, including ENTIRE_API_BASE_URL, names the fake
// server, so a sender the hooks start detached reaches nothing else: it is
// refused there before any request, because it runs without
// --insecure-http-auth.
func newSessionIntentEnv(t *testing.T) (*TestEnv, *sessionIntentServer) {
	t.Helper()
	return newSessionIntentEnvWithOrigin(t, "https://github.com/entireio/cli.git")
}

// newSessionIntentEnvWithOrigin is newSessionIntentEnv with another origin,
// or none when originURL is empty.
func newSessionIntentEnvWithOrigin(t *testing.T, originURL string) (*TestEnv, *sessionIntentServer) {
	t.Helper()
	env := NewFeatureBranchEnv(t)
	if originURL != "" {
		addTrailResumeIntegrationOrigin(t, env, originURL)
	}
	server := newSessionIntentServer(t)
	configureTrailResumeIntegrationAuth(t, env, server.URL)
	trackDetachedChildren(t, env)
	return env, server
}

func intentEchoCommand(intent string) string {
	return `echo "Entire-Session-Intent: ` + intent + `"`
}

func claudeSessionIntentInput(sessionID, command string) []byte {
	data, err := json.Marshal(map[string]any{
		"session_id": sessionID, "tool_name": "Bash", "tool_use_id": "toolu_1",
		"tool_input": map[string]any{"command": command},
	})
	if err != nil {
		panic(err)
	}
	return data
}

func runClaudeSessionIntentHook(t *testing.T, env *TestEnv, sessionID, command string) {
	t.Helper()
	out := env.newHookRunner().runAgentHookWithOutput(agentClaudeCode, "session-intent", claudeSessionIntentInput(sessionID, command))
	require.NoError(t, out.Err, "stdout: %s\nstderr: %s", out.Stdout, out.Stderr)
}

func sessionIntentState(t *testing.T, env *TestEnv, sessionID string) *session.IntentState {
	t.Helper()
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	return state.SessionIntent
}

func startClaudeSession(t *testing.T, env *TestEnv) string {
	t.Helper()
	sess := env.NewSession()
	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "make the button red"))
	return sess.ID
}

// The hook records the redacted intent in session state, never the secret,
// and an echo of the same intent changes nothing.
func TestSessionIntent_ClaudeEchoRecordsRedactedIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)

	const token = "ghp_1234567890abcdefghijklmnopqrstuvwxABCD"
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("rotate the deploy key "+token))

	si := sessionIntentState(t, env, sessionID)
	require.NotNil(t, si, "the hook recorded no intent")
	require.NotContains(t, si.Text, token)
	require.Contains(t, si.Text, "rotate the deploy key")
	require.False(t, si.SetAt.IsZero())
	raw, err := os.ReadFile(filepath.Join(env.RepoDir, ".git", "entire-sessions", sessionID+".json"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), token, "the secret must not reach session state")

	firstSetAt := si.SetAt
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("rotate the deploy key "+token))
	require.Equal(t, firstSetAt, sessionIntentState(t, env, sessionID).SetAt, "the same intent again must change nothing")

	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("rotate the deploy key and the CI secret"))
	require.Equal(t, "rotate the deploy key and the CI secret", sessionIntentState(t, env, sessionID).Text)
}

// The privacy filter shells out and can take seconds, and Codex waits for its
// tool hook, so the hook redacts with the in-process rules only and the
// detached sender applies the privacy filter's spans before sending. The stub
// is slower than the sender's network deadline, which must not cover it.
func TestSessionIntent_PrivacyFilterRunsInSenderNotHook(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	marker := filepath.Join(t.TempDir(), "opf-ran")
	// "Alice" is characters 10 to 15 of the intent below; no regex rule
	// catches it, so only the filter's span can redact it.
	stub := "#!/bin/sh\ntouch " + marker + "\ncat >/dev/null\nsleep 16\n" +
		`printf '{"detected_spans":[{"label":"private_person","start":10,"end":15}]}'` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, ".entire", "opf"), []byte(stub), 0o755))
	env.WriteFile(".entire/settings.local.json",
		`{"redaction":{"openai_privacy_filter":{"enabled":true,"prompt_default":"always",`+
			`"categories":{"private_person":true},"command":"./.entire/opf"}}}`)
	sessionID := startClaudeSession(t, env)

	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("pair with Alice on the deploy key"))
	require.NoFileExists(t, marker, "the hook must not run the privacy filter")
	require.Equal(t, "pair with Alice on the deploy key", sessionIntentState(t, env, sessionID).Text)

	runSender(t, env, sessionID)
	require.FileExists(t, marker, "the sender must run the privacy filter")
	posts := server.recordedPosts()
	require.Len(t, posts, 1)
	sent := bodyString(t, posts[0].Body, "intent")
	require.NotContains(t, sent, "Alice", "the filter's span must be redacted from what is sent")
	require.Contains(t, sent, "pair with")
	require.Equal(t, "pair with Alice on the deploy key", sessionIntentState(t, env, sessionID).SentText)
}

// When the privacy filter fails, the sender posts nothing and keeps the
// intent pending, rather than sending text only the regex rules redacted.
func TestSessionIntent_PrivacyFilterFailureHoldsIntent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	opf := filepath.Join(env.RepoDir, ".entire", "opf")
	require.NoError(t, os.WriteFile(opf, []byte("#!/bin/sh\ncat >/dev/null\nexit 1\n"), 0o755))
	env.WriteFile(".entire/settings.local.json",
		`{"redaction":{"openai_privacy_filter":{"enabled":true,"prompt_default":"always",`+
			`"categories":{"private_person":true},"command":"./.entire/opf"}}}`)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("pair with Alice on the deploy key"))

	out, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
	require.Error(t, err, "a failed privacy filter must fail the send, output: %s", out)
	require.Empty(t, server.recordedPosts(), "nothing may be sent without the privacy filter")
	si := sessionIntentState(t, env, sessionID)
	require.Equal(t, "pair with Alice on the deploy key", si.Text)
	require.True(t, si.Pending(), "the intent must stay pending for the next sender")

	stub := "#!/bin/sh\ncat >/dev/null\n" +
		`printf '{"detected_spans":[{"label":"private_person","start":10,"end":15}]}'` + "\n"
	require.NoError(t, os.WriteFile(opf, []byte(stub), 0o755))
	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 1)
	require.NotContains(t, bodyString(t, posts[0].Body, "intent"), "Alice")
}

// Nothing is recorded when the setting is off, in a review session, for a
// subagent's echo, for a chained echo, or when redaction cannot be set up.
func TestSessionIntent_HookRecordsNothing(t *testing.T) {
	t.Parallel()

	t.Run("setting off", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		env.PatchSettings(map[string]any{"disable_session_intent": true})
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		require.Nil(t, sessionIntentState(t, env, sessionID))
	})

	t.Run("user settings off for this repository", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		// The opt-out lives only in the user settings file, keyed by the
		// repository's origin, so it reaches a worktree with no local file.
		userSettings, err := json.Marshal(map[string]any{
			"repos": map[string]any{"gh/entireio/cli": map[string]any{"disable_session_intent": true}},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, ".entire-test-config", "settings.json"), userSettings, 0o600))
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		require.Nil(t, sessionIntentState(t, env, sessionID))
	})

	t.Run("review session", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		state, err := env.GetSessionState(sessionID)
		require.NoError(t, err)
		state.Kind = session.KindAgentReview
		require.NoError(t, env.WriteSessionState(sessionID, state))
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		require.Nil(t, sessionIntentState(t, env, sessionID))
	})

	t.Run("subagent echo", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		input, err := json.Marshal(map[string]any{
			"session_id": sessionID, "agent_id": "a1", "agent_type": "Explore", "tool_name": "Bash",
			"tool_input": map[string]any{"command": intentEchoCommand("not mine")},
		})
		require.NoError(t, err)
		out := env.newHookRunner().runAgentHookWithOutput(agentClaudeCode, "session-intent", input)
		require.NoError(t, out.Err)
		require.Nil(t, sessionIntentState(t, env, sessionID))
	})

	t.Run("chained echo", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it")+" && git status")
		require.Nil(t, sessionIntentState(t, env, sessionID))
	})

	t.Run("redaction cannot be set up", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		env.PatchSettings(map[string]any{
			"redaction": map[string]any{
				"betterleaks": map[string]any{"enabled": false},
				"goredact":    map[string]any{"enabled": false},
			},
		})
		// The hook may refuse outright on these settings; either way nothing
		// is recorded.
		_ = env.newHookRunner().runAgentHookWithOutput(agentClaudeCode, "session-intent", claudeSessionIntentInput(sessionID, intentEchoCommand("ship it")))
		require.Nil(t, sessionIntentState(t, env, sessionID))
	})
}

// writeAgentState writes a minimal session state for an agent whose turn hooks
// these tests do not drive.
func writeAgentState(t *testing.T, env *TestEnv, sessionID, agentType string) {
	t.Helper()
	statePath := filepath.Join(env.RepoDir, ".git", "entire-sessions", sessionID+".json")
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
	data, err := json.Marshal(map[string]any{
		"session_id": sessionID, "agent_type": agentType, "base_commit": env.GetHeadHash(),
		"started_at": time.Now().Format(time.RFC3339Nano), "branch": "feature",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(statePath, data, 0o600))
}

// Codex, OpenCode and Pi reach the same recording through their own hooks.
func TestSessionIntent_OtherAgentsRecordIntent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		agentName, agentType, hook, sessionID string
		payload                               func(sessionID string) map[string]any
	}{
		{"codex", "Codex", "post-tool-use", "codex-session-1", func(id string) map[string]any {
			return map[string]any{"session_id": id, "turn_id": "t", "cwd": "", "tool_name": "Bash", "tool_use_id": "c1",
				"tool_input": map[string]any{"command": intentEchoCommand("ship it")}, "tool_response": ""}
		}},
		{"opencode", "OpenCode", "session-intent", "ses_opencode1", func(id string) map[string]any {
			return map[string]any{"session_id": id, "command": intentEchoCommand("ship it")}
		}},
		{"pi", "Pi", "session_intent", "pi-session-1", func(id string) map[string]any {
			return map[string]any{"type": "session_intent", "session_id": id, "command": intentEchoCommand("ship it")}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.agentName, func(t *testing.T) {
			t.Parallel()
			env, _ := newSessionIntentEnv(t)
			writeAgentState(t, env, tc.sessionID, tc.agentType)
			input, err := json.Marshal(tc.payload(tc.sessionID))
			require.NoError(t, err)
			out := env.newHookRunner().runAgentHookWithOutput(tc.agentName, tc.hook, input)
			require.NoError(t, out.Err, "stderr: %s", out.Stderr)
			si := sessionIntentState(t, env, tc.sessionID)
			require.NotNil(t, si)
			require.Equal(t, "ship it", si.Text)
		})
	}
}

func runSender(t *testing.T, env *TestEnv, sessionID string) {
	t.Helper()
	out, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
	require.NoError(t, err, "output: %s", out)
}

// The sender POSTs the intent to the repo's cell under the agent's registry
// name and the agent's own session ID, then records it as sent; with nothing
// due it sends nothing.
func TestSessionIntent_SenderSendsIntent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship the intent sender"))

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 1)
	require.Equal(t, sessionIntentPostPrefix+"claude-code/"+sessionID, posts[0].Path)
	require.Equal(t, "ship the intent sender", posts[0].Body["intent"])
	require.Equal(t, "feature/test-branch", posts[0].Body["branch"])
	require.NotContains(t, posts[0].Body, "ended_at")
	require.NotEmpty(t, posts[0].Key)
	rawIntentAt, ok := posts[0].Body["intent_at"].(string)
	require.True(t, ok, "intent_at is a string")
	intentAt, err := time.Parse(time.RFC3339Nano, rawIntentAt)
	require.NoError(t, err)

	si := sessionIntentState(t, env, sessionID)
	require.Equal(t, si.Text, si.SentText)
	require.True(t, si.SetAt.Equal(intentAt), "intent_at is when the intent was set")
	require.NotNil(t, si.SeenAt)

	runSender(t, env, sessionID)
	require.Len(t, server.recordedPosts(), 1, "nothing was due, so nothing is sent")
}

// A failed send leaves the intent pending, and the turn end starts a sender
// for it; once sent, a turn end starts none.
func TestSessionIntent_TurnEndResendsFailedIntent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sess := env.NewSession()
	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "make the button red"))
	runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("ship it"))

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusInternalServerError })
	_, err := env.RunCLIWithError("__send_session_intent", sess.ID, "--insecure-http-auth")
	require.Error(t, err, "a failed send exits non-zero")
	si := sessionIntentState(t, env, sess.ID)
	require.Empty(t, si.SentText, "a failed send is not recorded as sent")

	ageSpawn(t, env, sess.ID)
	sess.CreateTranscript("make the button red", nil)
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	require.True(t, spawnedRecently(t, env, sess.ID), "the turn end must start a sender for the failed intent")

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })
	runSender(t, env, sess.ID)
	require.Equal(t, "ship it", sessionIntentState(t, env, sess.ID).SentText)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, posts[0].Body, posts[1].Body, "a retry resends the same body")
	require.Equal(t, posts[0].Key, posts[1].Key, "a retry resends the same Idempotency-Key")

	runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("ship it and the docs"))
	runSender(t, env, sess.ID)
	posts = server.recordedPosts()
	require.Len(t, posts, 3)
	require.NotEqual(t, posts[1].Key, posts[2].Key, "a new write gets a new Idempotency-Key")

	ageSpawn(t, env, sess.ID)
	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "and the link"))
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	require.False(t, spawnedRecently(t, env, sess.ID), "nothing is due, so no sender starts")
}

// "Still here" goes out once the last successful send is over 15 minutes old.
func TestSessionIntent_TurnStartSendsStillHere(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)

	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	old := time.Now().Add(-20 * time.Minute)
	state.SessionIntent.SeenAt = &old
	state.SessionIntent.SpawnedAt = &old
	require.NoError(t, env.WriteSessionState(sessionID, state))

	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sessionID, "next"))
	require.True(t, spawnedRecently(t, env, sessionID), "a stale session must send still-here")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Empty(t, posts[1].Body, "still-here is an empty body")
	require.NotEqual(t, posts[0].Key, posts[1].Key, "each still-here is a new write")
}

// Session end marks a sent intent ended, and the sender reports it once. A
// session that never sent an intent sends nothing.
func TestSessionIntent_SessionEndSendsEnded(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)

	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	endedAt := sessionIntentState(t, env, sessionID).EndedAt
	require.NotNil(t, endedAt)

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body), "ended sends ended_at alone")
	sentEnd, err := time.Parse(time.RFC3339Nano, bodyString(t, posts[1].Body, "ended_at"))
	require.NoError(t, err)
	require.True(t, endedAt.Equal(sentEnd))
	require.True(t, sessionIntentState(t, env, sessionID).EndedSent)

	runSender(t, env, sessionID)
	require.Len(t, server.recordedPosts(), 2, "ended is reported once")
}

func runPiHook(t *testing.T, env *TestEnv, hook string, payload map[string]any) {
	t.Helper()
	input, err := json.Marshal(payload)
	require.NoError(t, err)
	out := env.newHookRunner().runAgentHookWithOutput("pi", hook, input)
	require.NoError(t, out.Err, "stdout: %s\nstderr: %s", out.Stdout, out.Stderr)
}

// Pi has no session-end hook Entire acts on, so its session_shutdown ends the
// intent alone: the sender reports the end, and the session phase is left for
// the turn hooks. A reload keeps the same session, so it ends nothing.
func TestSessionIntent_PiShutdownEndsIntent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	const sessionID = "pi-session-1"
	sessionFile := filepath.Join(t.TempDir(), "2026-12-11_"+sessionID+".jsonl")
	writeAgentState(t, env, sessionID, "Pi")
	runPiHook(t, env, "session_intent", map[string]any{
		"type": "session_intent", "session_file": sessionFile, "command": intentEchoCommand("ship it"),
	})
	runSender(t, env, sessionID)
	require.Len(t, server.recordedPosts(), 1)
	before, err := env.GetSessionState(sessionID)
	require.NoError(t, err)

	runPiHook(t, env, "session_shutdown", map[string]any{
		"type": "session_shutdown", "session_file": sessionFile, "reason": "reload",
	})
	require.Nil(t, sessionIntentState(t, env, sessionID).EndedAt, "a reload keeps the session")

	ageSpawn(t, env, sessionID)
	runPiHook(t, env, "session_shutdown", map[string]any{
		"type": "session_shutdown", "session_file": sessionFile, "reason": "quit",
	})
	after, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.NotNil(t, after.SessionIntent.EndedAt, "quitting Pi ends the intent")
	require.True(t, spawnedRecently(t, env, sessionID), "the end starts a sender")
	require.Equal(t, before.Phase, after.Phase, "session_shutdown must not end the session itself")
	require.Nil(t, after.EndedAt, "session_shutdown must not end the session itself")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, sessionIntentPostPrefix+"pi/"+sessionID, posts[1].Path)
	require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body))
}

// `entire session stop` ends a sent intent and starts a sender, which reports
// the end once, as a session-end hook would.
func TestSessionIntent_SessionStopSendsEnded(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)

	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)
	ageSpawn(t, env, sessionID)

	out, err := env.RunCLIWithError("session", "stop", sessionID, "--force")
	require.NoError(t, err, "output: %s", out)
	si := sessionIntentState(t, env, sessionID)
	require.NotNil(t, si.EndedAt, "stopping the session ends its intent")
	require.True(t, spawnedRecently(t, env, sessionID), "stopping the session starts a sender")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body), "ended sends ended_at alone")
	require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
}

// No hook runs for an ended session again, so an end that failed to send is
// retried from the start of a later session in the same repository, under the
// failed attempt's Idempotency-Key. The session changes no files, so only the
// unsent end keeps its state from being cleared as orphaned.
func TestSessionIntent_LaterSessionStartResendsFailedEnd(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sess := env.NewSession()
	sessionID := sess.ID
	require.NoError(t, env.SimulateUserPromptSubmitWithTranscriptPath(sessionID, sess.TranscriptPath))
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusGatewayTimeout })
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	_, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
	require.Error(t, err, "the end send fails")
	require.False(t, sessionIntentState(t, env, sessionID).EndedSent)

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })
	ageSpawn(t, env, sessionID)
	out := env.SimulateSessionStartWithOutput(env.NewSession().ID)
	require.NoError(t, out.Err, "stdout: %s\nstderr: %s", out.Stdout, out.Stderr)
	require.True(t, spawnedRecently(t, env, sessionID), "a later session start must start a sender for the failed end")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 3)
	require.Equal(t, []string{"ended_at"}, bodyKeys(posts[2].Body))
	require.Equal(t, posts[1].Key, posts[2].Key, "the retry resends the end under its key")
	require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
}

// A session can end while its first send is still in flight, or after it
// failed. The end is kept either way: the next send carries the intent and
// the end together, so the row the server may hold does not stay listed.
func TestSessionIntent_SessionEndBeforeFirstSendIsKept(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	endedAt := sessionIntentState(t, env, sessionID).EndedAt
	require.NotNil(t, endedAt, "the end of a session whose intent is not sent yet must be kept")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 1)
	require.Equal(t, []string{"branch", "ended_at", "intent", "intent_at"}, bodyKeys(posts[0].Body))
	si := sessionIntentState(t, env, sessionID)
	require.True(t, si.EndedSent)
	require.Equal(t, "ship it", si.SentText)
}

func optOutOfSessionIntent(t *testing.T, env *TestEnv) {
	t.Helper()
	out, err := env.RunCLIWithError("configure", "--local", "--session-intent=false")
	require.NoError(t, err, "output: %s", out)
}

// Opting out leaves an intent already sent listed, but a session that then
// ends still reports the end, so the list does not keep showing it for a day.
// Nothing else goes out once opted out: no new intent, no "still here", and
// no end for an intent entire-api never had.
func TestSessionIntent_OptOutStillReportsSessionEnd(t *testing.T) {
	t.Parallel()

	t.Run("sent intent", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		runSender(t, env, sessionID)
		optOutOfSessionIntent(t, env)
		ageSpawn(t, env, sessionID)

		require.NoError(t, env.SimulateSessionEnd(sessionID))
		endedAt := sessionIntentState(t, env, sessionID).EndedAt
		require.NotNil(t, endedAt, "the end of a session whose intent was sent must be kept")
		require.True(t, spawnedRecently(t, env, sessionID), "session end must start a sender for the end")

		runSender(t, env, sessionID)
		posts := server.recordedPosts()
		require.Len(t, posts, 2)
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body), "only the end goes out")
		sentEnd, err := time.Parse(time.RFC3339Nano, bodyString(t, posts[1].Body, "ended_at"))
		require.NoError(t, err)
		require.True(t, endedAt.Equal(sentEnd))
		require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
	})

	t.Run("newer intent pending", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		runSender(t, env, sessionID)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it and the docs"))
		optOutOfSessionIntent(t, env)

		require.NoError(t, env.SimulateSessionEnd(sessionID))
		runSender(t, env, sessionID)
		posts := server.recordedPosts()
		require.Len(t, posts, 2)
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body), "the newer intent is not sent after opting out")
		require.Equal(t, "ship it", sessionIntentState(t, env, sessionID).SentText)
	})

	// The person opts out and the session ends while the first send is in
	// flight. entire-api accepts it, so its end must still go out.
	t.Run("send in flight", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		var optOutOut string
		var optOutErr, endErr error
		server.set(func(s *sessionIntentServer) {
			s.onPost = func() {
				server.set(func(s *sessionIntentServer) { s.onPost = nil })
				optOutOut, optOutErr = env.RunCLIWithError("configure", "--local", "--session-intent=false")
				endErr = env.SimulateSessionEnd(sessionID)
			}
		})
		runSender(t, env, sessionID)
		require.NoError(t, optOutErr, "output: %s", optOutOut)
		require.NoError(t, endErr)
		si := sessionIntentState(t, env, sessionID)
		require.Equal(t, "ship it", si.SentText)
		require.NotNil(t, si.EndedAt, "an end during the send must be kept")

		runSender(t, env, sessionID)
		posts := server.recordedPosts()
		require.Len(t, posts, 2)
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body))
		require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
	})

	// The first send may have landed even though no answer came back, so its
	// end still goes out.
	t.Run("send unanswered", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusGatewayTimeout })
		_, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
		require.Error(t, err)
		server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })
		optOutOfSessionIntent(t, env)

		require.NoError(t, env.SimulateSessionEnd(sessionID))
		require.NotNil(t, sessionIntentState(t, env, sessionID).EndedAt)
		runSender(t, env, sessionID)
		posts := server.recordedPosts()
		require.Len(t, posts, 2)
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body), "only the end goes out, never the intent")
	})

	// A failed end send must not erase that entire-api may hold the intent:
	// another sender already queued still sends the end.
	t.Run("end send fails", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusGatewayTimeout })
		_, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
		require.Error(t, err)
		optOutOfSessionIntent(t, env)
		require.NoError(t, env.SimulateSessionEnd(sessionID))
		_, err = env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
		require.Error(t, err, "the end send fails too")

		server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })
		runSender(t, env, sessionID)
		posts := server.recordedPosts()
		require.Len(t, posts, 3, "the next sender retries the end")
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[2].Body))
		require.Equal(t, posts[1].Key, posts[2].Key, "the retry resends the end under its key")
		require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
	})

	t.Run("intent never sent", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		optOutOfSessionIntent(t, env)

		require.NoError(t, env.SimulateSessionEnd(sessionID))
		require.Nil(t, sessionIntentState(t, env, sessionID).EndedAt, "no end for an intent entire-api never had")
		runSender(t, env, sessionID)
		require.Empty(t, server.recordedPosts())
	})

	t.Run("no still here", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		runSender(t, env, sessionID)
		optOutOfSessionIntent(t, env)

		state, err := env.GetSessionState(sessionID)
		require.NoError(t, err)
		old := time.Now().Add(-20 * time.Minute)
		state.SessionIntent.SeenAt = &old
		state.SessionIntent.SpawnedAt = &old
		require.NoError(t, env.WriteSessionState(sessionID, state))

		require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sessionID, "next"))
		require.False(t, spawnedRecently(t, env, sessionID), "an opted-out session says no still here")
		runSender(t, env, sessionID)
		require.Len(t, server.recordedPosts(), 1)
	})
}

// Turning Entire off in the repository is an opt-out too. `entire session
// stop` runs no hook, so it must not post an intent whose send failed or never
// happened; only the end of an intent Entire may hold goes out.
func TestSessionIntent_DisableIsAnOptOut(t *testing.T) {
	t.Parallel()

	disableAndStop := func(t *testing.T, env *TestEnv, sessionID string) {
		t.Helper()
		out, err := env.RunCLIWithError("disable")
		require.NoError(t, err, "output: %s", out)
		out, err = env.RunCLIWithError("session", "stop", sessionID, "--force")
		require.NoError(t, err, "output: %s", out)
	}

	t.Run("send failed", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
		server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusGatewayTimeout })
		_, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
		require.Error(t, err, "the intent send fails")
		server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })

		disableAndStop(t, env, sessionID)
		runSender(t, env, sessionID)
		posts := server.recordedPosts()
		require.Len(t, posts, 2)
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body), "only the end goes out after disable")
	})

	t.Run("intent never sent", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))

		disableAndStop(t, env, sessionID)
		runSender(t, env, sessionID)
		require.Empty(t, server.recordedPosts(), "nothing goes out for an intent Entire never had")
	})
}

// Session state is shared by every worktree of a repository, but the opt-out
// and privacy rules a session's intent was promised live in its own worktree.
// A later session in another worktree, where intent is on, retries the end of
// a session that opted out, and must send only that end.
func TestSessionIntent_OtherWorktreeSendsOnlyTheEnd(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	other := worktreeEnv(t, env, "other")
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship X"))
	runSender(t, env, sessionID)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship Y"))
	optOutOfSessionIntent(t, env)

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusGatewayTimeout })
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	_, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
	require.Error(t, err, "the end send fails")
	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })

	ageSpawn(t, env, sessionID)
	otherID := other.NewSession().ID
	require.NotEqual(t, sessionID, otherID)
	out := other.SimulateSessionStartWithOutput(otherID)
	require.NoError(t, out.Err, "stdout: %s\nstderr: %s", out.Stdout, out.Stderr)
	require.True(t, spawnedRecently(t, env, sessionID), "the other worktree's session start retries the end")

	runSender(t, other, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 3)
	require.Equal(t, []string{"ended_at"}, bodyKeys(posts[2].Body), "another worktree sends only the end")
	for _, p := range posts {
		require.NotEqual(t, "ship Y", p.Body["intent"], "the intent stated after the opt-out never goes out")
	}
	require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
}

// An opt-out that lands while a sender waits its turn, or while it runs the
// privacy filter, holds back what that sender was about to send: a new intent
// or a "still here". The end of an intent entire-api may hold still goes out.
func TestSessionIntent_OptOutDuringSendIsHonored(t *testing.T) {
	t.Parallel()

	t.Run("during the lock wait", func(t *testing.T) {
		t.Parallel()
		env, server, sessionID := sendWhileSecondSenderWaits(t, func(env *TestEnv, sessionID string) {
			restateSessionIntent(t, env, sessionID, "ship C")
			optOutOfSessionIntent(t, env)
		})
		posts := server.recordedPosts()
		require.Len(t, posts, 2, "the waiting sender must not send after the opt-out")
		for _, p := range posts {
			require.NotEqual(t, "ship C", p.Body["intent"])
		}
		si := sessionIntentState(t, env, sessionID)
		require.Equal(t, "ship C", si.Text)
		require.True(t, si.Pending(), "the held back intent stays pending")
	})

	t.Run("session ends during the lock wait", func(t *testing.T) {
		t.Parallel()
		env, server, sessionID := sendWhileSecondSenderWaits(t, func(env *TestEnv, sessionID string) {
			restateSessionIntent(t, env, sessionID, "ship C")
			optOutOfSessionIntent(t, env)
			require.NoError(t, env.SimulateSessionEnd(sessionID))
		})
		posts := server.recordedPosts()
		require.Len(t, posts, 3)
		require.Equal(t, []string{"ended_at"}, bodyKeys(posts[2].Body), "only the end goes out after the opt-out")
		si := sessionIntentState(t, env, sessionID)
		require.True(t, si.EndedSent)
		require.Equal(t, "ship B", si.SentText)
	})

	t.Run("during the privacy filter", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		marker := filepath.Join(t.TempDir(), "opf-ran")
		stub := "#!/bin/sh\ntouch " + marker + "\ncat >/dev/null\nsleep 5\n" +
			`printf '{"detected_spans":[{"label":"private_person","start":10,"end":15}]}'` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, ".entire", "opf"), []byte(stub), 0o755))
		env.WriteFile(".entire/settings.local.json",
			`{"redaction":{"openai_privacy_filter":{"enabled":true,"prompt_default":"always",`+
				`"categories":{"private_person":true},"command":"./.entire/opf"}}}`)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("pair with Alice on the deploy key"))

		errs := make(chan error, 1)
		go func() { errs <- runSenderErr(env, sessionID) }()
		waitUntil(t, "the sender never ran the privacy filter", fileExists(marker))
		optOutOfSessionIntent(t, env)
		requirePrivacyFilterKept(t, env)
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(time.Minute):
			t.Fatal("the sender never finished")
		}

		require.Empty(t, server.recordedPosts(), "nothing may be sent after the opt-out")
		si := sessionIntentState(t, env, sessionID)
		require.Equal(t, "pair with Alice on the deploy key", si.Text)
		require.True(t, si.Pending(), "the held back intent stays pending")
	})
}

// A sender settles its body under the session's state lock, which a
// condensation can hold for tens of seconds at session end. An opt-out that
// lands while the sender waits for that lock holds back the new intent.
func TestSessionIntent_OptOutWhileWaitingForStateLockIsHonored(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)
	// The sender runs the privacy filter after it read the setting and before
	// it waits for the state lock, so the filter's marker shows it saw intent on.
	marker := usePrivacyFilterMarker(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it and the docs"))

	release, err := flock.Acquire(filepath.Join(env.RepoDir, ".git", strategy.SessionLockDirName, sessionID+".lock"))
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	errs := make(chan error, 1)
	go func() { errs <- runSenderErr(env, sessionID) }()
	waitUntil(t, "the sender never ran the privacy filter", fileExists(marker))
	optOutOfSessionIntent(t, env)
	requirePrivacyFilterKept(t, env)
	release()
	released = true
	select {
	case err := <-errs:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("the sender never finished")
	}

	require.Len(t, server.recordedPosts(), 1, "nothing may be sent after the opt-out")
	si := sessionIntentState(t, env, sessionID)
	require.Equal(t, "ship it and the docs", si.Text)
	require.True(t, si.Pending(), "the held back intent stays pending")
	require.Nil(t, si.Attempt, "no attempt is saved for a body that is not sent")
}

// A session end starts the end's sender before it condenses, and condensation
// holds the session's state lock for tens of seconds, longer than the sender's
// network deadline. The sender waits for the lock outside that deadline and
// still posts once the lock is free.
func TestSessionIntent_SenderOutwaitsAHeldStateLock(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	marker := usePrivacyFilterMarker(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))

	release, err := flock.Acquire(filepath.Join(env.RepoDir, ".git", strategy.SessionLockDirName, sessionID+".lock"))
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	errs := make(chan error, 1)
	go func() { errs <- runSenderErr(env, sessionID) }()
	// The filter runs before the sender waits for the state lock.
	waitUntil(t, "the sender never ran the privacy filter", fileExists(marker))
	// Held past the sender's 15 second network deadline, as a condensation holds it.
	time.Sleep(20 * time.Second)
	release()
	released = true
	select {
	case err := <-errs:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("the sender never finished")
	}

	posts := server.recordedPosts()
	require.Len(t, posts, 1, "the sender posts once the lock is free")
	require.Equal(t, "ship it", bodyString(t, posts[0].Body, "intent"))
	si := sessionIntentState(t, env, sessionID)
	require.Equal(t, "ship it", si.SentText)
	require.Nil(t, si.Attempt, "the sent attempt is settled")
}

// usePrivacyFilterMarker configures a privacy filter stub that redacts nothing
// and touches the returned marker each time a sender runs it.
func usePrivacyFilterMarker(t *testing.T, env *TestEnv) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "opf-ran")
	stub := "#!/bin/sh\ntouch " + marker + "\ncat >/dev/null\n" + `printf '{"detected_spans":[]}'` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, ".entire", "opf"), []byte(stub), 0o755))
	env.WriteFile(".entire/settings.local.json",
		`{"redaction":{"openai_privacy_filter":{"enabled":true,"prompt_default":"always",`+
			`"categories":{"private_person":true},"command":"./.entire/opf"}}}`)
	return marker
}

// requirePrivacyFilterKept checks that a local opt-out kept the privacy
// filter's settings beside it.
func requirePrivacyFilterKept(t *testing.T, env *TestEnv) {
	t.Helper()
	local, err := os.ReadFile(filepath.Join(env.RepoDir, ".entire", "settings.local.json"))
	require.NoError(t, err)
	require.Contains(t, string(local), "openai_privacy_filter", "the opt-out must keep the filter's settings")
}

// waitUntil polls done until it reports true, failing after 30 seconds.
func waitUntil(t *testing.T, failure string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		require.True(t, time.Now().Before(deadline), failure)
		time.Sleep(50 * time.Millisecond)
	}
}

func fileExists(path string) func() bool {
	return func() bool {
		_, err := os.Stat(path)
		return err == nil
	}
}

// sendWhileSecondSenderWaits sends "ship A", then holds the send of "ship B"
// in flight while a second sender starts and waits its turn, and runs during
// before letting both finish. It returns once both senders have exited.
func sendWhileSecondSenderWaits(t *testing.T, during func(env *TestEnv, sessionID string)) (*TestEnv, *sessionIntentServer, string) {
	t.Helper()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship A"))
	runSender(t, env, sessionID)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship B"))

	held, release := make(chan struct{}), make(chan struct{})
	var holdOnce sync.Once
	server.set(func(s *sessionIntentServer) {
		s.onPost = func() {
			holdOnce.Do(func() {
				close(held)
				select {
				case <-release:
				case <-time.After(time.Minute):
				}
			})
		}
	})

	errs := make(chan error, 2)
	go func() { errs <- runSenderErr(env, sessionID) }()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		close(release)
		t.Fatal("the first sender never posted")
	}
	// Only the second sender logs at debug, so its line in the log shows it
	// is waiting for the first one's lock, with the setting still on, when
	// during runs.
	go func() { errs <- runSenderErr(env, sessionID, logging.LogLevelEnvVar+"=debug") }()
	logPath := filepath.Join(env.RepoDir, ".entire", "logs", "entire.log")
	waitUntil(t, "the second sender never waited for its turn", func() bool {
		data, err := os.ReadFile(logPath)
		return err == nil && strings.Contains(string(data), "session intent sender waiting for its turn")
	})
	during(env, sessionID)
	close(release)
	for range 2 {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(3 * time.Minute):
			t.Fatal("a sender never finished")
		}
	}
	return env, server, sessionID
}

// restateSessionIntent records a new intent the way the hook would, without
// starting a sender.
func restateSessionIntent(t *testing.T, env *TestEnv, sessionID, text string) {
	t.Helper()
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.NotNil(t, state.SessionIntent)
	state.SessionIntent.Text = text
	state.SessionIntent.SetAt = time.Now()
	require.NoError(t, env.WriteSessionState(sessionID, state))
}

// runSenderErr runs the sender with extraEnv added to the CLI's environment.
func runSenderErr(env *TestEnv, sessionID string, extraEnv ...string) error {
	cmd := execx.NonInteractive(context.Background(), getTestBinary(), "__send_session_intent", sessionID, "--insecure-http-auth")
	cmd.Dir = env.RepoDir
	cmd.Env = append(env.cliEnv(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// Claude's intent hook runs asynchronously, so an echo can land after the
// session ended. It must not undo the end or revive the session; only a new
// turn resumes it.
func TestSessionIntent_EchoAfterSessionEndIsIgnored(t *testing.T) {
	t.Parallel()

	t.Run("ended with an intent", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship A"))
		runSender(t, env, sessionID)
		require.NoError(t, env.SimulateSessionEnd(sessionID))
		runSender(t, env, sessionID)
		before := sessionIntentState(t, env, sessionID)
		require.True(t, before.EndedSent)

		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship B"))
		after := sessionIntentState(t, env, sessionID)
		require.Equal(t, "ship A", after.Text)
		require.NotNil(t, after.EndedAt, "a late echo must not erase the end")
		require.True(t, before.EndedAt.Equal(*after.EndedAt))
		require.True(t, after.EndedSent)

		runSender(t, env, sessionID)
		require.Len(t, server.recordedPosts(), 2, "nothing is sent for a late echo")
	})

	t.Run("ended without an intent", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		sessionID := startClaudeSession(t, env)
		require.NoError(t, env.SimulateSessionEnd(sessionID))

		runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship A"))
		require.Nil(t, sessionIntentState(t, env, sessionID))
		runSender(t, env, sessionID)
		require.Empty(t, server.recordedPosts())
	})
}

// The agent goes back to an earlier intent while the send of a newer one is in
// flight. The server ends up holding the newer one, so the earlier one must
// still be pending and sent next.
func TestSessionIntent_IntentRestatedDuringSendIsResent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship A"))
	runSender(t, env, sessionID)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship B"))

	var once sync.Once
	server.set(func(s *sessionIntentServer) {
		s.onPost = func() {
			once.Do(func() {
				state, err := env.GetSessionState(sessionID)
				if err != nil || state == nil || state.SessionIntent == nil {
					t.Errorf("read session state mid-send: %v", err)
					return
				}
				state.SessionIntent.Text = "ship A"
				state.SessionIntent.SetAt = time.Now()
				if err := env.WriteSessionState(sessionID, state); err != nil {
					t.Errorf("write session state mid-send: %v", err)
				}
			})
		}
	})
	runSender(t, env, sessionID)
	require.Equal(t, "ship B", bodyString(t, server.recordedPosts()[1].Body, "intent"))
	si := sessionIntentState(t, env, sessionID)
	require.Equal(t, "ship B", si.SentText, "the server holds B")
	require.True(t, si.Pending(), "A was restated after B, so it is pending")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 3)
	require.Equal(t, "ship A", bodyString(t, posts[2].Body, "intent"))
}

// A repo Entire does not know backs off instead of starting a sender every
// turn.
func TestSessionIntent_NotOnboardedBacksOff(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	server.set(func(s *sessionIntentServer) { s.onboarded = false })
	sess := env.NewSession()
	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "make the button red"))
	runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("ship it"))

	runSender(t, env, sess.ID)
	require.Empty(t, server.recordedPosts())
	si := sessionIntentState(t, env, sess.ID)
	require.NotNil(t, si.BlockedUntil)
	require.True(t, si.BlockedUntil.After(time.Now()))

	ageSpawn(t, env, sess.ID)
	sess.CreateTranscript("make the button red", nil)
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	require.False(t, spawnedRecently(t, env, sess.ID), "a blocked session starts no sender")
}

// An origin Entire can never host backs off like a repo Entire does not know,
// instead of failing and starting a sender every turn.
func TestSessionIntent_OriginNotOnEntireBacksOff(t *testing.T) {
	t.Parallel()
	for name, originURL := range map[string]string{
		"gitlab origin": "https://gitlab.com/acme/app.git",
		"no origin":     "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, server := newSessionIntentEnvWithOrigin(t, originURL)
			sess := env.NewSession()
			require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "make the button red"))
			runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("ship it"))

			runSender(t, env, sess.ID)
			require.Empty(t, server.recordedPosts())
			si := sessionIntentState(t, env, sess.ID)
			require.NotNil(t, si.BlockedUntil, "the sender backs off")
			require.True(t, si.BlockedUntil.After(time.Now()))

			ageSpawn(t, env, sess.ID)
			sess.CreateTranscript("make the button red", nil)
			require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
			require.False(t, spawnedRecently(t, env, sess.ID), "a blocked session starts no sender")
		})
	}
}

// A session resumed after it ended sends its intent again with a time after
// the end: entire-api resumes a session only for an intent stated after it
// ended.
func TestSessionIntent_ResumedSessionSendsIntentAfterEnd(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	runSender(t, env, sessionID)
	endedAt := *sessionIntentState(t, env, sessionID).EndedAt

	ageSpawn(t, env, sessionID)
	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sessionID, "carry on"))
	si := sessionIntentState(t, env, sessionID)
	require.Nil(t, si.EndedAt, "a new turn resumes the session")
	require.True(t, si.SetAt.After(endedAt), "the resumed intent is dated after the end")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 3)
	require.Equal(t, "ship it", posts[2].Body["intent"])
	intentAt, err := time.Parse(time.RFC3339Nano, bodyString(t, posts[2].Body, "intent_at"))
	require.NoError(t, err)
	require.True(t, intentAt.After(endedAt))

	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship more"))
	require.Equal(t, "ship more", sessionIntentState(t, env, sessionID).Text, "a resumed session records new intents")
}

// The session is resumed while the send that carries its intent and its end is
// in flight. entire-api ends the session on that send, so the next send must
// restate the intent dated after the end, or the session stays ended there.
func TestSessionIntent_ResumedDuringEndSendIsResent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	endedAt := *sessionIntentState(t, env, sessionID).EndedAt

	var once sync.Once
	server.set(func(s *sessionIntentServer) {
		s.onPost = func() {
			once.Do(func() {
				if err := env.SimulateUserPromptSubmitWithPrompt(sessionID, "carry on"); err != nil {
					t.Errorf("resume the session mid-send: %v", err)
				}
			})
		}
	})
	runSender(t, env, sessionID)
	require.Equal(t, []string{"branch", "ended_at", "intent", "intent_at"}, bodyKeys(server.recordedPosts()[0].Body))
	si := sessionIntentState(t, env, sessionID)
	require.Nil(t, si.EndedAt, "the turn start resumed the session")
	require.True(t, si.Pending(), "the resumed intent is not on the server yet")

	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, "ship it", bodyString(t, posts[1].Body, "intent"))
	require.NotContains(t, posts[1].Body, "ended_at")
	intentAt, err := time.Parse(time.RFC3339Nano, bodyString(t, posts[1].Body, "intent_at"))
	require.NoError(t, err)
	require.True(t, intentAt.After(endedAt), "entire-api resumes a session only for an intent dated after its end")
}

// A turn start right after a session end resumes the session and starts a
// sender, even though the end started one moments before: that one may be
// sending the end, and nothing else may come along to send the intent again.
func TestSessionIntent_ResumeRightAfterEndStartsSender(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)
	require.NoError(t, env.SimulateSessionEnd(sessionID))
	endSpawn := sessionIntentState(t, env, sessionID).SpawnedAt
	require.NotNil(t, endSpawn, "session end starts a sender")

	require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sessionID, "carry on"))
	si := sessionIntentState(t, env, sessionID)
	require.Nil(t, si.EndedAt)
	require.NotNil(t, si.SpawnedAt)
	require.True(t, si.SpawnedAt.After(*endSpawn), "the resume starts its own sender")
}

// State written before Entire kept the accepted intent_at has only the sent
// text. That intent is settled: an end goes out alone, without waiting on the
// privacy filter the intent would need.
func TestSessionIntent_EndAfterUpgradeIsSentAlone(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))
	runSender(t, env, sessionID)

	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	state.SessionIntent.SentSetAt = nil
	require.NoError(t, env.WriteSessionState(sessionID, state))
	opf := filepath.Join(env.RepoDir, ".entire", "opf")
	require.NoError(t, os.WriteFile(opf, []byte("#!/bin/sh\ncat >/dev/null\nexit 1\n"), 0o755))
	env.WriteFile(".entire/settings.local.json",
		`{"redaction":{"openai_privacy_filter":{"enabled":true,"prompt_default":"always",`+
			`"categories":{"private_person":true},"command":"./.entire/opf"}}}`)

	require.NoError(t, env.SimulateSessionEnd(sessionID))
	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, []string{"ended_at"}, bodyKeys(posts[1].Body))
	require.True(t, sessionIntentState(t, env, sessionID).EndedSent)
}

// A body entire-api refuses (400, 413, 422) will be refused again, so the
// sender settles it instead of resending it every turn. Any other failure
// stays pending.
func TestSessionIntent_RefusedSendIsNotRetried(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status  int
		settled bool
	}{
		{http.StatusUnprocessableEntity, true},
		{http.StatusBadRequest, true},
		{http.StatusRequestEntityTooLarge, true},
		{http.StatusConflict, false},
		{http.StatusTooManyRequests, false},
		{http.StatusServiceUnavailable, false},
		// A proxy or a server without the route: not a refusal of this body.
		{http.StatusMethodNotAllowed, false},
		{http.StatusGone, false},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			t.Parallel()
			env, server := newSessionIntentEnv(t)
			sess := env.NewSession()
			require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "make the button red"))
			runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("ship it"))

			server.set(func(s *sessionIntentServer) { s.postStatus = tc.status })
			_, err := env.RunCLIWithError("__send_session_intent", sess.ID, "--insecure-http-auth")
			require.Error(t, err, "a failed send exits non-zero")
			require.Equal(t, tc.settled, sessionIntentState(t, env, sess.ID).SentText == "ship it")

			ageSpawn(t, env, sess.ID)
			sess.CreateTranscript("make the button red", nil)
			require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
			require.Equal(t, !tc.settled, spawnedRecently(t, env, sess.ID))
		})
	}
}

// A 409 is a write to the wrong cell or a key the server holds for another
// body; either way the retry is a new write under a new key.
func TestSessionIntent_ConflictRetriesUnderNewKey(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship it"))

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusConflict })
	_, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
	require.Error(t, err, "a conflict exits non-zero")
	require.Empty(t, sessionIntentState(t, env, sessionID).SentText, "a conflict stays pending")

	server.set(func(s *sessionIntentServer) { s.postStatus = http.StatusOK })
	runSender(t, env, sessionID)
	posts := server.recordedPosts()
	require.Len(t, posts, 2)
	require.Equal(t, posts[0].Body, posts[1].Body)
	require.NotEqual(t, posts[0].Key, posts[1].Key, "a retry after a conflict uses a new key")
	require.Equal(t, "ship it", sessionIntentState(t, env, sessionID).SentText)
}

// Two senders for one session take turns: a second one started while the
// first one's POST is in flight waits for it, then reads the state the first
// one recorded and sends what is still due. Without that, the second POST
// could land first and the state would record the wrong intent as sent.
func TestSessionIntent_SendersTakeTurns(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sessionID := startClaudeSession(t, env)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship A"))
	runSender(t, env, sessionID)
	runClaudeSessionIntentHook(t, env, sessionID, intentEchoCommand("ship B"))

	var mu sync.Mutex
	inFlight, overlapped, calls := false, false, 0
	held := make(chan struct{})
	server.set(func(s *sessionIntentServer) {
		s.onPost = func() {
			mu.Lock()
			calls++
			first := calls == 1
			if inFlight {
				overlapped = true
			}
			inFlight = true
			mu.Unlock()
			if first {
				// The agent states C while B is in flight, and a second
				// sender starts for it; B is held long enough for that
				// sender to reach its POST if nothing stops it.
				state, err := env.GetSessionState(sessionID)
				if err != nil || state == nil || state.SessionIntent == nil {
					t.Errorf("read session state mid-send: %v", err)
				} else {
					state.SessionIntent.Text = "ship C"
					state.SessionIntent.SetAt = time.Now()
					if err := env.WriteSessionState(sessionID, state); err != nil {
						t.Errorf("write session state mid-send: %v", err)
					}
				}
				close(held)
				time.Sleep(3 * time.Second)
			}
			mu.Lock()
			inFlight = false
			mu.Unlock()
		}
	})

	errs := make(chan error, 2)
	send := func() {
		out, err := env.RunCLIWithError("__send_session_intent", sessionID, "--insecure-http-auth")
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		errs <- err
	}
	go send()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the first sender never posted")
	}
	go send()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	mu.Lock()
	require.False(t, overlapped, "the second sender posted while the first one's POST was in flight")
	mu.Unlock()
	posts := server.recordedPosts()
	require.Len(t, posts, 3)
	require.Equal(t, "ship B", bodyString(t, posts[1].Body, "intent"))
	require.Equal(t, "ship C", bodyString(t, posts[2].Body, "intent"), "the last POST is the latest intent")
	si := sessionIntentState(t, env, sessionID)
	require.Equal(t, "ship C", si.SentText)
	require.False(t, si.Pending())
}

func bodyKeys(body map[string]any) []string {
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func bodyString(t *testing.T, body map[string]any, key string) string {
	t.Helper()
	v, ok := body[key].(string)
	require.True(t, ok, "%s is a string in %v", key, body)
	return v
}

func ageSpawn(t *testing.T, env *TestEnv, sessionID string) {
	t.Helper()
	state, err := env.GetSessionState(sessionID)
	require.NoError(t, err)
	old := time.Now().Add(-time.Hour)
	state.SessionIntent.SpawnedAt = &old
	require.NoError(t, env.WriteSessionState(sessionID, state))
}

func spawnedRecently(t *testing.T, env *TestEnv, sessionID string) bool {
	t.Helper()
	si := sessionIntentState(t, env, sessionID)
	return si != nil && si.SpawnedAt != nil && time.Since(*si.SpawnedAt) < time.Minute
}

// The list reads every page and names each session's owner like the web
// console: the display name, then the Entire username or else the GitHub
// login. It never shows a Google ID or an SSO email. Each row says when the
// session was last heard from and when it stated its intent.
func TestSessionIntents_List(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	now := time.Now().UTC()
	server.set(func(s *sessionIntentServer) {
		s.pageSize = 1
		s.rows = []map[string]any{
			{
				"agent": "claude-code", "session_id": "6f1d0c2e-1111-2222-3333-444455556666",
				"intent": "ship the intent sender", "intent_at": now.Add(-5 * time.Minute).Format(time.RFC3339),
				"branch": "feat/intents", "last_seen_at": now.Add(-2 * time.Minute).Format(time.RFC3339),
				"owner": map[string]any{"kind": "account", "account_id": "acc_1", "username": "octodev", "display_name": "Octo Dev", "avatar_url": nil, "handles": []any{
					map[string]any{"provider": "github", "handle": "octo-dev", "is_primary": true},
				}},
			},
			{
				"agent": "codex", "session_id": "a91b77f0-aaaa-bbbb-cccc-ddddeeeeffff",
				"intent": "rotate the deploy key", "intent_at": now.Add(-3 * time.Hour).Format(time.RFC3339),
				"last_seen_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
				"owner":        map[string]any{"kind": "account", "account_id": "acc_2", "avatar_url": nil, "handles": []any{map[string]any{"provider": "github", "handle": "samkeys", "is_primary": true}}},
			},
			{
				"agent": "pi", "session_id": "c0ffee00-aaaa-bbbb-cccc-ddddeeeeffff",
				"intent": "tidy the docs", "intent_at": now.Add(-time.Hour).Format(time.RFC3339),
				"last_seen_at": now.Add(-time.Hour).Format(time.RFC3339),
				"owner": map[string]any{"kind": "account", "account_id": "acc_3", "display_name": "Pat Lee", "avatar_url": nil, "handles": []any{
					map[string]any{"provider": "google", "handle": "google-100482", "is_primary": false},
					map[string]any{"provider": "workos", "handle": "pat@corp.example", "is_primary": true},
				}},
			},
		}
	})

	text := env.RunCLI("session", "intents", "--insecure-http-auth")
	for _, want := range []string{
		"ship the intent sender\n  claude-code · 6f1d0c2e · feat/intents · Octo Dev (@octodev) · seen 2m ago · intent 5m ago\n",
		"rotate the deploy key\n  codex · a91b77f0 · @samkeys · seen 10m ago · intent 3h ago\n",
		"tidy the docs\n  pi · c0ffee00 · Pat Lee · seen 1h ago · intent 1h ago\n",
	} {
		require.Contains(t, text, want)
	}
	require.NotContains(t, text, "google-")
	require.NotContains(t, text, "corp.example")

	var parsed struct {
		SessionIntents []map[string]any `json:"session_intents"`
	}
	jsonOut := env.RunCLI("session", "intents", "--json", "--insecure-http-auth")
	require.NotContains(t, jsonOut, "corp.example", "--json leaves out the owner's handles")
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &parsed))
	require.Len(t, parsed.SessionIntents, 3, "every page")
	require.Equal(t, "ship the intent sender", parsed.SessionIntents[0]["intent"])
	require.Equal(t, "6f1d0c2e-1111-2222-3333-444455556666", parsed.SessionIntents[0]["session_id"])
	owner, ok := parsed.SessionIntents[0]["owner"].(map[string]any)
	require.True(t, ok, "owner is an object")
	require.Equal(t, "octodev", owner["username"])
}

// The text list leaves out the server's active/idle status, which --json
// keeps. The list starts over once when a later page's cursor is refused (the caller's access changed, or the cursor predates the
// server), and lists a session that moved between pages only once.
func TestSessionIntents_ListStatusRestartAndRepeats(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	now := time.Now().UTC()
	row := func(agent, id, intent, status string, age time.Duration) map[string]any {
		r := map[string]any{
			"agent": agent, "session_id": id, "intent": intent,
			"intent_at": now.Add(-age).Format(time.RFC3339), "last_seen_at": now.Add(-age).Format(time.RFC3339),
			"owner": map[string]any{"kind": "account", "account_id": "acc_" + id[:4], "username": "dev" + id[:4]},
		}
		if status != "" {
			r["status"] = status
		}
		return r
	}
	active := row("claude-code", "1111aaaa-0000", "fix the login redirect", "active", 3*time.Minute)
	idle := row("codex", "2222bbbb-0000", "rotate the deploy key", "idle", 3*time.Hour)
	unlabelled := row("pi", "3333cccc-0000", "tidy the docs", "", time.Hour)
	server.set(func(s *sessionIntentServer) {
		// The idle session said "still here" between pages, so it is on both.
		s.pages = [][]map[string]any{{active, idle}, {idle, unlabelled}}
		s.rejectCursors = map[string]int{"0": 1}
	})

	text := env.RunCLI("session", "intents", "--insecure-http-auth")
	require.Equal(t, []string{"", "0", "", "0"}, server.listCursorsSeen(), "one restart from page 1")
	require.Equal(t, 1, strings.Count(text, "rotate the deploy key"), "a repeated session is listed once")
	for _, want := range []string{"fix the login redirect", "tidy the docs"} {
		require.Contains(t, text, want)
	}
	require.NotRegexp(t, `\b(active|idle)\b`, text, "seen says how recent a session is")

	var parsed struct {
		SessionIntents []map[string]any `json:"session_intents"`
	}
	require.NoError(t, json.Unmarshal([]byte(env.RunCLI("session", "intents", "--json", "--insecure-http-auth")), &parsed))
	require.Len(t, parsed.SessionIntents, 3)
	require.Equal(t, "active", parsed.SessionIntents[0]["status"])
	require.Equal(t, "idle", parsed.SessionIntents[1]["status"])
	require.NotContains(t, parsed.SessionIntents[2], "status")
}

// A cursor refused again after the restart is an error, not a loop.
func TestSessionIntents_ListRestartsOnlyOnce(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	server.set(func(s *sessionIntentServer) {
		s.pages = [][]map[string]any{{}, {}}
		s.rejectCursors = map[string]int{"0": 2}
	})
	out, err := env.RunCLIWithError("session", "intents", "--insecure-http-auth")
	require.Error(t, err)
	require.Contains(t, out, "invalid cursor")
	require.Equal(t, []string{"", "0", "", "0"}, server.listCursorsSeen())
}

// Anyone who can write a session intent can put escape sequences in it, so
// the text list prints none of them; --json keeps the server's values.
func TestSessionIntents_ListStripsTerminalControls(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	const intent = "ship \x1b]52;c;aGk=\x07it\x1b[2J\u202e"
	server.set(func(s *sessionIntentServer) {
		s.rows = []map[string]any{{
			"agent": "claude-code\x1b[31m", "session_id": "6f1d0c2e-1111", "intent": intent,
			"intent_at": time.Now().UTC().Format(time.RFC3339), "branch": "main\x1b[0m",
			"last_seen_at": time.Now().UTC().Format(time.RFC3339),
			"owner":        map[string]any{"kind": "account", "account_id": "acc_1", "username": "octo\x07dev"},
		}}
	})

	text := env.RunCLI("session", "intents", "--insecure-http-auth")
	require.NotContains(t, text, "\x1b")
	require.NotContains(t, text, "\x07")
	require.NotContains(t, text, "\u202e")
	for _, want := range []string{"ship ]52;c;aGk=it[2J", "claude-code[31m", "main[0m", "octodev"} {
		require.Contains(t, text, want)
	}

	var parsed struct {
		SessionIntents []map[string]any `json:"session_intents"`
	}
	require.NoError(t, json.Unmarshal([]byte(env.RunCLI("session", "intents", "--json", "--insecure-http-auth")), &parsed))
	require.Equal(t, intent, parsed.SessionIntents[0]["intent"])
}

func TestSessionIntents_ListEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("none", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		require.Contains(t, env.RunCLI("session", "intents", "--insecure-http-auth"), "No active session intents")
		require.JSONEq(t, `{"session_intents":[]}`, env.RunCLI("session", "intents", "--json", "--insecure-http-auth"))
	})

	t.Run("server without the route", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		server.set(func(s *sessionIntentServer) { s.listCode = http.StatusNotFound })
		out, err := env.RunCLIWithError("session", "intents", "--insecure-http-auth")
		require.Error(t, err)
		require.Contains(t, out, "does not support session intents yet")
	})

	t.Run("repo not on Entire", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		server.set(func(s *sessionIntentServer) { s.onboarded = false })
		out, err := env.RunCLIWithError("session", "intents", "--insecure-http-auth")
		require.Error(t, err)
		require.Contains(t, out, "entireio/cli")
	})

	t.Run("not logged in", func(t *testing.T) {
		t.Parallel()
		env := NewFeatureBranchEnv(t)
		addTrailResumeIntegrationOrigin(t, env, "https://github.com/entireio/cli.git")
		dir := t.TempDir()
		env.ExtraEnv = append(env.ExtraEnv,
			"ENTIRE_CONFIG_DIR="+filepath.Join(dir, "config"),
			"XDG_CACHE_HOME="+filepath.Join(dir, "cache"),
			"ENTIRE_TOKEN_STORE=file",
			"ENTIRE_TOKEN_STORE_PATH="+filepath.Join(dir, "tokens.json"),
		)
		out, err := env.RunCLIWithError("session", "intents")
		require.Error(t, err)
		require.Contains(t, out, "entire login")
	})
}

const callerNotIdentifiedLine = "Could not tell which session is calling, so every session is listed.\n"

// othersEnv is a session intents env whose list holds callerID's row and one
// from another session, with every caller-session variable left unset except
// those in callerEnv.
func othersEnv(t *testing.T, callerID string, callerEnv ...string) *TestEnv {
	t.Helper()
	env, server := newSessionIntentEnv(t)
	env.ExtraEnv = append(env.ExtraEnv, callerEnv...)
	listCallerAndOther(server, callerID)
	return env
}

func listCallerAndOther(server *sessionIntentServer, callerID string) {
	now := time.Now().UTC().Format(time.RFC3339)
	server.set(func(s *sessionIntentServer) {
		s.rows = []map[string]any{
			{"agent": "claude-code", "session_id": callerID, "intent": "my own work", "intent_at": now, "last_seen_at": now},
			{"agent": "codex", "session_id": "theirs-0000", "intent": "their work", "intent_at": now, "last_seen_at": now},
		}
	})
}

// startOwnerlessClaudeSession starts a tracked session with no recorded
// owner. The harness would record the test binary, an ancestor of every
// command a test runs, which would identify the session by ancestry.
func startOwnerlessClaudeSession(t *testing.T, env *TestEnv) string {
	t.Helper()
	sessionID := startClaudeSession(t, env)
	withoutOwner(t, env, sessionID)
	return sessionID
}

func runSessionIntents(t *testing.T, env *TestEnv, args ...string) (stdout, stderr string) {
	t.Helper()
	stdout, stderr, err := runEntire(t, env.cliEnv(), env.RepoDir, append([]string{"session", "intents", "--insecure-http-auth"}, args...)...)
	require.NoError(t, err, "stdout: %s\nstderr: %s", stdout, stderr)
	return stdout, stderr
}

func sessionIntentIDs(t *testing.T, stdout string) []string {
	t.Helper()
	var parsed struct {
		SessionIntents []struct {
			SessionID string `json:"session_id"`
		} `json:"session_intents"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &parsed), "stdout is JSON: %s", stdout)
	ids := make([]string, 0, len(parsed.SessionIntents))
	for _, row := range parsed.SessionIntents {
		ids = append(ids, row.SessionID)
	}
	return ids
}

// --others leaves out the calling session's row only when Entire identified
// the caller. Otherwise it lists every session and says so on stderr, without
// naming the session it would have guessed.
func TestSessionIntents_Others(t *testing.T) {
	t.Parallel()

	identified := func(t *testing.T, env *TestEnv) {
		t.Helper()
		text, stderr := runSessionIntents(t, env, "--others")
		require.Empty(t, stderr)
		require.Contains(t, text, "their work")
		require.NotContains(t, text, "my own work")

		stdout, stderr := runSessionIntents(t, env, "--others", "--json")
		require.Empty(t, stderr)
		require.Equal(t, []string{"theirs-0000"}, sessionIntentIDs(t, stdout))
	}
	unidentified := func(t *testing.T, env *TestEnv, guesses ...string) {
		t.Helper()
		text, stderr := runSessionIntents(t, env, "--others")
		require.Equal(t, callerNotIdentifiedLine, stderr)
		require.Contains(t, text, "their work")
		require.Contains(t, text, "my own work")

		stdout, stderr := runSessionIntents(t, env, "--others", "--json")
		require.Equal(t, callerNotIdentifiedLine, stderr)
		require.Len(t, sessionIntentIDs(t, stdout), 2)
		for _, guess := range guesses {
			require.NotContains(t, stderr, guess, "a guessed session is never named")
		}
	}

	t.Run("identified tracked caller", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		callerID := startOwnerlessClaudeSession(t, env)
		env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID="+callerID)
		listCallerAndOther(server, callerID)
		identified(t, env)
	})

	t.Run("identified untracked caller", func(t *testing.T) {
		t.Parallel()
		identified(t, othersEnv(t, "mine-untracked", "CLAUDE_CODE_SESSION_ID=mine-untracked"))
	})

	t.Run("unidentified caller", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		guess := startOwnerlessClaudeSession(t, env)
		listCallerAndOther(server, guess)
		unidentified(t, env, guess)
	})

	t.Run("ambiguous caller", func(t *testing.T) {
		t.Parallel()
		env := othersEnv(t, "outer-claim", "CLAUDE_CODE_SESSION_ID=outer-claim", "CODEX_SESSION_ID=inner-claim")
		unidentified(t, env, "outer-claim", "inner-claim")
	})

	t.Run("no session at all", func(t *testing.T) {
		t.Parallel()
		unidentified(t, othersEnv(t, "anyone"))
	})

	t.Run("without --others nothing changes", func(t *testing.T) {
		t.Parallel()
		env := othersEnv(t, "mine-untracked", "CLAUDE_CODE_SESSION_ID=mine-untracked")
		text, stderr := runSessionIntents(t, env)
		require.Empty(t, stderr)
		require.Contains(t, text, "my own work")
		require.Contains(t, text, "their work")

		stdout, stderr := runSessionIntents(t, env, "--json")
		require.Empty(t, stderr)
		require.Equal(t, []string{"mine-untracked", "theirs-0000"}, sessionIntentIDs(t, stdout))
	})

	t.Run("only the caller's own row", func(t *testing.T) {
		t.Parallel()
		env, server := newSessionIntentEnv(t)
		env.ExtraEnv = append(env.ExtraEnv, "CLAUDE_CODE_SESSION_ID=mine-untracked")
		now := time.Now().UTC().Format(time.RFC3339)
		server.set(func(s *sessionIntentServer) {
			s.rows = []map[string]any{
				{"agent": "claude-code", "session_id": "mine-untracked", "intent": "my own work", "intent_at": now, "last_seen_at": now},
			}
		})
		text, stderr := runSessionIntents(t, env, "--others")
		require.Empty(t, stderr)
		require.Equal(t, "No other active session intents in gh/entireio/cli.\n", text)

		stdout, stderr := runSessionIntents(t, env, "--others", "--json")
		require.Empty(t, stderr)
		require.JSONEq(t, `{"session_intents":[]}`, stdout)
	})
}

// claudeHooksWithoutIntentHook is a Claude Code config an older CLI wrote:
// Entire's hooks are installed, but none catches the intent echo.
const claudeHooksWithoutIntentHook = `{
  "hooks": {
    "Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "entire hooks claude-code stop"}]}],
    "PreToolUse": [{"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code pre-task"}]}],
    "PostToolUse": [{"matcher": "Task", "hooks": [{"type": "command", "command": "entire hooks claude-code post-task"}]}]
  }
}`

// Through the real binary: with hooks that cannot catch the intent echo, the
// banner says the intent is not sent live and points at `entire doctor`, and
// prompts still ask for it, since checkpoints record the echo from the
// transcript. After `entire doctor --force` adds the hooks, the banner drops
// the warning.
func TestSessionIntent_ClaudeHooksWithoutIntentHook(t *testing.T) {
	t.Parallel()
	env := NewRepoWithCommit(t)
	// Claude Code runs hooks with its launch directory set; launched here,
	// it loads this repo's .claude/settings.json.
	launchDir := "CLAUDE_PROJECT_DIR=" + env.RepoDir
	// Its own user-level settings, with no session-intent hook to catch the
	// echo instead: other tests install user-level hooks in the shared one.
	env.ExtraEnv = append(env.ExtraEnv, launchDir, "CLAUDE_CONFIG_DIR="+t.TempDir())
	env.WriteFile(".claude/settings.json", claudeHooksWithoutIntentHook)
	sess := env.NewSession()

	start := env.SimulateSessionStartWithOutput(sess.ID)
	require.NoError(t, start.Err, "stderr: %s", start.Stderr)
	var banner struct {
		SystemMessage string `json:"systemMessage"`
	}
	require.NoError(t, json.Unmarshal(start.Stdout, &banner), "stdout: %s", start.Stdout)
	require.Contains(t, banner.SystemMessage, "Teammates won't see it live in 'entire session intents' until the missing hooks are added.")
	require.Contains(t, banner.SystemMessage, "Run 'entire doctor' to add them.")

	prompt := func(text string) string {
		input := map[string]any{"session_id": sess.ID, "transcript_path": "", "prompt": text}
		return additionalContextFrom(t, runTurnStartHookOutput(t, env, agentClaudeCode, "user-prompt-submit", input, launchDir))
	}
	require.Contains(t, prompt("first"), transcriptlib.SessionIntentMarker, "checkpoints record the echo without the hook, so prompts still ask")

	env.RunCLI("doctor", "--force")
	start = env.SimulateSessionStartWithOutput(env.NewSession().ID)
	require.NoError(t, start.Err, "stderr: %s", start.Stderr)
	require.NotContains(t, string(start.Stdout), "won't see it live", "with the hooks added, the banner drops the warning")
}

// shellOutcome is how a shell call in a test transcript ended.
type shellOutcome int

const (
	shellRan shellOutcome = iota
	shellFailed
	shellDeclined
	shellUnfinished
)

type shellCall struct {
	command string
	outcome shellOutcome
}

// echoOutput is what a shell prints for command: the argument of a leading
// echo of a double-quoted string, else a placeholder.
func echoOutput(command string) string {
	if quoted, ok := strings.CutPrefix(command, `echo "`); ok {
		if end := strings.IndexByte(quoted, '"'); end >= 0 {
			return quoted[:end] + "\n"
		}
	}
	return "done\n"
}

func ran(command string) shellCall { return shellCall{command: command, outcome: shellRan} }

// writeClaudeTurn appends a turn to sess's transcript, the prompt and then
// each shell call with its result, and writes the whole transcript out. The
// tool hook is not run for any call.
func writeClaudeTurn(t *testing.T, sess *Session, prompt string, calls ...shellCall) {
	t.Helper()
	b := sess.TranscriptBuilder
	b.SessionID = sess.ID
	b.AddUserMessage(prompt)
	for _, c := range calls {
		id := b.AddBashToolUse(c.command)
		switch c.outcome {
		case shellRan:
			b.AddToolResultContent(id, echoOutput(c.command), false)
		case shellFailed:
			b.AddToolResultContent(id, "Exit code 1", true)
		case shellDeclined:
			b.AddToolResultContent(id, "The user doesn't want to proceed with this tool use. The tool use was rejected.", true)
		case shellUnfinished:
		}
	}
	b.AddAssistantMessage("Done!")
	require.NoError(t, b.WriteToFile(sess.TranscriptPath))
}

// startClaudeTurn starts a turn as Claude Code does, with the transcript path
// in the hook input, so the turn start records where the transcript ends.
func startClaudeTurn(t *testing.T, env *TestEnv, sess *Session, prompt string) {
	t.Helper()
	require.NoError(t, env.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sess.ID, prompt, sess.TranscriptPath))
}

// runUncaughtIntentTurn starts a turn, writes calls to the transcript with no tool
// hook catching them, and ends the turn.
func runUncaughtIntentTurn(t *testing.T, env *TestEnv, sess *Session, calls ...shellCall) {
	t.Helper()
	startClaudeTurn(t, env, sess, "make the button red")
	writeClaudeTurn(t, sess, "make the button red", calls...)
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
}

// When no tool hook caught the echo, the turn end records the intent from the
// turn's transcript and starts a sender, which sends it.
func TestSessionIntent_TurnEndRecordsUncaughtIntent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sess := env.NewSession()
	require.NoFileExists(t, sess.TranscriptPath, "a first turn starts before its transcript exists")
	startClaudeTurn(t, env, sess, "make the button red")
	statedAt := time.Now().UTC().Truncate(time.Millisecond)
	sess.TranscriptBuilder.Now = func() time.Time { return statedAt }
	writeClaudeTurn(t, sess, "make the button red", ran("ls"), ran(intentEchoCommand("make the button red")))
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))

	si := sessionIntentState(t, env, sess.ID)
	require.NotNil(t, si, "the turn end recorded no intent")
	require.Equal(t, "make the button red", si.Text)
	require.True(t, si.SetAt.Equal(statedAt), "the intent is dated when the agent stated it, not when the turn ended: %s, want %s", si.SetAt, statedAt)
	require.True(t, spawnedRecently(t, env, sess.ID), "the turn end must start a sender")

	runSender(t, env, sess.ID)
	posts := server.recordedPosts()
	require.Len(t, posts, 1)
	require.Equal(t, "make the button red", posts[0].Body["intent"])
}

// The turn end redacts the intent exactly as the tool hook does: the secret
// never reaches session state.
func TestSessionIntent_TurnEndRedactsUncaughtIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	const token = "ghp_1234567890abcdefghijklmnopqrstuvwxABCD"
	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("rotate the deploy key "+token)))

	si := sessionIntentState(t, env, sess.ID)
	require.NotNil(t, si, "the turn end recorded no intent")
	require.NotContains(t, si.Text, token)
	require.Contains(t, si.Text, "rotate the deploy key")
	raw, err := os.ReadFile(filepath.Join(env.RepoDir, ".git", "entire-sessions", sess.ID+".json"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), token, "the secret must not reach session state")
}

// An intent the tool hook already recorded and sent is left alone: the turn
// end changes nothing and starts no second sender.
func TestSessionIntent_TurnEndLeavesCaughtIntent(t *testing.T) {
	t.Parallel()
	env, server := newSessionIntentEnv(t)
	sess := env.NewSession()
	startClaudeTurn(t, env, sess, "make the button red")
	echo := intentEchoCommand("make the button red")
	writeClaudeTurn(t, sess, "make the button red", ran(echo))
	runClaudeSessionIntentHook(t, env, sess.ID, echo)
	runSender(t, env, sess.ID)
	ageSpawn(t, env, sess.ID)
	setAt := sessionIntentState(t, env, sess.ID).SetAt

	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	si := sessionIntentState(t, env, sess.ID)
	require.Equal(t, setAt, si.SetAt, "the turn end must not restate a caught intent")
	require.False(t, spawnedRecently(t, env, sess.ID), "nothing is due, so no sender starts")
	require.Len(t, server.recordedPosts(), 1)
}

// Claude Code's tool hook is async and can land after the turn end; with the
// same echo it then changes nothing.
func TestSessionIntent_LateToolHookAfterTurnEndChangesNothing(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	echo := intentEchoCommand("make the button red")
	runUncaughtIntentTurn(t, env, sess, ran(echo))
	si := sessionIntentState(t, env, sess.ID)
	require.NotNil(t, si, "the turn end recorded no intent")

	runClaudeSessionIntentHook(t, env, sess.ID, echo)
	after := sessionIntentState(t, env, sess.ID)
	require.Equal(t, si.SetAt, after.SetAt)
	require.Equal(t, si.Text, after.Text)
}

// The intent stated last in the turn wins.
func TestSessionIntent_TurnEndRecordsLastIntentOfTurn(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("make the button red")), ran(intentEchoCommand("restyle every button")))

	si := sessionIntentState(t, env, sess.ID)
	require.NotNil(t, si, "the turn end recorded no intent")
	require.Equal(t, "restyle every button", si.Text)
}

// An intent the tool hook recorded during the turn is newer than anything the
// turn end reads from the transcript, which may be stale, so it stays.
func TestSessionIntent_TurnEndKeepsIntentHookRecordedThisTurn(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	startClaudeTurn(t, env, sess, "make the button red")
	writeClaudeTurn(t, sess, "make the button red", ran(intentEchoCommand("make the button red")))
	runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("restyle every button"))

	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	require.Equal(t, "restyle every button", sessionIntentState(t, env, sess.ID).Text)
}

// An intent the tool hook recorded is never replaced from the transcript, in
// a later turn either: the hook saw that echo, the transcript read did not.
func TestSessionIntent_TurnEndNeverReplacesHookIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	startClaudeTurn(t, env, sess, "make the button red")
	echo := intentEchoCommand("restyle every button")
	writeClaudeTurn(t, sess, "make the button red", ran(echo))
	runClaudeSessionIntentHook(t, env, sess.ID, echo)
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))

	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("make the button red")))
	require.Equal(t, "restyle every button", sessionIntentState(t, env, sess.ID).Text)
}

// An intent the turn end read is replaced by a newer echo the hook also
// missed, in a later turn.
func TestSessionIntent_TurnEndReplacesItsOwnIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("make the button red")))
	si := sessionIntentState(t, env, sess.ID)
	require.Equal(t, "make the button red", si.Text)
	require.True(t, si.ReadAtTurnEnd)

	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("restyle every button")))
	require.Equal(t, "restyle every button", sessionIntentState(t, env, sess.ID).Text)
}

// A second Stop for the same turn, reading an older snapshot of the
// transcript (here the leftover turn start state of a turn that ended), does
// not put back an echo older than the intent the first one recorded.
func TestSessionIntent_StaleTurnEndKeepsNewerIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	startClaudeTurn(t, env, sess, "make the button red")
	prePrompt := filepath.Join(env.RepoDir, ".entire", "tmp", "pre-prompt-"+sess.ID+".json")
	turnStart, err := os.ReadFile(prePrompt)
	require.NoError(t, err)

	writeClaudeTurn(t, sess, "make the button red", ran(intentEchoCommand("make the button red")))
	olderSnapshot, err := os.ReadFile(sess.TranscriptPath)
	require.NoError(t, err)
	b := sess.TranscriptBuilder
	id := b.AddBashToolUse(intentEchoCommand("restyle every button"))
	b.AddToolResultContent(id, "Entire-Session-Intent: restyle every button\n", false)
	require.NoError(t, b.WriteToFile(sess.TranscriptPath))
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	require.Equal(t, "restyle every button", sessionIntentState(t, env, sess.ID).Text)

	require.NoError(t, os.WriteFile(prePrompt, turnStart, 0o600))
	require.NoError(t, os.WriteFile(sess.TranscriptPath, olderSnapshot, 0o600))
	require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
	require.Equal(t, "restyle every button", sessionIntentState(t, env, sess.ID).Text)
}

// The hook's write takes the intent over from the turn end: a later echo the
// hook missed no longer replaces it.
func TestSessionIntent_HookTakesOverTurnEndIntent(t *testing.T) {
	t.Parallel()
	env, _ := newSessionIntentEnv(t)
	sess := env.NewSession()
	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("make the button red")))
	require.True(t, sessionIntentState(t, env, sess.ID).ReadAtTurnEnd)

	runClaudeSessionIntentHook(t, env, sess.ID, intentEchoCommand("restyle every button"))
	si := sessionIntentState(t, env, sess.ID)
	require.Equal(t, "restyle every button", si.Text)
	require.False(t, si.ReadAtTurnEnd, "the hook's write clears the flag")

	runUncaughtIntentTurn(t, env, sess, ran(intentEchoCommand("ship the footer")))
	require.Equal(t, "restyle every button", sessionIntentState(t, env, sess.ID).Text)
}

// The turn end records nothing unless the transcript shows the tool hook would
// have recorded the intent, the turn start knew where the turn's lines begin,
// and sharing was on at both ends of the turn and the session may share.
func TestSessionIntent_TurnEndRecordsNothing(t *testing.T) {
	t.Parallel()
	echo := intentEchoCommand("ship it")

	for _, tc := range []struct {
		name  string
		calls []shellCall
	}{
		{"last echo never finished", []shellCall{ran(intentEchoCommand("first goal")), {command: echo, outcome: shellUnfinished}}},
		{"last echo failed", []shellCall{ran(intentEchoCommand("first goal")), {command: echo, outcome: shellFailed}}},
		{"echo declined", []shellCall{{command: echo, outcome: shellDeclined}}},
		{"chained echo", []shellCall{ran(echo + " && git status")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, _ := newSessionIntentEnv(t)
			sess := env.NewSession()
			runUncaughtIntentTurn(t, env, sess, tc.calls...)
			require.Nil(t, sessionIntentState(t, env, sess.ID))
		})
	}

	t.Run("echo in an earlier turn", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		env.PatchSettings(map[string]any{"disable_session_intent": true})
		sess := env.NewSession()
		runUncaughtIntentTurn(t, env, sess, ran(echo))

		env.PatchSettings(map[string]any{"disable_session_intent": false})
		runUncaughtIntentTurn(t, env, sess, ran("ls"))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	t.Run("history copied into a transcript that did not exist at turn start", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "make the button red")
		require.NoFileExists(t, sess.TranscriptPath, "the turn starts at offset 0 of a missing transcript")
		b := sess.TranscriptBuilder
		b.SessionID = sess.ID
		b.Now = func() time.Time { return time.Now().Add(-time.Hour) }
		b.AddUserMessage("an earlier session's prompt")
		id := b.AddBashToolUse(echo)
		b.AddToolResultContent(id, echoOutput(echo), false)
		b.Now = nil
		b.AddUserMessage("make the button red")
		b.AddAssistantMessage("Done!")
		require.NoError(t, b.WriteToFile(sess.TranscriptPath))
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	t.Run("turn start without a transcript path", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		require.NoError(t, env.SimulateUserPromptSubmitWithPrompt(sess.ID, "make the button red"))
		writeClaudeTurn(t, sess, "make the button red", ran(echo))
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	// State written before a flag existed lacks it; either flag missing alone
	// is enough to record nothing.
	for _, flag := range []string{"transcript_position_known", "session_intent_on"} {
		t.Run("turn start state without "+flag, func(t *testing.T) {
			t.Parallel()
			env, _ := newSessionIntentEnv(t)
			sess := env.NewSession()
			startClaudeTurn(t, env, sess, "make the button red")
			prePrompt := filepath.Join(env.RepoDir, ".entire", "tmp", "pre-prompt-"+sess.ID+".json")
			var state map[string]any
			raw, err := os.ReadFile(prePrompt)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &state))
			require.Equal(t, true, state[flag])
			delete(state, flag)
			raw, err = json.Marshal(state)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(prePrompt, raw, 0o600))
			writeClaudeTurn(t, sess, "make the button red", ran(echo))
			require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
			require.Nil(t, sessionIntentState(t, env, sess.ID))
		})
	}

	t.Run("sharing turned on during the turn", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		env.PatchSettings(map[string]any{"disable_session_intent": true})
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "make the button red")
		writeClaudeTurn(t, sess, "make the button red", ran(echo))
		env.PatchSettings(map[string]any{"disable_session_intent": false})
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	t.Run("sharing turned off during the turn", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "make the button red")
		writeClaudeTurn(t, sess, "make the button red", ran(echo))
		env.PatchSettings(map[string]any{"disable_session_intent": true})
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	t.Run("non-Bash tool with the echo as its command", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "make the button red")
		b := sess.TranscriptBuilder
		b.SessionID = sess.ID
		b.AddUserMessage("make the button red")
		id := b.AddToolUseInput("mcp__shell__run", map[string]any{"command": echo}, false)
		b.AddToolResultContent(id, echoOutput(echo), false)
		require.NoError(t, b.WriteToFile(sess.TranscriptPath))
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	t.Run("sidechain echo", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "make the button red")
		b := sess.TranscriptBuilder
		b.SessionID = sess.ID
		b.AddUserMessage("make the button red")
		id := b.AddToolUseInput("Bash", map[string]any{"command": echo}, true)
		b.AddToolResultContent(id, echoOutput(echo), false)
		require.NoError(t, b.WriteToFile(sess.TranscriptPath))
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	t.Run("review session", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "review this")
		state, err := env.GetSessionState(sess.ID)
		require.NoError(t, err)
		state.Kind = session.KindAgentReview
		require.NoError(t, env.WriteSessionState(sess.ID, state))
		writeClaudeTurn(t, sess, "review this", ran(echo))
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})

	// A session ended mid-turn (its end hook may land before the async tool
	// hook) records nothing, whichever end marker its state carries.
	for _, tc := range []struct {
		name string
		end  func(state *strategy.SessionState)
	}{
		{"session in the ended phase", func(state *strategy.SessionState) { state.Phase = session.PhaseEnded }},
		{"session with an end time", func(state *strategy.SessionState) {
			ended := time.Now()
			state.EndedAt = &ended
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, _ := newSessionIntentEnv(t)
			sess := env.NewSession()
			startClaudeTurn(t, env, sess, "make the button red")
			writeClaudeTurn(t, sess, "make the button red", ran(echo))
			state, err := env.GetSessionState(sess.ID)
			require.NoError(t, err)
			tc.end(state)
			require.NoError(t, env.WriteSessionState(sess.ID, state))
			require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
			require.Nil(t, sessionIntentState(t, env, sess.ID))
		})
	}

	t.Run("intent already ended", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		startClaudeTurn(t, env, sess, "make the button red")
		writeClaudeTurn(t, sess, "make the button red", ran(echo))
		state, err := env.GetSessionState(sess.ID)
		require.NoError(t, err)
		ended := time.Now()
		// Read at turn end and older than the echo, so only its end keeps it.
		state.SessionIntent = &session.IntentState{Text: "an earlier goal", SetAt: ended.Add(-time.Hour), ReadAtTurnEnd: true, EndedAt: &ended}
		require.NoError(t, env.WriteSessionState(sess.ID, state))
		require.NoError(t, env.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Equal(t, "an earlier goal", sessionIntentState(t, env, sess.ID).Text)
	})

	t.Run("turn in another worktree", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		sess := env.NewSession()
		runUncaughtIntentTurn(t, env, sess, ran("ls"))
		other := worktreeEnv(t, env, "other")
		require.NoError(t, other.SimulateUserPromptSubmitWithPromptAndTranscriptPath(sess.ID, "make the button red", sess.TranscriptPath))
		writeClaudeTurn(t, sess, "make the button red", ran(echo))
		require.NoError(t, other.SimulateStop(sess.ID, sess.TranscriptPath))
		require.Nil(t, sessionIntentState(t, env, sess.ID))
	})
}

// Turn end reads an uncaught intent only for Claude Code. Codex and Pi rely on
// their tool hooks alone: an echo those missed stays unrecorded.
func TestSessionIntent_OtherAgentsTurnEndRecordsNothing(t *testing.T) {
	t.Parallel()

	t.Run("codex", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		const sessionID = "codex-turn-end-intent"
		sessionDir := filepath.Join(env.RepoDir, ".entire", "tmp")
		rollout := filepath.Join(sessionDir, "codex-rollout.jsonl")
		writeJSONLines(t, rollout,
			map[string]any{"timestamp": "2026-01-01T00:00:00Z", "type": "session_meta", "payload": map[string]any{"id": sessionID, "thread_source": "user", "cwd": env.RepoDir}},
			map[string]any{"timestamp": "2026-01-01T00:00:01Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "add retries"}}}},
		)
		hook := func(name string, extra map[string]any) {
			t.Helper()
			in := map[string]any{"session_id": sessionID, "transcript_path": rollout, "cwd": env.RepoDir, "model": "gpt-5", "permission_mode": "default"}
			for k, v := range extra {
				in[k] = v
			}
			input, err := json.Marshal(in)
			require.NoError(t, err)
			out := env.newHookRunner().runAgentHookWithOutput("codex", name, input, "ENTIRE_TEST_CODEX_SESSION_DIR="+sessionDir)
			require.NoError(t, out.Err, "stdout: %s\nstderr: %s", out.Stdout, out.Stderr)
		}
		hook("user-prompt-submit", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add retries"})

		args, err := json.Marshal(map[string]any{"cmd": intentEchoCommand("add retries")})
		require.NoError(t, err)
		appendJSONLines(t, rollout,
			map[string]any{"timestamp": "2026-01-01T00:00:02Z", "type": "response_item", "payload": map[string]any{"type": "function_call", "name": "exec_command", "arguments": string(args), "call_id": "call_1"}},
			map[string]any{"timestamp": "2026-01-01T00:00:03Z", "type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "Entire-Session-Intent: add retries"}},
			map[string]any{"timestamp": "2026-01-01T00:00:04Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}},
		)
		hook("stop", map[string]any{"hook_event_name": "Stop"})

		state, err := env.GetSessionState(sessionID)
		require.NoError(t, err)
		require.NotNil(t, state, "the Codex turn ran")
		require.Nil(t, state.SessionIntent)
	})

	t.Run("pi", func(t *testing.T) {
		t.Parallel()
		env, _ := newSessionIntentEnv(t)
		const sessionID = "pi-turn-end-intent"
		sessionFile := filepath.Join(t.TempDir(), "pi-session.jsonl")
		writeJSONLines(t, sessionFile,
			map[string]any{"type": "session", "version": 3, "id": sessionID, "timestamp": "2026-03-27T21:00:00.000Z", "cwd": env.RepoDir},
		)
		payload := func(hook string) map[string]any {
			return map[string]any{"type": hook, "cwd": env.RepoDir, "session_id": sessionID, "session_file": sessionFile, "prompt": "add retries"}
		}
		runPiHook(t, env, "before_agent_start", payload("before_agent_start"))

		appendJSONLines(t, sessionFile,
			map[string]any{"type": "message", "id": "m1", "parentId": nil, "timestamp": "2026-03-27T21:00:01.000Z", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "add retries"}}, "timestamp": 1774646400000}},
			map[string]any{"type": "message", "id": "m2", "parentId": "m1", "timestamp": "2026-03-27T21:00:02.000Z", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "toolCall", "id": "tc1", "name": "bash", "arguments": map[string]any{"command": intentEchoCommand("add retries")}}}, "stopReason": "toolUse", "timestamp": 1774646401000}},
			map[string]any{"type": "message", "id": "m3", "parentId": "m2", "timestamp": "2026-03-27T21:00:03.000Z", "message": map[string]any{"role": "toolResult", "toolCallId": "tc1", "toolName": "bash", "content": []any{map[string]any{"type": "text", "text": "Entire-Session-Intent: add retries"}}, "isError": false, "timestamp": 1774646402000}},
		)
		runPiHook(t, env, "agent_end", payload("agent_end"))

		state, err := env.GetSessionState(sessionID)
		require.NoError(t, err)
		require.NotNil(t, state, "the Pi turn ran")
		require.Nil(t, state.SessionIntent)
	})
}

func appendJSONLines(t *testing.T, path string, lines ...map[string]any) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, l := range lines {
		require.NoError(t, enc.Encode(l))
	}
}
