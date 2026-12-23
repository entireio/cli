package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const (
	testPersonalAccount = "01ACCOUNTME"
	testPersonalProject = "01PROJECT"
	testPersonalRepoID  = "01REPOSESSIONS"
	testPersonalURL     = "entire://aws-us-east-2.entire.io/et/my-sessions/checkpoints"
)

// fakePersonalCore is a control plane holding one native repository,
// et/my-sessions/checkpoints, with the access the test sets. Every grant and
// collaborator list starts with the caller alone.
type fakePersonalCore struct {
	objectFormat string
	visibility   string
	canPush      bool
	clusterHost  string
	ownerType    coreapi.ProjectOwnerType
	ownerID      string

	projectMembers       []coreapi.ProjectGrant
	projectCollaborators []coreapi.ProjectCollaborator
	repoGrants           []coreapi.RepoGrant
	repoCollaborators    []coreapi.RepoCollaborator
	// fail answers this path (without /api/v1) with failStatus (default 500).
	fail       string
	failStatus int
	// pageSize, when set, serves every grant and collaborator list in pages
	// of that size; the next page's token is its offset.
	pageSize int
	requests int

	mu  sync.Mutex
	url string
}

func defaultFakePersonalCore() *fakePersonalCore {
	return &fakePersonalCore{
		visibility:           "private",
		canPush:              true,
		clusterHost:          "aws-us-east-2.entire.io",
		ownerType:            coreapi.ProjectOwnerTypeAccount,
		ownerID:              testPersonalAccount,
		projectMembers:       []coreapi.ProjectGrant{{GranteeId: testPersonalAccount, GranteeType: "account", Role: "admin", Source: "owner"}},
		projectCollaborators: []coreapi.ProjectCollaborator{{AccountId: testPersonalAccount}},
		repoGrants:           []coreapi.RepoGrant{{GranteeId: testPersonalAccount, GranteeType: "account", Role: "admin", Source: "project"}},
		repoCollaborators:    []coreapi.RepoCollaborator{{AccountId: testPersonalAccount, Role: coreapi.RepoCollaboratorRoleAdmin}},
	}
}

func (f *fakePersonalCore) client(t *testing.T) *coreapi.Client {
	t.Helper()
	c, err := coreapi.NewWithBearer(f.server(t), "tok")
	require.NoError(t, err)
	return c
}

func (f *fakePersonalCore) newClient(t *testing.T) func(context.Context) (*coreapi.Client, error) {
	t.Helper()
	c := f.client(t)
	return func(context.Context) (*coreapi.Client, error) { return c, nil }
}

