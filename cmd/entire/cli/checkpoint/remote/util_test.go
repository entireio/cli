package remote

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/go-git/go-git/v6"
	"github.com/stretchr/testify/require"
)

func TestFetchURL(t *testing.T) {
	tests := []struct {
		name              string
		originURL         string
		settingsJSON      string
		settingsLocalJSON string
		token             string
		wantURL           string
		wantErr           bool
	}{
		{
			name:         "checkpoint remote with token and https origin returns https checkpoint url",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "secret-token",
			wantURL:      "https://github.com/acme/checkpoints.git",
		},
		{
			name:         "checkpoint remote with token and ssh origin returns https checkpoint url",
			originURL:    "git@github.com:acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "secret-token",
			wantURL:      "https://github.com/acme/checkpoints.git",
		},
		{
			// Cross-forge, so it must be declared per-clone; see TestPushURL.
			name:              "github.com origin with gitlab provider reads from gitlab.com",
			originURL:         "https://github.com/acme/app.git",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			wantURL:           "git@gitlab.com:acme/checkpoints.git",
		},
		{
			name:         "gitlab checkpoint remote with token returns https url on gitlab.com",
			originURL:    "git@gitlab.com:acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			token:        "secret-token",
			wantURL:      "https://gitlab.com/acme/checkpoints.git",
		},
		{
			name:         "checkpoint remote without token and https origin reuses https",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/checkpoints.git",
		},
		{
			name:         "checkpoint remote without token and ssh origin reuses ssh",
			originURL:    "git@github.com:acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "git@github.com:acme/checkpoints.git",
		},
		{
			name:         "no checkpoint remote with https origin returns origin url",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true}`,
			wantURL:      "https://github.com/acme/app.git",
		},
		{
			name:         "no checkpoint remote with ssh origin returns origin url",
			originURL:    "git@github.com:acme/app.git",
			settingsJSON: `{"enabled":true}`,
			wantURL:      "git@github.com:acme/app.git",
		},
		{
			name:         "token drops ssh port when coercing ssh origin to https",
			originURL:    "ssh://git@git.example.com:2222/acme/app.git",
			settingsJSON: `{"enabled":true}`,
			token:        "secret-token",
			wantURL:      "https://git.example.com/acme/app.git",
		},
		{
			name:         "token preserves https port when source is already https",
			originURL:    "https://git.example.com:8443/acme/app.git",
			settingsJSON: `{"enabled":true}`,
			token:        "secret-token",
			wantURL:      "https://git.example.com:8443/acme/app.git",
		},
		{
			// The seam, not the helper: FetchURL is one of the five callers
			// that gate on the token alone, so this fails if the transport
			// guard moves back out of deriveTokenOriginURL or a new caller
			// rewrites the URL itself. An entire:// host is an Entire cluster,
			// and coercing it to HTTPS made it the fetch target with the
			// token attached. See COR-1892.
			name:         "token does not coerce entire:// origin to https",
			originURL:    "entire://aws-us-east-2.entire.io/gh/acme/app",
			settingsJSON: `{"enabled":true}`,
			token:        "secret-token",
			wantURL:      "entire://aws-us-east-2.entire.io/gh/acme/app",
		},
		{
			// The other half of that seam: an origin git dials over ssh must
			// reach the token whichever of git's three ssh spellings named it.
			// Left as configured, the fetch carries no credential at all.
			name:         "token coerces a git+ssh origin to https",
			originURL:    "git+ssh://git@github.com/acme/app.git",
			settingsJSON: `{"enabled":true}`,
			token:        "secret-token",
			wantURL:      "https://github.com/acme/app.git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			writeSettings(t, repoDir, tt.settingsJSON)
			if tt.settingsLocalJSON != "" {
				writeLocalSettings(t, repoDir, tt.settingsLocalJSON)
			}
			t.Chdir(repoDir)
			if tt.token != "" {
				t.Setenv(CheckpointTokenEnvVar, tt.token)
			}

			got, err := FetchURL(context.Background())
			if tt.wantErr {
				if err == nil {
					t.Fatal("FetchURL() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("FetchURL() error = %v", err)
			}
			if got != tt.wantURL {
				t.Fatalf("FetchURL() = %q, want %q", got, tt.wantURL)
			}
		})
	}
}

func TestFetchURL_ErrorsWhenOriginMissing(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	t.Chdir(repoDir)

	_, err := FetchURL(context.Background())
	if err == nil {
		t.Fatal("FetchURL() error = nil, want error")
	}
}

func TestFetchURL_EdgeCases(t *testing.T) {
	tests := []struct {
		name         string
		addOrigin    bool
		originURL    string
		settingsJSON string
		// localJSON declares the store in settings.local.json, which skips the
		// ownership vote, for rows about routing an owned store.
		localJSON string
		token     string
		wantURL   string
		wantErr   bool
	}{
		{
			// A file-path origin has no determinable owner, so the committed
			// checkpoint_remote cannot be confirmed as ours and is ignored for
			// reads, exactly as PushURL already ignores it for writes.
			name:         "unsupported origin protocol without token falls back to origin because ownership cannot be established",
			addOrigin:    true,
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
		},
		{
			name:         "entire:// origin without token derives mirror checkpoint url on same cluster",
			originURL:    "entire://app.entire.io/gh/acme/app",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "entire://app.entire.io/gh/acme/checkpoints",
		},
		{
			// An owned store (settings.local.json) on an entire:// mirror of
			// another forge routes to the provider host, not the mirror.
			name:         "entire:// origin with forge not matching provider routes an owned store to provider checkpoint url (ssh default)",
			originURL:    "entire://app.entire.io/et/acme/app",
			settingsJSON: `{"enabled":true}`,
			localJSON:    `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "git@github.com:acme/checkpoints.git",
		},
		{
			// Committed, the same store is refused: an et owner says nothing
			// about the github namespace, so reads stay on origin.
			name:         "entire:// et origin refuses a committed github store",
			originURL:    "entire://app.entire.io/et/acme/app",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
		},
		{
			// hostToForge has no gitlab.com entry, so a gitlab checkpoint_remote can
			// never ride the gh mirror: an owned store falls to the provider host
			// over direct transport.
			name:         "entire:// gh origin with an owned gitlab store routes to gitlab.com not the mirror",
			originURL:    "entire://app.entire.io/gh/acme/app",
			settingsJSON: `{"enabled":true}`,
			localJSON:    `{"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			wantURL:      "git@gitlab.com:acme/checkpoints.git",
		},
		{
			// Committed, it is refused: the gh mirror's owner is a github
			// account, unrelated to a same-named gitlab one.
			name:         "entire:// gh origin refuses a committed gitlab store",
			originURL:    "entire://app.entire.io/gh/acme/app",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
		},
		{
			name:         "non-derivable origin with unknown provider falls back to origin",
			originURL:    "entire://app.entire.io/gh/acme/app",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
		},
		{
			// The ownership check runs before the token shortcut, matching the
			// push side's ordering: a token does not vouch for ownership.
			name:         "unsupported origin protocol with token falls back to origin because ownership cannot be established",
			addOrigin:    true,
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "secret-token",
			wantURL:      "",
		},
		{
			// With no remote at all there is no identity to establish ownership
			// with, so the committed checkpoint_remote is ignored and resolution
			// fails for want of any fetch URL.
			name:         "missing origin with token errors because ownership cannot be established",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "secret-token",
			wantErr:      true,
		},
		{
			name:         "malformed settings with token falls back to origin because checkpoint remote config is unavailable",
			addOrigin:    true,
			settingsJSON: `{`,
			token:        "secret-token",
			wantURL:      "",
		},
		{
			name:         "malformed settings with token and ssh origin returns https origin url",
			originURL:    "git@github.com:acme/app.git",
			settingsJSON: `{`,
			token:        "secret-token",
			wantURL:      "https://github.com/acme/app.git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)

			originURL := tt.originURL
			if tt.addOrigin {
				originDir := t.TempDir()
				initBareRepo(t, originDir)
				originURL = fileURL(originDir)
			}
			if originURL != "" {
				runGit(t, repoDir, "remote", "add", "origin", originURL)
			}

			writeSettings(t, repoDir, tt.settingsJSON)
			if tt.localJSON != "" {
				writeLocalSettings(t, repoDir, tt.localJSON)
			}
			t.Chdir(repoDir)
			if tt.token != "" {
				t.Setenv(CheckpointTokenEnvVar, tt.token)
			}

			got, err := FetchURL(context.Background())
			if tt.wantErr {
				if err == nil {
					t.Fatal("FetchURL() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("FetchURL() error = %v", err)
			}

			wantURL := tt.wantURL
			if wantURL == "" {
				wantURL = originURL
			}
			if got != wantURL {
				t.Fatalf("FetchURL() = %q, want %q", got, wantURL)
			}
		})
	}
}

// TestFetchURL_OwnershipCheck pins that reads apply the same checkpoint_remote
// ownership rule as writes: a committed setting whose owner does not match the
// repo's own remotes arrived with the clone, and it must not select the
// repository local checkpoint refs are populated from.
func TestFetchURL_OwnershipCheck(t *testing.T) {
	tests := []struct {
		name         string
		originURL    string
		settingsJSON string
		localJSON    string
		leadRemote   string
		leadURL      string
		wantURL      string
	}{
		{
			// The fork-first topology from checkpointRemoteIsInherited's doc
			// comment, exercised through FetchURL: origin belongs to the fork
			// owner, the committed checkpoint_remote to upstream.
			name:         "committed checkpoint_remote owned by another account falls back to origin",
			originURL:    "https://github.com/fork-owner/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"upstream/checkpoints"}}}`,
			wantURL:      "https://github.com/fork-owner/app.git",
		},
		{
			name:         "committed checkpoint_remote with matching owner still resolves to the checkpoint repo",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/checkpoints.git",
		},
		{
			// GitLab nested groups: Owner() and the origin parser both take the
			// first path segment, so the vote compares group to group.
			name:         "nested-group gitlab checkpoint_remote with matching top-level group resolves",
			originURL:    "https://gitlab.com/group/subgroup/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"group/subgroup/checkpoints"}}}`,
			wantURL:      "https://gitlab.com/group/subgroup/checkpoints.git",
		},
		{
			// settings.local.json is the escape hatch for a checkpoint repo that
			// is genuinely ours under a different owner.
			name:         "local-layer checkpoint_remote is honored regardless of origin owner",
			originURL:    "https://github.com/fork-owner/app.git",
			settingsJSON: `{"enabled":true}`,
			localJSON:    `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"upstream/checkpoints"}}}`,
			wantURL:      "https://github.com/upstream/checkpoints.git",
		},
		{
			// The read candidate votes on ownership the way push URLs do on the
			// push side: origin matches the checkpoint owner, but the elected
			// read remote belongs to someone else, so the setting reads as
			// inherited and resolution falls back to the candidate chain.
			name:         "differently owned read candidate marks the checkpoint_remote inherited",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			leadRemote:   "fork",
			leadURL:      "https://github.com/fork-owner/app.git",
			wantURL:      "https://github.com/fork-owner/app.git",
		},
		{
			// A read candidate that cannot be resolved is an identity whose
			// owner cannot be confirmed, so the ownership check fails closed
			// rather than proceeding without that identity's vote — omitting it
			// would let a transient resolution failure skip the very identity
			// that might have vetoed the setting.
			name:         "unresolvable read candidate marks the checkpoint_remote inherited",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			leadRemote:   "ghost",
			wantURL:      "https://github.com/acme/app.git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			if tt.leadRemote != "" && tt.leadURL != "" {
				runGit(t, repoDir, "remote", "add", tt.leadRemote, tt.leadURL)
			}
			writeSettings(t, repoDir, tt.settingsJSON)
			if tt.localJSON != "" {
				writeLocalSettings(t, repoDir, tt.localJSON)
			}
			t.Chdir(repoDir)

			var opts []FetchURLOptions
			if tt.leadRemote != "" {
				opts = append(opts, FetchURLOptions{LeadReadRemote: tt.leadRemote})
			}
			got, err := FetchURL(context.Background(), opts...)
			if err != nil {
				t.Fatalf("FetchURL() error = %v", err)
			}
			if got != tt.wantURL {
				t.Fatalf("FetchURL() = %q, want %q", got, tt.wantURL)
			}
		})
	}
}

