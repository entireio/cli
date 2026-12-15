package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/internal/coreapi"
)

const trailDescriptionTestETag = `W/"2026-12-15T10:00:00.123456789Z"`

// trailDescriptionPut is one recorded PUT to a change's body route.
type trailDescriptionPut struct {
	path    string
	ifMatch string
	body    map[string]any
}

// runTrailDescription runs `trail description <args...> 42 --repo
// gh/acme/widget` against a project trail whose only change is widget/7, and
// a repository cell that serves that change's description and records writes.
// respond answers each PUT; nil saves it.
func runTrailDescription(t *testing.T, stdin string, respond func(w http.ResponseWriter, put trailDescriptionPut), args ...string) (puts []trailDescriptionPut, stdout string, err error) {
	t.Helper()
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		// The parent trail is only read: a description never touches intent.
		if !serveWorkingProjectRead(t, w, r) {
			t.Errorf("unexpected project request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	withFakeCellCore(t, &fakeCellCore{repo: &coreapi.Repo{ID: "repo-id", RepoGroupId: coreapi.NewOptString("01ARZ3NDEKTSV4RRFFQ69G5FAV")}})
	setupWorkingRepoClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/repos/repo-id/changes/7":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"id": projectTrailTestChange, "number": 7, "branch": "feature/work",
				"body_document": map[string]any{
					"id": "doc-1", "content_json": map[string]any{"type": "doc"},
					"text_snapshot": "Adds the widget.", "updated_at": "2026-12-15T10:00:00.123Z", "etag": trailDescriptionTestETag,
				},
			}))
		case "PUT /api/v1/repos/repo_01ARZ3NDEKTSV4RRFFQ69G5FAV/changes/7/body":
			put := trailDescriptionPut{path: r.URL.Path, ifMatch: r.Header.Get("If-Match")}
			assert.Equal(t, "Bearer repo-token", r.Header.Get("Authorization"))
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&put.body))
			puts = append(puts, put)
			if respond != nil {
				respond(w, put)
				return
			}
			markdown, _ := put.body["markdown"].(string) //nolint:errcheck // asserted by callers
			w.Header().Set("ETag", `W/"saved"`)
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"id": "doc-1", "text_snapshot": markdown, "updated_at": "2026-12-15T11:00:00Z", "etag": `W/"body-etag"`,
			}))
		default:
			t.Errorf("unexpected repository request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	cmd := newTrailCmdForMode(true)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	verb := args[0]
	cmd.SetArgs(append([]string{"description", verb, "42", "--repo", "gh/acme/widget"}, args[1:]...))
	err = cmd.Execute()
	return puts, out.String(), err
}

func TestTrailDescriptionSet_PutsMarkdownOnTheSelectedChange(t *testing.T) {
	// Serial: replaces global clients.
	puts, out, err := runTrailDescription(t, "", nil, "set", "--body", "## Summary\n\nAdds the widget.")
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Equal(t, "/api/v1/repos/repo_01ARZ3NDEKTSV4RRFFQ69G5FAV/changes/7/body", puts[0].path)
	assert.Equal(t, map[string]any{"markdown": "## Summary\n\nAdds the widget."}, puts[0].body, "no overwrite unless asked")
	assert.Empty(t, puts[0].ifMatch)
	assert.Contains(t, out, "Set the description of trail #42 (gh/acme/widget / feature/work)")
}

func TestTrailDescriptionSet_SendsIfMatchOrOverwrite(t *testing.T) {
	// Serial: replaces global clients.
	puts, _, err := runTrailDescription(t, "", nil, "set", "-m", "New", "--if-match", " "+trailDescriptionTestETag+" ")
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Equal(t, trailDescriptionTestETag, puts[0].ifMatch)
	assert.Equal(t, map[string]any{"markdown": "New"}, puts[0].body)

	puts, _, err = runTrailDescription(t, "", nil, "set", "-m", "New", "--overwrite")
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Empty(t, puts[0].ifMatch)
	assert.Equal(t, map[string]any{"markdown": "New", "overwrite": true}, puts[0].body)
}

func TestTrailDescriptionSet_ReadsBodyFileAndStdin(t *testing.T) {
	// Serial: replaces global clients.
	path := filepath.Join(t.TempDir(), "description.md")
	require.NoError(t, os.WriteFile(path, []byte("From a file\n"), 0o600))
	puts, _, err := runTrailDescription(t, "", nil, "set", "--body-file", path)
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Equal(t, "From a file\n", puts[0].body["markdown"])

	puts, _, err = runTrailDescription(t, "From stdin", nil, "set", "--body-file", "-")
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Equal(t, "From stdin", puts[0].body["markdown"])
}

func TestTrailDescriptionSet_EmptyBodyClears(t *testing.T) {
	// Serial: replaces global clients.
	puts, out, err := runTrailDescription(t, "", nil, "set", "--body=", "--overwrite")
	require.NoError(t, err)
	require.Len(t, puts, 1)
	assert.Equal(t, map[string]any{"markdown": "", "overwrite": true}, puts[0].body, "markdown is sent even when empty")
	assert.Contains(t, out, "Cleared the description")
}

