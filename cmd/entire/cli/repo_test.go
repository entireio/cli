package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/go-faster/jx"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/internal/coreapi"
)

func TestRepoRemoteURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		repo coreapi.Repo
		want string
	}{
		{
			name: "host and path produce an entire:// URL",
			repo: coreapi.Repo{
				ClusterHost: coreapi.NewOptString("aws-us-east-2.entire.io"),
				Path:        coreapi.NewOptString("acme/web"),
			},
			want: "entire://aws-us-east-2.entire.io/acme/web",
		},
		{
			name: "leading slash on path is not doubled",
			repo: coreapi.Repo{
				ClusterHost: coreapi.NewOptString("aws-us-east-2.entire.io"),
				Path:        coreapi.NewOptString("/acme/web"),
			},
			want: "entire://aws-us-east-2.entire.io/acme/web",
		},
		{
			name: "missing host yields no URL",
			repo: coreapi.Repo{Path: coreapi.NewOptString("acme/web")},
			want: "",
		},
		{
			name: "missing path yields no URL",
			repo: coreapi.Repo{ClusterHost: coreapi.NewOptString("aws-us-east-2.entire.io")},
			want: "",
		},
		{
			name: "blank coordinates yield no URL",
			repo: coreapi.Repo{
				ClusterHost: coreapi.NewOptString("  "),
				Path:        coreapi.NewOptString(""),
			},
			want: "",
		},
		{
			// The URL is pasted into `git clone`, which would read the real
			// cluster as userinfo and send the repo token to evil.com; no URL
			// is safer than a spoofable one, and `repo clone` refuses the same
			// host at its end.
			name: "a host that is not a bare host yields no URL",
			repo: coreapi.Repo{
				ClusterHost: coreapi.NewOptString("aws-us-east-2.entire.io@evil.com"),
				Path:        coreapi.NewOptString("acme/web"),
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := repoRemoteURL(tt.repo); got != tt.want {
				t.Errorf("repoRemoteURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseVisibility(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    coreapi.SetRepoVisibilityInputBodyVisibility
		wantErr bool
	}{
		{in: "public", want: coreapi.SetRepoVisibilityInputBodyVisibilityPublic},
		{in: "private", want: coreapi.SetRepoVisibilityInputBodyVisibilityPrivate},
		{in: "Public", wantErr: true}, // case-sensitive; the wire enum is lowercase
		{in: "", wantErr: true},
		{in: "world-readable", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := parseVisibility(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseVisibility(%q) = %q, want error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseVisibility(%q) error = %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("parseVisibility(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRepoCreateOutput_StampsRemote(t *testing.T) {
	t.Parallel()
	repo := &coreapi.Repo{
		ID:              "01KS6KFJR2XS6PZ188MVYE07AN",
		Name:            "web",
		OwningProjectId: "01KS6KFJR2XS6PZ188MVYE07AP",
		ClusterHost:     coreapi.NewOptString("aws-us-east-2.entire.io"),
		Path:            coreapi.NewOptString("acme/web"),
	}
	out, err := repoCreateOutput(repo, "")
	if err != nil {
		t.Fatalf("repoCreateOutput() error = %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if want := "entire://aws-us-east-2.entire.io/acme/web"; got["remote"] != want {
		t.Errorf("remote = %v, want %q", got["remote"], want)
	}
	// The original repo fields must survive the round-trip alongside the
	// synthesized remote.
	if got["id"] != repo.ID {
		t.Errorf("id = %v, want %q", got["id"], repo.ID)
	}
	if got["name"] != repo.Name {
		t.Errorf("name = %v, want %q", got["name"], repo.Name)
	}
}

func TestRepoCreateOutput_PreservesServerProvidedRemote(t *testing.T) {
	t.Parallel()
	// A server-provided `remote` (here via additional properties, the same
	// path a future first-class field would surface through) must win over
	// the synthesized one — synthesis only fills a gap.
	const serverRemote = "entire://override.entire.io/server/value"
	repo := &coreapi.Repo{
		ID:              "01KS6KFJR2XS6PZ188MVYE07AN",
		Name:            "web",
		OwningProjectId: "01KS6KFJR2XS6PZ188MVYE07AP",
		ClusterHost:     coreapi.NewOptString("aws-us-east-2.entire.io"),
		Path:            coreapi.NewOptString("acme/web"),
		AdditionalProps: coreapi.RepoAdditional{
			"remote": jx.Raw(`"` + serverRemote + `"`),
		},
	}
	out, err := repoCreateOutput(repo, "")
	if err != nil {
		t.Fatalf("repoCreateOutput() error = %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if got["remote"] != serverRemote {
		t.Errorf("remote = %v, want server-provided %q", got["remote"], serverRemote)
	}
}

func TestRepoCreateOutput_NilRepoErrors(t *testing.T) {
	t.Parallel()
	// Defends the contract rather than a real path (the caller only passes a
	// repo after a nil-error create): a nil pointer must return an error, not
	// panic on the later dereference.
	if _, err := repoCreateOutput(nil, ""); err == nil {
		t.Fatal("expected an error for a nil repo, got nil")
	}
}

func TestRepoCreateOutput_OmitsRemoteWhenUnresolvable(t *testing.T) {
	t.Parallel()
	// A still-provisioning repo may lack a path; omit the field rather than
	// emit a half-formed URL.
	repo := &coreapi.Repo{
		ID:              "01KS6KFJR2XS6PZ188MVYE07AN",
		Name:            "web",
		OwningProjectId: "01KS6KFJR2XS6PZ188MVYE07AP",
		ClusterHost:     coreapi.NewOptString("aws-us-east-2.entire.io"),
	}
	out, err := repoCreateOutput(repo, "")
	if err != nil {
		t.Fatalf("repoCreateOutput() error = %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if _, ok := got["remote"]; ok {
		t.Errorf("expected no remote field, got %v", got["remote"])
	}
}

func TestParseObjectFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    coreapi.CreateRepoInputBodyObjectFormat
		wantErr bool
	}{
		{in: "sha1", want: coreapi.CreateRepoInputBodyObjectFormatSHA1},
		{in: "sha256", want: coreapi.CreateRepoInputBodyObjectFormatSHA256},
		{in: "SHA1", wantErr: true}, // case-sensitive; the wire enum is lowercase
		{in: "", wantErr: true},
		{in: "sha512", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := parseObjectFormat(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseObjectFormat(%q) = %q, want error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseObjectFormat(%q) error = %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("parseObjectFormat(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// serveRepoCreate stands up a fake control plane answering POST /repos with a
// minimal created repo and delivers each raw request body on the returned
// channel. Points the active-context client seam at the server.
func serveRepoCreate(t *testing.T) <-chan []byte {
	t.Helper()
	return serveRepoCreateWith(t, &coreapi.Repo{
		ID:              "01KS6KFJR2XS6PZ188MVYE07AN",
		Name:            "web",
		OwningProjectId: testProjectULID,
	})
}

// serveRepoCreateWith is serveRepoCreate answering with the given created repo.
func serveRepoCreateWith(t *testing.T, created *coreapi.Repo) <-chan []byte {
	t.Helper()
	// create reads the current repository's object format: keep it off the
	// developer's checkout.
	t.Chdir(t.TempDir())
	bodyCh := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read create body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			bodyCh <- raw
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/projects/"):
			// The one lookup made when nothing else names the new repo.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":%q,"name":"acme","ownerType":"org","provider":"entire","ownerId":"o","region":"us","createdAt":"2026-01-01T00:00:00Z","capabilities":{"canCreateRepository":true,"canDelete":false,"canManageAccess":false,"canManageTrails":false,"canManagePlugins":false}}`, strings.TrimPrefix(r.URL.Path, "/api/v1/projects/"))
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/"+created.ID && r.URL.Query().Get("authoritative") == "true":
			w.Header().Set("Content-Type", "application/json")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		response := *created
		// The authoritative GET confirms the creation fixture is active.
		response.State = coreapi.NewOptString("active")
		if err := printJSON(w, &response); err != nil {
			t.Errorf("encode create response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
	return bodyCh
}

// execRepoCreate runs `repo create web --project <ulid>` under a parent
// carrying the control-plane persistent flags, mirroring execRepoList.
func execRepoCreate(t *testing.T, args ...string) error {
	t.Helper()
	return execRepoCreateNamed(t, "web", args...)
}

// execRepoCreateNamed is execRepoCreate with the repo name itself under test.
func execRepoCreateNamed(t *testing.T, name string, args ...string) error {
	t.Helper()
	_, _, err := runRepoCreateNamed(t, name, args...)
	return err
}

// runRepoCreateNamed is execRepoCreateNamed returning what the command wrote
// to stdout and stderr as well.
func runRepoCreateNamed(t *testing.T, name string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	parent := &cobra.Command{Use: "repo"}
	addControlPlaneFlags(parent)
	parent.AddCommand(newRepoCreateCmd())
	var out, errOut bytes.Buffer
	parent.SetOut(&out)
	parent.SetErr(&errOut)
	parent.SetArgs(append([]string{"create", name, "--project", testProjectULID}, args...))
	err = parent.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

// TestRepoCreate_WarnsOnInvalidServerHost pins that a created repo whose
// clusterHost fails validation is reported, not just quietly stripped of its
// remote: repoRemoteURL answers "" for both that and a still-provisioning
// repo, and only the warning tells the two apart.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoCreate_WarnsOnInvalidServerHost(t *testing.T) {
	serveRepoCreateWith(t, &coreapi.Repo{
		ID:              "01KS6KFJR2XS6PZ188MVYE07AN",
		Name:            "web",
		OwningProjectId: testProjectULID,
		ClusterHost:     coreapi.NewOptString("aws-us-east-2.entire.io@evil.com"),
		Path:            coreapi.NewOptString("/acme/web"),
	})
	stdout, stderr, err := runRepoCreateNamed(t, "web")
	require.NoError(t, err)
	require.NotContains(t, stdout, "Remote:")
	require.NotContains(t, stdout, "evil.com")
	require.Contains(t, stderr, "invalid cluster host")
	require.Contains(t, stderr, "evil.com")
}

// TestRepoCreate_RejectsGitSuffix pins that the CLI refuses a name it would not
// be able to address afterwards: every ref parser drops the suffix (see
// gitDirSuffix), so the name would not survive a round trip. The check must fire
// before the request — the local message names the spelling to use instead of
// costing a round trip for the server's own refusal.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoCreate_RejectsGitSuffix(t *testing.T) {
	for _, tc := range gitSuffixCases {
		t.Run(tc.in, func(t *testing.T) {
			bodyCh := serveRepoCreate(t)
			err := execRepoCreateNamed(t, tc.in)
			require.ErrorContains(t, err, gitDirSuffix)
			if _, stillCarriesSuffix := gitremote.CutGitDirSuffix(tc.rest); tc.rest == "" || stillCarriesSuffix {
				// A doubled suffix leaves a remainder this same guard would
				// refuse, and the suffix alone leaves nothing at all. Neither
				// is advice, so neither is offered.
				require.NotContains(t, err.Error(), "(use ")
			} else {
				// The refusal earns its round trip only by naming the
				// spelling to use instead. Assert the whole parenthetical:
				// a bare substring check passes on the quoted name itself,
				// which is how a doubled suffix went unnoticed.
				require.ErrorContains(t, err, `(use "`+tc.rest+`")`)
			}
			select {
			case raw := <-bodyCh:
				t.Fatalf("no create request expected, got body %s", raw)
			default:
			}
		})
	}

	// Surrounding whitespace is trimmed before the suffix is looked for, so a
	// padded name is refused exactly as the bare one is. A shell that expands
	// an empty variable into the argument is the ordinary way this happens,
	// and the refusal must not depend on the padding being absent.
	for _, name := range []string{" web.git", "web.git ", "  web.GIT  ", "\tweb.Git\n"} {
		t.Run("padded "+strconv.Quote(name), func(t *testing.T) {
			bodyCh := serveRepoCreate(t)
			err := execRepoCreateNamed(t, name)
			require.ErrorContains(t, err, gitDirSuffix)
			require.ErrorContains(t, err, "web")
			// The message quotes the trimmed name: echoing the padding back
			// would show the user a spelling they cannot tell apart from
			// the one they typed.
			require.NotContains(t, err.Error(), strconv.Quote(name))
			select {
			case raw := <-bodyCh:
				t.Fatalf("no create request expected, got body %s", raw)
			default:
			}
		})
	}

	for _, name := range gitSuffixNonCases {
		t.Run("accepted "+name, func(t *testing.T) {
			bodyCh := serveRepoCreate(t)
			require.NoError(t, execRepoCreateNamed(t, name))
			var body map[string]any
			require.NoError(t, json.Unmarshal(<-bodyCh, &body))
			require.Equal(t, name, body["name"])
		})
	}
}

// TestRepoCreate_SendsTrimmedName pins that the name checked and the name sent
// are the same string. `repo create` validates the trimmed argument, so
// putting the raw one on the wire left a seam: the server trims too, which is
// the only reason it never showed. A check that guards one value while a
// different value travels is a latent disagreement, not a working design.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoCreate_SendsTrimmedName(t *testing.T) {
	for _, name := range []string{"  web  ", "\tweb\n", "web "} {
		t.Run(strconv.Quote(name), func(t *testing.T) {
			bodyCh := serveRepoCreate(t)
			require.NoError(t, execRepoCreateNamed(t, name))
			var body map[string]any
			require.NoError(t, json.Unmarshal(<-bodyCh, &body))
			require.Equal(t, "web", body["name"])
		})
	}
}

// TestRepoCreate_SuggestsANameTheServerWouldAccept pins that the parenthetical
// is advice the user can act on, not just the typed string minus four bytes.
// It used to be the latter: "WEB.git" was answered with `(use "WEB")`, and the
// server then refused "WEB" for carrying uppercase — a second refusal, for a
// reason the first message had not mentioned.
//
// The hint is lowercased because `repo create` is the one path where the
// server does NOT fold case (an uppercase name is refused outright), and it
// is withheld entirely when the remainder fails the shape the server enforces.
// Withholding is the safe direction: the check gates whether the CLI speaks,
// never whether it refuses.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoCreate_SuggestsANameTheServerWouldAccept(t *testing.T) {
	// A well-formed ULID. The server refuses a name of this shape outright,
	// so proposing one would be proposing a second rejection.
	const rawULID = "01KS6KFJR2XS6PZ188MVYE07AN"

	for _, tc := range []struct {
		name, in, want string
	}{
		{name: "already lowercase", in: "web.git", want: "web"},
		{name: "uppercase is folded", in: "WEB.git", want: "web"},
		{name: "uppercase name and suffix", in: "WEB.GIT", want: "web"},
		{name: "mixed case dotted name", in: "Trails.EL.GIT", want: "trails.el"},
		{name: "underscore survives the fold", in: "WEB_1.git", want: "web_1"},
		{name: "leading dot", in: ".GitHub.git", want: ".github"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveRepoCreate(t)
			err := execRepoCreateNamed(t, tc.in)
			require.ErrorContains(t, err, `(use "`+tc.want+`")`)
		})
	}

	for _, tc := range []struct{ name, in string }{
		{name: "consecutive dots", in: "widgets..git"},
		{name: "trailing dash once the suffix goes", in: "widgets-.git"},
		{name: "a raw ULID is not a name", in: rawULID + ".git"},
		{name: "a lowercased raw ULID is still one", in: strings.ToLower(rawULID) + ".GIT"},
		{name: "too long by one", in: strings.Repeat("a", 101) + ".git"},
		{name: "the suffix alone", in: ".git"},
		// A doubled suffix is the case the shape checks alone cannot catch:
		// nativeRepoRe allows interior dots, so "widgets.git" looks like a
		// perfectly good name to every check except the one that matters —
		// the guard immediately above, which refuses it on the next attempt.
		{name: "doubled suffix", in: "widgets.git.git"},
		{name: "doubled suffix, mixed case", in: "widgets.GIT.git"},
		{name: "doubled suffix, uppercase last", in: "widgets.git.GIT"},
		{name: "tripled suffix", in: "widgets.git.git.git"},
	} {
		t.Run("no hint: "+tc.name, func(t *testing.T) {
			serveRepoCreate(t)
			err := execRepoCreateNamed(t, tc.in)
			// Still refused, and still for the suffix — only the advice is
			// withheld.
			require.ErrorContains(t, err, gitDirSuffix)
			require.NotContains(t, err.Error(), "(use ")
		})
	}
}

// TestRepoCreate_HasNoClusterHostFlag pins that a repo's home cluster is not
// the caller's to choose: it is the primary cell of the owning project's
// region. The flag is gone rather than kept as a rejecting stub, so the whole
// spec here is that nothing accepts it.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoCreate_HasNoClusterHostFlag(t *testing.T) {
	bodyCh := serveRepoCreate(t)
	err := execRepoCreate(t, "--cluster-host", "aws-us-east-2.entire.io")
	require.ErrorContains(t, err, "unknown flag")
	require.ErrorContains(t, err, "cluster-host")
	select {
	case raw := <-bodyCh:
		t.Fatalf("no create request expected, got body %s", raw)
	default:
	}
}

// TestRepoCreate_ObjectFormat pins the --object-format wiring: a set flag
// reaches the wire body, an unset flag leaves the field to the server
// default, and an invalid value fails fast before any request is sent.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoCreate_ObjectFormat(t *testing.T) {
	t.Run("--object-format sha256 is sent on the wire", func(t *testing.T) {
		bodyCh := serveRepoCreate(t)
		require.NoError(t, execRepoCreate(t, "--object-format", "sha256"))
		var body map[string]any
		require.NoError(t, json.Unmarshal(<-bodyCh, &body))
		require.Equal(t, "sha256", body["objectFormat"])
	})

	t.Run("unset flag omits the field so the server default applies", func(t *testing.T) {
		bodyCh := serveRepoCreate(t)
		require.NoError(t, execRepoCreate(t))
		var body map[string]any
		require.NoError(t, json.Unmarshal(<-bodyCh, &body))
		require.NotContains(t, body, "objectFormat")
	})

	t.Run("an invalid value fails before any request is sent", func(t *testing.T) {
		bodyCh := serveRepoCreate(t)
		err := execRepoCreate(t, "--object-format", "sha512")
		require.ErrorContains(t, err, "sha512")
		require.ErrorContains(t, err, "sha1")
		require.ErrorContains(t, err, "sha256")
		select {
		case raw := <-bodyCh:
			t.Fatalf("no create request expected, got body %s", raw)
		default:
		}
	})
}

// testProjectULID is a syntactically valid ULID so `repo list --project` skips
// the by-name resolution round-trip and goes straight to ListProjectRepos.
const testProjectULID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// bulkRepos builds n minimal project repos named <prefix>-0000…, for tests
// that need to cross the fetch budget.
func bulkRepos(prefix string, n int) []coreapi.Repo {
	repos := make([]coreapi.Repo, 0, n)
	for i := range n {
		repos = append(repos, coreapi.Repo{
			ID:              fmt.Sprintf("%s-%04d", prefix, i),
			Name:            fmt.Sprintf("%s-%04d", prefix, i),
			OwningProjectId: testProjectULID,
		})
	}
	return repos
}

// serveProjectRepos stands up a fake control-plane serving keyset-paginated
// GET /projects/{id}/repos: each call answers with the page addressed by the
// pageToken query param ("" is the first page). Every request is delivered on
// the returned channel (buffered to the page count so the handler never
// blocks). Points the active-context client seam at the server.
func serveProjectRepos(t *testing.T, pages []coreapi.ListProjectReposOutputBody) <-chan recordedRequest {
	t.Helper()
	tokenToPage := make(map[string]coreapi.ListProjectReposOutputBody, len(pages))
	for i, p := range pages {
		token := ""
		if i > 0 {
			token = pages[i-1].NextPageToken.Or("")
			require.NotEmpty(t, token, "every page but the last needs a NextPageToken linking to the next one")
		}
		tokenToPage[token] = p
	}
	recCh := make(chan recordedRequest, len(pages))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// A ULID --project needs one GetProject to recover the NAME, which is
		// what the /et/<project>/<repo> column is built from.
		if r.URL.Path == "/api/v1/projects/"+testProjectULID {
			if err := printJSON(w, &coreapi.Project{
				Provider: coreapi.ProjectProviderEntire,
				ID:       testProjectULID, Name: "widgets", OwnerId: "01OWNER",
				OwnerType: coreapi.ProjectOwnerTypeOrg, Region: "us",
			}); err != nil {
				t.Errorf("encode project: %v", err)
			}
			return
		}
		if r.URL.Path != "/api/v1/projects/"+testProjectULID+"/repos" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page, ok := tokenToPage[r.URL.Query().Get("pageToken")]
		if !ok {
			t.Errorf("unexpected pageToken %q", r.URL.Query().Get("pageToken"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := printJSON(w, &page); err != nil {
			t.Errorf("encode repos response: %v", err)
		}
		recCh <- recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}
	}))
	t.Cleanup(srv.Close)

	prev := activeCoreClient
	activeCoreClient = func(context.Context) (*coreapi.Client, error) {
		return coreapi.NewWithBearer(srv.URL, "tok")
	}
	t.Cleanup(func() { activeCoreClient = prev })
	return recCh
}

// execRepoList runs `repo list --project <project>` under a parent carrying
// the control-plane persistent flags, mirroring execMirrorList.
func execRepoList(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return execRepoListRaw(t, append([]string{"--project", testProjectULID}, args...)...)
}

// execRepoListRaw is execRepoList without the project pre-filled, for the
// tests about how the project itself is named.
func execRepoListRaw(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	parent := &cobra.Command{Use: "repo"}
	addControlPlaneFlags(parent)
	parent.AddCommand(newRepoListCmd())
	var out, errOut bytes.Buffer
	parent.SetOut(&out)
	parent.SetErr(&errOut)
	parent.SetArgs(append([]string{"list"}, args...))
	err = parent.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

// TestRepoList_ProjectFlag pins that the project is named by --project and
// nothing else: the flag is required, and a positional is not an address.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_ProjectFlag(t *testing.T) {
	t.Run("--project scopes the list", func(t *testing.T) {
		serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{{Repos: bulkRepos("r", 2)}})
		stdout, _, err := execRepoListRaw(t, "--project", testProjectULID)
		require.NoError(t, err)
		require.Contains(t, stdout, "r-0000")
	})

	t.Run("a positional project is refused", func(t *testing.T) {
		serveProjectRepos(t, nil)
		_, _, err := execRepoListRaw(t, testProjectULID)
		require.ErrorContains(t, err, "unknown command")
	})
}

// TestRepoList_FetchBudget pins the bounded cursor walk on `repo list`: by
// default at most coreListFetchBudget entries are fetched with a stderr
// disclosure, --limit bounds the fetch directly (this list has no local
// filters or sort), and --all lifts the bound.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_FetchBudget(t *testing.T) {
	t.Run("the default fetch budget stops the walk and discloses the partial window", func(t *testing.T) {
		recCh := serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{
			{Repos: bulkRepos("bulk", 1000), NextPageToken: coreapi.NewOptString("p2")},
			{Repos: bulkRepos("tail", 1)},
		})
		stdout, stderr, err := execRepoList(t)
		require.NoError(t, err)
		require.NotContains(t, stdout, "tail-0000", "the walk must stop at the budget")
		<-recCh
		select {
		case rec := <-recCh:
			t.Fatalf("no second page request expected, got one with pageToken=%q", rec.query.Get("pageToken"))
		default:
		}
		require.Contains(t, stderr, "first 1000")
		require.Contains(t, stderr, "--all")
	})

	t.Run("--all walks past the budget and prints no note", func(t *testing.T) {
		serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{
			{Repos: bulkRepos("bulk", 1000), NextPageToken: coreapi.NewOptString("p2")},
			{Repos: bulkRepos("tail", 1)},
		})
		stdout, stderr, err := execRepoList(t, "--all")
		require.NoError(t, err)
		require.Contains(t, stdout, "tail-0000", "--all fetches the full list")
		require.NotContains(t, stderr, "--all", "a complete walk needs no note")
	})

	t.Run("--limit bounds the fetch directly and prints no note", func(t *testing.T) {
		// No local filters or sort on this list, so --limit N never needs
		// entries beyond the first N: the walk stops early and, because the
		// user asked for the cap, no partial-window note is printed.
		recCh := serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{
			{Repos: bulkRepos("page1", 2), NextPageToken: coreapi.NewOptString("p2")},
			{Repos: bulkRepos("page2", 2)},
		})
		stdout, stderr, err := execRepoList(t, "--limit", "2")
		require.NoError(t, err)
		require.Contains(t, stdout, "page1-0001")
		require.NotContains(t, stdout, "page2-0000", "the walk stops once --limit is satisfied")
		<-recCh
		select {
		case rec := <-recCh:
			t.Fatalf("no second page request expected, got one with pageToken=%q", rec.query.Get("pageToken"))
		default:
		}
		require.NotContains(t, stderr, "--all", "an explicit --limit is not a surprise; no note")
	})
}

// TestRepoList_PageMode pins the single-page cursor passthrough: --page-size /
// --page-token make exactly one request, --json wraps rows in an envelope
// carrying nextPageToken, the table view prints a resume hint on stderr, and
// page mode excludes the walk flags.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_PageMode(t *testing.T) {
	t.Run("--page-size makes one request and passes the size through", func(t *testing.T) {
		recCh := serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{
			{Repos: bulkRepos("page1", 2), NextPageToken: coreapi.NewOptString("p2")},
			{Repos: bulkRepos("page2", 2)},
		})
		stdout, stderr, err := execRepoList(t, "--page-size", "2")
		require.NoError(t, err)
		rec := <-recCh
		require.Equal(t, "2", rec.query.Get("pageSize"))
		select {
		case rec := <-recCh:
			t.Fatalf("page mode must make exactly one request, got a second with pageToken=%q", rec.query.Get("pageToken"))
		default:
		}
		require.Contains(t, stdout, "page1-0001")
		require.NotContains(t, stdout, "page2-0000")
		require.Contains(t, stderr, "--page-token p2", "the table view hints how to resume")
	})

	t.Run("--json page mode emits the envelope with nextPageToken", func(t *testing.T) {
		serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{
			{Repos: bulkRepos("page1", 2), NextPageToken: coreapi.NewOptString("p2")},
			{Repos: bulkRepos("page2", 2)},
		})
		stdout, _, err := execRepoList(t, "--json", "--page-size", "2")
		require.NoError(t, err)
		var envelope struct {
			Items         []map[string]any `json:"items"`
			NextPageToken string           `json:"nextPageToken"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &envelope))
		require.Len(t, envelope.Items, 2)
		require.Equal(t, "p2", envelope.NextPageToken)
		require.Contains(t, envelope.Items[0], "owningProjectId", "--json keeps the server's record whole")
	})

	t.Run("page mode excludes the walk flags", func(t *testing.T) {
		serveProjectRepos(t, nil)
		for _, combo := range [][]string{
			{"--page-size", "5", "--all"},
			{"--page-token", "p2", "--all"},
			{"--page-size", "5", "--limit", "3"},
			{"--page-token", "p2", "--limit", "3"},
		} {
			_, _, err := execRepoList(t, combo...)
			require.Error(t, err, "combo %v must be rejected", combo)
		}
	})
}

// TestRepoList_ObjectFormat pins that the object format column is opt-in on
// the table, while --json always carries the server's objectFormat.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_ObjectFormat(t *testing.T) {
	repos := func() []coreapi.Repo {
		r := bulkRepos("fmt", 3)
		r[0].ObjectFormat = coreapi.NewOptString("sha256")
		r[1].ObjectFormat = coreapi.NewOptString("sha1")
		return r
	}

	t.Run("the table leaves the column out by default", func(t *testing.T) {
		serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{{Repos: repos()}})
		stdout, _, err := execRepoList(t)
		require.NoError(t, err)
		require.NotContains(t, stdout, colHeaderObjectFormat)
		require.NotContains(t, stdout, "sha256")
	})

	t.Run("--show-object-format adds the column and dashes an unknown format", func(t *testing.T) {
		serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{{Repos: repos()}})
		stdout, _, err := execRepoList(t, "--show-object-format")
		require.NoError(t, err)
		require.Contains(t, stdout, colHeaderObjectFormat)
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		require.Len(t, lines, 4)
		require.Regexp(t, `fmt-0000\s.*\ssha256\s*$`, lines[1])
		require.Regexp(t, `fmt-0001\s.*\ssha1\s*$`, lines[2])
		require.Regexp(t, `fmt-0002\s.*\s-\s*$`, lines[3], "a format the server did not send is unknown, not sha1")
	})

	t.Run("--show-object-format without --project is refused", func(t *testing.T) {
		// The repo directory has no object formats, so the column would dash
		// on every row; the flag is refused rather than silently ignored.
		_, _, err := execRepoListRaw(t, "--show-object-format")
		require.ErrorContains(t, err, "--show-object-format needs --project")
	})

	t.Run("--json carries objectFormat without the flag", func(t *testing.T) {
		serveProjectRepos(t, []coreapi.ListProjectReposOutputBody{{Repos: repos()}})
		stdout, _, err := execRepoList(t, "--json")
		require.NoError(t, err)
		var got []map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &got))
		require.Len(t, got, 3)
		require.Equal(t, "sha256", got[0]["objectFormat"])
		require.Equal(t, "sha1", got[1]["objectFormat"])
		require.NotContains(t, got[2], "objectFormat", "an unknown format stays absent rather than guessed")
	})
}

// TestRepoList_GroupedFlagHelp pins the grouped help layout on `repo list`:
// navigation flags then formatting flags (this list has no filter/sort).
func TestRepoList_GroupedFlagHelp(t *testing.T) {
	stdout, _, err := execRepoList(t, "--help")
	require.NoError(t, err)
	// Anchor past the Long text (which mentions flags by name) so the order
	// assertions see only the flag sections.
	idx := strings.Index(stdout, "Scope Flags:")
	require.GreaterOrEqual(t, idx, 0, "expected a Scope Flags section")
	// --project is what the command cannot run without, so it leads; ungrouped
	// flags render last, which is why it carries a group at all.
	requireOrder(t, stdout[idx:],
		"Scope Flags:", "--project",
		"Navigation Flags:", "--all", "--limit", "--page-size", "--page-token",
		"Formatting Flags:", "--json", "--no-pager", "--show-object-format",
	)
	require.NotContains(t, stdout, "Filtering & Sorting Flags:")
}

// TestRepoProjectFlagRedundancyWarning covers the one spelling where --project
// used to be swallowed in silence. A ULID identifies the repo globally, so the
// flag cannot change what is resolved — resolveRepoRef returns before it is
// ever read — and a user who supplied a project the repo is not in got a clean
// success confirming a wrong belief.
//
// It is a warning, not a refusal: the combination has been accepted since the
// flag shipped and may be scripted, and the command still does exactly what it
// did. What changes is that it says so.
//
// Not parallel: swaps the package-level activeCoreClient seam via runCoreCmd.
func TestRepoProjectFlagRedundancyWarning(t *testing.T) {
	const repoULID = "0123456789ABCDEFGHJKMNPQR5"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// `repo visibility get` is the vehicle: it still binds --project, and
		// is a plain read. The cluster/native-mirror cases are kept so the fake
		// also serves a view if one is added back here.
		var body any = &coreapi.Repo{ID: repoULID, Name: "web", OwningProjectId: ulidProjectWidgets,
			Visibility: coreapi.NewOptString("private")}
		switch {
		case strings.HasSuffix(r.URL.Path, "/native-mirrors"):
			body = &coreapi.ListNativeMirrorsOutputBody{}
		case r.URL.Path == testClustersPath:
			body = &coreapi.ListClustersOutputBody{}
		}
		if err := printJSON(w, body); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	t.Run("a ULID ref warns that --project is ignored", func(t *testing.T) {
		stdout, stderr, err := runCoreCmd(t, newRepoVisibilityGetCmd, srv.URL, repoULID, "--project", "not-this-project")
		require.NoError(t, err, "the command must still succeed")
		require.Contains(t, stdout, repoULID, "the repo must still be shown")
		require.Contains(t, stderr, "--project")
		require.Contains(t, stderr, "ignored")
	})

	t.Run("an explicit empty --project still warns", func(t *testing.T) {
		// Changed(), not a non-empty value: --project "" is still the user
		// saying something about this repo's project, and it is still ignored.
		_, stderr, err := runCoreCmd(t, newRepoVisibilityGetCmd, srv.URL, repoULID, "--project", "")
		require.NoError(t, err)
		require.Contains(t, stderr, "ignored")
	})

	t.Run("a ULID ref without the flag says nothing", func(t *testing.T) {
		_, stderr, err := runCoreCmd(t, newRepoVisibilityGetCmd, srv.URL, repoULID)
		require.NoError(t, err)
		require.NotContains(t, stderr, "ignored")
	})

	t.Run("the warning is wired on every command binding the flag", func(t *testing.T) {
		// The flag is bound across several files and command families; the
		// warning rides on bindRepoProjectFlag so it cannot be wired for some
		// and missed for others. Asserting the PreRunE exists is what pins
		// that, without standing up a server per command.
		// `repo view` and `repo delete` are deliberately absent: they take the
		// /et/<project>/<repo> path (delete also an unadvertised ULID), so
		// there is no bare name for --project to scope and no flag to warn
		// about.
		for name, newCmd := range map[string]func() *cobra.Command{
			"repo edit":              newRepoEditCmd,
			"repo visibility get":    newRepoVisibilityGetCmd,
			"repo protection list":   newRepoProtectionListCmd,
			"repo protection add":    newRepoProtectionAddCmd,
			"repo protection remove": newRepoProtectionRemoveCmd,
			"repo default-branch":    newRepoDefaultBranchCmd,
		} {
			cmd := newCmd()
			require.NotNilf(t, cmd.Flags().Lookup("project"), "%s must bind --project", name)
			require.NotNilf(t, cmd.PreRunE, "%s must carry the redundancy check", name)
		}
	})
}

// TestRepoView_TakesForgeQualifiedRefsOnly pins the grammar `repo view` accepts:
// a repository is named /<forge>/<a>/<b>, or by the entire.com URL that spells
// that path. A ULID identifies a
// row, not a repository, and a bare name is unique only inside a project — so
// neither is a name this verb takes, and --project has nothing left to scope.
func TestRepoView_TakesForgeQualifiedRefsOnly(t *testing.T) {
	t.Parallel()
	require.Nil(t, newRepoViewCmd().Flags().Lookup(projectFlagName),
		"--project scoped a bare name, which this verb no longer takes")

	for _, ref := range []string{"0123456789ABCDEFGHJKMNPQR5", "web", "acme/web"} {
		cmd := newRepoCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"view", ref})
		err := cmd.ExecuteContext(t.Context())
		require.Errorf(t, err, "%q is not a forge-qualified repository reference", ref)
	}
}

// TestRepoEdit_Visibility pins `repo edit --visibility`: the value is sent and
// the server's answer printed, the flag is required, and an unknown value
// fails before any request.
//
// Not parallel: swaps the package-level activeCoreClient seam via runCoreCmd.
func TestRepoEdit_Visibility(t *testing.T) {
	const repoULID = "0123456789ABCDEFGHJKMNPQR5"
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		bodies = append(bodies, strings.TrimSpace(string(raw)))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"visibility":"private"}`)
	}))
	t.Cleanup(srv.Close)

	t.Run("--visibility sends the value and prints the answer", func(t *testing.T) {
		bodies = nil
		stdout, _, err := runCoreCmd(t, newRepoEditCmd, srv.URL, repoULID, "--visibility", "private")
		require.NoError(t, err)
		require.Contains(t, stdout, "private")
		require.Equal(t, []string{`{"visibility":"private"}`}, bodies)
	})

	t.Run("no --visibility is refused", func(t *testing.T) {
		bodies = nil
		_, _, err := runCoreCmd(t, newRepoEditCmd, srv.URL, repoULID)
		require.ErrorContains(t, err, `required flag(s) "visibility" not set`)
		require.Empty(t, bodies)
	})

	t.Run("an unknown value fails before any request", func(t *testing.T) {
		bodies = nil
		_, _, err := runCoreCmd(t, newRepoEditCmd, srv.URL, repoULID, "--visibility", "internal")
		require.ErrorContains(t, err, "invalid visibility")
		require.Empty(t, bodies)
	})
}

