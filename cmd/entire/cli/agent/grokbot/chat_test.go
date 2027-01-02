package grokbot

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

const (
	testChat = "138447e7-0982-4760-9be8-94655d67fe34"
	testHome = "/Users/dev"
	testRepo = "/Users/dev/code/repo"
)

func TestMain(m *testing.M) {
	retryDelay = 0
	os.Exit(m.Run())
}

func ask(seq int, request, text string) map[string]any {
	return map[string]any{"id": request + "-ask", "kind": "message", "role": "user", "content": text, "requestId": request, "seq": seq, "timestampMs": 1798756324000 + seq}
}

func by(e map[string]any, id string) map[string]any {
	e["author"] = map[string]any{"id": id, "kind": "cursor_user"}
	return e
}

func reply(seq int, request, text string) map[string]any {
	return map[string]any{"id": request + "-reply", "kind": "send-message", "requestId": request, "seq": seq, "timestampMs": 1798756324000 + seq, "message": map[string]any{"type": "text", "content": text}}
}

func writeChat(t *testing.T, dir, name, chat string, version int, entries ...map[string]any) {
	t.Helper()
	key, err := json.Marshal("a.b.c.transcript.replicas." + chat)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"schemaVersion": version, "value": map[string]any{"entries": entries}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), append(append(key, '\n'), value...), 0o600))
}

func excerpt(t *testing.T, dir, request string, after int) (agent.CommitExcerpt, error) {
	t.Helper()
	return excerptFrom(context.Background(), dir, testHome, request, agent.CommitExcerptRequest{SessionID: testChat, RepoRoot: testRepo, After: after})
}

func TestExcerpt_KeepsOnlyTheMessagesBehindTheCommit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChat(t, dir, "other", "3025bcd5-6975-43da-86aa-367e70b8a3f5", 1, ask(1, "r5", "another chat"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings"), []byte(`{"not":"a chat"}`), 0o600))
	// Written out of order: seq decides.
	writeChat(t, dir, "chat", testChat, 1,
		ask(9, "r5", "Now commit it and push."), reply(10, "r5", "Committing."),
		ask(1, "r1", "In "+testRepo+" add old.js"),
		ask(2, "r2", "remind me to buy a present"), reply(3, "r2", "ok"),
		ask(4, "r3", "In "+testRepo+"-off add off.js"),
		ask(6, "r4", "In ~/code/repo, add hop.js"), reply(7, "r4", "Added."),
		map[string]any{"id": "card", "kind": "send-message", "requestId": "r4", "seq": 8, "message": map[string]any{"type": "local-tool-permission"}},
	)

	got, err := excerpt(t, dir, "r5", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"In ~/code/repo, add hop.js", "Now commit it and push."}, got.Requests)
	require.Equal(t, 10, got.End)
	lines := strings.Split(strings.TrimSpace(string(got.Transcript)), "\n")
	require.Len(t, lines, 4)
	require.JSONEq(t, `{"type":"assistant","uuid":"r4-reply","timestamp":"2026-12-31T22:32:04.007Z","message":{"id":"r4-reply","role":"assistant","content":[{"type":"text","text":"Added."}]}}`, lines[1])
	require.NotContains(t, string(got.Transcript), "present")
}

// Two commits in one request each get that request.
func TestExcerpt_CurrentRequestIsKeptAfterItWasRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChat(t, dir, "chat", testChat, 1, ask(1, "r1", "two commits please"), reply(2, "r1", "On it."))
	got, err := excerpt(t, dir, "r1", 2)
	require.NoError(t, err)
	require.Equal(t, []string{"two commits please"}, got.Requests)
}

func TestExcerpt_LeavesOutOtherPeopleAndBots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fromBot := by(ask(2, "r2", "bot: "+testRepo), "me")
	fromBot["fromAgent"] = map[string]any{"id": "bot"}
	writeChat(t, dir, "chat", testChat, 1,
		by(ask(1, "r1", "teammate: "+testRepo), "them"), fromBot, by(ask(3, "r3", "mine"), "me"))
	got, err := excerpt(t, dir, "r3", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"mine"}, got.Requests)
}

