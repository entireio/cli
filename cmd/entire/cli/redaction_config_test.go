package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRedactionConfigRepo(t *testing.T) (repoDir, configDir string) {
	t.Helper()
	repoDir = t.TempDir()
	testutil.InitRepo(t, repoDir)
	configDir = t.TempDir()
	t.Setenv(userdirs.EnvConfigDir, configDir)
	t.Chdir(repoDir)
	paths.ClearWorktreeRootCache()
	t.Cleanup(paths.ClearWorktreeRootCache)
	return repoDir, configDir
}

func runRedactionConfigCmd(t *testing.T) (redactionConfigOutput, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"redaction-config", "--json"})
	err := root.ExecuteContext(t.Context())
	if err != nil {
		return redactionConfigOutput{}, err
	}
	var out redactionConfigOutput
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &out), "stdout: %s", stdout.String())
	return out, nil
}

func writeRepoFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
}

func TestRedactionConfig_Defaults(t *testing.T) {
	setupRedactionConfigRepo(t)

	out, err := runRedactionConfigCmd(t)
	require.NoError(t, err)
	assert.True(t, out.Scanners.Betterleaks)
	assert.False(t, out.Scanners.Goredact)
	assert.False(t, out.PII.Enabled)
	assert.Empty(t, out.Inline)
	assert.Empty(t, out.Packs)
	assert.Empty(t, out.UserRules)
	assert.True(t, out.UserRulesChecked)
	assert.Empty(t, out.Warnings)
}

func TestRedactionConfig_MergesRepoPacksPIIAndUserRedaction(t *testing.T) {
	repoDir, configDir := setupRedactionConfigRepo(t)
	testutil.RunGit(t, repoDir, "remote", "add", "origin", "https://github.com/acme/widgets.git")

	writeRepoFile(t, repoDir, ".entire/settings.json", `{
		"redaction": {
			"goredact": {"enabled": true},
			"pii": {"enabled": true, "email": true, "custom_patterns": {"TICKET": "PROJ-[0-9]{4}"}},
			"custom_redactions": {"REPO_TOK": "rtok_[a-z]{6}"}
		}
	}`)
	writeRepoFile(t, repoDir, ".entire/settings.local.json", `{
		"redaction": {
			"custom_redactions": {"LOCAL_TOK": "ltok_[a-z]{6}"}
		}
	}`)
	writeRepoFile(t, repoDir, ".entire/redactors/acme.json", `{
		"name": "acme",
		"version": "1",
		"rules": [{"id": "acme-key", "regex": "ak_[0-9]{8}"}]
	}`)
	require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{
		"user_redaction": {
			"all": {
				"custom_redactions": {"USER_ALL": "uall_[a-z]{5}"},
				"pii": {"enabled": true, "address": true, "custom_patterns": {"USER_PII": "UPII-[0-9]{4}"}}
			},
			"repos": {
				"gh/acme/widgets": {
					"custom_redactions": {"USER_REPO": "urepo_[a-z]{5}"}
				},
				"gh/other/repo": {
					"custom_redactions": {"OTHER": "other_[a-z]{5}"}
				}
			}
		}
	}`), 0o600))

	out, err := runRedactionConfigCmd(t)
	require.NoError(t, err)
	assert.True(t, out.Scanners.Betterleaks)
	assert.True(t, out.Scanners.Goredact)
	assert.True(t, out.PII.Enabled)
	assert.True(t, out.PII.Email)
	assert.True(t, out.PII.Address)
	assert.Equal(t, map[string]string{"TICKET": "PROJ-[0-9]{4}"}, out.PII.CustomPatterns)
	assert.Equal(t, []redactionLabeledPattern{{Label: "USER_PII", Pattern: "UPII-[0-9]{4}"}}, out.PII.UserPatterns)
	assert.Equal(t, map[string]string{
		"REPO_TOK":  "rtok_[a-z]{6}",
		"LOCAL_TOK": "ltok_[a-z]{6}",
	}, out.Inline)
	require.Len(t, out.Packs, 1)
	assert.Equal(t, "acme", out.Packs[0].Name)
	assert.Equal(t, []redactionPackRuleConfig{{ID: "acme-key", Regex: "ak_[0-9]{8}"}}, out.Packs[0].Rules)
	assert.Equal(t, []redactionLabeledPattern{
		{Label: "user:all/USER_ALL", Pattern: "uall_[a-z]{5}"},
		{Label: "user:repo github.com/acme/widgets/USER_REPO", Pattern: "urepo_[a-z]{5}"},
	}, out.UserRules)
	assert.True(t, out.UserRulesChecked)
	assert.Empty(t, out.Warnings)
}

func TestRedactionConfig_Warnings(t *testing.T) {
	t.Run("narrowed scanners, tracked local settings, and the removed privacy filter", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/settings.json", `{
			"redaction": {
				"betterleaks": {"enabled": false},
				"goredact": {"enabled": true},
				"openai_privacy_filter": {"enabled": true}
			}
		}`)
		writeRepoFile(t, repoDir, ".entire/settings.local.json", `{"redaction":{"custom_redactions":{"X":"xxx_[0-9]+"}}}`)
		testutil.RunGit(t, repoDir, "add", ".entire/settings.local.json")

		out, err := runRedactionConfigCmd(t)
		require.NoError(t, err)
		assert.False(t, out.Scanners.Betterleaks)
		assert.True(t, out.Scanners.Goredact)
		assert.Empty(t, out.Inline, "tracked settings.local.json must be ignored")
		require.Len(t, out.Warnings, 3)
		assert.Contains(t, out.Warnings[0], "betterleaks scanner is disabled")
		assert.Contains(t, out.Warnings[1], "ignoring .entire/settings.local.json")
		assert.Contains(t, out.Warnings[2], "openai_privacy_filter")
	})

	t.Run("symlinked user settings sets UserRulesChecked false", func(t *testing.T) {
		_, configDir := setupRedactionConfigRepo(t)
		target := filepath.Join(t.TempDir(), "real-settings.json")
		require.NoError(t, os.WriteFile(target, []byte(`{"user_redaction":{"all":{"custom_redactions":{"A":"aaa_[0-9]+"}}}}`), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(configDir, usersettings.FileName)))

		out, err := runRedactionConfigCmd(t)
		require.NoError(t, err)
		assert.False(t, out.UserRulesChecked)
		assert.Empty(t, out.UserRules)
		require.NotEmpty(t, out.Warnings)
		assert.Contains(t, out.Warnings[0], "user settings ignored")
	})
}

func TestRedactionConfig_FailsClosed(t *testing.T) {
	t.Run("invalid inline regex", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/settings.json", `{"redaction":{"custom_redactions":{"BAD":"[unclosed"}}}`)

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `custom_redactions["BAD"]`)
	})

	t.Run("invalid PII custom pattern", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/settings.json", `{"redaction":{"pii":{"enabled":true,"custom_patterns":{"BAD":"[unclosed"}}}}`)

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `pii.custom_patterns["BAD"]`)
	})

	t.Run("invalid pack file", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/redactors/broken.json", `{not valid json`)

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redactor pack")
	})

	t.Run("invalid user_redaction", func(t *testing.T) {
		_, configDir := setupRedactionConfigRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{"user_redaction": "not-an-object"}`), 0o600))

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "user_redaction")
	})

	t.Run("both scanners disabled", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/settings.json", `{"redaction":{"betterleaks":{"enabled":false},"goredact":{"enabled":false}}}`)

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
	})

	t.Run("settings file declaring redaction fails closed on parse error", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/settings.json", `{"redaction": { invalid json`)

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "load settings")
	})

	t.Run("invalid user_redaction custom pattern", func(t *testing.T) {
		_, configDir := setupRedactionConfigRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{
			"user_redaction": {"all": {"custom_redactions": {"BAD": "[unclosed"}}}
		}`), 0o600))

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "user_redaction")
	})

	t.Run("invalid user_redaction PII pattern", func(t *testing.T) {
		_, configDir := setupRedactionConfigRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{
			"user_redaction": {"all": {"pii": {"enabled": true, "custom_patterns": {"BAD": "[unclosed"}}}}
		}`), 0o600))

		_, err := runRedactionConfigCmd(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "user_redaction")
	})
}