// TestInheritedCheckpointRemote pins the status surface for the ownership
// rejection: without it the rejection lives only in a Warn log and users
// experience it as checkpoints silently vanishing.
func TestInheritedCheckpointRemote(t *testing.T) {
	tests := []struct {
		name          string
		originURL     string
		settingsJSON  string
		wantRepo      string
		wantInherited bool
	}{
		{
			name:          "differently owned committed checkpoint_remote reports inherited with the reason",
			originURL:     "https://github.com/fork-owner/app.git",
			settingsJSON:  `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"upstream/checkpoints"}}}`,
			wantRepo:      "upstream/checkpoints",
			wantInherited: true,
		},
		{
			name:         "matching owner reports not inherited",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
		},
		{
			name:         "no checkpoint_remote configured reports nothing",
			originURL:    "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			writeSettings(t, repoDir, tt.settingsJSON)
			t.Chdir(repoDir)

			s, err := settings.Load(context.Background())
			if err != nil {
				t.Fatalf("settings.Load() error = %v", err)
			}
			repo, reason, inherited := InheritedCheckpointRemote(context.Background(), s, "origin")
			if inherited != tt.wantInherited {
				t.Fatalf("inherited = %v, want %v (reason %q)", inherited, tt.wantInherited, reason)
			}
			if !tt.wantInherited {
				return
			}
			if repo != tt.wantRepo {
				t.Fatalf("repo = %q, want %q", repo, tt.wantRepo)
			}
			if reason == "" {
				t.Fatal("reason must name what mismatched")
			}
		})
	}
}

