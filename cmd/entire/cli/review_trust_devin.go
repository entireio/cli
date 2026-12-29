package cli

import (
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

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
			"sh -c 'if command -v entire >/dev/null 2>&1; then { entire hooks devin " + verb + " || true; } >/dev/null 2>&1; fi'",
			// Installed by earlier versions of the agent.
			"sh -c 'if command -v entire >/dev/null 2>&1; then entire hooks devin " + verb + " >/dev/null 2>&1 || true; fi'",
			`cmd.exe /d /s /c "set NoDefaultCurrentDirectoryInExePath=1& pushd %SystemRoot%& where.exe entire >nul 2>nul & if errorlevel 1 (popd& ver>nul) else (popd& entire hooks devin ` + verb + ` >nul 2>nul & ver>nul)"`,
		}
	}
	return out
}

// devinNestedInstructions stands for the rule files Devin also loads from a
// subdirectory once it reads a file there. Finding them takes a walk of the
// whole checkout, so they are named as a group.
const devinNestedInstructions = "any AGENTS.md or rules folder in subdirectories (not listed one by one)"

func devinTrustEntries(files trustFiles) ([]cliReview.TrustEntry, error) {
	c := &devinTrustCollector{files: files, read: map[string]map[string]json.RawMessage{}}
	for _, collect := range []func() error{c.hooks, c.mcpServers, c.skillPermissions} {
		if err := collect(); err != nil {
			return nil, err
		}
	}
	return append(c.out, instructionDirEntries(files, devin.AgentName, devinInstructionDirs)...), nil
}

type devinTrustCollector struct {
	files trustFiles
	out   []cliReview.TrustEntry
	read  map[string]map[string]json.RawMessage
}

func (c *devinTrustCollector) unknown(rel, reason string) {
	c.out = append(c.out, unknownTrustEntry(devin.AgentName, rel, reason))
}

func (c *devinTrustCollector) setting(rel, key string, raw json.RawMessage) {
	c.out = append(c.out, cliReview.TrustEntry{Agent: devin.AgentName, Kind: cliReview.TrustKindSetting, Name: key, Command: trustSettingValue(key, raw), Source: rel})
}

// object reads rel as a JSON object, once. A file with comments, which Devin
// accepts, is listed as one that could not be parsed.
func (c *devinTrustCollector) object(rel string) (map[string]json.RawMessage, error) {
	if doc, ok := c.read[rel]; ok {
		return doc, nil
	}
	data, unknown, ok, err := readTrustFile(c.files, devin.AgentName, rel)
	if err != nil {
		return nil, err
	}
	c.out = append(c.out, unknown...)
	var doc map[string]json.RawMessage // stays nil for a file that is not there
	if ok {
		var parsed bool
		if doc, parsed = jsonObject(data); !parsed {
			c.unknown(rel, "could not parse")
		}
	}
	c.read[rel] = doc
	return doc, nil
}

func (c *devinTrustCollector) addHooks(rel string, raw json.RawMessage, canonical map[string][]string) {
	entries, ok := hookTrustEntries(devin.AgentName, rel, raw, canonical)
	if !ok {
		c.unknown(rel, "could not parse hooks")
	}
	c.out = append(c.out, entries...)
}

// hooks collects the files that hold hooks, with the settings next to them.
func (c *devinTrustCollector) hooks() error {
	// The hooks object is this whole file.
	doc, err := c.object(devinHooksFile)
	if err != nil {
		return err
	}
	if doc != nil {
		c.addHooks(devinHooksFile, mustMarshal(doc), devinEntireHookCommands())
	}
	for _, rel := range devinConfigFiles {
		if doc, err = c.object(rel); err != nil {
			return err
		}
		for _, key := range trustSortedKeys(doc) {
			switch key {
			case trustHooksKey:
				c.addHooks(rel, doc[key], devinEntireHookCommands())
			case "read_config_from": // only turns sources off; those are listed anyway
			default:
				c.setting(rel, key, doc[key])
			}
		}
	}
	// Devin imports the hooks of Claude Code's settings, not their permissions.
	for _, rel := range []string{claudeSettingsFile, claudeLocalFile} {
		if doc, err = c.object(rel); err != nil {
			return err
		}
		if raw, ok := doc[trustHooksKey]; ok {
			c.addHooks(rel, raw, claudecode.EntireHookCommands())
		}
	}
	if doc, err = c.object(windsurfHooksFile); err != nil {
		return err
	}
	for _, key := range trustSortedKeys(doc) {
		c.setting(windsurfHooksFile, key, doc[key])
	}
	return nil
}

func (c *devinTrustCollector) mcpServers() error {
	for _, file := range devinMCPFiles {
		doc, err := c.object(file.path)
		if err != nil {
			return err
		}
		raw, ok := doc[file.key]
		if !ok {
			continue
		}
		servers, ok := jsonObject(raw)
		if !ok {
			c.unknown(file.path, "could not parse "+file.key)
			continue
		}
		for _, name := range trustSortedKeys(servers) {
			c.out = append(c.out, cliReview.TrustEntry{Agent: devin.AgentName, Kind: cliReview.TrustKindMCP, Name: name, Command: mcpServerCommand(servers[name]), Source: file.path})
		}
	}
	return nil
}

// skillPermissions lists what a skill lets Devin do without asking while it
// runs. The skills themselves are listed with the other instruction folders.
func (c *devinTrustCollector) skillPermissions() error {
	for _, dir := range devinInstructionDirs {
		if !strings.HasSuffix(dir, "/skills") {
			continue
		}
		regular, _, err := c.files.files(dir)
		if err != nil {
			continue // instructionDirEntries reports it
		}
		listed := 0
		for _, rel := range regular {
			if !strings.EqualFold(path.Base(rel), "SKILL.md") {
				continue
			}
			if listed++; listed > trustMaxItems {
				break // instructionDirEntries says that not all are listed
			}
			data, unknown, ok, err := readTrustFile(c.files, devin.AgentName, rel)
			if err != nil {
				return err
			}
			c.out = append(c.out, unknown...)
			if ok {
				// A commit's paths come in lower case.
				c.frontMatter(path.Dir(rel)+"/SKILL.md", data)
			}
		}
	}
	return nil
}

func (c *devinTrustCollector) frontMatter(rel string, data []byte) {
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
	if !strings.HasPrefix(strings.TrimSpace(text), "---") {
		return // no settings
	}
	// Which variants Devin accepts isn't documented, so only the plain form is
	// read: a line of three dashes first, and again after the settings.
	text, opened := strings.CutPrefix(text, "---\n")
	text, rest, closed := strings.Cut("\n"+text, "\n---")
	var fields map[string]any
	if !opened || !closed || rest != "" && rest[0] != '\n' || yaml.Unmarshal([]byte(text), &fields) != nil {
		c.unknown(rel, "could not parse the skill's settings")
		return
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !strings.EqualFold(key, "allowed-tools") && !strings.EqualFold(key, "permissions") {
			continue
		}
		value := fields[key]
		raw, err := json.Marshal(value)
		if err != nil {
			c.unknown(rel, "could not parse "+key)
			continue
		}
		c.setting(rel, key, raw)
	}
}
