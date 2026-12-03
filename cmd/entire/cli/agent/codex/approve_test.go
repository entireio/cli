package codex

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Approving records Codex's approval for every Entire user-level hook as
// declared, keeps the rest of config.toml, and a second approval replaces
// rather than duplicates the records.
func TestApproveUserHooks_ApprovesEveryHookAndKeepsTheConfig(t *testing.T) {
	home := userCodexHome(t)
	ag := &CodexAgent{}
	ctx := context.Background()
	_, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	configPath := filepath.Join(home, "config.toml")
	const users = "model = \"gpt\"\n\n[hooks.state.\"/elsewhere/hooks.json:stop:0:0\"]\ntrusted_hash = \"sha256:" + "ab" + "\"\n"
	require.NoError(t, os.WriteFile(configPath, []byte(users), 0o600))
	require.True(t, ag.UserHooksAwaitApproval(ctx))

	path, err := ag.ApproveUserHooks(ctx)
	require.NoError(t, err)
	assert.Equal(t, configPath, path)
	assert.False(t, ag.UserHooksAwaitApproval(ctx), "every hook approved as declared")
	assert.Empty(t, ag.InspectUserHooks(ctx).Notes)

	_, err = ag.ApproveUserHooks(ctx)
	require.NoError(t, err)
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	content := string(data)
	assert.True(t, strings.HasPrefix(content, users), "the user's config is kept: %s", content)
	assert.Equal(t, len(managedHooks)+1, strings.Count(content, "[hooks.state."), "no duplicate records")
	assert.Equal(t, len(managedHooks), strings.Count(content, entireApprovalMarker))
}

// After Entire rewrites hooks it approved itself, it re-approves them; hooks
// the user approved in /hooks are left for the user to re-approve.
func TestEnsureUserHooks_ReapprovesOnlyWhatEntireApproved(t *testing.T) {
	home := userCodexHome(t)
	ag := &CodexAgent{}
	ctx := context.Background()
	install, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	_, err = ag.ApproveUserHooks(ctx)
	require.NoError(t, err)

	breakEntireHook(t, install.Path)
	_, err = ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	assert.False(t, ag.UserHooksAwaitApproval(ctx), "Entire re-approved its rewritten hooks")

	// An approval the user recorded (no marker), here for an older hook
	// definition, is not renewed.
	configPath := filepath.Join(home, "config.toml")
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	userApproved := regexp.MustCompile(`sha256:[0-9a-f]{64}`).ReplaceAllString(
		strings.ReplaceAll(string(data), entireApprovalMarker+"\n", ""), "sha256:"+strings.Repeat("0", 64))
	require.NoError(t, os.WriteFile(configPath, []byte(userApproved), 0o600))
	breakEntireHook(t, install.Path)
	_, err = ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	assert.True(t, ag.UserHooksAwaitApproval(ctx), "the user approves rewritten hooks themselves")
}

// breakEntireHook edits one Entire hook so the next install rewrites it.
func breakEntireHook(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	changed := strings.Replace(string(data), " stop", " stop ", 1)
	require.NotEqual(t, string(data), changed)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o600))
}

// HookTrustTOML approves every event the project install writes (an event
// it misses would be installed but never run under a pre-approved Codex),
// and is empty without a hooks file.
func TestHookTrustTOML_CoversEveryInstalledEvent(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	_, err := (&CodexAgent{}).InstallHooks(context.Background(), false)
	require.NoError(t, err)
	hooksPath := filepath.Join(dir, ".codex", HooksFileName)

	state, err := HookTrustTOML(hooksPath)
	require.NoError(t, err)
	for _, h := range managedHooks {
		assert.Contains(t, state, hooksPath+":"+h.label+":", "no approval for %s", h.event)
	}
	assert.Equal(t, len(managedHooks), strings.Count(state, "trusted_hash = \"sha256:"))

	empty, err := HookTrustTOML(filepath.Join(t.TempDir(), ".codex", HooksFileName))
	require.NoError(t, err)
	assert.Empty(t, empty)
}

// Removing the user-level hooks also drops the approvals Entire wrote for
// them, so a later enable asks again; the user's own approvals stay.
func TestRemoveUserHooks_DropsEntiresApprovals(t *testing.T) {
	home := userCodexHome(t)
	ag := &CodexAgent{}
	ctx := context.Background()
	_, err := ag.EnsureUserHooks(ctx, nil)
	require.NoError(t, err)
	configPath := filepath.Join(home, "config.toml")
	const users = "[hooks.state.\"/elsewhere/hooks.json:stop:0:0\"]\ntrusted_hash = \"sha256:ab\"\n"
	require.NoError(t, os.WriteFile(configPath, []byte(users), 0o600))
	_, err = ag.ApproveUserHooks(ctx)
	require.NoError(t, err)

	_, _, err = ag.RemoveUserHooks(ctx)
	require.NoError(t, err)
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.NotContains(t, string(data), entireApprovalMarker)
	assert.Contains(t, string(data), users)
}

// An indented table header after Entire's approval ends that table: replacing
// the approval keeps the section that follows.
func TestDropTrustTables_StopsAtAnIndentedHeader(t *testing.T) {
	t.Parallel()
	text := "[hooks.state.\"/h/hooks.json:stop:0:0\"]\n# approved by entire\ntrusted_hash = \"sha256:ab\"\n  [profiles.work]\n  model = \"x\"\n"
	got := dropTrustTables(text, func(string, string) bool { return true })
	assert.Equal(t, "  [profiles.work]\n  model = \"x\"\n", got)
}
