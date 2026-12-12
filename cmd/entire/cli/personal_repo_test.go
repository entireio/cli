package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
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
	visibility  string
	canPush     bool
	clusterHost string
	ownerType   coreapi.ProjectOwnerType
	ownerID     string

	projectMembers       []coreapi.ProjectGrant
	projectCollaborators []coreapi.ProjectCollaborator
	repoGrants           []coreapi.RepoGrant
	repoCollaborators    []coreapi.RepoCollaborator
	// fail answers this path (without /api/v1) with a server error.
	fail string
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1")
		if f.fail != "" && path == f.fail {
			http.Error(w, `{"title":"boom","status":500}`, http.StatusInternalServerError)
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
				Capabilities: coreapi.NewOptRepoCapabilities(coreapi.RepoCapabilities{CanPull: true, CanPush: f.canPush}),
				Placements:   []coreapi.RepoPlacement{},
			}
		case "/repos/" + testPersonalRepoID + "/grants":
			body = &coreapi.ListRepoGrantsOutputBody{Grants: f.repoGrants}
		case "/repos/" + testPersonalRepoID + "/collaborators":
			body = &coreapi.ListRepoCollaboratorsOutputBody{Collaborators: f.repoCollaborators}
		case "/projects/" + testPersonalProject:
			body = &coreapi.Project{
				ID: testPersonalProject, Name: "my-sessions", OwnerId: f.ownerID, OwnerType: f.ownerType,
				OwnerName: coreapi.NewOptString("someone"), CreatedAt: time.Unix(0, 0).UTC(), Region: "us",
			}
		case "/projects/" + testPersonalProject + "/members":
			body = &coreapi.ListProjectMembersOutputBody{Members: f.projectMembers}
		case "/projects/" + testPersonalProject + "/collaborators":
			body = &coreapi.ListProjectCollaboratorsOutputBody{Collaborators: f.projectCollaborators}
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
	return srv.URL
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

// No push access, and a missing or spoofable cluster host, are refused
// outright: --allow-shared does not reach them.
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
			ps := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID, AllowShared: true}
			_, err = personalRepoTarget(t.Context(), f.client(t), ps)
			require.Error(t, err)
		})
	}
}

// Uploads resolve the configured repository by ID and re-check sharing each
// time, unless the user allowed a shared one.
func TestPersonalRepoTarget(t *testing.T) {
	t.Parallel()
	ps := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID}
	url, err := personalRepoTarget(t.Context(), defaultFakePersonalCore().client(t), ps)
	require.NoError(t, err)
	assert.Equal(t, testPersonalURL, url)

	shared := defaultFakePersonalCore()
	shared.visibility = "public"
	_, err = personalRepoTarget(t.Context(), shared.client(t), ps)
	require.ErrorIs(t, err, errPersonalRepoShared)
	assert.Contains(t, err.Error(), "--allow-shared")

	allowed := *ps
	allowed.AllowShared = true
	url, err = personalRepoTarget(t.Context(), shared.client(t), &allowed)
	require.NoError(t, err)
	assert.Equal(t, testPersonalURL, url)

	missing := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/gone", RepoID: "01MISSING"}
	_, err = personalRepoTarget(t.Context(), defaultFakePersonalCore().client(t), missing)
	require.Error(t, err)
}

// personalRepoTestEnv isolates the user config and data directories and runs
// outside any repository. Sets process state, so callers are not parallel.
func personalRepoTestEnv(t *testing.T) (configDir, dataDir string) {
	t.Helper()
	configDir, dataDir = t.TempDir(), t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	t.Setenv(userdirs.EnvDataDir, dataDir)
	t.Chdir(t.TempDir())
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	return configDir, dataDir
}

// writeTestPersonalCheckpoint writes one personal checkpoint, which queues it.
func writeTestPersonalCheckpoint(t *testing.T, startDrain func(context.Context) error) {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o600))
	require.NoError(t, runPersonalCheckpoint(context.Background(), "sess-1", "Claude Code", transcript, "aaaaaaaaaaaa", startDrain))
}

func savePersonalStoreForTest(t *testing.T) {
	t.Helper()
	require.NoError(t, settings.SavePersonalStore(t.Context(), settings.PersonalStore{
		Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID,
	}))
}