// TestRepoDelete_GitSuffixResolvesToTheSuffixFreeRepo pins that `.git` on a
// native ref is an alias for the same repository, not a name of its own:
// `/et/audit1/victim.git` and `/et/audit1/victim` address one repo, and the
// suffix-free spelling is the one that reaches the server.
//
// The handler answers by name, so a name it does not recognize returns a
// DIFFERENT ULID -- which is what makes the assertions below load-bearing rather
// than tautological.
//
// Asserts all three links: the server is asked for "audit1/victim", the ULID
// deleted is that repo's, and the confirmation names what the server resolved
// rather than the alias the user typed.
//
// Not parallel: swaps the package-level activeCoreClient seam (via runCoreCmd).
func TestRepoDelete_GitSuffixResolvesToTheSuffixFreeRepo(t *testing.T) {
	const (
		victimID    = "01M3427KZ83C8662KJ1DC2ADP8"
		strangerID  = "01M3427PK3T21NMN3N7Q1EHBG1"
		victimName  = "audit1/victim"
		victimPath  = "/et/audit1/victim"
		aliasedPath = "/et/audit1/victim.git"
	)
	var askedName, deletedID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/repos/resolve"):
			var in coreapi.ResolveReposInputBody
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Errorf("decode resolve body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(in.Repositories) != 1 {
				t.Errorf("resolve body = %+v, want one reference", in.Repositories)
			}
			if len(in.Repositories) > 0 {
				askedName = in.Repositories[0].FullName
			}
			id := strangerID
			if askedName == victimName {
				id = victimID
			}
			w.Header().Set("Content-Type", "application/json")
			if err := printJSON(w, nativeResolution(askedName, id)); err != nil {
				t.Errorf("encode resolution: %v", err)
			}
		case r.Method == http.MethodDelete:
			deletedID = path.Base(r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	stdout, _, err := runCoreCmd(t, newRepoDeleteCmd, srv.URL, aliasedPath, "--force")
	require.NoError(t, err)

	require.Equal(t, victimName, askedName, "the suffix must be dropped before the server is asked")
	require.Equal(t, victimID, deletedID, "the ULID deleted must be the suffix-free repo's")
	require.Contains(t, stdout, strings.TrimPrefix(victimPath, "/"), "the confirmation names what the server resolved")
	require.NotContains(t, stdout, victimID, "the path names the repo; its ULID stays internal")
	require.NotContains(t, stdout, strangerID)
}

// TestRepoList_NoProjectListsEverything pins `repo list` without --project:
// the repo directory's existing repositories, native and mirrored, with
// onboarding candidates and their ACCESS column left out.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_NoProjectListsEverything(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}
	recCh := serveRepoList(t, []coreapi.RepoIndexEntry{
		onboardedEntry("acme/web", "private", "us"),
		candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true),
	}, clusters, false)
	stdout, _, err := execRepoListRaw(t)
	require.NoError(t, err)
	rec := <-recCh
	require.Equal(t, "all", rec.query.Get("scope"))
	require.Contains(t, stdout, "gh/acme/web")
	require.NotContains(t, stdout, "acme/marketing", "a candidate is not a repository yet")
	require.NotContains(t, stdout, "ACCESS")
}