//nolint:maintidx // table-driven: the score tracks the size of the case table (data), not branching logic; splitting the table would scatter closely related URL-resolution cases
func TestPushURL(t *testing.T) {
	tests := []struct {
		name              string
		originURL         string
		originPushURL     string
		pushRemote        string
		pushURL           string
		extraPushURLs     []string
		settingsJSON      string
		settingsLocalJSON string
		token             string
		wantURL           string
		wantEnabled       bool
		wantErr           bool
	}{
		// A committed repo field whose first segment is not the store's real
		// owner must not reach the URL: an empty owner skipped the ownership
		// check, and a dot segment passed it as myorg while git normalizes the
		// HTTPS URL to attacker/loot. Both read as no checkpoint_remote.
		{
			name:         "empty-owner checkpoint remote is ignored and falls back to origin",
			originURL:    "https://github.com/myorg/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"/attacker/loot"}}}`,
			wantURL:      "https://github.com/myorg/app.git",
			wantEnabled:  false,
		},
		{
			name:         "empty-owner checkpoint remote is ignored over ssh",
			originURL:    "git@github.com:myorg/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"/attacker/loot"}}}`,
			wantURL:      "git@github.com:myorg/app.git",
			wantEnabled:  false,
		},
		{
			name:         "dot-segment checkpoint remote is ignored and falls back to origin",
			originURL:    "https://github.com/myorg/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"myorg/../attacker/loot"}}}`,
			wantURL:      "https://github.com/myorg/app.git",
			wantEnabled:  false,
		},
		{
			name:         "no checkpoint remote falls back to origin https url and reports disabled",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true}`,
			wantURL:      "https://github.com/acme/app.git",
			wantEnabled:  false,
		},
		{
			name:         "no checkpoint remote falls back to origin ssh url and reports disabled",
			originURL:    "git@github.com:acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true}`,
			wantURL:      "git@github.com:acme/app.git",
			wantEnabled:  false,
		},
		{
			name:         "token forces https for origin fallback when no checkpoint remote is configured",
			originURL:    "git@github.com:acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true}`,
			token:        "push-token",
			wantURL:      "https://github.com/acme/app.git",
			wantEnabled:  false,
		},
		{
			name:         "configured checkpoint remote with https push remote uses https",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "configured checkpoint remote with ssh push remote uses ssh",
			originURL:    "git@github.com:acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "git@github.com:acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "token forces https for push url with ssh remote",
			originURL:    "git@github.com:acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "push-token",
			wantURL:      "https://github.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "token keeps https for push url with https remote",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "push-token",
			wantURL:      "https://github.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			// The push side of the same coercion (isDirectGitTransport),
			// reached through a spelling of ssh:// rather than ssh:// itself.
			// The host is deliberately not github.com: an unrecognized
			// transport fails the coercion, fails deriveCheckpointURLFromInfo,
			// and lands on the provider-host fallback — which on github.com
			// returns the right URL by accident and pins nothing. Here that
			// fallback sends an enterprise host's checkpoints to github.com.
			name:         "token forces https for push url with git+ssh remote",
			originURL:    "git+ssh://git@ghe.example.com/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "push-token",
			wantURL:      "https://ghe.example.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "token drops ssh port when coercing ssh origin to https",
			originURL:    "ssh://git@git.example.com:2222/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "push-token",
			wantURL:      "https://git.example.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "token preserves https port when source is already https",
			originURL:    "https://git.example.com:8443/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "push-token",
			wantURL:      "https://git.example.com:8443/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "different push remote owner disables checkpoint push url",
			originURL:    "https://github.com/fork/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/fork/app.git",
			wantEnabled:  false,
		},
		{
			name:         "entire:// origin derives mirror checkpoint url on same cluster",
			originURL:    "entire://app.entire.io/gh/acme/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "entire://app.entire.io/gh/acme/checkpoints",
			wantEnabled:  true,
		},
		{
			name:              "entire:// origin with forge not matching provider routes an owned store to provider checkpoint url (ssh default)",
			originURL:         "entire://app.entire.io/et/acme/app",
			pushRemote:        "origin",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:           "git@github.com:acme/checkpoints.git",
			wantEnabled:       true,
		},
		{
			// An et owner says nothing about the github namespace.
			name:         "entire:// et origin refuses a committed github store",
			originURL:    "entire://app.entire.io/et/acme/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "entire://app.entire.io/et/acme/app",
			wantEnabled:  false,
		},
		{
			name:         "entire:// origin with different owner disables checkpoint push url",
			originURL:    "entire://app.entire.io/gh/fork/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "entire://app.entire.io/gh/fork/app",
			wantEnabled:  false,
		},
		{
			name:         "file:// origin routes to provider checkpoint url (ssh default)",
			originURL:    "file:///acme/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "git@github.com:acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			name:         "file:// origin with gitlab provider routes to gitlab.com (ssh default)",
			originURL:    "file:///acme/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			wantURL:      "git@gitlab.com:acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			// The owner names match, so the store is adopted; its URL must be
			// built on the configured provider's host, not on github.com.
			// Cross-forge, so it must be declared per-clone: a COMMITTED
			// cross-forge store is refused, because an owner name on one forge
			// says nothing about the same name on another.
			name:              "github.com origin with gitlab provider routes to gitlab.com",
			originURL:         "https://github.com/acme/app.git",
			pushRemote:        "origin",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			wantURL:           "git@gitlab.com:acme/checkpoints.git",
			wantEnabled:       true,
		},
		{
			// The credential case: the token is for the provider, so it must
			// ride to gitlab.com, never to the origin's github.com.
			// Cross-forge, so it must be declared per-clone: a COMMITTED
			// cross-forge store is refused, because an owner name on one forge
			// says nothing about the same name on another.
			name:              "token with github.com origin and gitlab provider targets gitlab.com",
			originURL:         "git@github.com:acme/app.git",
			pushRemote:        "origin",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"gitlab","repo":"acme/checkpoints"}}}`,
			token:             "secret-token",
			wantURL:           "https://gitlab.com/acme/checkpoints.git",
			wantEnabled:       true,
		},
		{
			// Cross-forge, so it must be declared per-clone: a COMMITTED
			// cross-forge store is refused, because an owner name on one forge
			// says nothing about the same name on another.
			name:              "gitlab.com origin with github provider routes to github.com",
			originURL:         "git@gitlab.com:acme/app.git",
			pushRemote:        "origin",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:           "git@github.com:acme/checkpoints.git",
			wantEnabled:       true,
		},
		{
			// Enterprise installations keep their own host: only public forge
			// hosts are known to belong to one provider.
			name:         "enterprise host keeps its host for the github provider",
			originURL:    "https://ghe.example.com/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://ghe.example.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			// A provider with no host of its own cannot be served from github.com
			// either, so pushes fall back to origin instead of inventing a
			// github.com checkpoint URL.
			name:         "github.com origin with unknown provider falls back to origin",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/app.git",
			wantEnabled:  false,
		},
		{
			// Owned store, no URL for its provider: withheld, never sent to the
			// push remote. See TestPushURL_WithholdsWhenProviderHasNoURL.
			// Owned via settings.local.json: a committed one would be refused,
			// since a gh owner says nothing about a bitbucket namespace.
			name:              "non-derivable origin with unknown provider withholds rather than falling back to origin",
			originURL:         "entire://app.entire.io/gh/acme/app",
			pushRemote:        "origin",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`,
			wantErr:           true,
		},
		{
			name:         "entire:// gh origin refuses a committed store of an unknown provider",
			originURL:    "entire://app.entire.io/gh/acme/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`,
			wantURL:      "entire://app.entire.io/gh/acme/app",
			wantEnabled:  false,
		},
		{
			name:         "token with entire:// origin routes to provider host not origin host",
			originURL:    "entire://app.entire.io/gh/acme/app",
			pushRemote:   "origin",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			token:        "push-token",
			wantURL:      "https://github.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			// Nothing pushes to the returned URL when enabled is false, so
			// returning origin here would only mislead a caller into using it.
			name:         "missing push remote returns no url when checkpoint remote configured",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "upstream",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
			wantEnabled:  false,
		},
		{
			name:         "raw url push target returns no url when checkpoint remote configured",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
			wantEnabled:  false,
		},
		{
			name:         "raw url push target returns no url when origin is missing",
			pushRemote:   "git@github.com:acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "",
			wantEnabled:  false,
		},
		{
			name:         "no checkpoint remote falls back to requested push remote when origin missing",
			pushRemote:   "upstream",
			pushURL:      "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true}`,
			wantURL:      "https://github.com/acme/app.git",
			wantEnabled:  false,
		},
		{
			// A differently-owned push destination reads as inherited even when
			// origin's owner matches, because that combination is exactly the
			// "cloned the base repo, added my fork" contributor topology and is
			// indistinguishable from this one (own repo + backup remote in
			// another org) using local git config alone. Erring toward "not
			// ours" keeps transcripts out of repositories we cannot confirm we
			// own; pushes to origin still route to the checkpoint repo, and
			// ENT-1451's pre-push gate blocks checkpoint sync on pushes to a
			// non-elected remote anyway.
			name:         "differently owned push remote reads as inherited even when origin owner matches",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "backup",
			pushURL:      "https://github.com/otherorg/backup.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/app.git",
			wantEnabled:  false,
		},
		{
			// git fans out to every push URL on the git-branch backend, so
			// ownership has to hold for the whole set: a differently-owned mirror
			// in SECOND position would otherwise read as ours and receive session
			// transcripts. The same-owner URL is deliberately first, so a
			// first-URL-only check would pass this.
			//
			// Two extraPushURLs, not one: the first `pushurl` REPLACES the
			// remote's url as a push destination (git's push_url_of_remote), so a
			// single --push --add yields a one-URL remote, not a two-URL one.
			name:          "differently owned second push url reads as inherited",
			originURL:     "https://github.com/acme/app.git",
			pushRemote:    "mirror",
			pushURL:       "https://github.com/acme/app.git",
			extraPushURLs: []string{"https://github.com/acme/app.git", "https://github.com/otherorg/mirror.git"},
			settingsJSON:  `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:       "https://github.com/acme/app.git",
			wantEnabled:   false,
		},
		{
			// Same shape, every push URL owned by the checkpoint owner: still ours.
			name:          "multiple same-owner push urls keep the checkpoint remote",
			originURL:     "https://github.com/acme/app.git",
			pushRemote:    "mirror",
			pushURL:       "https://github.com/acme/app.git",
			extraPushURLs: []string{"https://github.com/acme/app.git", "https://github.com/acme/mirror.git"},
			settingsJSON:  `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:       "https://github.com/acme/checkpoints.git",
			wantEnabled:   true,
		},
		{
			// The regression this change exists for: a contributor who cloned
			// the UPSTREAM base repo and added their own fork. Origin belongs to
			// upstream, so an origin-only ownership check read the inherited
			// committed setting as ours and aimed the contributor's session
			// transcripts at the upstream project's checkpoint repo.
			name:         "committed setting is inherited when origin is upstream and we push to our fork",
			originURL:    "https://github.com/acme/app.git",
			pushRemote:   "myfork",
			pushURL:      "https://github.com/contributor/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/app.git",
			wantEnabled:  false,
		},
		{
			// Trail finding 01M0AK6Q03PQ argued that deduplicating a push URL
			// equal to origin's drops the push-destination signal and reduces the
			// check to origin-only, reinstating the row above. It cannot: the two
			// identities are the same string, so parsing an owner from either is
			// identical and the all-identities-must-match loop is unchanged by
			// removing a duplicate. This case pins that — pushing straight to
			// origin's own URL in the upstream topology keeps the setting, which
			// is correct, because upstream IS the push destination here and no
			// fork is involved.
			name:          "push url equal to origin keeps a same-owner committed setting",
			originURL:     "https://github.com/acme/app.git",
			originPushURL: "https://github.com/acme/app.git",
			pushRemote:    "origin",
			settingsJSON:  `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:       "https://github.com/acme/checkpoints.git",
			wantEnabled:   true,
		},
		{
			// The mirror image, and the case that would actually regress if the
			// dedup were wrong: same equal-URL shape, mismatched owner. The
			// ownership refusal still fires.
			name:          "push url equal to origin still refuses a mismatched owner",
			originURL:     "https://github.com/contributor/app.git",
			originPushURL: "https://github.com/contributor/app.git",
			pushRemote:    "origin",
			settingsJSON:  `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:       "https://github.com/contributor/app.git",
			wantEnabled:   false,
		},
		{
			// Same topology, but the developer confirmed the checkpoint repo is
			// theirs by putting it in the gitignored settings.local.json. That
			// provenance short-circuit still wins — it is the escape hatch for
			// every case the owner comparison has to refuse.
			name:              "settings.local.json still wins in the fork topology",
			originURL:         "https://github.com/acme/app.git",
			pushRemote:        "myfork",
			pushURL:           "https://github.com/contributor/app.git",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:           "https://github.com/acme/checkpoints.git",
			wantEnabled:       true,
		},
		{
			// The escape hatch for a checkpoint repo owned by a different account
			// or org than origin: settings.local.json is gitignored and per-clone,
			// so a setting there cannot have been inherited by forking.
			name:              "checkpoint remote from settings.local.json is honored despite mismatched origin owner",
			originURL:         "https://github.com/fork/app.git",
			pushRemote:        "origin",
			settingsJSON:      `{"enabled":true}`,
			settingsLocalJSON: `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:           "https://github.com/acme/checkpoints.git",
			wantEnabled:       true,
		},
		{
			// Regression: ownership is decided by origin, but a repo can have no
			// remote named origin at all. The push remote is then the only identity
			// it has, and a matching owner must keep the configured checkpoint
			// remote rather than silently falling back.
			name:         "no origin remote falls back to the push remote owner and keeps the checkpoint remote",
			pushRemote:   "upstream",
			pushURL:      "https://github.com/acme/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/acme/checkpoints.git",
			wantEnabled:  true,
		},
		{
			// The same topology with a mismatched owner still reads as inherited.
			name:         "no origin remote with a differently owned push remote stays disabled",
			pushRemote:   "upstream",
			pushURL:      "https://github.com/fork/app.git",
			settingsJSON: `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:      "https://github.com/fork/app.git",
			wantEnabled:  false,
		},
		{
			// Transport comes from where the push actually goes: a remote with a
			// pushurl pushes there, not to its (fetch) url. Reading the plain url
			// would derive https here.
			name:          "checkpoint url derives transport from the push url, not the fetch url",
			originURL:     "https://github.com/acme/app.git",
			originPushURL: "git@github.com:acme/app.git",
			pushRemote:    "origin",
			settingsJSON:  `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`,
			wantURL:       "git@github.com:acme/checkpoints.git",
			wantEnabled:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			if tt.originURL != "" {
				runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			}
			if tt.originPushURL != "" {
				runGit(t, repoDir, "remote", "set-url", "--push", "origin", tt.originPushURL)
			}
			if tt.pushURL != "" {
				runGit(t, repoDir, "remote", "add", tt.pushRemote, tt.pushURL)
			}
			for _, extra := range tt.extraPushURLs {
				runGit(t, repoDir, "remote", "set-url", "--push", "--add", tt.pushRemote, extra)
			}
			writeSettings(t, repoDir, tt.settingsJSON)
			if tt.settingsLocalJSON != "" {
				writeLocalSettings(t, repoDir, tt.settingsLocalJSON)
			}
			t.Chdir(repoDir)
			if tt.token != "" {
				t.Setenv(CheckpointTokenEnvVar, tt.token)
			}

			gotURL, gotEnabled, err := PushURL(context.Background(), tt.pushRemote)
			if tt.wantErr {
				if err == nil {
					t.Fatal("PushURL() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("PushURL() error = %v", err)
			}
			if gotEnabled != tt.wantEnabled {
				t.Fatalf("PushURL() enabled = %v, want %v", gotEnabled, tt.wantEnabled)
			}
			if gotURL != tt.wantURL {
				t.Fatalf("PushURL() URL = %q, want %q", gotURL, tt.wantURL)
			}
		})
	}
}

