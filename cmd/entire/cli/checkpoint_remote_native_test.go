package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/stretchr/testify/require"
)

func placement(id, cell, jurisdiction, slug string) coreapi.RepoPlacement {
	return coreapi.RepoPlacement{ID: id, Cell: cell, Jurisdiction: jurisdiction, ClusterSlug: slug}
}

func resolution(provider, requested, fullName string, status coreapi.RepoResolutionStatus, primary string, placements ...coreapi.RepoPlacement) coreapi.RepoResolution {
	r := coreapi.RepoResolution{Provider: provider, RequestedFullName: requested, Status: status, Placements: placements}
	if fullName != "" {
		r.FullName = coreapi.NewOptString(fullName)
	}
	if primary != "" {
		r.Primaries = coreapi.NewOptRepoPrimaries(coreapi.RepoPrimaries{Processing: primary})
	}
	return r
}

var nativeTestHosts = map[string]string{
	"use2": "aws-us-east-2.entire.io",
	"euc1": "aws-eu-central-1.entire.io",
}

func TestAnalyzeNativeStore(t *testing.T) {
	t.Parallel()
	github := codeRepoReference("https://github.com/proj/app.git")
	native := codeRepoReference("entire://aws-us-east-2.entire.io/et/proj/app")
	storeUS := resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1",
		placement("s1", "us-1", "us", "use2"))
	storeEU := resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1",
		placement("s1", "eu-1", "eu", "euc1"))
	storeUS2 := resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1",
		placement("s1", "us-2", "us", "use2"))
	codeUS := resolution("github", "proj/app", "proj/app", coreapi.RepoResolutionStatusReady, "c1",
		placement("c1", "us-1", "us", "use2"))

	tests := []struct {
		name        string
		code        nativeCodeRef
		resolutions []coreapi.RepoResolution
		wantSev     []nativeStoreSeverity
		wantText    string
		wantPushURL string
		wantRepo    string
	}{
		{
			name:        "1 store unavailable blocks",
			code:        github,
			resolutions: []coreapi.RepoResolution{resolution("entire", "proj/checkpoints", "", coreapi.RepoResolutionStatusUnavailable, ""), codeUS},
			wantSev:     []nativeStoreSeverity{nativeStoreBlock},
			wantText:    "doesn't exist or you don't have access",
		},
		{
			name:        "1 store missing from the answer blocks",
			code:        github,
			resolutions: []coreapi.RepoResolution{codeUS},
			wantSev:     []nativeStoreSeverity{nativeStoreBlock},
			wantText:    "et/proj/checkpoints doesn't exist",
		},
		{
			name:        "2 code repo not connected warns",
			code:        github,
			resolutions: []coreapi.RepoResolution{storeUS, resolution("github", "proj/app", "", coreapi.RepoResolutionStatusNoMirror, "")},
			wantSev:     []nativeStoreSeverity{nativeStoreWarn},
			wantText:    "proj/app isn't connected to Entire",
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
			wantRepo:    "proj/checkpoints",
		},
		{
			name:        "3 different cell same jurisdiction warns with the cell to use",
			code:        github,
			resolutions: []coreapi.RepoResolution{storeUS2, codeUS},
			wantSev:     []nativeStoreSeverity{nativeStoreWarn},
			wantText:    "Create the checkpoint repository in a project homed in us-1",
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		},
		{
			name:        "4 different jurisdiction names the data-residency boundary",
			code:        github,
			resolutions: []coreapi.RepoResolution{storeEU, codeUS},
			wantSev:     []nativeStoreSeverity{nativeStoreWarn},
			wantText:    "data stays in the US, but et/proj/checkpoints is in the EU. Checkpoints can't cross that data-residency boundary",
			wantPushURL: "entire://aws-eu-central-1.entire.io/et/proj/checkpoints",
		},
		{
			name:        "5 co-located passes silently and pushes next to the code",
			code:        github,
			resolutions: []coreapi.RepoResolution{storeUS, codeUS},
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
			wantRepo:    "proj/checkpoints",
		},
		{
			name: "5 a multi-placement store pushes to the placement next to the code",
			code: github,
			resolutions: []coreapi.RepoResolution{
				resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1",
					placement("s1", "eu-1", "eu", "euc1"), placement("s2", "us-1", "us", "use2")),
				codeUS,
			},
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		},
		{
			name: "5 native code repo in the same cell",
			code: native,
			resolutions: []coreapi.RepoResolution{storeUS,
				resolution("entire", "proj/app", "proj/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2"))},
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		},
		{
			name: "owners differ warns",
			code: codeRepoReference("https://github.com/acme/app.git"),
			resolutions: []coreapi.RepoResolution{storeUS,
				resolution("github", "acme/app", "acme/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2"))},
			wantSev:     []nativeStoreSeverity{nativeStoreWarn},
			wantText:    "the checkpoint repository's project (proj) must match acme/app's owner (acme)",
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		},
		{
			name: "6 processing primary not visible is a note",
			code: github,
			resolutions: []coreapi.RepoResolution{storeUS,
				resolution("github", "proj/app", "proj/app", coreapi.RepoResolutionStatusReady, "hidden", placement("c2", "eu-1", "eu", "euc1"))},
			wantSev:     []nativeStoreSeverity{nativeStoreNote},
			wantText:    "Couldn't verify where proj/app is processed",
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		},
		{
			name: "requested name matches case-insensitively and the server spelling wins",
			code: github,
			resolutions: []coreapi.RepoResolution{
				resolution("entire", "PROJ/Checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1", placement("s1", "us-1", "us", "use2")),
				resolution("github", "PROJ/App", "proj/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2")),
			},
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
			wantRepo:    "proj/checkpoints",
		},
		{
			name:        "origin Entire cannot know about is a note",
			code:        codeRepoReference("https://git.corp.example/org/app.git"),
			resolutions: []coreapi.RepoResolution{storeUS},
			wantSev:     []nativeStoreSeverity{nativeStoreNote},
			wantText:    "origin is not a GitHub or Entire repository",
			wantPushURL: "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rep := analyzeNativeStore(tt.code, "proj/checkpoints", tt.resolutions, nativeTestHosts)
			var sevs []nativeStoreSeverity
			var text strings.Builder
			for _, f := range rep.findings {
				sevs = append(sevs, f.severity)
				text.WriteString(f.message)
				text.WriteString("\n")
			}
			require.Equal(t, tt.wantSev, sevs, text.String())
			if tt.wantText != "" {
				require.Contains(t, text.String(), tt.wantText)
			}
			for _, internal := range []string{"placement", "primary", "processing primary"} {
				require.NotContains(t, strings.ToLower(text.String()), internal, "messages must not use internal terms")
			}
			require.Equal(t, tt.wantPushURL, rep.pushURL)
			if tt.wantRepo != "" {
				require.Equal(t, tt.wantRepo, rep.canonicalRepo)
			}
		})
	}
}

