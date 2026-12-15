package settings

import (
	"context"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetCheckpointRemote_NotConfigured(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_EmptyStrategyOptions(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{},
	}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_StructuredGithub(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"checkpoint_remote": map[string]any{
				"provider": "github",
				"repo":     "org/checkpoints",
			},
		},
	}
	config := s.GetCheckpointRemote()
	require.NotNil(t, config)
	assert.Equal(t, "github", config.Provider)
	assert.Equal(t, "org/checkpoints", config.Repo)
}

func TestValidCheckpointRepo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"org/checkpoints", true},
		{"group/subgroup/project", true},
		{"My-Org_1/repo.name", true},
		{"a/...", true},
		{"", false},
		{"noslash", false},
		{"/a/b", false},
		{"a//b", false},
		{"a/../b", false},
		{"myorg/../attacker/loot", false},
		{"./a/b", false},
		{"a/./b", false},
		{"a/..", false},
		{"a/b/", false},
		{"a/b?x", false},
		{"a/b#x", false},
		{"a%2fb/c", false},
		{"a/b c", false},
		{"a\\b/c", false},
		{"a:b/c", false},
		{"a/b\n", false},
	} {
		assert.Equal(t, tc.want, ValidCheckpointRepo(tc.repo), "ValidCheckpointRepo(%q)", tc.repo)
	}
}

// A repo field that would dodge the ownership check reads as no
// checkpoint_remote at all, and MalformedCheckpointRemote names it.
func TestGetCheckpointRemote_RejectsRepoThatDodgesOwnership(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{"/attacker/loot", "myorg/../attacker/loot", "a//b", "a/b?x"} {
		s := &EntireSettings{StrategyOptions: map[string]any{
			"checkpoint_remote": map[string]any{"provider": "github", "repo": repo},
		}}
		assert.Nil(t, s.GetCheckpointRemote(), repo)
		assert.True(t, s.HasCheckpointRemoteKey(), repo)
		assert.Contains(t, s.MalformedCheckpointRemote(), "not a valid owner/name path", repo)
	}
}

// Surrounding whitespace is a typo: trimmed rather than rejected, so it does
// not silently send checkpoints to the code remote.
func TestGetCheckpointRemote_TrimsRepoWhitespace(t *testing.T) {
	t.Parallel()
	s := &EntireSettings{StrategyOptions: map[string]any{
		"checkpoint_remote": map[string]any{"provider": "github", "repo": " org/checkpoints \n"},
	}}
	config := s.GetCheckpointRemote()
	require.NotNil(t, config)
	assert.Equal(t, "org/checkpoints", config.Repo)
	assert.Empty(t, s.MalformedCheckpointRemote())
}

func TestMalformedCheckpointRemote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		entry any
		set   bool
		want  string
	}{
		{name: "absent", want: ""},
		{name: "valid", entry: map[string]any{"provider": "github", "repo": "org/cp"}, set: true, want: ""},
		{name: "null", entry: nil, set: true, want: ""}, // null unsets; see TestCheckpointRemote_NullIsNotMalformed
		{name: "string", entry: "org/cp", set: true, want: "not an object"},
		{name: "no provider", entry: map[string]any{"repo": "org/cp"}, set: true, want: "no provider"},
		{name: "no repo", entry: map[string]any{"provider": "github"}, set: true, want: "no repo"},
		{name: "bad repo", entry: map[string]any{"provider": "github", "repo": "/x/y"}, set: true, want: `"/x/y" is not a valid owner/name path`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &EntireSettings{StrategyOptions: map[string]any{}}
			if tc.set {
				s.StrategyOptions["checkpoint_remote"] = tc.entry
			}
			got := s.MalformedCheckpointRemote()
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

func TestGetCheckpointRemote_MissingProvider(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"checkpoint_remote": map[string]any{
				"repo": "org/checkpoints",
			},
		},
	}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_MissingRepo(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"checkpoint_remote": map[string]any{
				"provider": "github",
			},
		},
	}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_RepoWithoutSlash(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"checkpoint_remote": map[string]any{
				"provider": "github",
				"repo":     "just-a-name",
			},
		},
	}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_LegacyStringIgnored(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"checkpoint_remote": "git@github.com:org/checkpoints.git",
		},
	}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_WrongType(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"checkpoint_remote": 42,
		},
	}
	assert.Nil(t, s.GetCheckpointRemote())
}