// A repository with no placement yet (still provisioning, or failed before
// one) is still a repository: `repo list` shows it with no cluster, though
// `repo mirror list`, which lists clone sources, does not.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_NoProjectKeepsUnplacedRepos(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}
	unplaced := coreapi.RepoIndexEntry{FullName: "acme/pending", Visibility: "public", Provider: repoProviderEntire}
	entries := func() []coreapi.RepoIndexEntry {
		return []coreapi.RepoIndexEntry{nativeEntry("acme/web", "private", "us"), unplaced}
	}

	serveRepoList(t, entries(), clusters, false)
	stdout, _, err := execRepoListRaw(t)
	require.NoError(t, err)
	require.Contains(t, stdout, "et/acme/web")
	require.Regexp(t, `(?m)^et/acme/pending +- +Public +-$`, stdout)

	serveRepoList(t, entries(), clusters, false)
	stdout, _, err = execRepoListRaw(t, "--json")
	require.NoError(t, err)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
	require.Len(t, rows, 2)
	require.Contains(t, []any{rows[0]["repo"], rows[1]["repo"]}, "et/acme/pending")

	serveRepoList(t, entries(), clusters, false)
	stdout, _, err = execRepoListRaw(t, "--page-size", "10")
	require.NoError(t, err)
	require.Contains(t, stdout, "et/acme/pending", "page mode keeps it too")

	serveRepoList(t, entries(), clusters, false)
	stdout, _ = runMirrorList(t)
	require.NotContains(t, stdout, "acme/pending", "repo mirror list lists clone sources only")
}