type fakeNativeStoreClient struct {
	resolutions []coreapi.RepoResolution
	resolveErr  error
	requested   []coreapi.RepoReference
}

func (f *fakeNativeStoreClient) ResolveRepos(_ context.Context, req *coreapi.ResolveReposInputBody) (*coreapi.ResolveReposResponse, error) {
	f.requested = req.Repositories
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	return &coreapi.ResolveReposResponse{Resolutions: f.resolutions}, nil
}

func (f *fakeNativeStoreClient) ListClusters(context.Context) (*coreapi.ListClustersOutputBody, error) {
	return &coreapi.ListClustersOutputBody{Clusters: []coreapi.Cluster{
		{Slug: "use2", PublicUrl: "https://aws-us-east-2.entire.io"},
	}}, nil
}

func TestCheckNativeCheckpointStore_SendsBothReposAndSkipsOnFailure(t *testing.T) {
	t.Parallel()
	c := &fakeNativeStoreClient{resolveErr: errors.New("dial tcp: timeout")}
	rep := checkNativeCheckpointStore(context.Background(), c, codeRepoReference("git@github.com:proj/app.git"), "proj/checkpoints")
	require.Equal(t, []coreapi.RepoReference{
		{Provider: "entire", FullName: "proj/checkpoints"},
		{Provider: "github", FullName: "proj/app"},
	}, c.requested)
	_, blocked := rep.blocked()
	require.False(t, blocked, "a control-plane failure must never block configure")
	require.Len(t, rep.findings, 1)
	require.Contains(t, rep.findings[0].message, "the check was skipped")
}

