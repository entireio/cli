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

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// externalHookAnnotation marks `entire hooks`, which runs the hooks of
// external agents itself, as the command enterRepoBelow may move.
const externalHookAnnotation = "entire_external_agent_hook"

// devinCloudSessionID matches the IDs of Devin's cloud sessions. Sessions on a
// developer's machine have names made of words, such as snowy-efraasia.
var devinCloudSessionID = regexp.MustCompile(`^devin-[0-9a-f]{32}$`)

// enterRepoBelow moves a hook of a Devin cloud session that fired outside any
// repository into the repository directly below, if exactly one there has
// Entire enabled with external agents.
//
// Devin's cloud clones into ~/repos/<name> and runs every hook in ~/repos.
// External agents are only loaded where a repository's settings allow them, so
// without this such a hook fails as an unknown agent and the session is never
// recorded.
//
// It covers only cloud sessions, whose machine is set up for the repositories
// they work on. On a developer's machine a session started in a folder of
// repositories may be about anything, and must not end up in the one that has
// Entire. With several such repositories the hook stays where it is: a prompt
// does not say which one it is about.
//
// Like followSessionHome, it changes the process directory and runs before the
// `.entire` check, which then validates the repository's `.entire`. The error
// is failing to return from a directory it did not settle on.
func enterRepoBelow(cmd *cobra.Command, args []string) error {
	if cmd.Annotations[externalHookAnnotation] != agentHookEnabled || len(args) < 2 || types.AgentName(args[0]) != devinAgentName {
		return nil
	}
	ctx := cmd.Context()
	if _, err := paths.WorktreeRoot(ctx); !errors.Is(err, paths.ErrNotARepository) {
		return nil
	}
	if !isDevinCloudHook(cmd) {
		return nil
	}
	from, err := os.Getwd() //nolint:forbidigo // the hook's directory is not in a repository
	if err != nil {
		return nil //nolint:nilerr // without a way back, do not move
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return nil //nolint:nilerr // nothing to choose from: stay where the hook fired
	}

	found := ""
	for _, entry := range entries {
		dir := filepath.Join(from, entry.Name())
		if !entry.IsDir() || !holdsEntireRepo(dir) || !moveTo(dir) {
			continue
		}
		if !recordsExternalAgents(ctx, dir) {
			continue
		}
		if found != "" {
			found = ""
			break
		}
		found = dir
	}
	if found != "" && moveTo(found) {
		return nil
	}
	if !moveTo(from) {
		return fmt.Errorf("could not return to %s after looking for a repository below it", from)
	}
	return nil
}

// isDevinCloudHook reports whether the hook's payload names a cloud session. The
// payload stays readable for the handler.
func isDevinCloudHook(cmd *cobra.Command) bool {
	raw, err := agent.ReadHookInputRaw(cmd.InOrStdin())
	cmd.SetIn(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	var payload struct {
		SessionID string `json:"session_id"`
	}
	return json.Unmarshal(raw, &payload) == nil && devinCloudSessionID.MatchString(payload.SessionID)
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