// TestPushURL_EntireOriginCrossForgeStoreIsRefused: an entire:// origin's
// owner belongs to the forge behind the mirror (gh -> github.com), not to the
// Entire cluster host. A gitlab store with the same owner name is an unrelated
// account, so it must be refused, never routed to gitlab.com; a github store
// on the same origin is still ours. An entire:// forge that maps to no known
// host proves nothing and is refused too. Global enable honors the committed
// key, so the same refusal applies there.
//
// Not parallel: t.Setenv and t.Chdir.
func TestPushURL_EntireOriginCrossForgeStoreIsRefused(t *testing.T) {
	const ghOrigin = "entire://aws-us-east-2.entire.io/gh/acme/app"
	for _, tc := range []struct {
		name         string
		origin       string
		provider     string
		globalEnable bool
		wantURL      string
		wantEnabled  bool
	}{
		{name: "gitlab store on a gh mirror is refused", origin: ghOrigin, provider: "gitlab", wantURL: ghOrigin},
		{name: "github store on a gh mirror is accepted", origin: ghOrigin, provider: "github",
			wantURL: "entire://aws-us-east-2.entire.io/gh/acme/checkpoints", wantEnabled: true},
		{name: "unknown mirror forge is refused", origin: "entire://aws-us-east-2.entire.io/zz/acme/app", provider: "github",
			wantURL: "entire://aws-us-east-2.entire.io/zz/acme/app"},
		{name: "gitlab store on a gh mirror under global enable", origin: ghOrigin, provider: "gitlab", globalEnable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			if tc.globalEnable {
				if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tc.origin)
			writeSettings(t, repoDir, `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"`+tc.provider+`","repo":"acme/checkpoints"}}}`)
			t.Chdir(repoDir)

			gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
			if strings.Contains(gotURL, "gitlab.com") {
				t.Fatalf("PushURL() = %q: a same-named owner on another forge was vouched for", gotURL)
			}
			if tc.globalEnable {
				// The committed key is honored under global enable, so the
				// store goes through the same refusal: origin fallback.
				tc.wantURL = ghOrigin
			}
			if err != nil {
				t.Fatalf("PushURL() error = %v", err)
			}
			if gotEnabled != tc.wantEnabled || gotURL != tc.wantURL {
				t.Fatalf("PushURL() = (%q, %v), want (%q, %v)", gotURL, gotEnabled, tc.wantURL, tc.wantEnabled)
			}
		})
	}
}

// TestCheckpointRemoteIsInherited_EntireMirrorVotesForItsForge pins the
// verdicts behind the PushURL test above.
func TestCheckpointRemoteIsInherited_EntireMirrorVotesForItsForge(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{"enabled":true}`)
	t.Chdir(repoDir)

	for _, tc := range []struct {
		provider, origin string
		want             OwnershipVerdict
	}{
		{"gitlab", "entire://aws-us-east-2.entire.io/gh/acme/app", OwnershipUnprovable},
		{"github", "entire://aws-us-east-2.entire.io/gh/acme/app", OwnershipOurs},
		{"github", "entire://aws-us-east-2.entire.io/gh/other/app", OwnershipDisproved},
		{"github", "entire://aws-us-east-2.entire.io/zz/acme/app", OwnershipUnprovable},
	} {
		config := &settings.CheckpointRemoteConfig{Provider: tc.provider, Repo: "acme/checkpoints"}
		verdict, reason := checkpointRemoteIsInherited(context.Background(), nil, config, tc.origin, nil)
		if verdict != tc.want {
			t.Errorf("%s store, origin %s: verdict = %v (%q), want %v", tc.provider, tc.origin, verdict, reason, tc.want)
		}
	}
}

// TestPushURL_EntireOriginDerivesMirrorURL reproduces the real-world setup:
// origin migrated to an entire:// URL (forge-prefixed /gh/owner/repo) with a
// github checkpoint_remote. Checkpoints must follow origin through the
// push-through mirror on the same cluster — even when leftover direct github
// remotes (e.g. URL-named promisor entries from filtered fetches) exist. The
// exception is a checkpoint token, which is an HTTPS credential for the
// provider host and therefore forces direct provider HTTPS.
func TestPushURL_EntireOriginDerivesMirrorURL(t *testing.T) {
	const entireOrigin = "entire://aws-ap-southeast-2.entire.io/gh/entireio/cli"
	const mirrorCheckpointURL = "entire://aws-ap-southeast-2.entire.io/gh/entireio/cli-checkpoints"
	tests := []struct {
		name        string
		githubURL   string
		token       string
		wantURL     string
		wantEnabled bool
	}{
		{
			name:        "existing ssh github remote does not divert checkpoints off the mirror",
			githubURL:   "git@github.com:entireio/cli.git",
			wantURL:     mirrorCheckpointURL,
			wantEnabled: true,
		},
		{
			name:        "existing https github remote does not divert checkpoints off the mirror",
			githubURL:   "https://github.com/entireio/cli.git",
			wantURL:     mirrorCheckpointURL,
			wantEnabled: true,
		},
		{
			name:        "entire origin alone derives mirror checkpoint url",
			wantURL:     mirrorCheckpointURL,
			wantEnabled: true,
		},
		{
			name:        "token forces https on the provider host",
			githubURL:   "git@github.com:entireio/cli.git",
			token:       "ci-token",
			wantURL:     "https://github.com/entireio/cli-checkpoints.git",
			wantEnabled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", entireOrigin)
			if tt.githubURL != "" {
				runGit(t, repoDir, "remote", "add", "github", tt.githubURL)
			}
			writeSettings(t, repoDir, `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"entireio/cli-checkpoints"}}}`)
			t.Chdir(repoDir)
			if tt.token != "" {
				t.Setenv(CheckpointTokenEnvVar, tt.token)
			}

			gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
			if err != nil {
				t.Fatalf("PushURL() error = %v", err)
			}
			if gotEnabled != tt.wantEnabled {
				t.Fatalf("PushURL() enabled = %v, want %v", gotEnabled, tt.wantEnabled)
			}
			if gotURL != tt.wantURL {
				t.Fatalf("PushURL() URL = %q, want %q", gotURL, tt.wantURL)
			}
		})
	}
}

// TestPushURL_WithholdsWhenProviderHasNoURL: a checkpoint_remote this
// developer owns (declared in settings.local.json) whose provider has no known
// host cannot be routed. It used to fall back to the push remote, sending
// checkpoints to the code repository the user had explicitly moved them away
// from. It must now report ErrCheckpointRemoteUnroutable and no URL.
//
// Not parallel: t.Chdir.
func TestPushURL_WithholdsWhenProviderHasNoURL(t *testing.T) {
	const localUnknown = `{"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`
	tests := []struct {
		name      string
		originURL string
		// pushPath, when set, is a bare filesystem path added as the push
		// remote "local": a URL that does not parse at all.
		pushPath string
		token    string
	}{
		{name: "github https origin", originURL: "https://github.com/acme/app.git"},
		{name: "bare path push remote", originURL: "https://github.com/acme/app.git", pushPath: "/srv/repos/app.git"},
		{name: "github ssh origin", originURL: "git@github.com:acme/app.git"},
		{name: "github origin with checkpoint token", originURL: "git@github.com:acme/app.git", token: "ci-token"},
		{name: "entire mirror origin", originURL: "entire://aws-us-east-2.entire.io/gh/acme/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			writeSettings(t, repoDir, `{"enabled":true}`)
			writeLocalSettings(t, repoDir, localUnknown)
			pushRemote := "origin"
			if tt.pushPath != "" {
				pushRemote = "local"
				runGit(t, repoDir, "remote", "add", pushRemote, tt.pushPath)
			}
			t.Chdir(repoDir)
			if tt.token != "" {
				t.Setenv(CheckpointTokenEnvVar, tt.token)
			}

			gotURL, gotEnabled, err := PushURL(context.Background(), pushRemote)
			if !errors.Is(err, ErrCheckpointRemoteUnroutable) {
				t.Fatalf("PushURL() error = %v, want ErrCheckpointRemoteUnroutable", err)
			}
			if !gotEnabled {
				t.Fatal("PushURL() enabled = false, want true: the store is configured and owned")
			}
			if gotURL != "" {
				t.Fatalf("PushURL() URL = %q, want none", gotURL)
			}
		})
	}
}