// Not parallel: t.Chdir and swapped package-level seams.
func TestPreflightNativeCheckpointRemote(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/proj/app.git")
	t.Chdir(dir)

	fake := &fakeNativeStoreClient{resolutions: []coreapi.RepoResolution{
		resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1", placement("s1", "us-1", "us", "use2")),
		resolution("github", "proj/app", "proj/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2")),
	}}
	origClient, origDry := newNativeStoreClient, nativeStoreDryRunPush
	t.Cleanup(func() { newNativeStoreClient, nativeStoreDryRunPush = origClient, origDry })
	newNativeStoreClient = func() (nativeStoreClient, error) { return fake, nil }
	var probed string
	nativeStoreDryRunPush = func(_ context.Context, url string) error {
		probed = url
		return errors.New("you do not have access to et/proj/checkpoints")
	}

	opts := EnableOptions{CheckpointRemote: "entire:PROJ/checkpoints"}
	var out bytes.Buffer
	require.NoError(t, opts.preflightNativeCheckpointRemote(context.Background(), &out))

	const want = "entire://aws-us-east-2.entire.io/et/proj/checkpoints"
	require.Equal(t, "entire:proj/checkpoints", opts.CheckpointRemote, "the server's spelling is what gets saved")
	require.Equal(t, want, strings.TrimSpace(testutil.RunGit(t, dir, "remote", "get-url", nativeCheckpointRemoteName)))
	require.Equal(t, want, probed)
	require.Contains(t, out.String(), "couldn't confirm you can push")

	// The combined check runs once per invocation.
	out.Reset()
	opts.CheckpointRemote = "entire:proj/checkpoints"
	require.NoError(t, opts.checkCheckpointRemoteChange(context.Background(), &out, checkpoint.BackendTypeGitRefs))
	out.Reset()
	require.NoError(t, opts.checkCheckpointRemoteChange(context.Background(), &out, checkpoint.BackendTypeGitRefs))
	require.Empty(t, out.String())

	// A store that does not exist refuses the configure.
	fake.resolutions = []coreapi.RepoResolution{resolution("entire", "proj/nope", "", coreapi.RepoResolutionStatusUnavailable, "")}
	opts = EnableOptions{CheckpointRemote: "entire:proj/nope"}
	err := opts.preflightNativeCheckpointRemote(context.Background(), &out)
	require.ErrorContains(t, err, "et/proj/nope doesn't exist or you don't have access to it")
}

func TestPreflightNativeCheckpointRemote_IgnoresOtherProviders(t *testing.T) {
	t.Parallel()
	opts := EnableOptions{CheckpointRemote: "github:org/checkpoints"}
	var out bytes.Buffer
	require.NoError(t, opts.preflightNativeCheckpointRemote(context.Background(), &out))
	require.Empty(t, out.String())
}