func TestGetCheckpointRemote_JSONRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	entireDir := filepath.Join(tmpDir, ".entire")
	require.NoError(t, os.MkdirAll(entireDir, 0o755))
	testutil.InitRepo(t, tmpDir)

	settingsJSON := `{
		"enabled": true,
		"strategy_options": {
			"checkpoint_remote": {
				"provider": "github",
				"repo": "org/checkpoints"
			}
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(entireDir, "settings.json"), []byte(settingsJSON), 0o644))

	t.Chdir(tmpDir)

	s, err := Load(context.Background())
	require.NoError(t, err)
	config := s.GetCheckpointRemote()
	require.NotNil(t, config)
	assert.Equal(t, "github", config.Provider)
	assert.Equal(t, "org/checkpoints", config.Repo)
}

func TestGetCheckpointRemote_CoexistsWithPushSessions(t *testing.T) {
	t.Parallel()

	s := &EntireSettings{
		StrategyOptions: map[string]any{
			"push_sessions": false,
			"checkpoint_remote": map[string]any{
				"provider": "github",
				"repo":     "org/checkpoints",
			},
		},
	}
	config := s.GetCheckpointRemote()
	require.NotNil(t, config)
	assert.Equal(t, "org/checkpoints", config.Repo)
	assert.True(t, s.IsPushSessionsDisabled())
}

func TestCheckpointRemoteConfig_Owner(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		repo string
		want string
	}{
		{"standard", "org/checkpoints", "org"},
		{"nested", "org/sub/repo", "org"},
		{"no slash", "just-name", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &CheckpointRemoteConfig{Provider: "github", Repo: tt.repo}
			assert.Equal(t, tt.want, c.Owner())
		})
	}
}

func TestHasCheckpointRemoteKey(t *testing.T) {
	t.Parallel()

	assert.False(t, (&EntireSettings{}).HasCheckpointRemoteKey(), "nil strategy options")
	assert.False(t, (&EntireSettings{StrategyOptions: map[string]any{}}).HasCheckpointRemoteKey(), "empty strategy options")
	assert.True(t, (&EntireSettings{StrategyOptions: map[string]any{
		"checkpoint_remote": map[string]any{"provider": "github", "repo": "org/repo"},
	}}).HasCheckpointRemoteKey(), "well-formed entry")
	// The reason this method exists: a malformed entry still counts as
	// present even though GetCheckpointRemote rejects it.
	assert.True(t, (&EntireSettings{StrategyOptions: map[string]any{
		"checkpoint_remote": map[string]any{"provider": "github"},
	}}).HasCheckpointRemoteKey(), "malformed entry still counts as present")
	assert.True(t, (&EntireSettings{StrategyOptions: map[string]any{
		"checkpoint_remote": nil,
	}}).HasCheckpointRemoteKey(), "null entry still counts as present")
}

// TestCheckpointRemote_NullIsNotMalformed: a JSON null names no store. In a
// developer's own layer it is how they unset the project's checkpoint_remote
// for their clone (the merge copies the null over the committed value), so it
// must not read as a malformed entry that gets withheld. The key still counts
// as present (TestHasCheckpointRemoteKey).
func TestCheckpointRemote_NullIsNotMalformed(t *testing.T) {
	t.Parallel()
	s := &EntireSettings{StrategyOptions: map[string]any{"checkpoint_remote": nil}}
	assert.True(t, s.HasCheckpointRemoteKey())
	assert.Nil(t, s.GetCheckpointRemote())
	assert.Empty(t, s.MalformedCheckpointRemote())
}