func TestRedactionConfig_AdditionalBranches(t *testing.T) {
	t.Run("human summary without --json flag", func(t *testing.T) {
		setupRedactionConfigRepo(t)
		var stdout, stderr bytes.Buffer
		root := NewRootCmd()
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{"redaction-config"})
		require.NoError(t, root.ExecuteContext(t.Context()))
		assert.Contains(t, stdout.String(), "scanners: betterleaks=true goredact=false")
		assert.Contains(t, stdout.String(), "pii: enabled=false")
	})

	t.Run("settings error without redaction key downgrades to warning", func(t *testing.T) {
		repoDir, _ := setupRedactionConfigRepo(t)
		writeRepoFile(t, repoDir, ".entire/settings.json", `{"unknown_future_key": true}`)

		out, err := runRedactionConfigCmd(t)
		require.NoError(t, err)
		assert.True(t, out.Scanners.Betterleaks)
		require.NotEmpty(t, out.Warnings)
		assert.Contains(t, out.Warnings[0], "failed to load settings")
	})

	t.Run("outside a git repository applies user_redaction.all", func(t *testing.T) {
		nonRepo := t.TempDir()
		configDir := t.TempDir()
		t.Setenv(userdirs.EnvConfigDir, configDir)
		t.Chdir(nonRepo)
		paths.ClearWorktreeRootCache()
		t.Cleanup(paths.ClearWorktreeRootCache)

		require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{
			"user_redaction": {
				"all": {
					"custom_redactions": {"GLOBAL": "glob_[0-9]{4}"},
					"pii": {"enabled": true, "email": true}
				}
			}
		}`), 0o600))

		out, err := runRedactionConfigCmd(t)
		require.NoError(t, err)
		assert.True(t, out.PII.Enabled)
		assert.True(t, out.PII.Email)
		assert.Equal(t, []redactionLabeledPattern{{Label: "user:all/GLOBAL", Pattern: "glob_[0-9]{4}"}}, out.UserRules)
		assert.Empty(t, out.Packs)
	})

	t.Run("user_redaction rejections surface as warnings", func(t *testing.T) {
		_, configDir := setupRedactionConfigRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(configDir, usersettings.FileName), []byte(`{
			"user_redaction": {
				"all": {
					"betterleaks": {"enabled": false}
				}
			}
		}`), 0o600))

		out, err := runRedactionConfigCmd(t)
		require.NoError(t, err)
		assert.True(t, out.Scanners.Betterleaks, "user_redaction cannot disable betterleaks")
		require.NotEmpty(t, out.Warnings)
		assert.Contains(t, out.Warnings[0], "user_redaction:")
	})
}