// Not parallel: t.Chdir.
func TestCheckpointRemoteChangeWarnings(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"),
		[]byte(`{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"proj/old-checkpoints"}}}`), 0o600))
	t.Chdir(dir)

	var out bytes.Buffer
	warnCheckpointRemoteSwitch(context.Background(), &out, "entire:proj/checkpoints")
	require.Contains(t, out.String(), "checkpoints already saved to github:proj/old-checkpoints stay there, and entire.io will stop showing them")

	out.Reset()
	warnCheckpointRemoteSwitch(context.Background(), &out, "github:PROJ/old-checkpoints")
	require.Empty(t, out.String(), "re-setting the same store is not a switch")

	out.Reset()
	warnEntireStoreBackend(context.Background(), &out, "entire:proj/checkpoints", checkpoint.BackendTypeGitBranch)
	require.Contains(t, out.String(), "needs the git-refs checkpoint backend")
	out.Reset()
	warnEntireStoreBackend(context.Background(), &out, "entire:proj/checkpoints", checkpoint.BackendTypeGitRefs)
	warnEntireStoreBackend(context.Background(), &out, "entire:proj/checkpoints", checkpointBackendRefsAlias)
	warnEntireStoreBackend(context.Background(), &out, "github:proj/checkpoints", checkpoint.BackendTypeGitBranch)
	require.Empty(t, out.String())
}

