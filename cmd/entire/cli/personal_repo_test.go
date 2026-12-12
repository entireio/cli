package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

const (
	testPersonalAccount = "01ACCOUNTME"
	testPersonalProject = "01PROJECT"
	testPersonalRepoID  = "01REPOSESSIONS"
)

// fakePersonalCore is a control plane holding one native repository,
// et/my-sessions/checkpoints, with the sharing the test sets.
type fakePersonalCore struct {
	visibility   string
	canPush      bool
	clusterHost  string
	ownerType    coreapi.ProjectOwnerType
	ownerID      string
	otherMembers int
}

func defaultFakePersonalCore() *fakePersonalCore {
	return &fakePersonalCore{
		visibility:  "private",
		canPush:     true,
		clusterHost: "aws-us-east-2.entire.io",
		ownerType:   coreapi.ProjectOwnerTypeAccount,
		ownerID:     testPersonalAccount,
	}
}

func (f *fakePersonalCore) client(t *testing.T) *coreapi.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch strings.TrimPrefix(r.URL.Path, "/api/v1") {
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
		case "/projects/" + testPersonalProject:
			body = &coreapi.Project{
				ID: testPersonalProject, Name: "my-sessions", OwnerId: f.ownerID, OwnerType: f.ownerType,
				OwnerName: coreapi.NewOptString("someone"), CreatedAt: time.Unix(0, 0).UTC(), Region: "us",
			}
		case "/projects/" + testPersonalProject + "/members":
			members := []coreapi.ProjectGrant{{GranteeId: testPersonalAccount, GranteeType: "account", Role: "admin", Source: "owner"}}
			for i := range f.otherMembers {
				members = append(members, coreapi.ProjectGrant{GranteeId: "01OTHER" + string(rune('A'+i)), GranteeType: "account", Role: "read", Source: "direct"})
			}
			body = &coreapi.ListProjectMembersOutputBody{Members: members}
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
	c, err := coreapi.NewWithBearer(srv.URL, "tok")
	require.NoError(t, err)
	return c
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
		"other members":      {mutate: func(f *fakePersonalCore) { f.otherMembers = 2 }, shared: "2 other members"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := defaultFakePersonalCore()
			tc.mutate(f)
			check, err := checkPersonalRepo(t.Context(), f.client(t), "my-sessions", "checkpoints")
			require.NoError(t, err)
			assert.Equal(t, "entire://aws-us-east-2.entire.io/et/my-sessions/checkpoints", check.URL)
			if tc.shared == "" {
				assert.Empty(t, check.Shared)
				return
			}
			require.Len(t, check.Shared, 1)
			assert.Contains(t, check.Shared[0], tc.shared)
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
		})
	}
}

// The configured repository is resolved by ID at upload time; a bad host
// leaves the checkpoints queued rather than build a URL.
func TestPersonalRepoURL_FailsClosed(t *testing.T) {
	t.Parallel()
	ps := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID}
	f := defaultFakePersonalCore()
	url, err := personalRepoURL(t.Context(), f.client(t), ps)
	require.NoError(t, err)
	assert.Equal(t, "entire://aws-us-east-2.entire.io/et/my-sessions/checkpoints", url)

	f = defaultFakePersonalCore()
	f.clusterHost = "real.entire.io@evil.example"
	_, err = personalRepoURL(t.Context(), f.client(t), ps)
	require.Error(t, err)

	missing := &settings.PersonalStore{Provider: settings.PersonalStoreProviderEntire, Repo: "my-sessions/gone", RepoID: "01MISSING"}
	_, err = personalRepoURL(t.Context(), defaultFakePersonalCore().client(t), missing)
	require.Error(t, err)
}

// set refuses a shared repository unless --allow-shared, writing nothing;
// with it, or for a private one, it saves the block. Sets the user config and
// data directories, so not parallel.
func TestRunPersonalRepoSet(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	t.Setenv(userdirs.EnvDataDir, t.TempDir())
	userFile := filepath.Join(configDir, usersettings.FileName)

	shared := defaultFakePersonalCore()
	shared.otherMembers = 1
	var out bytes.Buffer
	err := runPersonalRepoSet(t.Context(), &out, shared.client(t), "my-sessions", "checkpoints", false, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--allow-shared")
	_, statErr := os.Stat(userFile)
	assert.True(t, os.IsNotExist(statErr), "a refused set must write nothing")

	out.Reset()
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, shared.client(t), "my-sessions", "checkpoints", true, false))
	assert.Contains(t, out.String(), "Warning:")
	ps, err := settings.LoadPersonalStore(t.Context())
	require.NoError(t, err)
	require.NotNil(t, ps)
	assert.Equal(t, settings.PersonalStore{Provider: "entire", Repo: "my-sessions/checkpoints", RepoID: testPersonalRepoID}, *ps)

	out.Reset()
	require.NoError(t, runPersonalRepoSet(t.Context(), &out, defaultFakePersonalCore().client(t), "my-sessions", "checkpoints", false, true))
	assert.NotContains(t, out.String(), "Warning:")
	assert.Contains(t, out.String(), "et/my-sessions/checkpoints")
}