func TestTrailDescriptionSet_JSONReportsTheSavedETag(t *testing.T) {
	// Serial: replaces global clients.
	_, out, err := runTrailDescription(t, "", nil, "set", "-m", "Saved", "--json")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "widget/7", got["change"])
	assert.Equal(t, "gh/acme", got["project"])
	assert.InDelta(t, 42, got["trail"], 0)
	assert.InDelta(t, 7, got["number"], 0)
	assert.Equal(t, "Saved", got["text"])
	assert.Equal(t, `W/"saved"`, got["etag"], "the ETag header is what If-Match compares")
	assert.NotContains(t, got, "contentJson")
}

func TestTrailDescriptionSet_ExplainsPreconditionRefusals(t *testing.T) {
	// Serial: replaces global clients.
	for _, tc := range []struct {
		name   string
		status int
		args   []string
		want   []string
	}{
		{"non-empty", http.StatusConflict, []string{"set", "-m", "New"},
			[]string{"already has a description", "entire trail description show widget/7 --project gh/acme --json", "--if-match <etag>", "--overwrite", "status 409"}},
		{"stale etag", http.StatusPreconditionFailed, []string{"set", "-m", "New", "--if-match", `W/"old"`},
			[]string{"changed since that etag", "entire trail description show widget/7 --project gh/acme --json", "status 412"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refuse := func(w http.ResponseWriter, _ trailDescriptionPut) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"title":"refused","detail":"document not empty"}`) //nolint:errcheck // test server
			}
			puts, out, err := runTrailDescription(t, "", refuse, tc.args...)
			require.Error(t, err)
			require.Len(t, puts, 1, "a refused write is not retried")
			assert.Empty(t, out, "must not claim success")
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestTrailDescriptionShow_PrintsTheChangeDescription(t *testing.T) {
	// Serial: replaces global clients.
	puts, out, err := runTrailDescription(t, "", nil, "show")
	require.NoError(t, err)
	assert.Empty(t, puts, "show must not write")
	assert.Equal(t, "Description of trail #42 (gh/acme/widget / feature/work):\nAdds the widget.\n", out)
	assert.NotContains(t, out, "Description\n", "the parent trail's intent is not shown")

	_, out, err = runTrailDescription(t, "", nil, "show", "--json")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "widget/7", got["change"])
	assert.Equal(t, "Adds the widget.", got["text"])
	assert.Equal(t, trailDescriptionTestETag, got["etag"])
	assert.Equal(t, map[string]any{"type": "doc"}, got["contentJson"])
	assert.Equal(t, "feature/work", got["branch"])
}

func TestTrailDescriptionSet_ValidatesFlagsBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", api.ChangeDescriptionMaxBytes+1)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"set", "42"}, "at least one of the flags in the group [body body-file] is required"},
		{[]string{"set", "42", "-m", "a", "--body-file", "x.md"}, "if any flags in the group [body body-file] are set none of the others can be"},
		{[]string{"set", "42", "-m", "a", "--if-match", "x", "--overwrite"}, "if any flags in the group [if-match overwrite] are set none of the others can be"},
		{[]string{"set", "42", "-m", "a", "--if-match", "  "}, "--if-match must not be empty"},
		{[]string{"set", "42", "--body-file", " "}, "--body-file must name a file"},
		{[]string{"set", "42", "-m", big}, "a change description is limited to 100000 bytes"},
		{[]string{"set", "42", "--body-file", filepath.Join(t.TempDir(), "missing.md")}, "missing.md: read:"},
		{[]string{"set", "42", "--body-file", t.TempDir()}, "not a regular file"},
	} {
		cmd := newTrailCmdForMode(true)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SilenceUsage = true
		cmd.SetArgs(append([]string{"description"}, tc.args...))
		require.ErrorContains(t, cmd.Execute(), tc.want, "args %v", tc.args[:min(len(tc.args), 4)])
	}
}

func TestTrailDescriptionSet_RefusesOversizedStdin(t *testing.T) {
	t.Parallel()
	cmd := newTrailCmdForMode(true)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetIn(strings.NewReader(strings.Repeat("x", api.ChangeDescriptionMaxBytes+1)))
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"description", "set", "42", "--body-file", "-"})
	require.ErrorContains(t, cmd.Execute(), "exceeds the 100000-byte limit")
}

func TestTrailDescription_OnlyInTheProjectTree(t *testing.T) {
	t.Parallel()
	project, _, err := newTrailCmdForMode(true).Find([]string{"description", "set"})
	require.NoError(t, err)
	assert.Equal(t, "set", project.Name())
	legacy, _, err := newTrailCmdForMode(false).Find([]string{"description"})
	require.NoError(t, err)
	assert.NotEqual(t, "description", legacy.Name(), "legacy trails have no change descriptions")
}

func TestIsTrailChangeWriteCommand_DescriptionSetOnly(t *testing.T) {
	t.Parallel()
	root := newTrailCmdForMode(true)
	for path, want := range map[string]bool{"description set": true, "description show": false, "ready": true, "show": false} {
		cmd, _, err := root.Find(strings.Fields(path))
		require.NoError(t, err)
		assert.Equal(t, want, isTrailChangeWriteCommand(cmd), path)
	}
}

func TestTrailDescriptionSet_WrongCellIsNotAnOverwriteConflict(t *testing.T) {
	// Serial: replaces global clients.
	_, _, err := runTrailDescription(t, "", func(w http.ResponseWriter, _ trailDescriptionPut) {
		w.WriteHeader(http.StatusConflict)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"code": "wrong_cell", "error": "not the primary"}))
	}, "set", "-m", "New")
	require.ErrorContains(t, err, "processing primary")
	assert.NotContains(t, err.Error(), "--overwrite")
}