// TestPushURL_UnknownProviderOnSelfHostedOriginStillDerives is the control for
// the test above: a self-hosted origin is trusted to serve whatever provider is
// configured, so its host is a URL to build on and nothing is withheld.
//
// Not parallel: t.Chdir.
func TestPushURL_UnknownProviderOnSelfHostedOriginStillDerives(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	runGit(t, repoDir, "remote", "add", "origin", "https://git.corp.example/acme/app.git")
	writeSettings(t, repoDir, `{"enabled":true}`)
	writeLocalSettings(t, repoDir, `{"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`)
	t.Chdir(repoDir)

	gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
	require.NoError(t, err)
	require.True(t, gotEnabled)
	require.Equal(t, "https://git.corp.example/acme/checkpoints.git", gotURL)
}

// TestPushURL_BarePathPushRemoteRoutesToProvider: a push remote that is a bare
// filesystem path has no transport to derive from, so an owned store is built
// on origin's — keeping a self-hosted origin's store on its own host — and on
// the provider's host only when origin has none either.
//
// Not parallel: t.Chdir.
func TestPushURL_BarePathPushRemoteRoutesToProvider(t *testing.T) {
	tests := []struct {
		name      string
		originURL string
		want      string
	}{
		{name: "github origin", originURL: "https://github.com/acme/app.git", want: "https://github.com/acme/checkpoints.git"},
		{name: "self-hosted origin", originURL: "git@ghe.corp.example:acme/app.git", want: "git@ghe.corp.example:acme/checkpoints.git"},
		{name: "origin without a parseable URL", originURL: "/srv/repos/origin.git", want: "git@github.com:acme/checkpoints.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			runGit(t, repoDir, "remote", "add", "local", "/srv/repos/app.git")
			writeSettings(t, repoDir, `{"enabled":true}`)
			writeLocalSettings(t, repoDir, `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`)
			t.Chdir(repoDir)

			gotURL, gotEnabled, err := PushURL(context.Background(), "local")
			require.NoError(t, err)
			require.True(t, gotEnabled)
			require.Equal(t, tt.want, gotURL)
		})
	}
}

// TestPushURL_UnroutableErrorQuotesNoRemoteURL: status, enable and attach print
// the unroutable error as-is, so it must not carry a remote URL's raw bytes —
// here a terminal escape in the push URL — and it must say what to do.
//
// Not parallel: t.Chdir.
func TestPushURL_UnroutableErrorQuotesNoRemoteURL(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	runGit(t, repoDir, "remote", "add", "origin", "host:\x1b]0;PWNED\x07")
	writeSettings(t, repoDir, `{"enabled":true}`)
	writeLocalSettings(t, repoDir, `{"strategy_options":{"checkpoint_remote":{"provider":"bitbucket","repo":"acme/checkpoints"}}}`)
	t.Chdir(repoDir)

	_, _, err := PushURL(context.Background(), "origin")
	require.ErrorIs(t, err, ErrCheckpointRemoteUnroutable)
	require.NotContains(t, err.Error(), "\x1b")
	require.NotContains(t, err.Error(), "PWNED")
	require.Contains(t, err.Error(), "set checkpoint_remote to a github or gitlab repository, or remove it")
}

// A raw-URL push never syncs checkpoints, so PushURL must not log a fallback
// destination for it: users read that line as checkpoints going to origin. The
// target can carry credentials, so no line may contain them either.
//
// An Entire store on a non-native origin withholds checkpoints for a push to
// a configured remote (TestPushURL_EntireProvider), but a raw-URL push has
// none to withhold, so it must not report ErrCheckpointRemoteUnroutable.
//
// Not parallel: t.Chdir.
func TestPushURL_RawURLTargetLogsNoFallback(t *testing.T) {
	for _, provider := range []string{"github", "entire"} {
		t.Run(provider, func(t *testing.T) {
			testPushURLRawURLTargetLogsNoFallback(t, provider)
		})
	}
}

func testPushURLRawURLTargetLogsNoFallback(t *testing.T, provider string) {
	t.Helper()
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	runGit(t, repoDir, "remote", "add", "origin", "https://github.com/acme/app.git")
	writeSettings(t, repoDir, `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"`+provider+`","repo":"acme/checkpoints"}}}`)
	t.Chdir(repoDir)

	l, err := logging.New(logging.Config{Root: entiredir.OpenerAt(repoDir), Dir: logging.LogsName, Level: slog.LevelDebug})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	ctx := logging.WithLogger(context.Background(), l)
	// Proves the sink captures warn lines, so the absence below is not vacuous.
	logging.Warn(ctx, "sentinel")

	gotURL, gotEnabled, err := PushURL(ctx, "https://user:s3cret@github.com/acme/app.git")
	require.NoError(t, err)
	require.Empty(t, gotURL)
	require.False(t, gotEnabled)

	require.NoError(t, l.Close())
	content, err := os.ReadFile(filepath.Join(repoDir, ".entire", logging.LogsName, "entire.log"))
	require.NoError(t, err)
	require.Contains(t, string(content), "sentinel")
	require.Contains(t, string(content), "checkpoint_remote not applied")
	require.NotContains(t, string(content), "s3cret")
	require.NotContains(t, string(content), "fallback_url")
	require.Equal(t, 1, strings.Count(string(content), `"level":"WARN"`), "only the sentinel may warn:\n%s", content)

	if provider == "entire" {
		// The same setup still withholds a push to a configured remote.
		gotURL, gotEnabled, err = PushURL(context.Background(), "origin")
		require.ErrorIs(t, err, ErrCheckpointRemoteUnroutable)
		require.ErrorIs(t, err, ErrEntireStoreNeedsNativeOrigin)
		require.True(t, gotEnabled)
		require.Empty(t, gotURL)
	}
}

func TestPushURL_ErrorsWhenNoCheckpointRemoteAndOriginMissing(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{"enabled":true}`)
	t.Chdir(repoDir)

	_, _, err := PushURL(context.Background(), "origin")
	if err == nil {
		t.Fatal("PushURL() error = nil, want error")
	}
}

func TestConfigured_MalformedSettingsTreatedAsNotConfigured(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{`)
	t.Chdir(repoDir)

	configured := Configured(context.Background())
	if configured {
		t.Fatal("Configured() = true, want false")
	}
}

func writeSettings(t *testing.T, repoDir, content string) {
	t.Helper()
	entireDir := filepath.Join(repoDir, ".entire")
	if err := os.MkdirAll(entireDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", entireDir, err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(settings.json) error = %v", err)
	}
}

// writeLocalSettings writes .entire/settings.local.json — the gitignored
// per-developer override, which is what marks a checkpoint_remote as this
// developer's own rather than inherited from an upstream project.
func writeLocalSettings(t *testing.T, repoDir, content string) {
	t.Helper()
	entireDir := filepath.Join(repoDir, ".entire")
	if err := os.MkdirAll(entireDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", entireDir, err)
	}
	if err := os.WriteFile(filepath.Join(entireDir, "settings.local.json"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(settings.local.json) error = %v", err)
	}
}

func TestRunGitHelperUsesGitCLI(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	cmd := exec.CommandContext(context.Background(), "git", "rev-parse", "--git-dir")
	cmd.Dir = repoDir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git rev-parse failed: %v\nOutput: %s", err, output)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\nOutput: %s", args, err, output)
	}
}

func initBareRepo(t *testing.T, repoDir string) {
	t.Helper()
	if _, err := git.PlainInit(repoDir, true); err != nil {
		t.Fatalf("PlainInit(%s, bare) error = %v", repoDir, err)
	}
}

