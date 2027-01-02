package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

// userHooksVersion is the version stamped into the user-level hooks. Bump it
// when what they hold changes.
const userHooksVersion = 1

// userScopePrefix starts the --scope value of every user-level hook command,
// which the hooks command reads to step aside for a project install.
const userScopePrefix = "user/v"

var userVersionPattern = regexp.MustCompile(` hooks grok --scope=` + userScopePrefix + `(\d+) `)

// userHooksFile is ~/.grok/hooks/entire.json. Grok loads every JSON file there
// in every project, so Entire has one to itself. Only Grok 1 does so without
// asking for trust (see AgentHostInUse).
func userHooksFile(ctx context.Context) (agent.GeneratedUserFile, error) {
	home, err := grokHome()
	if err != nil {
		return agent.GeneratedUserFile{}, err
	}
	return agent.GeneratedUserFile{
		Home:    home,
		Path:    filepath.Join(home, "hooks", hooksFileName),
		Marker:  " hooks grok --scope=" + userScopePrefix,
		Render:  func(binary string) (string, error) { return renderUserHooks(ctx, binary) },
		Version: userVersionPattern,
	}, nil
}

func renderUserHooks(ctx context.Context, binary string) (string, error) {
	windows := agent.UseWindowsProductionHooks(ctx)
	if binary != "" {
		if err := agent.ValidateHookBinary(binary, windows); err != nil {
			return "", fmt.Errorf("cannot pin the entire binary in Grok's hooks: %w", err)
		}
	}
	prefix := projectHookCommandPrefix + "--scope=" + userScopePrefix + strconv.Itoa(userHooksVersion) + " "
	out, _, err := mergeHooks(nil, func(verb string) string {
		if windows {
			return agent.WrapWindowsSilentHookCommand(binary, prefix+verb)
		}
		return agent.WrapSilentHookCommand(binary, prefix+verb)
	})
	return string(out), err
}

// EnsureUserHooks implements agent.UserHookInstaller.
func (g *GrokAgent) EnsureUserHooks(ctx context.Context, wanted func(context.Context) bool) (agent.UserHookInstall, error) {
	file, err := userHooksFile(ctx)
	if err != nil {
		return agent.UserHookInstall{}, err
	}
	return file.Ensure(ctx, wanted) //nolint:wrapcheck // names the file or its lock
}

// RemoveUserHooks implements agent.UserHookInstaller.
func (g *GrokAgent) RemoveUserHooks(ctx context.Context) (bool, string, error) {
	file, err := userHooksFile(ctx)
	if err != nil {
		return false, "", err
	}
	removed, err := file.Remove(ctx)
	return removed, file.Path, err //nolint:wrapcheck // names the file or its lock
}

// InspectUserHooks implements agent.UserHookInstaller.
func (g *GrokAgent) InspectUserHooks(ctx context.Context) agent.UserHookReport {
	file, err := userHooksFile(ctx)
	if err != nil {
		return agent.UserHookReport{State: agent.UserHooksUnavailable, Err: err}
	}
	return file.Inspect()
}

// HookSessionID implements agent.UserHookInstaller.
func (g *GrokAgent) HookSessionID(raw []byte) string {
	var in baseHookInput
	if json.Unmarshal(raw, &in) != nil {
		return ""
	}
	return in.SessionID
}

// ProjectHooksSupersede implements agent.UserHookInstaller. A project's hooks
// that Grok skips because the folder is not trusted do not supersede: the
// user-level ones are then the only ones that run.
func (g *GrokAgent) ProjectHooksSupersede(ctx context.Context) bool {
	installed, err := g.AreHooksInstalled(ctx)
	return err == nil && installed && ProjectTrusted(ctx)
}