// Not parallel: t.Chdir.
func TestCommitEntireCheckpointRemote(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/proj/app.git")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"), []byte(`{"enabled":true,"log_level":"debug"}`), 0o600))
	t.Chdir(dir)

	local := &EntireSettings{StrategyOptions: map[string]any{"checkpoint_remote": map[string]any{"provider": "entire", "repo": "proj/checkpoints"}}}
	wrote, replaced, err := commitEntireCheckpointRemote(context.Background(), local)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Empty(t, replaced)
	raw, err := os.ReadFile(filepath.Join(dir, ".entire", "settings.json"))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"provider": "entire"`)
	require.Contains(t, string(raw), `"repo": "proj/checkpoints"`)
	require.Contains(t, string(raw), `"log_level": "debug"`, "other project settings are preserved")

	wrote, _, err = commitEntireCheckpointRemote(context.Background(), local)
	require.NoError(t, err)
	require.False(t, wrote, "already committed")

	github := &EntireSettings{StrategyOptions: map[string]any{"checkpoint_remote": map[string]any{"provider": "github", "repo": "proj/checkpoints"}}}
	wrote, _, err = commitEntireCheckpointRemote(context.Background(), github)
	require.NoError(t, err)
	require.False(t, wrote, "only an Entire-native store is mirrored")
}

// Not parallel: t.Chdir and a swapped package-level seam.
func TestNativeStoreStatusFindings(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/proj/app.git")
	t.Chdir(dir)
	fake := &fakeNativeStoreClient{resolutions: []coreapi.RepoResolution{
		resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1", placement("s1", "eu-1", "eu", "euc1")),
		resolution("github", "proj/app", "proj/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2")),
	}}
	orig := newNativeStoreClient
	t.Cleanup(func() { newNativeStoreClient = orig })
	newNativeStoreClient = func() (nativeStoreClient, error) { return fake, nil }

	native := &EntireSettings{StrategyOptions: map[string]any{"checkpoint_remote": map[string]any{"provider": "entire", "repo": "proj/checkpoints"}}}
	got := nativeStoreStatusFindings(context.Background(), native)
	require.Len(t, got, 1)
	require.Equal(t, "warning", got[0].Level)
	require.Contains(t, got[0].Message, "data-residency boundary")

	github := &EntireSettings{StrategyOptions: map[string]any{"checkpoint_remote": map[string]any{"provider": "github", "repo": "proj/checkpoints"}}}
	require.Nil(t, nativeStoreStatusFindings(context.Background(), github), "only an Entire-native store is checked")
}

// withFakeNativeStore swaps the control-plane client and the dry-run probe.
// Callers are not parallel.
func withFakeNativeStore(t *testing.T, fake *fakeNativeStoreClient) {
	t.Helper()
	origClient, origDry := newNativeStoreClient, nativeStoreDryRunPush
	t.Cleanup(func() { newNativeStoreClient, nativeStoreDryRunPush = origClient, origDry })
	newNativeStoreClient = func() (nativeStoreClient, error) { return fake, nil }
	nativeStoreDryRunPush = func(context.Context, string) error { return nil }
}

// Not parallel: t.Chdir and swapped package-level seams.
func TestUpdateStrategyOptions_EntireStoreSavedLocally(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/proj/app.git")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".entire"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".entire", "settings.json"),
		[]byte(`{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"proj/team-checkpoints"}}}`), 0o600))
	t.Chdir(dir)
	withFakeNativeStore(t, &fakeNativeStoreClient{resolutions: []coreapi.RepoResolution{
		resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1", placement("s1", "us-1", "us", "use2")),
		resolution("github", "proj/app", "proj/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2")),
	}})

	var out bytes.Buffer
	require.NoError(t, updateStrategyOptions(context.Background(), &out, EnableOptions{
		UseLocalSettings: true,
		CheckpointRemote: "entire:proj/checkpoints",
		errOut:           &out,
	}))

	local, err := os.ReadFile(filepath.Join(dir, ".entire", "settings.local.json"))
	require.NoError(t, err)
	require.Contains(t, string(local), `"provider": "entire"`)
	committed, err := os.ReadFile(filepath.Join(dir, ".entire", "settings.json"))
	require.NoError(t, err)
	require.Contains(t, string(committed), `"repo":"proj/team-checkpoints"`, "--local never replaces the team's committed store (file untouched)")
	require.Equal(t, "entire://aws-us-east-2.entire.io/et/proj/checkpoints",
		strings.TrimSpace(testutil.RunGit(t, dir, "remote", "get-url", nativeCheckpointRemoteName)))
	require.Contains(t, out.String(), "github:proj/team-checkpoints stay there")
	require.NotContains(t, out.String(), "Also saved checkpoint_remote")
	require.Contains(t, out.String(), "Left github:proj/team-checkpoints, the checkpoint_remote committed in .entire/settings.json, in place")
}

// Not parallel: t.Chdir.
func TestEnsureNativeCheckpointGitRemote_RepointsPreviousStore(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", nativeCheckpointRemoteName, "entire://aws-us-east-2.entire.io/et/proj/old")
	t.Chdir(dir)

	const next = "entire://aws-eu-central-1.entire.io/et/proj/new"
	note := ensureNativeCheckpointGitRemote(context.Background(), next)
	require.Contains(t, note, "Pointed git remote")
	require.Equal(t, next, strings.TrimSpace(testutil.RunGit(t, dir, "remote", "get-url", nativeCheckpointRemoteName)))

	// A remote of the user's own under that name is left alone.
	testutil.RunGit(t, dir, "remote", "set-url", nativeCheckpointRemoteName, "https://github.com/proj/mine.git")
	note = ensureNativeCheckpointGitRemote(context.Background(), next)
	require.Contains(t, note, "already exists with another URL")
	require.Equal(t, "https://github.com/proj/mine.git", strings.TrimSpace(testutil.RunGit(t, dir, "remote", "get-url", nativeCheckpointRemoteName)))
}

// Not parallel: t.Chdir and swapped package-level seams.
func TestPreflightNativeCheckpointRemote_UnknownClusterSaysHowToRoute(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/proj/app.git")
	t.Chdir(dir)
	withFakeNativeStore(t, &fakeNativeStoreClient{resolutions: []coreapi.RepoResolution{
		resolution("entire", "proj/checkpoints", "proj/checkpoints", coreapi.RepoResolutionStatusReady, "s1", placement("s1", "us-1", "us", "unknown-slug")),
	}})

	opts := EnableOptions{CheckpointRemote: "entire:proj/checkpoints"}
	var out bytes.Buffer
	require.NoError(t, opts.preflightNativeCheckpointRemote(context.Background(), &out))
	require.Contains(t, out.String(), "git remote add entire-checkpoints entire://<cluster>/et/proj/checkpoints")
}

// Not parallel: t.Chdir and swapped package-level seams.
func TestPreflightNativeCheckpointRemote_OwnerMismatchAddsNoRemote(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "entire://aws-us-east-2.entire.io/et/acme/app")
	t.Chdir(dir)
	withFakeNativeStore(t, &fakeNativeStoreClient{resolutions: []coreapi.RepoResolution{
		resolution("entire", "other/checkpoints", "other/checkpoints", coreapi.RepoResolutionStatusReady, "s1", placement("s1", "us-1", "us", "use2")),
		resolution("entire", "acme/app", "acme/app", coreapi.RepoResolutionStatusReady, "c1", placement("c1", "us-1", "us", "use2")),
	}})

	opts := EnableOptions{CheckpointRemote: "entire:other/checkpoints"}
	var out bytes.Buffer
	require.NoError(t, opts.preflightNativeCheckpointRemote(context.Background(), &out))
	require.Contains(t, out.String(), "must match")
	require.NotContains(t, testutil.RunGit(t, dir, "remote"), nativeCheckpointRemoteName, "no remote for a store the vote refuses")

	// A clone confirming the store for itself gets the remote.
	opts = EnableOptions{CheckpointRemote: "entire:other/checkpoints", UseLocalSettings: true}
	out.Reset()
	require.NoError(t, opts.preflightNativeCheckpointRemote(context.Background(), &out))
	require.Contains(t, testutil.RunGit(t, dir, "remote"), nativeCheckpointRemoteName)
}

// Not parallel: t.Chdir.
func TestPrivateCheckpointRepoExample(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	require.Equal(t, "github:<owner>/<repo>", privateCheckpointRepoExample(context.Background()))
	testutil.RunGit(t, dir, "remote", "add", "origin", "entire://aws-us-east-2.entire.io/et/acme/app")
	require.Equal(t, "entire:<project>/<repo>", privateCheckpointRepoExample(context.Background()))
}

// Not parallel: t.Chdir.
func TestCommitEntireCheckpointRemote_SkipsOwnerMismatch(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://github.com/acme/app.git")
	t.Chdir(dir)
	local := &EntireSettings{StrategyOptions: map[string]any{"checkpoint_remote": map[string]any{"provider": "entire", "repo": "other/checkpoints"}}}
	wrote, note, err := commitEntireCheckpointRemote(context.Background(), local)
	require.NoError(t, err)
	require.False(t, wrote, "teammates' vote would refuse a store of another owner")
	require.Contains(t, note, "et/other/checkpoints belongs to project other, not to acme/app's owner acme, so entire.io won't link it")
	_, statErr := os.Stat(filepath.Join(dir, ".entire", "settings.json"))
	require.True(t, os.IsNotExist(statErr))
}

func TestAnalyzeNativeStore_IgnoresUnexpectedCanonicalName(t *testing.T) {
	t.Parallel()
	hosts := map[string]string{"use2": "aws-us-east-2.entire.io"}
	for _, name := range []string{"evil/elsewhere", "proj/checkpoints\x1b[2J", "proj/a/b"} {
		res := []coreapi.RepoResolution{resolution("entire", "proj/checkpoints", name, coreapi.RepoResolutionStatusReady, "s1", placement("s1", "us-1", "us", "use2"))}
		rep := analyzeNativeStore(nativeCodeRef{}, "proj/checkpoints", res, hosts)
		require.Empty(t, rep.canonicalRepo, name)
		require.Equal(t, "entire://aws-us-east-2.entire.io/et/proj/checkpoints", rep.pushURL, name)
	}
}

// Not parallel: t.Chdir.
func TestEntireStoreCommitBlocker(t *testing.T) {
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	require.Contains(t, entireStoreCommitBlocker(context.Background(), "acme/checkpoints"), "has no origin")
	testutil.RunGit(t, dir, "remote", "add", "origin", "https://gitlab.com/acme/app.git")
	require.Contains(t, entireStoreCommitBlocker(context.Background(), "acme/checkpoints"), "origin isn't a GitHub or Entire repository")
	testutil.RunGit(t, dir, "remote", "set-url", "origin", "https://github.com/ACME/app.git")
	require.Empty(t, entireStoreCommitBlocker(context.Background(), "acme/checkpoints"))
	testutil.RunGit(t, dir, "remote", "set-url", "origin", "entire://aws-us-east-2.entire.io/et/acme/app")
	require.Empty(t, entireStoreCommitBlocker(context.Background(), "acme/checkpoints"))
}
