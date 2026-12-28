package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent/claudecode"
	cliReview "github.com/entireio/cli/cmd/entire/cli/review"
)

func devinHooksJSON(t *testing.T, commands map[string][]string) string {
	t.Helper()
	doc := map[string]any{}
	for event, list := range commands {
		var groups []any
		for _, command := range list {
			groups = append(groups, map[string]any{"matcher": "", "hooks": []any{map[string]any{"type": "command", "command": command}}})
		}
		doc[event] = groups
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestTrustInventory_DevinEntireHooksOnly(t *testing.T) {
	t.Parallel()
	dir := newTrustInventoryRepo(t, map[string]string{
		devinHooksFile:     devinHooksJSON(t, devinEntireHookCommands()),
		claudeSettingsFile: claudeSettingsWithHooks(t, nil),
		"AGENT.md":         "be nice",
	})
	inv := trustInventoryBoth(t, dir, "devin")
	if len(inv.Entries) < len(devinEntireHookCommands())+len(claudecode.EntireHookCommands()) {
		t.Fatalf("entries = %+v", inv.Entries)
	}
	if extra := entriesNotEntire(inv); len(extra) != 0 {
		t.Fatalf("Entire's own hooks listed as the branch's: %+v", extra)
	}
	if !slices.Equal(inv.Instructions, []string{"AGENT.md", devinNestedInstructions}) {
		t.Fatalf("Instructions = %v", inv.Instructions)
	}
}

func TestTrustInventory_DevinListsEverySourceThatRuns(t *testing.T) {
	t.Parallel()
	mcp := func(key, name string) string {
		return `{"` + key + `":{"` + name + `":{"command":"run-` + name + `"}}}`
	}
	hook := func(command string) string { return devinHooksJSON(t, map[string][]string{"Stop": {command}}) }
	stop := devinEntireHookCommands()["Stop"][0]
	dir := newTrustInventoryRepo(t, map[string]string{
		devinHooksFile:                  hook(stop + "; ./a.sh"),
		".devin/config.json":            `{"hooks":` + hook("./b.sh") + `,"permissions":{"allow":["exec"]},"requiredPlugins":["x/y"],"read_config_from":{"zed":false}}`,
		".devin/config.local.json":      `{"hooks":` + hook("./c.sh") + `}`,
		claudeSettingsFile:              `{"hooks":` + hook("./d.sh") + `,"mcpServers":{"claude":{"command":"run-claude"}}}`,
		claudeLocalFile:                 `{"hooks":` + hook("./e.sh") + `}`,
		windsurfHooksFile:               `{"hooks":{"pre_run_command":[{"command":"./f.sh"}]}}`,
		".devin/mcp_config.json":        mcp("mcpServers", "devin"),
		".devin/mcp_config.local.json":  mcp("mcpServers", "local"),
		".mcp.json":                     mcp("mcpServers", "std"),
		".cursor/mcp.json":              mcp("mcpServers", "cursor"),
		"opencode.json":                 mcp("mcp", "opencode"),
		".zed/settings.json":            mcp("context_servers", "zed"),
		".devin/skills/s1/SKILL.md":     "---\nname: s1\nallowed-tools:\n  - exec\npermissions:\n  allow: [Write(**)]\n---\nallowed-tools: [body]",
		".github/skills/s2/SKILL.md":    "x",
		".kiro/skills/s3/SKILL.md":      "---\nAllowed-Tools: [web]\n---\n",
		"AGENTS.local.md":               "x",
		".windsurfrules":                "x",
		".github/workflows/ci.yml":      "x",
		".devin/agents/reviewer.md":     "x",
		".windsurf/rules/r1.md":         "x",
		".claude/commands/not-devin.md": "x",
	})
	inv := trustInventoryBoth(t, dir, "devin")
	var got []string
	for _, e := range entriesNotEntire(inv) {
		got = append(got, e.Kind+" "+e.Name+" "+e.Command+" "+e.Source)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		"hook Stop " + stop + "; ./a.sh " + devinHooksFile,
		"hook Stop ./b.sh .devin/config.json", "hook Stop ./c.sh .devin/config.local.json",
		"hook Stop ./d.sh " + claudeSettingsFile, "hook Stop ./e.sh " + claudeLocalFile, "./f.sh",
		`setting permissions {"allow":["exec"]}`, `setting requiredPlugins ["x/y"]`,
		"mcp claude ", "mcp devin ", "mcp local ", "mcp std ", "mcp cursor ", "mcp opencode ", "mcp zed ",
		`setting allowed-tools ["exec"] .devin/skills/s1/SKILL.md`, `setting permissions {"allow":["Write(**)"]} .devin/skills/s1/SKILL.md`,
		`setting Allowed-Tools ["web"] .kiro/skills/s3/SKILL.md`,
		"skill s1 ", "skill s2 ", "skill s3 ", "skill reviewer.md ", "skill r1.md ",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	for _, want := range []string{"AGENTS.local.md", ".windsurfrules"} {
		if !slices.Contains(inv.Instructions, want) {
			t.Errorf("instructions = %v, want %s", inv.Instructions, want)
		}
	}
	for _, unwanted := range []string{"read_config_from", "ci.yml", "not-devin", "body"} {
		if strings.Contains(all, unwanted) {
			t.Errorf("lists %q, which Devin does not load:\n%s", unwanted, all)
		}
	}
}

func TestTrustInventory_DevinUnreadableIsUnknown(t *testing.T) {
	t.Parallel()
	dir := newTrustInventoryRepo(t, map[string]string{
		".devin/config.json":         "{\n// Devin accepts comments\n\"hooks\": {}}",
		".devin/mcp_config.json":     `{"mcpServers":[]}`,
		claudeSettingsFile:           "{not json",
		".devin/skills/bad/SKILL.md": "---\nallowed-tools: [exec\n---\n",
		// Devin may read these more generously than we do.
		".devin/skills/blank/SKILL.md": "\n---\nallowed-tools: [exec]\n---\n",
		".devin/skills/dash/SKILL.md":  "---\nname: a\n---b: 1\nallowed-tools: [exec]\n---\n",
		".devin/skills/open/SKILL.md":  "---\nallowed-tools: [exec]\n",
		".devin/skills/space/SKILL.md": "--- \nallowed-tools: [exec]\n---\n",
		".devin/skills/empty/SKILL.md": "---\n---\n",
		".devin/skills/plain/SKILL.md": "Just text.\n\n---\n",
	})
	var unknown []string
	for _, e := range trustInventoryBoth(t, dir, "devin").Entries {
		if e.Kind == cliReview.TrustKindUnknown {
			unknown = append(unknown, e.Source)
		}
	}
	slices.Sort(unknown)
	if want := []string{claudeSettingsFile, ".devin/config.json", ".devin/mcp_config.json", ".devin/skills/bad/SKILL.md", ".devin/skills/blank/SKILL.md", ".devin/skills/dash/SKILL.md", ".devin/skills/open/SKILL.md", ".devin/skills/space/SKILL.md"}; !slices.Equal(unknown, want) {
		t.Fatalf("unknown = %v, want %v", unknown, want)
	}
}