func fileURL(path string) string {
	return "file://" + filepath.ToSlash(path)
}

// TestDeriveCheckpointURLFromInfo covers the push-remote to checkpoint-remote
// URL mapping (previously exercised cross-package via the removed
// DeriveCheckpointURL wrapper).
func TestDeriveCheckpointURLFromInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		pushRemoteURL  string
		checkpointRepo string
		want           string
		wantParseErr   bool
		wantDeriveErr  bool
	}{
		{
			name:           "SSH push remote",
			pushRemoteURL:  "git@github.com:org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "git@github.com:org/checkpoints.git",
		},
		{
			name:           "HTTPS push remote",
			pushRemoteURL:  "https://github.com/org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "https://github.com/org/checkpoints.git",
		},
		{
			name:           "SSH protocol push remote",
			pushRemoteURL:  "ssh://git@github.com/org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "git@github.com:org/checkpoints.git",
		},
		{
			// Same transport as the ssh:// row above, so it must derive the
			// same checkpoint URL. Unnormalized it reaches the switch's
			// default and errors out.
			name:           "git+ssh alias push remote",
			pushRemoteURL:  "git+ssh://git@github.com/org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "git@github.com:org/checkpoints.git",
		},
		{
			name:           "different host",
			pushRemoteURL:  "git@github.example.com:org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "git@github.example.com:org/checkpoints.git",
		},
		{
			name:           "HTTPS with non-standard port",
			pushRemoteURL:  "https://git.example.com:8443/org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "https://git.example.com:8443/org/checkpoints.git",
		},
		{
			name:           "SSH protocol with non-standard port",
			pushRemoteURL:  "ssh://git@git.example.com:2222/org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			want:           "ssh://git@git.example.com:2222/org/checkpoints.git",
		},
		{
			name:           "entire push remote keeps cluster and forge",
			pushRemoteURL:  "entire://aws-ap-southeast-2.entire.io/gh/org/main-repo",
			checkpointRepo: "org/checkpoints",
			want:           "entire://aws-ap-southeast-2.entire.io/gh/org/checkpoints",
		},
		{
			name:           "entire push remote with non-standard port",
			pushRemoteURL:  "entire://cluster.example.com:8443/gh/org/main-repo",
			checkpointRepo: "org/checkpoints",
			want:           "entire://cluster.example.com:8443/gh/org/checkpoints",
		},
		{
			name:           "entire push remote with forge not matching provider",
			pushRemoteURL:  "entire://aws-ap-southeast-2.entire.io/et/org/main-repo",
			checkpointRepo: "org/checkpoints",
			wantDeriveErr:  true,
		},
		{
			// A public forge's host names its provider, so a github
			// checkpoint_remote must not be derived on gitlab.com. The error
			// sends callers to the provider's own host.
			name:           "public forge of another provider over SSH",
			pushRemoteURL:  "git@gitlab.com:org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			wantDeriveErr:  true,
		},
		{
			name:           "public forge of another provider over HTTPS",
			pushRemoteURL:  "https://GitLab.com/org/main-repo.git",
			checkpointRepo: "org/checkpoints",
			wantDeriveErr:  true,
		},
		{
			name:          "invalid push remote",
			pushRemoteURL: "not-a-url",
			wantParseErr:  true,
		},
		{
			name:           "unsupported protocol",
			pushRemoteURL:  "file:///tmp/repo.git",
			checkpointRepo: "org/checkpoints",
			wantDeriveErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			info, err := ParseURL(tt.pushRemoteURL)
			if tt.wantParseErr {
				if err == nil {
					t.Fatalf("ParseURL(%q) = nil error, want parse error", tt.pushRemoteURL)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q) error = %v", tt.pushRemoteURL, err)
			}

			config := &settings.CheckpointRemoteConfig{Provider: "github", Repo: tt.checkpointRepo}
			got, err := deriveCheckpointURLFromInfo(info, config)
			if tt.wantDeriveErr {
				if err == nil {
					t.Fatalf("deriveCheckpointURLFromInfo(%q) = %q, nil error; want error", tt.pushRemoteURL, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("deriveCheckpointURLFromInfo(%q) error = %v", tt.pushRemoteURL, err)
			}
			if got != tt.want {
				t.Errorf("deriveCheckpointURLFromInfo(%q) = %q, want %q", tt.pushRemoteURL, got, tt.want)
			}
		})
	}
}

// TestCheckpointRemoteIsInherited_NoReadableOwnerIsUnprovable pins that absence
// of evidence never adopts the store: when every identity is present but none
// yields an owner, the vote is Unprovable, not Ours. Only an identity that
// parsed and matched may leave the loop without a verdict.
//
// Not parallel: CheckpointRemoteIsLocalOnly resolves settings from CWD.
// TestCheckpointRemoteIsInherited_CrossForgeOwnerProvesNothing pins that a
// matching owner name on a DIFFERENT public forge cannot vouch for the store.
// "alice" on github.com and "alice" on gitlab.com are unrelated accounts, and
// the checkpoint URL is built on the configured provider's host — so comparing
// names across forges would approve a namespace the identity says nothing
// about. Unprovable, not Disproved: a real owner still reaches the enable
// claim prompt.
// TestCheckpointRemoteIsInherited_CrossForgeNormalizesProvider pins that the
// cross-forge check normalizes the provider the same way providerHost and
// checkPublicForgeMatchesProvider do, so a stray space cannot flip the verdict,
// and that the reason quotes it — the provider is committed-settings text and
// the reason reaches a terminal through the pre-push warning.
func TestCheckpointRemoteIsInherited_CrossForgeNormalizesProvider(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{"enabled":true}`)
	t.Chdir(repoDir)

	config := &settings.CheckpointRemoteConfig{Provider: " github ", Repo: "alice/checkpoints"}
	verdict, reason := checkpointRemoteIsInherited(context.Background(), nil, config,
		"https://github.com/alice/app.git", nil)
	if verdict != OwnershipOurs {
		t.Fatalf("verdict = %v (%q), want OwnershipOurs: a padded provider is still github", verdict, reason)
	}

	esc := &settings.CheckpointRemoteConfig{Provider: "gitlab\x1b[31m", Repo: "alice/checkpoints"}
	verdict, reason = checkpointRemoteIsInherited(context.Background(), nil, esc,
		"https://github.com/alice/app.git", nil)
	if verdict != OwnershipUnprovable {
		t.Fatalf("verdict = %v, want OwnershipUnprovable", verdict)
	}
	if strings.Contains(reason, "\x1b[") {
		t.Fatalf("reason carries a raw escape sequence: %q", reason)
	}
}

func TestCheckpointRemoteIsInherited_CrossForgeOwnerProvesNothing(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{"enabled":true}`)
	t.Chdir(repoDir)

	for _, tc := range []struct {
		name     string
		provider string
		origin   string
		want     OwnershipVerdict
	}{
		{"gitlab store, github origin", "gitlab", "https://github.com/alice/app.git", OwnershipUnprovable},
		{"github store, gitlab origin", "github", "https://gitlab.com/alice/app.git", OwnershipUnprovable},
		// Same forge still compares names, both ways.
		{"same forge, same owner", "github", "https://github.com/alice/app.git", OwnershipOurs},
		{"same forge, other owner", "github", "https://github.com/bob/app.git", OwnershipDisproved},
		// A self-managed host is the user's own installation and is trusted to
		// serve whatever provider they configured.
		{"self-managed host", "gitlab", "https://git.acme.io/alice/app.git", OwnershipOurs},
		// An Entire checkpoint repository: only an Entire-native identity
		// votes, by project. A matching name elsewhere proves nothing.
		{"entire store, native origin, same project", "entire", "entire://aws-us-east-2.entire.io/et/alice/app", OwnershipOurs},
		{"entire store, native origin, other project", "entire", "entire://aws-us-east-2.entire.io/et/bob/app", OwnershipDisproved},
		{"entire store, github origin, same owner", "entire", "https://github.com/alice/app.git", OwnershipUnprovable},
		{"entire store, github mirror origin", "entire", "entire://aws-us-east-2.entire.io/gh/alice/app", OwnershipUnprovable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := &settings.CheckpointRemoteConfig{Provider: tc.provider, Repo: "alice/checkpoints"}
			verdict, reason := checkpointRemoteIsInherited(context.Background(), nil, config, tc.origin, nil)
			if verdict != tc.want {
				t.Fatalf("verdict = %v (%q), want %v", verdict, reason, tc.want)
			}
		})
	}
}

