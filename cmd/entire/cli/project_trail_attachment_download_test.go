package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const secondAttachmentID = "01ARZ3NDEKTSV4RRFFQ69G5ATV"

func attachmentDownloadTestList() []api.ProjectTrailAttachment {
	return []api.ProjectTrailAttachment{
		{ID: trailAttachmentTestID, Filename: "image.png", IsReady: true, SizeBytes: 26},
		{ID: secondAttachmentID, Filename: "image.png", IsReady: true, SizeBytes: 26},
		{ID: projectTrailTestID, Filename: "unfinished.png"},
	}
}

func setupAttachmentDownloads(t *testing.T, denied string) {
	t.Helper()
	serveAttachmentDownloads(t, denied, attachmentDownloadTestList(), func() {})
}

// Serial tests below replace global clients and change the working directory.
// onStorage runs before storage answers each download.
func serveAttachmentDownloads(t *testing.T, denied string, list []api.ProjectTrailAttachment, onStorage func()) {
	t.Helper()
	t.Chdir(t.TempDir())
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Referer"))
		assert.Equal(t, "signed", r.URL.Query().Get("sig"))
		onStorage()
		_, err := w.Write([]byte(r.URL.Path[1:]))
		assert.NoError(t, err)
	}))
	t.Cleanup(storage.Close)
	const collection = projectTrailTestPath + "/attachments"
	setupProjectTrailTest(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer project-token", r.Header.Get("Authorization"))
		assert.Equal(t, http.MethodGet, r.Method)
		if r.URL.Path == collection+denied {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case projectTrailTestPath:
			assert.NoError(t, json.NewEncoder(w).Encode(projectTrailTestResource()))
		case collection:
			assert.NoError(t, json.NewEncoder(w).Encode(api.ProjectTrailAttachmentList{Attachments: list}))
		case collection + "/" + trailAttachmentTestID, collection + "/" + secondAttachmentID:
			http.Redirect(w, r, storage.URL+r.URL.Path[len(collection):]+"?sig=signed", http.StatusFound)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

func TestTrailAttachmentDownloadAll(t *testing.T) {
	setupAttachmentDownloads(t, "/unused")
	out, stderr, err := executeProjectTrailTest(t, trailAttachmentArgs("download")...)
	require.NoError(t, err)
	assert.Contains(t, stderr, "Skipping incomplete")
	for _, id := range []string{trailAttachmentTestID, secondAttachmentID} {
		name := id + "-image.png"
		assert.Contains(t, out, name)
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		assert.Equal(t, id, string(data))
	}
}

func TestTrailAttachmentDownloadOne(t *testing.T) {
	setupAttachmentDownloads(t, "/"+secondAttachmentID)
	args := trailAttachmentArgs("download", "--id", trailAttachmentTestID)
	_, _, err := executeProjectTrailTest(t, args...)
	require.NoError(t, err)
	const name = trailAttachmentTestID + "-image.png"
	require.NoError(t, os.WriteFile(name, []byte("keep"), 0o600))
	_, _, err = executeProjectTrailTest(t, args...)
	require.ErrorIs(t, err, os.ErrExist)
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(data))
	assert.NoFileExists(t, secondAttachmentID+"-image.png")
}

func TestTrailAttachmentDownloadTruncated(t *testing.T) {
	list := attachmentDownloadTestList()[:1]
	list[0].SizeBytes++ // Storage returns the ID, one byte short of the declared size.
	serveAttachmentDownloads(t, "/unused", list, func() {})

	_, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download")...)
	require.ErrorContains(t, err, "could not read the expected attachment size")
	assert.NoFileExists(t, trailAttachmentTestID+"-image.png")
}

func TestTrailAttachmentDownloadRefusesDanglingSymlink(t *testing.T) {
	testutil.SkipWithoutSymlinks(t)
	setupAttachmentDownloads(t, "/unused")
	target := filepath.Join(t.TempDir(), "outside.png")
	const name = trailAttachmentTestID + "-image.png"
	require.NoError(t, os.Symlink(target, name))

	_, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download", "--id", trailAttachmentTestID)...)
	require.ErrorIs(t, err, os.ErrExist)
	assert.NoFileExists(t, target)
	got, err := os.Readlink(name)
	require.NoError(t, err)
	assert.Equal(t, target, got)
}

func TestTrailAttachmentDownloadDenied(t *testing.T) {
	setupAttachmentDownloads(t, "")
	_, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download")...)
	require.Error(t, err)
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestTrailAttachmentDownloadRevokedAfterListing(t *testing.T) {
	setupAttachmentDownloads(t, "/"+trailAttachmentTestID)
	_, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download")...)
	require.ErrorContains(t, err, trailAttachmentTestID)
	assert.NoFileExists(t, trailAttachmentTestID+"-image.png")
	assert.FileExists(t, secondAttachmentID+"-image.png")
}

func TestTrailAttachmentDownloadUnfinishedSelection(t *testing.T) {
	setupAttachmentDownloads(t, "/unused")
	_, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download", "--id", projectTrailTestID)...)
	require.EqualError(t, err, "attachment is not ready")
}

func TestTrailAttachmentDownloadEmptyList(t *testing.T) {
	serveAttachmentDownloads(t, "/unused", nil, func() {})
	out, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download")...)
	require.NoError(t, err)
	assert.Contains(t, out, "No attachments on ")
}

func TestTrailAttachmentDownloadStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var storageRequests atomic.Int32
	serveAttachmentDownloads(t, "/unused", attachmentDownloadTestList(), func() {
		storageRequests.Add(1)
		cancel()
	})
	cmd := newTrailCmdForMode(true)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(trailAttachmentArgs("download"))
	require.ErrorIs(t, cmd.ExecuteContext(ctx), context.Canceled)
	assert.Equal(t, int32(1), storageRequests.Load())
	assert.NoFileExists(t, secondAttachmentID+"-image.png")
}

func TestTrailAttachmentDownloadInvalidSelection(t *testing.T) {
	setupAttachmentDownloads(t, "/unused")
	for _, id := range []string{"", "34", projectTrailTestID, "01ARZ3NDEKTSV4RRFFQ69G5ATX"} {
		_, _, err := executeProjectTrailTest(t, trailAttachmentArgs("download", "--id", id)...)
		require.Error(t, err)
	}
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestFetchTrailAttachmentRefusesUnsafeStorage(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/data?sig=private", http.StatusFound)
			return
		}
		_, err := w.Write([]byte("data"))
		assert.NoError(t, err)
	}))
	defer server.Close()
	for _, raw := range []string{"http://example.com/?sig=private", "https://user:private@example.com/data", server.URL + "/redirect?sig=private", server.URL + "/data?sig=private"} {
		_, err := fetchTrailAttachment(t.Context(), raw, 3)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "private")
	}
}

func TestAttachmentDownloadName(t *testing.T) {
	t.Parallel()
	for _, filename := range []string{"../outside", `..\outside`, "file:stream", "image\n.png", "image\u202e.png", ""} {
		a := api.ProjectTrailAttachment{ID: trailAttachmentTestID, Filename: filename}
		assert.Equal(t, trailAttachmentTestID, attachmentDownloadName(a))
	}
}
