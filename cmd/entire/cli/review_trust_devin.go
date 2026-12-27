package cli

import (
	"encoding/json"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	cliReview "github.com/entireio/cli/cmd/entire/cli/review"
	"github.com/entireio/cli/cmd/entire/cli/review/devin"
)

// Devin loads its own project configuration and, unless the user turned it off,
// that of several other tools. The lists below follow Devin's documentation
// ("Configuration Import", "Hooks", "Skills", "Subagents") and, for
// .windsurf/hooks.json, the devin binary.
var (
	// devinConfigFiles hold settings, with hooks under a "hooks" key.
	devinConfigFiles = []string{".devin/config.json", ".devin/config.local.json"}

	// devinMCPFiles hold MCP servers, under the key given.
	devinMCPFiles = []struct{ path, key string }{
		{".devin/mcp_config.json", mcpServersKey},
		{".devin/mcp_config.local.json", mcpServersKey},
		{trustMCPFile, mcpServersKey},
		{".claude/settings.json", mcpServersKey},
		{".claude/settings.local.json", mcpServersKey},
		{".cursor/mcp.json", mcpServersKey},
		{"opencode.json", "mcp"},
		{".zed/settings.json", "context_servers"},
	}

	// devinInstructionDirs hold skills, subagents and rules.
	devinInstructionDirs = []string{
		".devin/skills", ".devin/agents", ".agents/skills", ".agents/agents",
		trustClaudeSkills, ".codex/skills", ".github/skills", ".kiro/skills", ".windsurf/skills", ".codeium/skills",
		".devin/rules", ".cursor/rules", ".windsurf/rules",
	}

	// devinInstructions are the rule files Devin reads besides those every
	// inventory lists.
	devinInstructions = []string{"AGENTS.local.md", "AGENT.md", ".windsurfrules", ".devin/global_rules.md", ".windsurf/global_rules.md"}
)

const (
	mcpServersKey      = "mcpServers"
	devinHooksFile     = ".devin/hooks.v1.json"
	windsurfHooksFile  = ".windsurf/hooks.json"
	claudeSettingsFile = ".claude/settings.json"
	claudeLocalFile    = ".claude/settings.local.json"
)

// devinEntireHookCommands are the hook lines entire-agent-devin installs, on
// macOS and Linux and on Windows. They repeat hookCommand in that agent's
// hooks.go, in the external-agents repository; a line that differs is listed as
// the branch's own.
func devinEntireHookCommands() map[string][]string {
	out := map[string][]string{}
	for event, verb := range map[string]string{
		"SessionStart":     "session-start",
		"UserPromptSubmit": "user-prompt-submit",
		"PostToolUse":      "post-tool-use",
		"Stop":             "stop",
		"SessionEnd":       "session-end",
	} {
		out[event] = []string{
			"sh -c 'if command -v entire >/dev/null 2>&1; then entire hooks devin " + verb + " >/dev/null 2>&1 || true; fi'",
			`cmd.exe /d /s /c "set NoDefaultCurrentDirectoryInExePath=1& pushd %SystemRoot%& where.exe entire >nul 2>nul & if errorlevel 1 (popd& ver>nul) else (popd& entire hooks devin ` + verb + ` >nul 2>nul & ver>nul)"`,
		}
	}
	return out
}

func devinTrustEntries(files trustFiles) ([]cliReview.TrustEntry, error) {
	const agentName = devin.AgentName
	var out []cliReview.TrustEntry
	// object reads rel as a JSON object, once. A file with comments, which
	// Devin accepts, is listed as one that could not be parsed.
	read := map[string]map[string]json.RawMessage{}
	object := func(rel string) (doc map[string]json.RawMessage, err error) {
		if doc, ok := read[rel]; ok {
			return doc, nil
		}
		defer func() { read[rel] = doc }()
		data, unknown, ok, err := readTrustFile(files, agentName, rel)
		if err != nil {
			return nil, err
		}
		out = append(out, unknown...)
		if !ok {
			return doc, nil
		}
		doc, parsed := jsonObject(data)
		if !parsed {
			out = append(out, unknownTrustEntry(agentName, rel, "could not parse"))
		}
		return doc, nil
	}
	hooks := func(rel string, raw json.RawMessage, canonical map[string][]string) {
		entries, ok := hookTrustEntries(agentName, rel, raw, canonical)
		if !ok {
			out = append(out, unknownTrustEntry(agentName, rel, "could not parse hooks"))
		}
		out = append(out, entries...)
	}
	setting := func(rel, key string, raw json.RawMessage) {
		out = append(out, cliReview.TrustEntry{Agent: agentName, Kind: cliReview.TrustKindSetting, Name: key, Command: trustSettingValue(key, raw), Source: rel})
	}

	// The hooks object is this whole file.
	doc, err := object(devinHooksFile)
	if err != nil {
		return nil, err
	}
	if doc != nil {
		hooks(devinHooksFile, mustMarshal(doc), devinEntireHookCommands())
	}
	for _, rel := range devinConfigFiles {
		if doc, err = object(rel); err != nil {
			return nil, err
		}
		for _, key := range trustSortedKeys(doc) {
			switch key {
			case trustHooksKey:
				hooks(rel, doc[key], devinEntireHookCommands())
			case "read_config_from": // only turns sources off; those are listed anyway
			default:
				setting(rel, key, doc[key])
			}
		}
	}
	// Devin imports the hooks of Claude Code's settings, not their permissions.
	for _, rel := range []string{claudeSettingsFile, claudeLocalFile} {
		if doc, err = object(rel); err != nil {
			return nil, err
		}
		if raw, ok := doc[trustHooksKey]; ok {
			hooks(rel, raw, claudecode.EntireHookCommands())
		}
	}
	if doc, err = object(windsurfHooksFile); err != nil {
		return nil, err
	}
	for _, key := range trustSortedKeys(doc) {
		setting(windsurfHooksFile, key, doc[key])
	}

	for _, file := range devinMCPFiles {
		if doc, err = object(file.path); err != nil {
			return nil, err
		}
		raw, ok := doc[file.key]
		if !ok {
			continue
		}
		servers, ok := jsonObject(raw)
		if !ok {
			out = append(out, unknownTrustEntry(agentName, file.path, "could not parse "+file.key))
			continue
		}
		for _, name := range trustSortedKeys(servers) {
			out = append(out, cliReview.TrustEntry{Agent: agentName, Kind: cliReview.TrustKindMCP, Name: name, Command: mcpServerCommand(servers[name]), Source: file.path})
		}
	}
	return append(out, instructionDirEntries(files, agentName, devinInstructionDirs)...), nil
}