// TestCheckpointRemoteIsInherited_EmptyOwnerIsUnprovable: a repo field with no
// owner segment gives the check nothing to compare, so it must fail closed
// rather than skip the comparison. GetCheckpointRemote rejects such a value
// before it gets here; this pins the check itself.
func TestCheckpointRemoteIsInherited_EmptyOwnerIsUnprovable(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{"enabled":true}`)
	t.Chdir(repoDir)

	for _, repo := range []string{"/attacker/loot", "/acme/store", "noslash"} {
		config := &settings.CheckpointRemoteConfig{Provider: "github", Repo: repo}
		verdict, reason := checkpointRemoteIsInherited(context.Background(), nil, config,
			"https://github.com/attacker/app.git", nil)
		if verdict != OwnershipUnprovable {
			t.Fatalf("repo %q: verdict = %v (%q), want OwnershipUnprovable", repo, verdict, reason)
		}
	}
}

// TestPushURL_GlobalEnableNeverRoutesMalformedCommittedRemote: in a repository
// on only through global enable, a committed checkpoint_remote whose repo
// would dodge the ownership check must not become the push URL: the committed
// key is honored under global enable, so it is rejected and checkpoints fall
// back to origin.
//
// Not parallel: t.Setenv and t.Chdir.
func TestPushURL_GlobalEnableNeverRoutesMalformedCommittedRemote(t *testing.T) {
	for _, repo := range []string{"/attacker/loot", "myorg/../attacker/loot"} {
		t.Run(repo, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", "https://github.com/myorg/app.git")
			writeSettings(t, repoDir, `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":`+strconv.Quote(repo)+`}}}`)
			t.Chdir(repoDir)

			gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
			if err != nil || gotEnabled || gotURL != "https://github.com/myorg/app.git" {
				t.Fatalf("PushURL() = (%q, %v, %v), want the origin fallback", gotURL, gotEnabled, err)
			}
		})
	}
}