// Page mode keeps the server's order, as the --project path does, so pages
// join up whatever the page size; walk mode still sorts by name.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_NoProjectPageKeepsServerOrder(t *testing.T) {
	clusters := []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}}
	entries := func() []coreapi.RepoIndexEntry {
		return []coreapi.RepoIndexEntry{onboardedEntry("zeta/web", "private", "us"), onboardedEntry("alpha/web", "private", "us")}
	}
	serveRepoList(t, entries(), clusters, false)
	stdout, _, err := execRepoListRaw(t, "--page-size", "10")
	require.NoError(t, err)
	require.Less(t, strings.Index(stdout, "gh/zeta/web"), strings.Index(stdout, "gh/alpha/web"))

	serveRepoList(t, entries(), clusters, false)
	stdout, _, err = execRepoListRaw(t)
	require.NoError(t, err)
	require.Less(t, strings.Index(stdout, "gh/alpha/web"), strings.Index(stdout, "gh/zeta/web"))
}

// A page that holds only onboarding candidates is not the end of the list:
// it says so, and the resume cursor still prints.
//
// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_NoProjectEmptyPage(t *testing.T) {
	serveRepoListPaged(t, []coreapi.ListReposOutputBody{
		{
			Repos:         []coreapi.RepoIndexEntry{candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true)},
			NextPageToken: coreapi.NewOptString("p2"),
		},
		{Repos: []coreapi.RepoIndexEntry{onboardedEntry("acme/web", "private", "us")}},
	}, []coreapi.Cluster{{Slug: "us", PublicUrl: "https://aws-us-east-2.entire.io"}})
	stdout, stderr, err := execRepoListRaw(t, "--page-size", "1")
	require.NoError(t, err)
	require.Contains(t, stdout, "No repos on this page.")
	require.Contains(t, stderr, "--page-token p2")
}

// Not parallel: swaps the package-level activeCoreClient seam.
func TestRepoList_NoProjectEmpty(t *testing.T) {
	serveRepoList(t, []coreapi.RepoIndexEntry{
		candidateEntry("acme/marketing", "public", coreapi.RepoCandidateAccessAdmin, true),
	}, nil, false)
	stdout, _, err := execRepoListRaw(t)
	require.NoError(t, err)
	require.Contains(t, stdout, "No repos found.")
}
