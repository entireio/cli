package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/auth"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/internal/coreapi"
	"github.com/entireio/cli/internal/entireclient/clusterdiscovery"
	"github.com/entireio/cli/internal/entireclient/httpclient"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/entireio/cli/internal/movedrepo"
	"github.com/entireio/cli/internal/remotehelper/debuglog"
	"github.com/entireio/cli/internal/remotehelper/transport"
)

// movedLookupTimeout bounds the one core request a failed fetch makes. git is
// already failing at that point, so a slow core must not hold the error back.
const movedLookupTimeout = 10 * time.Second

// remoteNameRe admits the remote names the set-url hint can name verbatim.
// Anything else (git passes the URL itself when no remote is named) gets the
// URL alone, never a command built from an unchecked name.
var remoteNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// placementsLookup asks core for a GitHub repo's pullable placements and
// returns core's error for it. It is a seam: production dials core through
// coreapi, tests serve the answer directly.
type placementsLookup func(ctx context.Context, owner, repo string) error

// repoState is what the hint needs to know about the repository git is
// working in: where the named remote fetches and pushes, and whether the
// repository has a commit yet.
type repoState struct {
	fetchURLs, pushURLs []string
	// born is false before the first commit. That is every `git clone`,
	// whose failure deletes the repository the hint would name; a set-url
	// pasted afterwards would retarget whatever repository the user is in.
	born bool
}

// repoStateLoader reads repoState for a remote. A seam, like placementsLookup.
type repoStateLoader func(ctx context.Context, remoteName string) repoState

// movedAddressMessage renders a failed session on a gh/ address a detach
// released. The cluster only knows the repo is gone, so its 404 cannot say
// where the repo went; core can, and does in its answer to the placement
// lookup `entire repo clone` makes. That lookup is made only here, after git
// has already failed with a 404, so a working fetch costs nothing.
//
// ok is false for anything but a cluster 404 on a gh/ URL that core answers
// as moved, and the caller keeps its usual message. Core names the moved repo
// only to a caller who can pull it.
func movedAddressMessage(ctx context.Context, err error, remote *url.URL, rawURL, remoteName string, lookup placementsLookup, loadState repoStateLoader) (string, bool) {
	var status *transport.HTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusNotFound ||
		errors.Is(err, httpclient.ErrRequestPolicy) || errors.Is(err, context.Canceled) {
		return "", false
	}
	info, perr := gitremote.ParseURL(remote.String())
	if perr != nil || info.Forge != gitremote.ForgeGitHub || info.Owner == "" || info.Repo == "" {
		return "", false
	}
	owner, repo := strings.ToLower(info.Owner), strings.ToLower(info.Repo)

	ctx, cancel := context.WithTimeout(ctx, movedLookupTimeout)
	defer cancel()
	lerr := lookup(ctx, owner, repo)
	if coreapi.APIErrorStatus(lerr) != http.StatusNotFound {
		if lerr != nil {
			debuglog.Printf("moved-address lookup: %v", lerr)
		}
		return "", false
	}
	answer, ok := movedrepo.Parse(coreapi.APIError(lerr))
	if !ok {
		return "", false
	}

	msg := movedrepo.Summary(gitremote.ForgeGitHub+"/"+owner+"/"+repo, answer)
	var st repoState
	if remoteNameRe.MatchString(remoteName) {
		st = loadState(ctx, remoteName)
	}
	return msg + "\n" + updateHint(remoteName, rawURL, answer.RemoteURL(), st), true
}