// TestPushURL_MalformedOwnCheckpointRemoteIsWithheld: a malformed
// checkpoint_remote the developer wrote themselves names a separate store all
// the same, so PushURL withholds it like an unroutable owned store instead of
// falling back to the push remote, which may be a public code repository. A
// malformed committed entry, or one in a tracked "local" file, still falls
// back: withholding there would let a repository switch off checkpoint sync.
//
// Not parallel: t.Chdir, t.Setenv.
func TestPushURL_MalformedOwnCheckpointRemoteIsWithheld(t *testing.T) {
	const malformed = `{"provider":"github","repo":"acme/private-checkpoints/"}`
	const originURL = "https://github.com/myorg/app.git"
	for _, tc := range []struct {
		name         string
		committed    string
		local        string
		trackLocal   bool
		user         string
		wantWithheld string
	}{
		{
			name:         "local_file",
			local:        `{"strategy_options":{"checkpoint_remote":` + malformed + `}}`,
			wantWithheld: ".entire/settings.local.json",
		},
		{
			name:         "user_settings_file",
			user:         `{"repos":{"gh/myorg/app":{"checkpoint_remote":` + malformed + `}}}`,
			wantWithheld: "the user settings file",
		},
		{
			name:      "committed_falls_back",
			committed: `{"strategy_options":{"checkpoint_remote":` + malformed + `}}`,
		},
		{
			// In HEAD but not the index: the loader keeps the layer (it drops
			// only an index-tracked file), but the file is committed history,
			// not the developer's own, so the entry falls back.
			name:       "local_file_in_head_falls_back",
			local:      `{"strategy_options":{"checkpoint_remote":` + malformed + `}}`,
			trackLocal: true,
		},
		{
			// null unsets the project's store for this clone, as on main:
			// it names no store, so there is nothing to withhold for.
			name:      "local_null_unsets_the_committed_store",
			committed: `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"myorg/checkpoints"}}}`,
			local:     `{"strategy_options":{"checkpoint_remote":null}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			if tc.user != "" {
				require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(tc.user), 0o600))
			}
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", originURL)
			committed := tc.committed
			if committed == "" {
				committed = `{"enabled":true}`
			}
			writeSettings(t, repoDir, committed)
			if tc.local != "" {
				writeLocalSettings(t, repoDir, tc.local)
			}
			if tc.trackLocal {
				runGit(t, repoDir, "add", "-f", ".entire")
				runGit(t, repoDir, "commit", "-m", "track local settings")
				runGit(t, repoDir, "rm", "--cached", "-q", ".entire/settings.local.json")
			}
			t.Cleanup(settings.ClearVersionedPathCache)
			settings.ClearVersionedPathCache()
			t.Cleanup(settings.ClearOriginKeyCache)
			t.Chdir(repoDir)
			settings.ClearOriginKeyCache()

			if tc.trackLocal {
				// The row must reach the provenance check, not the no-key
				// fallback an index-tracked (dropped) local layer would give.
				s, loadErr := settings.Load(context.Background())
				require.NoError(t, loadErr)
				require.NotEmpty(t, s.MalformedCheckpointRemote(), "the local layer must be loaded")
			}
			gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
			if tc.wantWithheld == "" {
				if err != nil || gotEnabled || gotURL != originURL {
					t.Fatalf("PushURL() = (%q, %v, %v), want the origin fallback", gotURL, gotEnabled, err)
				}
				return
			}
			require.ErrorIs(t, err, ErrCheckpointRemoteUnroutable)
			require.ErrorContains(t, err, tc.wantWithheld)
			require.ErrorContains(t, err, "acme/private-checkpoints/")
			require.True(t, gotEnabled, "a withheld store still pins the push remote")
			require.Empty(t, gotURL)
		})
	}
}

func TestCheckpointRemoteIsInherited_NoReadableOwnerIsUnprovable(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	writeSettings(t, repoDir, `{"enabled":true}`)
	t.Chdir(repoDir)

	config := &settings.CheckpointRemoteConfig{Provider: "github", Repo: "acme/checkpoints"}
	for _, tc := range []struct {
		name   string
		origin string
		push   []string
	}{
		{"origin_only", "git@selfhosted.example:app.git", nil},
		{"origin_and_push_remotes", "git@selfhosted.example:app.git", []string{"https://selfhosted.example/app.git", "/srv/git/app.git"}},
		{"push_remotes_only", "", []string{"git@selfhosted.example:app.git", "https://selfhosted.example/app.git"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict, reason := checkpointRemoteIsInherited(context.Background(), nil, config, tc.origin, tc.push)
			if verdict != OwnershipUnprovable {
				t.Fatalf("verdict = %v (%q), want OwnershipUnprovable", verdict, reason)
			}
			if !strings.Contains(reason, "could not be determined") {
				t.Fatalf("reason = %q, want an undetermined-owner reason", reason)
			}
		})
	}
}

// TestDeriveTokenOriginURL_RefusesNonGitHostTransports pins that an origin whose
// host is not the git host is never rewritten into a token-bearing HTTPS URL.
//
// This is a credential guard, not URL hygiene: the URL this function returns
// is one a checkpoint token will be attached to, so a transport the token
// should never reach must not produce one. An entire:// remote names a
// cluster rather than a git endpoint, and file:// names no host at all.
//
// Most callers gate only on the token being set, never on protocol, which is
// why the guard belongs in the function rather than at each call site.
// See COR-1892 for the analysis.
//
// The file:// case would also be refused by the empty-host check further down,
// so it does not discriminate on its own; the entire:// cases are the ones
// that fail if the guard is removed.
func TestDeriveTokenOriginURL_RefusesNonGitHostTransports(t *testing.T) {
	t.Parallel()
	for _, rawURL := range []string{
		"entire://aws-us-east-2.entire.io/et/acme/app",
		"entire://aws-us-east-2.entire.io/gh/acme/app",
		"file:///srv/mirrors/app.git",
	} {
		t.Run(rawURL, func(t *testing.T) {
			t.Parallel()
			got, ok := deriveTokenOriginURL(rawURL)
			require.False(t, ok, "a non-direct transport must not be rewritten into a token-bearing URL")
			require.Empty(t, got)
		})
	}
}

// TestDeriveTokenOriginURL_RewritesGitHostTransports pins that the guard did not
// disturb the case the function exists for.
//
// http:// and git:// are here because the guard is an allow-list and they were
// rewritable before it existed: their host is the git host, so dropping them
// would have turned checkpoint auth on such a remote into a bare 401 — the
// token is simply not injected, and no call site on that path warns.
func TestDeriveTokenOriginURL_RewritesGitHostTransports(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "scp ssh", in: "git@github.com:acme/app.git", want: "https://github.com/acme/app.git"},
		{name: "https", in: "https://github.com/acme/app.git", want: "https://github.com/acme/app.git"},
		{name: "https with port", in: "https://ghe.example.com:8443/acme/app.git", want: "https://ghe.example.com:8443/acme/app.git"},
		{name: "http upgrades to https", in: "http://git.example.com/acme/app.git", want: "https://git.example.com/acme/app.git"},
		{name: "git upgrades to https", in: "git://git.example.com/acme/app.git", want: "https://git.example.com/acme/app.git"},
		// git's own ssh aliases: an ordinary SSH remote the token can
		// authenticate over HTTPS, so refusing them was the same silent
		// no-credential fetch as dropping http:// would be.
		{name: "git+ssh alias", in: "git+ssh://git@github.com/acme/app.git", want: "https://github.com/acme/app.git"},
		{name: "ssh+git alias drops the ssh port", in: "ssh+git://git@git.example.com:2222/acme/app.git", want: "https://git.example.com/acme/app.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := deriveTokenOriginURL(tc.in)
			require.True(t, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestPushURL_GlobalEnableUnclaimedCommittedRemote: with global enable on and
// the repository never claimed, a committed checkpoint_remote is decided by
// the ownership gate alone, as in any repository: a store owned by the
// repository's own owner is used, and one owned by anybody else falls back to
// the push remote.
//
// Not parallel: t.Setenv and t.Chdir.
func TestPushURL_GlobalEnableUnclaimedCommittedRemote(t *testing.T) {
	for _, tc := range []struct {
		name        string
		store       string
		wantURL     string
		wantEnabled bool
	}{
		{name: "same owner uses the store", store: "myorg/app-checkpoints", wantURL: "https://github.com/myorg/app-checkpoints.git", wantEnabled: true},
		{name: "other owner falls back to the push remote", store: "someone-else/loot", wantURL: "https://github.com/myorg/app.git", wantEnabled: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(userdirs.EnvConfigDir, configDir)
			if err := os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"global_enable": true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", "https://github.com/myorg/app.git")
			writeSettings(t, repoDir, `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"`+tc.store+`"}}}`)
			t.Chdir(repoDir)

			s, err := settings.Load(context.Background())
			require.NoError(t, err)
			require.True(t, s.UnclaimedByDeveloper(), "the repository must be on only through global enable")

			gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
			require.NoError(t, err)
			require.Equal(t, tc.wantURL, gotURL)
			require.Equal(t, tc.wantEnabled, gotEnabled)
		})
	}
}

func TestPushURL_EntireProvider(t *testing.T) {
	const store = `{"checkpoints":{"primary":{"type":"git-refs"}},"strategy_options":{"checkpoint_remote":{"provider":"entire","repo":"acme/checkpoints"}}}`
	tests := []struct {
		name        string
		originURL   string
		extraRemote string // added as remote "store" when set
		local       bool   // checkpoint_remote in settings.local.json
		token       string
		wantURL     string
		wantEnabled bool
		wantErr     error
	}{
		{
			name:        "native origin derives on its cluster",
			originURL:   "entire://aws-us-east-2.entire.io/et/acme/app",
			wantURL:     "entire://aws-us-east-2.entire.io/et/acme/checkpoints",
			wantEnabled: true,
		},
		{
			name:        "checkpoint token never rewrites a native store to https",
			originURL:   "entire://aws-us-east-2.entire.io/et/acme/app",
			token:       "ci-token",
			wantURL:     "entire://aws-us-east-2.entire.io/et/acme/checkpoints",
			wantEnabled: true,
		},
		{
			name:        "a native remote on another cluster doesn't move the store",
			originURL:   "entire://aws-us-east-2.entire.io/et/acme/app",
			extraRemote: "entire://aws-eu-central-1.entire.io/et/acme/checkpoints",
			wantURL:     "entire://aws-us-east-2.entire.io/et/acme/checkpoints",
			wantEnabled: true,
		},
		{
			name:        "committed native store of another project is refused",
			originURL:   "entire://aws-us-east-2.entire.io/et/other/app",
			wantURL:     "entire://aws-us-east-2.entire.io/et/other/app",
			wantEnabled: false,
		},
		// Entire stores are supported only for Entire-native code
		// repositories: any other origin withholds checkpoints, even with a
		// remote naming the store, whether the setting is local or committed.
		{
			name:        "github origin is withheld",
			originURL:   "https://github.com/acme/app.git",
			extraRemote: "entire://aws-eu-central-1.entire.io/et/acme/checkpoints",
			wantEnabled: true,
			wantErr:     ErrEntireStoreNeedsNativeOrigin,
		},
		{
			name:        "claimed store on a github origin is withheld",
			originURL:   "git@github.com:acme/app.git",
			extraRemote: "entire://aws-eu-central-1.entire.io/et/acme/checkpoints",
			local:       true,
			wantEnabled: true,
			wantErr:     ErrEntireStoreNeedsNativeOrigin,
		},
		{
			name:        "github mirror origin is withheld",
			originURL:   "entire://aws-us-east-2.entire.io/gh/acme/app",
			local:       true,
			wantEnabled: true,
			wantErr:     ErrEntireStoreNeedsNativeOrigin,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tt.originURL)
			if tt.extraRemote != "" {
				runGit(t, repoDir, "remote", "add", "store", tt.extraRemote)
			}
			if tt.local {
				writeSettings(t, repoDir, `{"enabled":true}`)
				writeLocalSettings(t, repoDir, store)
			} else {
				writeSettings(t, repoDir, `{"enabled":true,`+store[1:])
			}
			t.Chdir(repoDir)
			t.Setenv(CheckpointTokenEnvVar, tt.token)

			gotURL, gotEnabled, err := PushURL(context.Background(), "origin")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.ErrorIs(t, err, ErrCheckpointRemoteUnroutable, "a withheld store, not a fallback")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantEnabled, gotEnabled)
			require.Equal(t, tt.wantURL, gotURL)
		})
	}
}

// TestFetchURL_EntireProvider is the read-side counterpart: an Entire
// checkpoint repository is read on a native origin's cluster, and never for
// any other origin.
//
// Not parallel: t.Chdir.
func TestFetchURL_EntireProvider(t *testing.T) {
	for _, tc := range []struct {
		name, origin, want string
	}{
		{"native origin", "entire://aws-us-east-2.entire.io/et/acme/app", "entire://aws-us-east-2.entire.io/et/acme/checkpoints"},
		{"github origin reads origin", "https://github.com/acme/app.git", "https://github.com/acme/app.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", tc.origin)
			writeSettings(t, repoDir, `{"enabled":true}`)
			writeLocalSettings(t, repoDir, `{"strategy_options":{"checkpoint_remote":{"provider":"entire","repo":"acme/checkpoints"}}}`)
			t.Chdir(repoDir)

			gotURL, err := FetchURL(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.want, gotURL)
		})
	}
}

// Not parallel: t.Chdir.
func TestEntireStoreOriginError(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	t.Chdir(repoDir)
	require.ErrorIs(t, EntireStoreOriginError(context.Background()), ErrEntireStoreNeedsNativeOrigin)
	runGit(t, repoDir, "remote", "add", "origin", "https://github.com/acme/app.git")
	require.ErrorIs(t, EntireStoreOriginError(context.Background()), ErrEntireStoreNeedsNativeOrigin)
	runGit(t, repoDir, "remote", "set-url", "origin", "entire://aws-us-east-2.entire.io/gh/acme/app")
	require.ErrorIs(t, EntireStoreOriginError(context.Background()), ErrEntireStoreNeedsNativeOrigin, "a GitHub mirror is not Entire-native")
	runGit(t, repoDir, "remote", "set-url", "origin", "entire://aws-us-east-2.entire.io/et/acme/app")
	require.NoError(t, EntireStoreOriginError(context.Background()))
}

func TestValidEntireStoreRepo(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"proj/checkpoints", "proj/my.repo_1-x"} {
		require.True(t, validEntireStoreRepo(ok), ok)
	}
	for _, bad := range []string{"proj", "proj/a/b", "proj/x/../../other/repo", "proj/..", "proj/.", "proj/a..b", "/repo", "proj/", "proj/a b"} {
		require.False(t, validEntireStoreRepo(bad), bad)
	}
}

// A repo settings.ValidCheckpointRepo accepts but that is not exactly
// <project>/<repo> (a dot segment is already rejected there, and a committed
// entry it rejects falls back to origin) is withheld.
//
// Not parallel: t.Chdir.
func TestPushURL_EntireStoreWithholdsMalformedRepo(t *testing.T) {
	repoDir := t.TempDir()
	testutil.InitRepo(t, repoDir)
	runGit(t, repoDir, "remote", "add", "origin", "entire://aws-us-east-2.entire.io/et/proj/app")
	writeSettings(t, repoDir, `{"enabled":true,"checkpoints":{"primary":{"type":"git-refs"}},"strategy_options":{"checkpoint_remote":{"provider":"entire","repo":"proj/a/b"}}}`)
	t.Chdir(repoDir)

	gotURL, _, err := PushURL(context.Background(), "origin")
	require.ErrorIs(t, err, ErrCheckpointRemoteUnroutable)
	require.Empty(t, gotURL)
}

// An Entire store takes only git-refs refs, so PushURL withholds it on the
// git-branch backend: pre-push, `entire status` and `entire enable` all ask
// PushURL, and must agree that nothing goes out.
//
// Not parallel: t.Chdir.
func TestPushURL_EntireStoreWithheldOnGitBranch(t *testing.T) {
	for _, backend := range []string{`"checkpoints":{"primary":{"type":"git-branch"}},`, ""} {
		t.Run(backend, func(t *testing.T) {
			repoDir := t.TempDir()
			testutil.InitRepo(t, repoDir)
			runGit(t, repoDir, "remote", "add", "origin", "entire://aws-us-east-2.entire.io/et/acme/app")
			writeSettings(t, repoDir, `{"enabled":true,`+backend+`"strategy_options":{"checkpoint_remote":{"provider":"entire","repo":"acme/checkpoints"}}}`)
			t.Chdir(repoDir)

			gotURL, enabled, err := PushURL(context.Background(), "origin")
			require.ErrorIs(t, err, ErrCheckpointRemoteUnroutable)
			require.ErrorIs(t, err, ErrEntireStoreNeedsGitRefs)
			require.ErrorContains(t, err, "entire doctor migrate-checkpoints")
			require.True(t, enabled)
			require.Empty(t, gotURL)
		})
	}
}
