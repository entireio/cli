package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
)

const (
	testThread = "6b330217-74e0-43e8-8e0f-4d13efb97000"
	testRoot   = "/workspace/example"
)

func fixture() snapshot {
	return snapshot{Version: 1, Thread: testThread, Turns: []turn{{"a", 10, 20}, {"b", 21, 30}},
		Items: []item{
			{ID: "u1", Turn: "a", Kind: "user", Text: "first"},
			{ID: "cmd", Turn: "a", Kind: "command", Command: "cat unrelated.txt", Status: "completed"},
			{ID: "answer", Turn: "a", Kind: "assistant", Text: "ok"},
			{ID: "u2", Turn: "b", Kind: "user", Text: "second"},
			{ID: "patch", Turn: "b", Kind: "patch", Status: "completed", Files: []change{{Path: testRoot + "/src/x.go", Action: "add", Diff: "new file"}}},
			{ID: "failed", Turn: "b", Kind: "patch", Status: "failed", Files: []change{{Path: "bad", Action: "delete"}}},
		}}
}

func TestHistoryResume(t *testing.T) {
	t.Parallel()
	s := fixture()
	full, err := convert(s, testThread, testRoot)
	require.NoError(t, err)
	require.Equal(t, 2, bytes.Count(full, []byte(`"call_id":"cmd"`)))
	require.Contains(t, string(full), `"exit_code":null`)
	require.Contains(t, string(full), `"diff":"new file"`)
	require.Equal(t, []string{"src/x.go"}, (&codex.CodexAgent{}).AttachmentFiles(full, 0, testThread))
	require.Empty(t, (&codex.CodexAgent{}).AttachmentFiles(full, 0, "another"))
	require.Empty(t, (&codex.CodexAgent{}).AttachmentFiles(bytes.ReplaceAll(full, []byte(codex.CloudHistoryOrigin), []byte("cli")), 0, testThread))
	s.Items = s.Items[:3]
	s.Turns = s.Turns[:1]
	first, err := convert(s, testThread, testRoot)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(full, first))
	offset := bytes.Count(first, []byte("\n"))
	require.Equal(t, []string{"src/x.go"}, (&codex.CodexAgent{}).AttachmentFiles(full, offset, testThread))
	require.Empty(t, (&codex.CodexAgent{}).AttachmentFiles(full, bytes.Count(full, []byte("\n")), testThread))
}

func TestRejectBrokenHistory(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*snapshot){
		"mixed thread":   func(s *snapshot) { s.Thread = "other" },
		"duplicate item": func(s *snapshot) { s.Items[2].ID = "cmd" },
		"duplicate turn": func(s *snapshot) { s.Turns[1].ID = "a" },
		"incomplete":     func(s *snapshot) { s.Turns[0].End = 0 },
		"unknown item":   func(s *snapshot) { s.Items[1].Kind = "unsupported" },
		"missing prompt": func(s *snapshot) { s.Items = s.Items[1:] },
		"missing turn":   func(s *snapshot) { s.Turns = s.Turns[:1] },
		"foreign root":   func(s *snapshot) { s.Items[4].Files[0].Path = testRoot + "-other/private" },
		"escape":         func(s *snapshot) { s.Items[4].Files[0].Path = "../file" },
		"move escape":    func(s *snapshot) { s.Items[4].Files[0].To = "/outside" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := fixture()
			mutate(&s)
			data, err := convert(s, testThread, testRoot)
			require.Error(t, err)
			require.Empty(t, data)
		})
	}
}

func TestNativeCommandTimes(t *testing.T) {
	t.Parallel()
	s := fixture()
	start, end := int64(10500), int64(12250)
	s.Items[1].Started = &start
	s.Items[1].Completed = &end
	b, err := convert(s, testThread, testRoot)
	require.NoError(t, err)
	require.Contains(t, string(b), "1970-01-01T00:00:10.5Z")
	require.Contains(t, string(b), "1970-01-01T00:00:12.25Z")
}

func TestUnsupportedToolIsNotInvented(t *testing.T) {
	t.Parallel()
	s := fixture()
	s.Items = append(s.Items, item{Kind: "unavailable", Variant: "mcp", Turn: "b", Text: "opaque data"})
	b, err := convert(s, testThread, testRoot)
	require.NoError(t, err)
	require.Contains(t, string(b), `"variant":"mcp"`)
	require.NotContains(t, string(b), "opaque data")
	require.Equal(t, 1, bytes.Count(b, []byte(`"type":"function_call"`)))
}

func TestRunRedactsBeforePublishing(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home)
	for _, key := range []string{"HOME", "ENTIRE_CONFIG_DIR", "ENTIRE_DATA_DIR", "XDG_CACHE_HOME"} {
		t.Setenv(key, t.TempDir())
	}
	const secret = "sk-ant-api03-" + "xK9mZ2vL8nQ5rT1wY4bC7dF0gH3jE6pA"
	s := fixture()
	output := "key=" + secret
	s.Items[1].Command = "echo " + output
	s.Items[1].Output = &output
	s.Items[4].Files[0].Diff = output
	data, err := json.Marshal(s)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, run(t.Context(), bytes.NewReader(data), &out, testThread, testRoot))
	require.Contains(t, out.String(), "function_call_output")
	require.Contains(t, out.String(), "src/x.go")
	require.NotContains(t, out.String(), secret)
}