// set refuses a shared or unchecked repository unless --allow-shared,
// writing nothing; with it, it records allow_shared. It backfills the local
// store unless --no-backfill, and starts an upload.
func TestRunPersonalRepoSet(t *testing.T) {
	configDir, _ := personalRepoTestEnv(t)
	userFile := filepath.Join(configDir, usersettings.FileName)
	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	drains := 0
	startDrain := func(context.Context) error { drains++; return nil }

	shared := defaultFakePersonalCore()
	shared.repoCollaborators = append(shared.repoCollaborators, coreapi.RepoCollaborator{AccountId: "01OTHER", Role: coreapi.RepoCollaboratorRoleReader})
	unchecked := defaultFakePersonalCore()
	unchecked.fail = "/repos/" + testPersonalRepoID + "/grants"
	for _, f := range []*fakePersonalCore{shared, unchecked} {
		var out bytes.Buffer
		err := runPersonalRepoSet(t.Context(), &out, f.client(t), "my-sessions", "checkpoints", false, false, startDrain)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--allow-shared")
		_, statErr := os.Stat(userFile)
		assert.True(t, os.IsNotExist(statErr), "a refused set must write nothing")
	}
	assert.Zero(t, drains)

	var out bytes.Buffer
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, shared.client(t), "my-sessions", "checkpoints", true, false, startDrain))
	assert.Contains(t, out.String(), "Warning:")
	assert.Contains(t, out.String(), "Queued 1 existing checkpoint")
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	require.NotNil(t, ps)
	assert.Equal(t, settings.PersonalStore{Provider: "entire", Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID, AllowShared: true}, *ps)
	assert.Equal(t, 1, drains)

	out.Reset()
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, defaultFakePersonalCore().client(t), "my-sessions", "checkpoints", false, true, startDrain))
	assert.NotContains(t, out.String(), "Warning:")
	assert.NotContains(t, out.String(), "Queued")
	ps, err = settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	assert.False(t, ps.AllowShared, "a later set without --allow-shared withdraws the consent")
	assert.Equal(t, 2, drains)
}

// The personal checkpoint child starts an upload after writing, only when a
// personal repository is set.
func TestRunPersonalCheckpoint_StartsDrainOnlyWhenSet(t *testing.T) {
	personalRepoTestEnv(t)
	drains := 0
	writeTestPersonalCheckpoint(t, func(context.Context) error { drains++; return nil })
	assert.Zero(t, drains, "no upload without a personal repository")

	savePersonalStoreForTest(t)
	writeTestPersonalCheckpoint(t, func(context.Context) error { drains++; return nil })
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

// An unusable repository leaves the checkpoints queued and records why, and
// status and doctor say so and name the remedy.
func TestRunPersonalRepoPush_HeldBackStaysQueued(t *testing.T) {
	personalRepoTestEnv(t)
	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	savePersonalStoreForTest(t)

	// Ordered: the doctor check below reads the reason the last one recorded.
	for _, tc := range []struct {
		name   string
		mutate func(*fakePersonalCore)
	}{
		{"no URL", func(f *fakePersonalCore) { f.clusterHost = "real.entire.io@evil.example" }},
		{"now shared", func(f *fakePersonalCore) { f.visibility = "public" }},
	} {
		name := tc.name
		f := defaultFakePersonalCore()
		tc.mutate(f)
		var out bytes.Buffer
		err := runPersonalRepoPush(t.Context(), &out, f.newClient(t))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "stay queued", name)
		unpushed, err := strategy.PersonalStoreUnpushed(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, unpushed, name)
		held, err := strategy.PersonalStoreUploadBlocked()
		require.NoError(t, err)
		assert.NotEmpty(t, held, name)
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
	assert.Contains(t, out.String(), "Last upload held back: ")
	assert.Contains(t, out.String(), "can now be read by others")
	assert.Contains(t, out.String(), "Upload them now: "+personalRepoPushRemedy)
}

// A second upload finding the lock held exits quietly; it does not clear the
// queue.
func TestRunPersonalRepoPush_LockBusy(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	savePersonalStoreForTest(t)
	root, err := os.OpenRoot(filepath.Join(dataDir, "personal"))
	require.NoError(t, err)
	defer root.Close()
	release, err := flock.TryAcquireIn(root, ".push.lock")
	require.NoError(t, err)
	defer release()

	var out bytes.Buffer
	require.NoError(t, runPersonalRepoPush(t.Context(), &out, defaultFakePersonalCore().newClient(t)))
	assert.Contains(t, out.String(), "Another upload is running")
	unpushed, err := strategy.PersonalStoreUnpushed(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, unpushed)
}

// Status with nothing set and an empty store says so, in text and JSON.
func TestRunPersonalRepoStatus_Unset(t *testing.T) {
	personalRepoTestEnv(t)
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, false, defaultFakePersonalCore().newClient(t)))
	assert.Contains(t, out.String(), "Personal repository: not set")
	assert.Contains(t, out.String(), "Local store: empty")

	out.Reset()
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, true, defaultFakePersonalCore().newClient(t)))
	var st personalRepoStatus
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	assert.Empty(t, st.Repo)
	assert.Nil(t, st.Uploadable)
	assert.Empty(t, st.Remedy)
}