func (f *fakePersonalCore) server(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.url != "" {
		return f.url
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1")
		f.mu.Lock()
		f.requests++
		runaway := f.requests > 100 // a token never sent back pages forever
		f.mu.Unlock()
		if runaway || (f.fail != "" && path == f.fail) {
			status := f.failStatus
			if status == 0 {
				status = http.StatusInternalServerError
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"title":"refused","status":%d,"detail":"permission denied"}`, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch path {
		case "/repos/resolve":
			body = &coreapi.ResolveReposResponse{Resolutions: []coreapi.RepoResolution{{
				Provider:          repoProviderEntire,
				RequestedFullName: "my-sessions/checkpoints",
				FullName:          coreapi.NewOptString("my-sessions/checkpoints"),
				Status:            coreapi.RepoResolutionStatusReady,
				RepoId:            coreapi.NewOptString(testPersonalRepoID),
			}}}
		case "/repos/" + testPersonalRepoID:
			body = &coreapi.Repo{
				ID: testPersonalRepoID, Name: "checkpoints", OwningProjectId: testPersonalProject,
				ClusterHost:  coreapi.NewOptString(f.clusterHost),
				Path:         coreapi.NewOptString("/et/my-sessions/checkpoints"),
				Visibility:   coreapi.NewOptString(f.visibility),
				ObjectFormat: coreapi.NewOptString(f.objectFormat),
				Capabilities: coreapi.RepoCapabilities{CanPull: true, CanPush: f.canPush},
				Placements:   []coreapi.RepoPlacement{},
			}
		case "/repos/" + testPersonalRepoID + "/grants":
			grants, next := fakePage(f.pageSize, r, f.repoGrants)
			body = &coreapi.ListRepoGrantsOutputBody{Grants: grants, NextPageToken: next}
		case "/repos/" + testPersonalRepoID + "/collaborators":
			collaborators, next := fakePage(f.pageSize, r, f.repoCollaborators)
			body = &coreapi.ListRepoCollaboratorsOutputBody{Collaborators: collaborators, NextPageToken: next}
		case "/projects/" + testPersonalProject:
			body = &coreapi.Project{
				Provider: coreapi.ProjectProviderEntire, ID: testPersonalProject, Name: "my-sessions", OwnerId: f.ownerID, OwnerType: f.ownerType,
				OwnerName: coreapi.NewOptString("someone"), CreatedAt: time.Unix(0, 0).UTC(), Region: "us",
			}
		case "/projects/" + testPersonalProject + "/members":
			members, next := fakePage(f.pageSize, r, f.projectMembers)
			body = &coreapi.ListProjectMembersOutputBody{Members: members, NextPageToken: next}
		case "/projects/" + testPersonalProject + "/collaborators":
			collaborators, next := fakePage(f.pageSize, r, f.projectCollaborators)
			body = &coreapi.ListProjectCollaboratorsOutputBody{Collaborators: collaborators, NextCursor: next}
		case "/me":
			body = &coreapi.GetMeOutputBody{Global: coreapi.MeGlobal{AccountId: testPersonalAccount, CreatedAt: time.Unix(0, 0).UTC()}}
		default:
			http.NotFound(w, r)
			return
		}
		if err := printJSON(w, body); err != nil {
			t.Errorf("encode %s: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f.url
}

func TestParsePersonalRepoRef(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"et/my-sessions/checkpoints", "/et/my-sessions/checkpoints", "my-sessions/checkpoints"} {
		project, repo, err := parsePersonalRepoRef(ref)
		require.NoError(t, err, ref)
		assert.Equal(t, "my-sessions", project)
		assert.Equal(t, "checkpoints", repo)
	}
	for _, ref := range []string{"gh/acme/widgets", "checkpoints", "et/a/b/c", ""} {
		_, _, err := parsePersonalRepoRef(ref)
		require.Error(t, err, ref)
	}
}

// fakePage serves items from the offset in the request's pageToken or cursor,
// pageSize at a time (all of them when pageSize is 0), with the next page's
// offset as its token.
func fakePage[T any](pageSize int, r *http.Request, items []T) ([]T, coreapi.OptString) {
	if pageSize == 0 {
		return items, coreapi.OptString{}
	}
	token := r.URL.Query().Get("pageToken")
	if token == "" {
		token = r.URL.Query().Get("cursor")
	}
	start, _ := strconv.Atoi(token) //nolint:errcheck // no token is the first page
	start = min(start, len(items))
	end := min(start+pageSize, len(items))
	if end == len(items) {
		return items[start:end], coreapi.OptString{}
	}
	return items[start:end], coreapi.NewOptString(strconv.Itoa(end))
}

// Another reader on a later page of any list is found: every list is read
// to its last page, each with its own token field.
func TestCheckPersonalRepo_SharingOnALaterPage(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mutate func(*fakePersonalCore)
		shared string
	}{
		"project members": {mutate: func(f *fakePersonalCore) {
			f.projectMembers = append(f.projectMembers, coreapi.ProjectGrant{GranteeId: "01A", GranteeType: "account", Role: "read", Source: "direct"})
		}, shared: "project my-sessions has 1 other account or team grant"},
		"project collaborators": {mutate: func(f *fakePersonalCore) {
			f.projectCollaborators = append(f.projectCollaborators, coreapi.ProjectCollaborator{AccountId: "01C"})
		}, shared: "project my-sessions has 1 other collaborator"},
		"repo grants": {mutate: func(f *fakePersonalCore) {
			f.repoGrants = append(f.repoGrants, coreapi.RepoGrant{GranteeId: "01D", GranteeType: "account", Role: "read", Source: "direct"})
		}, shared: "the repository has 1 other account or team grant"},
		"repo collaborators": {mutate: func(f *fakePersonalCore) {
			f.repoCollaborators = append(f.repoCollaborators, coreapi.RepoCollaborator{AccountId: "01E", Role: coreapi.RepoCollaboratorRoleReader})
		}, shared: "the repository has 1 other collaborator"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := defaultFakePersonalCore()
			f.pageSize = 1
			tc.mutate(f)
			check, err := checkPersonalRepo(t.Context(), f.client(t), "my-sessions", "checkpoints")
			require.NoError(t, err)
			require.NoError(t, check.SharingErr)
			require.Len(t, check.Shared, 1)
			assert.Contains(t, check.Shared[0], tc.shared)
		})
	}
}

// Every source of access is checked; each one alone makes the repository
// shared.
func TestCheckPersonalRepo_SharingMatrix(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mutate func(*fakePersonalCore)
		shared string // substring of the one sharing reason; "" means private
	}{
		"private and own":    {mutate: func(*fakePersonalCore) {}},
		"not private":        {mutate: func(f *fakePersonalCore) { f.visibility = "public" }, shared: "not private"},
		"org project":        {mutate: func(f *fakePersonalCore) { f.ownerType, f.ownerID = coreapi.ProjectOwnerTypeOrg, "01ORG" }, shared: "not your account"},
		"other account owns": {mutate: func(f *fakePersonalCore) { f.ownerID = "01SOMEONEELSE" }, shared: "not your account"},
		"project members": {mutate: func(f *fakePersonalCore) {
			f.projectMembers = append(f.projectMembers,
				coreapi.ProjectGrant{GranteeId: "01A", GranteeType: "account", Role: "read", Source: "direct"},
				coreapi.ProjectGrant{GranteeId: "01B", GranteeType: "account", Role: "read", Source: "direct"})
		}, shared: "project my-sessions has 2 other account or team grants"},
		"project team": {mutate: func(f *fakePersonalCore) {
			f.projectMembers = append(f.projectMembers, coreapi.ProjectGrant{GranteeId: "01TEAM", GranteeType: "team", Role: "read", Source: "direct"})
		}, shared: "project my-sessions has 1 other account or team grant"},
		"project collaborators": {mutate: func(f *fakePersonalCore) {
			f.projectCollaborators = append(f.projectCollaborators, coreapi.ProjectCollaborator{AccountId: "01C"})
		}, shared: "project my-sessions has 1 other collaborator"},
		"repo grants": {mutate: func(f *fakePersonalCore) {
			f.repoGrants = append(f.repoGrants, coreapi.RepoGrant{GranteeId: "01D", GranteeType: "account", Role: "read", Source: "direct"})
		}, shared: "the repository has 1 other account or team grant"},
		"repo collaborators": {mutate: func(f *fakePersonalCore) {
			f.repoCollaborators = append(f.repoCollaborators, coreapi.RepoCollaborator{AccountId: "01E", Role: coreapi.RepoCollaboratorRoleReader})
		}, shared: "the repository has 1 other collaborator"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := defaultFakePersonalCore()
			tc.mutate(f)
			check, err := checkPersonalRepo(t.Context(), f.client(t), "my-sessions", "checkpoints")
			require.NoError(t, err)
			require.NoError(t, check.SharingErr)
			assert.Equal(t, testPersonalURL, check.URL)
			if tc.shared == "" {
				assert.Empty(t, check.Shared)
				return
			}
			require.Len(t, check.Shared, 1)
			assert.Contains(t, check.Shared[0], tc.shared)
		})
	}
}

// A sharing lookup that fails, or a grant whose grantee cannot be
// classified, is never read as private.
func TestCheckPersonalRepo_SharingFailsClosed(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*fakePersonalCore){
		"me fails":                      func(f *fakePersonalCore) { f.fail = "/me" },
		"project fails":                 func(f *fakePersonalCore) { f.fail = "/projects/" + testPersonalProject },
		"project members fail":          func(f *fakePersonalCore) { f.fail = "/projects/" + testPersonalProject + "/members" },
		"project collaborators fail":    func(f *fakePersonalCore) { f.fail = "/projects/" + testPersonalProject + "/collaborators" },
		"repo grants fail":              func(f *fakePersonalCore) { f.fail = "/repos/" + testPersonalRepoID + "/grants" },
		"repo collaborators fail":       func(f *fakePersonalCore) { f.fail = "/repos/" + testPersonalRepoID + "/collaborators" },
		"unknown project grantee":       func(f *fakePersonalCore) { f.projectMembers[0].GranteeType = "service_account" },
		"account grant without id":      func(f *fakePersonalCore) { f.repoGrants[0].GranteeId = "" },
		"unknown repo grantee":          func(f *fakePersonalCore) { f.repoGrants[0].GranteeType = "group" },
		"project collaborator no id":    func(f *fakePersonalCore) { f.projectCollaborators[0].AccountId = "" },
		"repository collaborator no id": func(f *fakePersonalCore) { f.repoCollaborators[0].AccountId = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := defaultFakePersonalCore()
			mutate(f)
			check, err := checkPersonalRepo(t.Context(), f.client(t), "my-sessions", "checkpoints")
			require.NoError(t, err)
			require.Error(t, check.SharingErr)

			ps := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID}
			_, err = personalRepoTarget(t.Context(), f.client(t), ps)
			require.Error(t, err, "an upload must not proceed on an unchecked repository")
		})
	}
}

// No push access, and a missing or spoofable cluster host, are refused.
func TestCheckPersonalRepo_FailsClosed(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*fakePersonalCore){
		"no push":        func(f *fakePersonalCore) { f.canPush = false },
		"no host":        func(f *fakePersonalCore) { f.clusterHost = "" },
		"spoofed host":   func(f *fakePersonalCore) { f.clusterHost = "real.entire.io@evil.example" },
		"host with path": func(f *fakePersonalCore) { f.clusterHost = "real.entire.io/x" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := defaultFakePersonalCore()
			mutate(f)
			_, err := checkPersonalRepo(t.Context(), f.client(t), "my-sessions", "checkpoints")
			require.Error(t, err)
			_, err = personalRepoTarget(t.Context(), f.client(t), testPersonalStoreSetting())
			require.Error(t, err)
		})
	}
}

func testPersonalStoreSetting() *settings.PersonalStore {
	return &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID}
}

// Uploads resolve the configured repository by ID and re-check, every time,
// that nobody else can read it; there is no way to allow a shared one.
func TestPersonalRepoTarget(t *testing.T) {
	t.Parallel()
	url, err := personalRepoTarget(t.Context(), defaultFakePersonalCore().client(t), testPersonalStoreSetting())
	require.NoError(t, err)
	assert.Equal(t, testPersonalURL, url)

	for name, mutate := range map[string]func(*fakePersonalCore){
		"public":      func(f *fakePersonalCore) { f.visibility = "public" },
		"org project": func(f *fakePersonalCore) { f.ownerType, f.ownerID = coreapi.ProjectOwnerTypeOrg, "01ORG" },
		"other reader": func(f *fakePersonalCore) {
			f.repoCollaborators = append(f.repoCollaborators, coreapi.RepoCollaborator{AccountId: "01E", Role: coreapi.RepoCollaboratorRoleReader})
		},
		"other team grant": func(f *fakePersonalCore) {
			f.repoGrants = append(f.repoGrants, coreapi.RepoGrant{GranteeId: "01T", GranteeType: "team"})
		},
	} {
		f := defaultFakePersonalCore()
		mutate(f)
		_, err = personalRepoTarget(t.Context(), f.client(t), testPersonalStoreSetting())
		require.ErrorIs(t, err, errPersonalRepoShared, name)
	}

	missing := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/gone", RepoID: "01MISSING"}
	_, err = personalRepoTarget(t.Context(), defaultFakePersonalCore().client(t), missing)
	require.Error(t, err)
}

// personalRepoTestEnv isolates the user config and data directories and
// writes one session ref outside any repository, which queues it. Sets
// process state, so callers are not parallel.
func personalRepoTestEnv(t *testing.T) (configDir, dataDir string) {
	t.Helper()
	dataDir = personalStoreWithSession(t)
	return os.Getenv(userdirs.EnvConfigDir), dataDir
}

func savePersonalStoreForTest(t *testing.T) {
	t.Helper()
	require.NoError(t, settings.SavePersonalStore(t.Context(), *testPersonalStoreSetting()))
}

func unpushedSessions(t *testing.T) int {
	t.Helper()
	n, err := strategy.PersonalStoreUnpushed(t.Context())
	require.NoError(t, err)
	return n
}

// set refuses a repository anyone else can read, or one it could not check,
// writing nothing. A private one is saved, the existing sessions queued
// (unless --no-backfill) and an upload started.
func TestRunPersonalRepoSet(t *testing.T) {
	configDir, _ := personalRepoTestEnv(t)
	userFile := filepath.Join(configDir, usersettings.FileName)
	drains := 0
	startDrain := func(context.Context) error { drains++; return nil }
	lock, err := strategy.LockPersonalStore(t.Context(), strategy.PersonalStoreLockWait, nil)
	require.NoError(t, err)
	_, err = lock.DropQueued(t.Context())
	lock.Release()
	require.NoError(t, err)

	shared := defaultFakePersonalCore()
	shared.repoCollaborators = append(shared.repoCollaborators, coreapi.RepoCollaborator{AccountId: "01OTHER", Role: coreapi.RepoCollaboratorRoleReader})
	unchecked := defaultFakePersonalCore()
	unchecked.fail = "/repos/" + testPersonalRepoID + "/grants"
	for _, f := range []*fakePersonalCore{shared, unchecked} {
		var out bytes.Buffer
		err := runPersonalRepoSet(t.Context(), &out, f.client(t), "my-sessions", "checkpoints", false, startDrain)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only you own")
		_, statErr := os.Stat(userFile)
		assert.True(t, os.IsNotExist(statErr), "a refused set must write nothing")
	}
	assert.Zero(t, drains)

	require.NoError(t, strategy.SetPersonalStoreUploadBlocked("the previous repository was shared"))
	var out bytes.Buffer
	private := defaultFakePersonalCore()
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, private.client(t), "my-sessions", "checkpoints", false, startDrain))
	assert.Contains(t, out.String(), "Queued 1 existing session")
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	require.NotNil(t, ps)
	assert.Equal(t, *testPersonalStoreSetting(), *ps)
	assert.Equal(t, 1, drains)
	assert.Equal(t, 1, unpushedSessions(t))
	held, err := strategy.PersonalStoreUploadBlocked()
	require.NoError(t, err)
	assert.Empty(t, held, "a new setting drops the previous repository's hold")

	out.Reset()
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, private.client(t), "my-sessions", "checkpoints", true, startDrain))
	assert.Contains(t, out.String(), "1 existing session stays local only")
	assert.Zero(t, unpushedSessions(t))
	assert.Equal(t, 2, drains)
}

// The session ref child starts an upload only when a personal repository is
// set.
func TestStartPersonalRepoDrainIfSet(t *testing.T) {
	personalRepoTestEnv(t)
	drains := 0
	start := func(context.Context) error { drains++; return nil }
	startPersonalRepoDrainIfSet(t.Context(), start)
	assert.Zero(t, drains, "no upload without a personal repository")
	savePersonalStoreForTest(t)
	startPersonalRepoDrainIfSet(t.Context(), start)
	assert.Equal(t, 1, drains)
}

func TestRunPersonalRepoPush_Unset(t *testing.T) {
	personalRepoTestEnv(t)
	var out bytes.Buffer
	called := false
	err := runPersonalRepoPush(t.Context(), &out, func(context.Context) (*coreapi.Client, error) {
		called = true
		return nil, assert.AnError
	})
	require.NoError(t, err)
	assert.False(t, called, "no control-plane call without a personal repository")
	assert.Contains(t, out.String(), "No personal repository is set")
}

// A repository someone else can now read, or one that cannot be checked,
// leaves the sessions queued and records why; status and doctor say so and
// name the remedy.
func TestRunPersonalRepoPush_HeldBackStaysQueued(t *testing.T) {
	personalRepoTestEnv(t)
	savePersonalStoreForTest(t)

	// Ordered: the doctor check below reads the reason the last one recorded.
	for _, tc := range []struct {
		name   string
		mutate func(*fakePersonalCore)
	}{
		{"no URL", func(f *fakePersonalCore) { f.clusterHost = "real.entire.io@evil.example" }},
		{"unchecked", func(f *fakePersonalCore) { f.fail = "/projects/" + testPersonalProject + "/members" }},
		{"now shared", func(f *fakePersonalCore) { f.visibility = "public" }},
	} {
		f := defaultFakePersonalCore()
		tc.mutate(f)
		var out bytes.Buffer
		err := runPersonalRepoPush(t.Context(), &out, f.newClient(t))
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), "stay queued", tc.name)
		assert.Equal(t, 1, unpushedSessions(t), tc.name)
		held, err := strategy.PersonalStoreUploadBlocked()
		require.NoError(t, err)
		assert.NotEmpty(t, held, tc.name)
	}

	shared := defaultFakePersonalCore()
	shared.visibility = "public"
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, true, shared.newClient(t)))
	var st personalRepoStatus
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	require.NotNil(t, st.Uploadable)
	assert.False(t, *st.Uploadable)
	assert.Contains(t, st.HeldBack, "can now be read by others")
	assert.Equal(t, 1, st.Unpushed)
	assert.Equal(t, personalRepoPushRemedy, st.Remedy)

	out.Reset()
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, false, shared.newClient(t)))
	assert.Contains(t, out.String(), "Uploads: held back")
	assert.Contains(t, out.String(), "Upload them now: "+personalRepoPushRemedy)

	out.Reset()
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	reportPersonalStore(cmd)
	assert.Contains(t, out.String(), "Uploading to et/my-sessions/checkpoints; 1 waiting")
	assert.Contains(t, out.String(), "Last upload held back: ")
	assert.Contains(t, out.String(), "can now be read by others")
}

// An upload finding the lock held and another upload already waiting exits
// quietly; it does not clear the queue.
func TestRunPersonalRepoPush_LockBusy(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	savePersonalStoreForTest(t)
	root, err := os.OpenRoot(filepath.Join(dataDir, "personal"))
	require.NoError(t, err)
	defer root.Close()
	for _, name := range []string{".push.lock", ".push.wait"} {
		release, err := flock.TryAcquireIn(root, name)
		require.NoError(t, err)
		defer release()
	}

	var out bytes.Buffer
	require.NoError(t, runPersonalRepoPush(t.Context(), &out, defaultFakePersonalCore().newClient(t)))
	assert.Contains(t, out.String(), "Another upload is running")
	assert.Equal(t, 1, unpushedSessions(t))
}

// An upload that waits for a running one starts its push timeout once it
// holds the lock: the wait does not eat into the time its push gets.
func TestRunPersonalRepoPush_TimeoutStartsAfterLockWait(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	savePersonalStoreForTest(t)
	root, err := os.OpenRoot(filepath.Join(dataDir, "personal"))
	require.NoError(t, err)
	defer root.Close()
	release, err := flock.TryAcquireIn(root, ".push.lock")
	require.NoError(t, err)
	const held = 300 * time.Millisecond
	time.AfterFunc(held, release)

	start := time.Now()
	var deadline time.Time
	var hasDeadline bool
	var out bytes.Buffer
	err = runPersonalRepoPush(t.Context(), &out, func(ctx context.Context) (*coreapi.Client, error) {
		deadline, hasDeadline = ctx.Deadline()
		return nil, assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	require.True(t, hasDeadline, "the upload's work runs under its push timeout")
	assert.True(t, deadline.After(start.Add(held+personalRepoPushTimeout)),
		"deadline %v: the push timeout started before the lock wait ended", deadline.Sub(start))
}

// disable waits for a running upload, saying so, then clears the setting and
// keeps the local store.
func TestRunPersonalRepoDisable_WaitsForRunningUpload(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	savePersonalStoreForTest(t)
	root, err := os.OpenRoot(filepath.Join(dataDir, "personal"))
	require.NoError(t, err)
	defer root.Close()
	release, err := flock.TryAcquireIn(root, ".push.lock")
	require.NoError(t, err)
	time.AfterFunc(200*time.Millisecond, release)

	var out bytes.Buffer
	require.NoError(t, runPersonalRepoDisable(t.Context(), &out))
	assert.Contains(t, out.String(), personalRepoLockWaitNote)
	assert.Contains(t, out.String(), "no longer uploaded")
	assert.Contains(t, out.String(), "Uploaded sessions stay in et/my-sessions/checkpoints")
	assert.Contains(t, out.String(), "1 local session stays")
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	assert.Nil(t, ps)

	out.Reset()
	require.NoError(t, runPersonalRepoDisable(t.Context(), &out))
	assert.Contains(t, out.String(), "No personal repository is set")
}

// disable clears a block that no longer loads.
func TestRunPersonalRepoDisable_ClearsInvalidBlock(t *testing.T) {
	configDir, _ := personalRepoTestEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName),
		[]byte(`{"personal_store": {"provider": "github"}, "global_enable": true}`), 0o600))
	_, err := settings.LoadPersonalStore(t.Context())
	require.Error(t, err)
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoDisable(t.Context(), &out))
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	assert.Nil(t, ps)
}

// Status with nothing set says so, in text and JSON, without a Core call.
func TestRunPersonalRepoStatus_Unset(t *testing.T) {
	personalRepoTestEnv(t)
	noCore := func(context.Context) (*coreapi.Client, error) { return nil, errors.New("no core") }
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, false, noCore))
	assert.Contains(t, out.String(), "Personal repository: not set")
	assert.Contains(t, out.String(), "Local store: 1 session")

	out.Reset()
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, true, noCore))
	var st personalRepoStatus
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	assert.Empty(t, st.Repo)
	assert.Nil(t, st.Uploadable)
	assert.Equal(t, 1, st.Sessions)
	assert.Empty(t, st.Remedy)
}

// Status of a usable repository reports it ready.
func TestRunPersonalRepoStatus_Ready(t *testing.T) {
	personalRepoTestEnv(t)
	savePersonalStoreForTest(t)
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, true, defaultFakePersonalCore().newClient(t)))
	var st personalRepoStatus
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	assert.Equal(t, "et/my-sessions/checkpoints", st.Repo)
	require.NotNil(t, st.Uploadable)
	assert.True(t, *st.Uploadable)
	assert.Equal(t, 1, st.Sessions)
	assert.Equal(t, 1, st.Unpushed)

	out.Reset()
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, false, defaultFakePersonalCore().newClient(t)))
	assert.Contains(t, out.String(), "Uploads: ready")
}

func TestPersonalRepoGroup_AcceptsInsecureHTTPFlag(t *testing.T) {
	t.Parallel()
	group := newPersonalRepoGroupCmd()
	for _, name := range []string{"set", "status", "push"} {
		cmd, _, err := group.Find([]string{name})
		require.NoError(t, err)
		require.NoError(t, cmd.ParseFlags([]string{"--insecure-http-auth"}), name)
		assert.True(t, insecureHTTPRequested(cmd), name)
	}
}

// With --insecure-http-auth, a personal-repo command turns on plain-HTTP token
// exchange before it builds its Core client; without it, never.
// Not parallel: sets the environment and swaps package-level seams.
func TestPersonalRepoStatus_InsecureHTTPBeforeClient(t *testing.T) {
	personalRepoTestEnv(t)
	savePersonalStoreForTest(t)
	var enabled bool
	prevEnable, prevClient := enableInsecureHTTP, activeCoreClient
	t.Cleanup(func() { enableInsecureHTTP, activeCoreClient = prevEnable, prevClient })
	enableInsecureHTTP = func() { enabled = true }
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"status", "--json", "--insecure-http-auth"}, true},
		{[]string{"status", "--json"}, false},
	} {
		enabled = false
		var atClient []bool
		activeCoreClient = func(context.Context) (*coreapi.Client, error) {
			atClient = append(atClient, enabled)
			return nil, errors.New("no core in this test")
		}
		group := newPersonalRepoGroupCmd()
		group.SetArgs(tc.args)
		group.SetOut(io.Discard)
		group.SetErr(io.Discard)
		require.NoError(t, group.ExecuteContext(t.Context()), tc.args)
		assert.Equal(t, []bool{tc.want}, atClient, tc.args)
	}
}

// The upload drops repository and object-store selectors and environment
// tokens, and keeps everything else.
func TestClearPersonalRepoPushEnv(t *testing.T) {
	cleared := []string{
		"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_REPLACE_REF_BASE",
		auth.EnvTokenVar, remote.CheckpointTokenEnvVar,
	}
	for _, name := range cleared {
		t.Setenv(name, "x")
	}
	t.Setenv("ENTIRE_PERSONAL_REPO_TEST_KEEP", "kept")
	clearPersonalRepoEnv()
	for _, name := range cleared {
		_, ok := os.LookupEnv(name)
		assert.False(t, ok, name)
	}
	assert.Equal(t, "kept", os.Getenv("ENTIRE_PERSONAL_REPO_TEST_KEEP"))
}

// The detached upload runs `personal-repo push --background` in the data
// directory, without repository selectors; an unusable data directory starts
// nothing and is reported.
func TestPersonalRepoDrainCommand(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	t.Setenv("GIT_DIR", "/elsewhere/.git")
	t.Setenv("GIT_INDEX_FILE", "/elsewhere/index")
	t.Setenv("ENTIRE_PERSONAL_REPO_TEST_KEEP", "kept")
	dir, env, args, err := personalRepoDrainCommand()
	require.NoError(t, err)
	assert.Equal(t, dataDir, dir)
	assert.Equal(t, []string{"personal-repo", "push", "--background"}, args)
	assert.Contains(t, env, "ENTIRE_PERSONAL_REPO_TEST_KEEP=kept")
	for _, kv := range env {
		assert.False(t, strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_INDEX_FILE="), kv)
	}
	cmd, _, err := NewRootCmd().Find(args)
	require.NoError(t, err)
	assert.Equal(t, "push", cmd.Name(), "the argv names a real command")
	require.NotNil(t, cmd.Flags().Lookup("background"))

	t.Setenv(userdirs.EnvDataDir, "relative/data")
	_, _, _, err = personalRepoDrainCommand()
	require.Error(t, err)
	require.Error(t, spawnPersonalRepoDrain(t.Context()))
}

// A queue change that fails restores the previous setting and leaves the
// queue as it was; when the previous setting could not be read, the setting
// is removed rather than left pointing uploads somewhere new.
func TestRunPersonalRepoSet_QueueFailureRollsBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	configDir, dataDir := personalRepoTestEnv(t)
	store := filepath.Join(dataDir, "personal", "sessions.git")
	f := defaultFakePersonalCore()
	noDrain := func(context.Context) error { return nil }
	set := func(noBackfill bool) error {
		t.Helper()
		require.NoError(t, os.Chmod(store, 0o500))
		defer func() { require.NoError(t, os.Chmod(store, 0o700)) }()
		var out bytes.Buffer
		return runPersonalRepoSet(t.Context(), &out, f.client(t), "my-sessions", "checkpoints", noBackfill, noDrain)
	}

	require.NoError(t, settings.SavePersonalStore(t.Context(), settings.PersonalStore{
		Provider: settings.PersonalStoreProviderEntire, Repo: "old/repo", RepoID: "01OLDREPO",
	}))
	err := set(true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "leave existing sessions local")
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	require.NotNil(t, ps)
	assert.Equal(t, "old/repo", ps.Repo, "the previous setting is restored")
	assert.Equal(t, 1, unpushedSessions(t), "the queue is as it was")

	require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName),
		[]byte(`{"personal_store": {"provider": "github", "repo": "a/b", "repo_id": "01X"}}`), 0o600))
	err = set(false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uploads are off")
	ps, err = settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	assert.Nil(t, ps, "the setting is removed")
}

// set and status check the repository as the same identity the upload pushes
// with, the `entire login`: an exported ENTIRE_TOKEN is dropped before the
// Core client is built. Not parallel: sets the environment and swaps a seam.
func TestPersonalRepoCommands_IgnoreEnvToken(t *testing.T) {
	personalRepoTestEnv(t)
	savePersonalStoreForTest(t)
	prevClient := activeCoreClient
	t.Cleanup(func() { activeCoreClient = prevClient })
	for _, args := range [][]string{{"status", "--json"}, {"set", "et/my-sessions/checkpoints"}} {
		t.Setenv(auth.EnvTokenVar, "ci-token")
		var tokenAtClient []string
		activeCoreClient = func(context.Context) (*coreapi.Client, error) {
			tokenAtClient = append(tokenAtClient, os.Getenv(auth.EnvTokenVar))
			return nil, errors.New("no core in this test")
		}
		group := newPersonalRepoGroupCmd()
		group.SetArgs(args)
		group.SetOut(io.Discard)
		group.SetErr(io.Discard)
		_ = group.ExecuteContext(t.Context()) //nolint:errcheck // set fails without Core; the client call is what is checked
		assert.Equal(t, []string{""}, tokenAtClient, args)
	}
}

// The upload's per-pass check skips only the first pass, which runs right
// after runPersonalRepoPush's own check; a repository that turns shared
// before a later pass stops the drain and records why.
func TestPersonalRepoRecheck_LaterPassesCheckAgain(t *testing.T) {
	personalRepoTestEnv(t)
	f := defaultFakePersonalCore()
	f.visibility = "public"
	recheck := personalRepoRecheck(f.client(t), testPersonalStoreSetting())
	require.NoError(t, recheck(t.Context()), "the first pass was just checked")
	require.ErrorIs(t, recheck(t.Context()), errPersonalRepoShared)
	held, err := strategy.PersonalStoreUploadBlocked()
	require.NoError(t, err)
	assert.Contains(t, held, "can now be read by others")
}

// git cannot push between object formats, so a repository whose format is
// not the personal store's is refused: set saves nothing and status says
// uploads cannot proceed.
func TestPersonalRepo_RefusesAnotherObjectFormat(t *testing.T) {
	configDir, _ := personalRepoTestEnv(t)
	f := defaultFakePersonalCore()
	f.objectFormat = "sha256"
	var out bytes.Buffer
	err := runPersonalRepoSet(t.Context(), &out, f.client(t), "my-sessions", "checkpoints", false,
		func(context.Context) error { t.Fatal("no upload starts"); return nil })
	require.ErrorContains(t, err, "sha256")
	_, statErr := os.Stat(filepath.Join(configDir, usersettings.FileName))
	if statErr == nil {
		ps, loadErr := settings.LoadPersonalStore(t.Context())
		require.NoError(t, loadErr)
		assert.Nil(t, ps, "nothing saved")
	}

	savePersonalStoreForTest(t)
	ok, why := personalRepoUploadable(t.Context(), f.client(t), testPersonalStoreSetting())
	assert.False(t, ok)
	assert.Contains(t, why, "sha256")

	f.objectFormat = "SHA1"
	ok, why = personalRepoUploadable(t.Context(), f.client(t), testPersonalStoreSetting())
	assert.True(t, ok, why)
}