// After a helper finishes, the Bot's request ID matches no message.
func TestExcerpt_ResumedBotUsesTheLatestRequestNamingTheRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeChat(t, dir, "chat", testChat, 1,
		ask(0, "r0", "older, from before the app saved authors"),
		by(ask(1, "r1", "In "+testRepo+" add a.js"), "me"), reply(2, "r1", "On it."), by(ask(3, "r2", "remind me to buy a present"), "me"))
	got, err := excerpt(t, dir, "resumed", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"In " + testRepo + " add a.js"}, got.Requests)
	require.Equal(t, 2, got.End)

	_, err = excerpt(t, dir, "resumed", 2) // already recorded
	require.ErrorIs(t, err, errMessageNotSaved)
}

func TestExcerpt_ResumedBotRefusesWhenSeveralPeopleWrote(t *testing.T) {
	t.Parallel()
	for name, entries := range map[string][]map[string]any{
		"teammate last":  {by(ask(1, "r1", "mine: "+testRepo), "me"), by(ask(2, "r2", "theirs: "+testRepo), "them")},
		"teammate first": {by(ask(1, "r1", "theirs, about something else"), "them"), by(ask(2, "r2", "mine: "+testRepo), "me")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeChat(t, dir, "chat", testChat, 1, entries...)
			_, err := excerpt(t, dir, "resumed", 0)
			require.ErrorIs(t, err, errMessageNotSaved)
		})
	}
}

// A current message the app never saved only goes missing; nothing is added.
func TestExcerpt_UnsavedMessageAddsNothing(t *testing.T) {
	t.Parallel()
	saved := []map[string]any{ask(1, "r1", "In "+testRepo+" add a.js"), reply(2, "r1", "Added."), ask(3, "r2", "something private")}
	late, full := t.TempDir(), t.TempDir()
	writeChat(t, late, "chat", testChat, 1, saved...)
	writeChat(t, full, "chat", testChat, 1, append(saved, ask(4, "r3", "now commit it"))...)
	gotLate, err := excerpt(t, late, "r3", 0)
	require.NoError(t, err)
	gotFull, err := excerpt(t, full, "r3", 0)
	require.NoError(t, err)
	require.Equal(t, gotFull.Requests[:1], gotLate.Requests)
	require.True(t, bytes.HasPrefix(gotFull.Transcript, gotLate.Transcript))
}

func TestExcerpt_RefusesRatherThanGuesses(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup func(t *testing.T, dir string)
		want  error
		text  string
	}{
		"message not saved yet": {func(t *testing.T, dir string) {
			t.Helper()
			writeChat(t, dir, "chat", testChat, 1, ask(1, "r0", "older, about something else"))
		}, errMessageNotSaved, ""},
		"no such chat":   {func(*testing.T, string) {}, errChatNotFound, ""},
		"unknown format": {func(t *testing.T, dir string) { t.Helper(); writeChat(t, dir, "chat", testChat, 2, ask(1, "r1", "hi")) }, errFormatChanged, ""},
		"two copies": {func(t *testing.T, dir string) {
			t.Helper()
			writeChat(t, dir, "a", testChat, 1, ask(1, "r1", "hi"))
			writeChat(t, dir, "b", testChat, 1, ask(1, "r1", "hi"))
		}, nil, "more than one copy"},
		"half written": {func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "chat"), []byte(`"x.transcript.replicas.`+testChat+`"`+"\n"+`{"schemaVersion":1,"value":{"secret`), 0o600))
		}, nil, "couldn't be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tc.setup(t, dir)
			_, err := excerpt(t, dir, "r1", 0)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.ErrorContains(t, err, tc.text)
		})
	}
}

func TestNamesFolder(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		testRepo:                      true,
		testRepo + ", add a file":     true,
		testRepo + "/src/a.js":        true,
		"it is in " + testRepo + ".":  true,
		"~/code/repo please":          true,
		testRepo + "-off":             false,
		testRepo + "2":                false,
		testRepo + ".git":             false,
		testRepo + "é":                false,
		testRepo + "-off " + testRepo: true,
		"repo":                        false,
	} {
		require.Equal(t, want, namesFolder(text, testRepo, testHome), text)
	}
}