// Status of a usable repository reports it ready.
func TestRunPersonalRepoStatus_Ready(t *testing.T) {
	personalRepoTestEnv(t)
	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	savePersonalStoreForTest(t)
	var out bytes.Buffer
	require.NoError(t, runPersonalRepoStatus(t.Context(), &out, true, defaultFakePersonalCore().newClient(t)))
	var st personalRepoStatus
	require.NoError(t, json.Unmarshal(out.Bytes(), &st))
	assert.Equal(t, "my-sessions/checkpoints", st.Repo)
	require.NotNil(t, st.Uploadable)
	assert.True(t, *st.Uploadable)
	assert.Equal(t, 1, st.Checkpoints)
	assert.Equal(t, 1, st.Unpushed)
}

// disable removes the setting and keeps the local store.
func TestPersonalRepoDisable(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	run := func() string {
		t.Helper()
		var out bytes.Buffer
		cmd := newPersonalRepoDisableCmd()
		cmd.SetOut(&out)
		cmd.SetContext(t.Context())
		require.NoError(t, cmd.RunE(cmd, nil))
		return out.String()
	}
	assert.Contains(t, run(), "No personal repository is set")

	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	savePersonalStoreForTest(t)
	got := run()
	assert.Contains(t, got, "no longer uploaded")
	assert.Contains(t, got, "1 local checkpoint stay")
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	assert.Nil(t, ps)
	_, err = os.Stat(filepath.Join(dataDir, "personal", "checkpoints.git"))
	require.NoError(t, err)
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
	clearPersonalRepoPushEnv()
	for _, name := range cleared {
		_, ok := os.LookupEnv(name)
		assert.False(t, ok, name)
	}
	assert.Equal(t, "kept", os.Getenv("ENTIRE_PERSONAL_REPO_TEST_KEEP"))
}

// The upload-hold note is per store: none without one, cleared once uploads
// proceed.
func TestPersonalStoreUploadBlockedRoundTrip(t *testing.T) {
	_, dataDir := personalRepoTestEnv(t)
	require.NoError(t, strategy.SetPersonalStoreUploadBlocked("held"))
	held, err := strategy.PersonalStoreUploadBlocked()
	require.NoError(t, err)
	assert.Empty(t, held, "nothing is recorded without a store")

	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	require.NoError(t, strategy.SetPersonalStoreUploadBlocked("held"))
	held, err = strategy.PersonalStoreUploadBlocked()
	require.NoError(t, err)
	assert.Equal(t, "held", held)
	require.NoError(t, strategy.SetPersonalStoreUploadBlocked(""))
	held, err = strategy.PersonalStoreUploadBlocked()
	require.NoError(t, err)
	assert.Empty(t, held)
	root, err := os.OpenRoot(filepath.Join(dataDir, "personal"))
	require.NoError(t, err)
	defer root.Close()
	_, err = osroot.LstatNoSymlinks(root, "upload-blocked")
	require.ErrorIs(t, err, os.ErrNotExist)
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

// --no-backfill leaves the checkpoints already written local only: they
// leave the queue before the setting exists, and later ones queue as usual.
// A failed upload start is reported with the remedy.
func TestRunPersonalRepoSet_NoBackfill(t *testing.T) {
	personalRepoTestEnv(t)
	writeTestPersonalCheckpoint(t, func(context.Context) error { return nil })
	var out bytes.Buffer
	failStart := func(context.Context) error { return assert.AnError }
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, defaultFakePersonalCore().client(t), "my-sessions", "checkpoints", false, true, failStart))
	assert.Contains(t, out.String(), "1 existing checkpoint stay local only")
	assert.Contains(t, out.String(), "Could not start the upload")
	assert.Contains(t, out.String(), personalRepoPushRemedy)
	unpushed, err := strategy.PersonalStoreUnpushed(t.Context())
	require.NoError(t, err)
	assert.Zero(t, unpushed)

	transcript := filepath.Join(t.TempDir(), "s2.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"later"}}`+"\n"), 0o600))
	require.NoError(t, runPersonalCheckpoint(context.Background(), "sess-2", "Claude Code", transcript, "bbbbbbbbbbbb", func(context.Context) error { return nil }))
	unpushed, err = strategy.PersonalStoreUnpushed(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, unpushed)
}
