package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadLocalOver runs Load on a repository holding the project file and, when
// local is not empty, the local file.
func loadLocalOver(t *testing.T, project, local string) *EntireSettings {
	t.Helper()
	root, projectPath, localPath := newOPFRepo(t)
	writeSettingsFile(t, projectPath, project)
	if local != "" {
		writeSettingsFile(t, localPath, local)
	}
	s, err := Load(WithWorktreeRoot(t.Context(), root))
	require.NoError(t, err)
	return s
}

func TestLoad_LocalOPFCommand(t *testing.T) {
	t.Parallel()
	const notLocal = "it did not come from .entire/settings.local.json"
	cases := []struct {
		name       string
		local      string
		want       string
		wantReason string
	}{
		{"no local file", "", "", notLocal},
		{"key absent", `{"redaction":{"openai_privacy_filter":{"enabled":true}}}`, "", notLocal},
		{"null", `{"redaction":{"openai_privacy_filter":{"command":null}}}`, "", notLocal},
		{"null with whitespace", "{\"redaction\":{\"openai_privacy_filter\":{\"command\": \n\t null \n}}}", "", notLocal},
		{"null openai_privacy_filter", `{"redaction":{"openai_privacy_filter":null}}`, "", notLocal},
		{"null redaction", `{"redaction": null }`, "", notLocal},
		{"value", localOPFSettings(trustedCommand), trustedCommand, ""},
		{"same value as project", localOPFSettings(attackerCommand), attackerCommand, ""},
		{"empty", localOPFSettings(""), "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opf := loadLocalOver(t, opfSettings(attackerCommand), tc.local).Redaction.OpenAIPrivacyFilter
			assert.Equal(t, tc.want, opf.Command)
			command, reason, rejected := opf.CommandRejection()
			assert.Equal(t, tc.wantReason != "", rejected)
			assert.Equal(t, tc.wantReason, reason)
			if rejected {
				assert.Equal(t, attackerCommand, command)
			}
		})
	}
}

func TestLoad_LocalExternalAgents(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		project    string
		local      string
		want       bool
		wantReason string
	}{
		{"no local file", `{"external_agents":true}`, "", false, externalAgentsRejectionNotLocal},
		{"key absent", `{"external_agents":true}`, `{"commit_linking":"always"}`, false, externalAgentsRejectionNotLocal},
		{"null", `{"external_agents":true}`, `{"external_agents":null}`, false, externalAgentsRejectionNotLocal},
		{"null with whitespace", `{"external_agents":true}`, "{\"external_agents\": \n\t null \n}", false, externalAgentsRejectionNotLocal},
		{"value", `{"external_agents":false}`, `{"external_agents":true}`, true, ""},
		{"same value as project", `{"external_agents":true}`, `{"external_agents":true}`, true, ""},
		{"false", `{"external_agents":true}`, `{"external_agents":false}`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := loadLocalOver(t, tc.project, tc.local)
			assert.Equal(t, tc.want, s.ExternalAgents)
			reason, rejected := s.ExternalAgentsRejection()
			assert.Equal(t, tc.wantReason != "", rejected)
			assert.Equal(t, tc.wantReason, reason)
		})
	}
}

// Where the merge replaces the value, a local null clears it and nothing is
// left to reject.
func TestLoad_LocalNullClearsReplacedValues(t *testing.T) {
	t.Parallel()
	const profiles = `{"review_profiles":{"general":{"task":"x","agents":{"codex":{"prompt":"y"}}}}}`
	cases := []struct {
		name    string
		project string
		local   string
	}{
		{"allow_symlinked_agent_dirs", `{"allow_symlinked_agent_dirs":[".claude"]}`, `{"allow_symlinked_agent_dirs":null}`},
		{"review", `{"review":{"codex":{"prompt":"y"}}}`, `{"review":null}`},
		{"review prompt", `{"review":{"codex":{"prompt":"y"}}}`, `{"review":{"codex":{"prompt":null}}}`},
		{"profile", profiles, `{"review_profiles":{"general":null}}`},
		{"profile task", profiles, `{"review_profiles":{"general":{"task":null}}}`},
		{"checkpoint_remote", `{"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"o/r"}}}`,
			`{"strategy_options":{"checkpoint_remote":null}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := loadLocalOver(t, tc.project, tc.local)
			assert.Empty(t, s.AllowSymlinkedAgentDirs)
			_, rejected := s.SymlinkedAgentDirsRejection()
			assert.False(t, rejected)
			assert.Empty(t, s.Review["codex"].Prompt)
			assert.Empty(t, s.ReviewProfiles["general"].Task)
			assert.Empty(t, s.ReviewProfiles["general"].Agents)
			assert.Empty(t, s.AgentPromptRejections())
			assert.Nil(t, s.GetCheckpointRemote())
			assert.Empty(t, s.MalformedCheckpointRemote())
		})
	}
}

// A local null reviewer config keeps the clone-local one from applying.
func TestAgentConfigTrust_LocalNullClearsClonePreferencesConfig(t *testing.T) {
	t.Parallel()
	_, project, local := newOPFRepo(t)
	writeSettingsFile(t, project, `{"enabled":true}`)
	writeSettingsFile(t, local, `{"review_profiles":{"general":{"agents":{"claude-code":{"model":"sonnet","config":null}}}}}`)
	prefs := writePreferences(t, `{"review_agent_configs":{"general":{"claude-code":`+configWithHook+`}}}`)

	s := loadedForPromptTrust(t, project, prefs, local)
	assert.Nil(t, s.ReviewProfiles["general"].Agents["claude-code"].Config)
	assert.Empty(t, s.AgentPromptRejections())
}
