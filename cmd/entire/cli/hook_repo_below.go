package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// externalHookAnnotation marks `entire hooks`, which runs the hooks of
// external agents itself, as the command enterRepoBelow may move.
const externalHookAnnotation = "entire_external_agent_hook"

// devinCloudSessionID matches the IDs of Devin's cloud sessions. Sessions on a
// developer's machine have names made of words, such as snowy-efraasia.
var devinCloudSessionID = regexp.MustCompile(`^devin-[0-9a-f]{32}$`)

const devinCloudRepoEnv = "ENTIRE_DEVIN_CLOUD_REPO"

// runHookInRepo runs `entire <args>` in dir and returns what it printed to
// stderr. Swappable in tests.
var runHookInRepo = func(ctx context.Context, dir string, args []string, stdin []byte) ([]byte, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the entire binary: %w", err)
	}
	cmd := execx.NonInteractive(ctx, self, args...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stderr.Bytes(), fmt.Errorf("run the hook in %s: %w", dir, err)
	}
	return stderr.Bytes(), nil
}

// enterRepoBelow runs a hook of a Devin cloud session that fired outside any
// repository in every repository directly below that has Entire enabled with
// external agents: it moves into the first and starts a process for each other.
//
// Devin's cloud clones into ~/repos/<name> and runs every hook in ~/repos.
// External agents are only loaded where a repository's settings allow them, so
// without this such a hook fails as an unknown agent and the session is never
// recorded. A prompt does not say which repository it is about. So each one
// follows the session, and a checkpoint is only made where Devin commits.
// A cloud environment can restrict delivery to one child directory by name.
//
// It covers only cloud sessions, whose machine is set up for the repositories
// they work on. On a developer's machine a session started in a folder of
// repositories may be about anything, and must not end up in those that have
// Entire.
//
// Like followSessionHome, it changes the process directory and runs before the
// `.entire` check, which then validates the repository's `.entire`. The error
// is failing to return from a directory it did not settle on. A hook that fails
// in another repository is reported and does not fail this one.
func enterRepoBelow(cmd *cobra.Command, args []string) error {
	if cmd.Annotations[externalHookAnnotation] != agentHookEnabled || len(args) < 2 || types.AgentName(args[0]) != devinAgentName {
		return nil
	}
	ctx := cmd.Context()
	if _, err := paths.WorktreeRoot(ctx); !errors.Is(err, paths.ErrNotARepository) {
		return nil
	}
	payload, ok := devinCloudPayload(cmd)
	if !ok {
		return nil
	}
	from, err := os.Getwd() //nolint:forbidigo // the hook's directory is not in a repository
	if err != nil {
		return nil //nolint:nilerr // without a way back, do not move
	}
	repos := reposRecordingExternalAgents(ctx, from)
	if len(repos) == 0 || !moveTo(repos[0]) {
		if !moveTo(from) {
			return fmt.Errorf("could not return to %s after looking for a repository below it", from)
		}
		return nil
	}

	others := repos[1:]
	hook := append([]string{cmd.Name()}, args...)
	stderrs := make([][]byte, len(others))
	errs := make([]error, len(others))
	var wg sync.WaitGroup
	for i, dir := range others {
		wg.Go(func() { stderrs[i], errs[i] = runHookInRepo(ctx, dir, hook, payload) })
	}
	wg.Wait()
	for i := range others {
		_, _ = cmd.ErrOrStderr().Write(stderrs[i]) //nolint:errcheck // best effort, as is all a hook prints
		if errs[i] != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), errs[i])
		}
	}
	return nil
}

// reposRecordingExternalAgents returns the repositories directly below parent
// that record external agents. It leaves the process in any of these directories.
func reposRecordingExternalAgents(ctx context.Context, parent string) []string {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil // nothing to choose from: the hook stays where it fired
	}
	var repos []string
	target, scoped := os.LookupEnv(devinCloudRepoEnv)
	for _, entry := range entries {
		// Compare the name exactly before touching a repository. Empty names,
		// path fragments and missing targets must never broaden the selection.
		if scoped && entry.Name() != target {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		if entry.IsDir() && holdsEntireRepo(dir) && moveTo(dir) && recordsExternalAgents(ctx, dir) {
			repos = append(repos, dir)
		}
	}
	return repos
}

// devinCloudPayload returns the hook's payload if it names a cloud session. The
// payload stays readable for the handler.
func devinCloudPayload(cmd *cobra.Command) (raw []byte, ok bool) {
	raw, err := agent.ReadHookInputRaw(cmd.InOrStdin())
	cmd.SetIn(bytes.NewReader(raw))
	if err != nil {
		return nil, false
	}
	var payload struct {
		SessionID string `json:"session_id"`
	}
	return raw, json.Unmarshal(raw, &payload) == nil && devinCloudSessionID.MatchString(payload.SessionID)
}

// holdsEntireRepo cheaply rules out directories that are not the top of a
// repository Entire was set up in, before git is asked about them.
func holdsEntireRepo(dir string) bool {
	for _, name := range []string{".git", paths.EntireDir} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

// recordsExternalAgents reports whether the process directory dir is the root
// of a repository with a usable `.entire` where Entire is enabled and external
// agents are allowed.
func recordsExternalAgents(ctx context.Context, dir string) bool {
	root, err := paths.WorktreeRoot(ctx)
	if err != nil || !sameDirectory(root, dir) {
		return false
	}
	// Before the settings, which are read from `.entire`.
	if err := paths.RequireEntireDir(ctx); err != nil {
		return false
	}
	if !settings.IsSetUpAndEnabled(ctx) {
		return false
	}
	s, err := settings.Load(ctx)
	return err == nil && s.ExternalAgents
}