// updateHint is the command that moves remoteName off rawURL, for the URL
// slot it actually fills: the fetch URL, a pushurl, or both. The helper runs
// for fetch and push alike, and a remote may push somewhere else than it
// fetches from, so a plain set-url could replace a working fetch URL and
// leave the failing push URL in place. With no slot to name (a clone, a URL
// typed on the command line, a rewritten URL) the new URL alone is given.
func updateHint(remoteName, rawURL, newURL string, st repoState) string {
	word := movedrepo.ShellWord(newURL)
	var commands []string
	if st.born && slices.Contains(st.fetchURLs, rawURL) {
		commands = append(commands, "git remote set-url "+remoteName+" "+word)
	}
	if st.born && slices.Contains(st.pushURLs, rawURL) {
		commands = append(commands, "git remote set-url --push "+remoteName+" "+word)
	}
	if len(commands) == 0 {
		return "It is served at " + newURL
	}
	return "To point " + remoteName + " at it:\n  " + strings.Join(commands, "\n  ")
}

// loadRepoState reads repoState with git in dir ("" for the working
// directory). git runs the helper inside the repository with GIT_DIR set, so
// the inherited environment selects the repository git is working on. Every
// read failure leaves its field empty, which only drops a command from the
// hint.
func loadRepoState(dir string) repoStateLoader {
	return func(ctx context.Context, remoteName string) repoState {
		run := func(args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = dir
			out, err := cmd.Output()
			return string(out), err
		}
		values := func(key string) []string {
			out, err := run("config", "--get-all", key)
			if err != nil {
				return nil
			}
			return strings.Fields(out)
		}
		_, headErr := run("rev-parse", "--quiet", "--verify", "HEAD")
		return repoState{
			fetchURLs: values("remote." + remoteName + ".url"),
			pushURLs:  values("remote." + remoteName + ".pushurl"),
			born:      headErr == nil,
		}
	}
}

// corePlacementsLookup is the production placementsLookup: the placement
// lookup on the core that authenticated this session, with the same bearer.
// A login context's core is the one ResolveContextForCluster chose for the
// cluster; an ENTIRE_TOKEN's is its audience, which resolveCreds has already
// checked against the cluster. A service account secret is skipped: its
// exchanged token is for the data plane, and the plain 404 stays.
func corePlacementsLookup(clusterHost string, httpClient *http.Client, creds credentialProvider) placementsLookup {
	return func(ctx context.Context, owner, repo string) error {
		coreURL, err := sessionCoreURL(ctx, clusterHost, httpClient)
		if err != nil {
			return err
		}
		token, err := creds(ctx)
		if err != nil {
			return fmt.Errorf("bearer for %s: %w", coreURL, err)
		}
		return resolvePlacementsOn(ctx, coreURL, token, owner, repo)
	}
}

// resolvePlacementsOn makes the placement lookup on coreURL with token. The
// generated client follows a cross-jurisdiction 421, so a login homed in one
// jurisdiction still gets the answer for a repo in another.
func resolvePlacementsOn(ctx context.Context, coreURL, token, owner, repo string) error {
	client, err := coreapi.NewWithBearer(coreURL, token)
	if err != nil {
		return fmt.Errorf("core client: %w", err)
	}
	_, err = client.ResolveMirrorPlacements(ctx, coreapi.ResolveMirrorPlacementsParams{
		Provider: coreapi.ResolveMirrorPlacementsProviderGithub,
		Owner:    owner,
		Repo:     repo,
	})
	return err
}

func sessionCoreURL(ctx context.Context, clusterHost string, httpClient *http.Client) (string, error) {
	if raw, ok := os.LookupEnv(auth.EnvTokenVar); ok {
		token := strings.TrimSpace(raw)
		if auth.IsServiceAccountSecret(token) {
			return "", errors.New("service account secret: no core lookup")
		}
		return auth.CoreURLFromEnvToken(token) //nolint:wrapcheck // names ENTIRE_TOKEN
	}
	clusterCtx, err := clusterdiscovery.ResolveContextForCluster(ctx, userdirs.Config(), userdirs.Cache(), clusterHost, httpClient, debuglog.Printf)
	if err != nil {
		return "", err //nolint:wrapcheck // debug-logged only
	}
	return clusterCtx.CoreURL, nil
}
