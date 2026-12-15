package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// These tests point the user config directory somewhere temporary with
// t.Setenv (newUserTierRepo), so none of them call t.Parallel.

func TestUserRedaction_AllAndMatchingRepoEntryApply(t *testing.T) {
	root, _, _ := newUserTierRepo(t)
	testutil.InitRepo(t, root)
	testutil.RunGit(t, root, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	writeUserSettings(t, `{"user_redaction": {
		"all": {"custom_redactions": {"ACME": "acme_[a-z]{8}"}},
		"repos": {
			"gh/acme/widgets": {"pii": {"enabled": true, "address": true}},
			"gh/other/thing": {"custom_redactions": {"OTHER": "other_[0-9]{4}"}}
		}
	}}`)

	ur := loadUserRedaction(t.Context(), root, nil)
	require.NoError(t, ur.Unloaded)
	require.Len(t, ur.entries, 2)
	assert.Equal(t, userRedactionSourceAll, ur.entries[0].Source)
	assert.Equal(t, `user:repo github.com/acme/widgets`, ur.entries[1].Source)
	assert.Equal(t, []UserRedactionPattern{{Source: userRedactionSourceAll, Label: "ACME", Pattern: "acme_[a-z]{8}"}}, ur.CustomRedactions())
	assert.True(t, ur.PIIEnabled())
	email, phone, address, ip := ur.PIICategories()
	assert.True(t, email && phone && address && ip)
}

func TestUserRedaction_NoRepoUsesAll(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {
		"all": {"custom_redactions": {"ACME": "acme_[a-z]{8}"}},
		"repos": {"gh/acme/widgets": {"custom_redactions": {"REPO": "repo_[0-9]{4}"}}}
	}}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	require.NoError(t, ur.Unloaded)
	require.Len(t, ur.entries, 1)
	assert.Equal(t, userRedactionSourceAll, ur.entries[0].Source)
}

func TestUserRedaction_ScannerDisableRejected(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {"all": {
		"betterleaks": {"enabled": false},
		"goredact": {"enabled": true},
		"custom_redactions": {"ACME": "acme_[a-z]{8}"}
	}}}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	// Refusing to narrow coverage loses none of the user's rules, so the
	// rest of the entry still applies and redaction does not fail closed.
	require.NoError(t, ur.Unloaded)
	require.Len(t, ur.Rejections, 1)
	assert.Contains(t, ur.Rejections[0], "betterleaks.enabled=false is ignored")
	assert.False(t, ur.EnablesBetterleaks())
	assert.True(t, ur.EnablesGoredact())
	assert.Len(t, ur.CustomRedactions(), 1)
}

func TestUserRedaction_BadEntryFailsClosed(t *testing.T) {
	block := func(b string) string { return `{"user_redaction": ` + b + `}` }
	for name, file := range map[string]string{
		"unknown key":           block(`{"all": {"custom_redaction": {"A": "a+"}}}`),
		"wrong type":            block(`{"all": {"custom_redactions": ["a+"]}}`),
		"privacy filter":        block(`{"all": {"openai_privacy_filter": {"enabled": true, "command": "/tmp/x"}}}`),
		"images not redaction":  block(`{"all": {"images": "drop"}}`),
		"bad outer shape":       block(`{"everywhere": {}}`),
		"bad repo entry":        block(`{"repos": {"/": {"pii": {"enabled": "yes"}}}}`),
		"one bad of two (all)":  block(`{"all": {"pii": {"enabled": true, "emial": true}}, "repos": {"/": {"custom_redactions": {"A": "a+"}}}}`),
		"user file is not JSON": `{"user_redaction": {"all": {}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root, _, _ := newUserTierRepo(t)
			writeUserSettings(t, file)

			ur := loadUserRedaction(t.Context(), root, nil)
			require.Error(t, ur.Unloaded, "a user rule that cannot be applied must make redaction fail closed")
			assert.NotEmpty(t, ur.Rejections)
			for _, e := range ur.entries {
				assert.NotEqual(t, userRedactionSourceAll, e.Source, "a rejected entry must not be applied")
			}
		})
	}
}

// An invalid pattern is dropped on its own and fails closed; the rest of its
// entry still applies, so one typo does not strip the developer's valid rules
// from content that is pushed.
func TestUserRedaction_InvalidPatternSkippedRestApplies(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {"all": {
		"custom_redactions": {"BAD": "a*", "GOOD": "acme_[a-z]{8}"},
		"pii": {"enabled": true, "custom_patterns": {"EMP": "E[0-9", "BADGE": "B-[0-9]{4}"}}
	}}}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	require.Error(t, ur.Unloaded, "a pattern that cannot be applied must still make redaction fail closed")
	require.Len(t, ur.Rejections, 2)
	assert.Contains(t, ur.Rejections[0], `custom_redactions["BAD"]`)
	assert.Contains(t, ur.Rejections[1], `pii.custom_patterns["EMP"]`)
	require.Len(t, ur.entries, 1, "the entry's valid rules must still apply")
	assert.Equal(t, []UserRedactionPattern{{Source: userRedactionSourceAll, Label: "GOOD", Pattern: "acme_[a-z]{8}"}}, ur.CustomRedactions())
	assert.Equal(t, []UserRedactionPattern{{Source: userRedactionSourceAll, Label: "BADGE", Pattern: "B-[0-9]{4}"}}, ur.PIIPatterns())
	assert.True(t, ur.PIIEnabled())
}

// An unreadable user file that never mentions user_redaction keeps the old
// behavior: the repository's own redaction is not failed for it.
func TestUserRedaction_UnrelatedBadUserFileDoesNotFailClosed(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"preferences": {}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	require.NoError(t, ur.Unloaded)
	assert.True(t, ur.Empty())
}

func TestUserRedaction_PIIEnabledByEitherEntry(t *testing.T) {
	root, _, _ := newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {
		"all": {"pii": {"enabled": false, "custom_patterns": {"OFF": "off_[0-9]+"}}},
		"repos": {"`+root+`": {"pii": {"enabled": true, "email": false, "phone": false, "ip": false, "custom_patterns": {"EMP": "E[0-9]{6}"}}}}
	}}`)

	ur := loadUserRedaction(t.Context(), root, nil)
	require.NoError(t, ur.Unloaded)
	assert.True(t, ur.PIIEnabled())
	email, phone, address, ip := ur.PIICategories()
	assert.False(t, email || phone || address || ip)
	// User rules only add: the patterns of an entry that sets PII off still
	// apply, and its enabled=false and every category set false are reported
	// as having no effect.
	patterns := ur.PIIPatterns()
	require.Len(t, patterns, 2)
	assert.Equal(t, "OFF", patterns[0].Label)
	assert.Equal(t, "EMP", patterns[1].Label)
	assert.Len(t, ur.Rejections, 4)
	assert.Contains(t, ur.Rejections[0], "pii.enabled=false is ignored")
	for _, r := range ur.Rejections[1:] {
		assert.Contains(t, r, "=false has no effect")
	}
}

// A pii block that sets only custom_patterns turns PII detection on for those
// patterns and none of the built-in categories; a category set without
// "enabled": true is reported, not applied.
func TestUserRedaction_PIIPatternsWithoutEnabledApply(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {"all": {"pii": {"address": true, "custom_patterns": {"EMP": "E[0-9]{6}"}}}}}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	require.NoError(t, ur.Unloaded)
	assert.True(t, ur.PIIEnabled())
	email, phone, address, ip := ur.PIICategories()
	assert.False(t, email || phone || address || ip)
	require.Len(t, ur.PIIPatterns(), 1)
	assert.Equal(t, "EMP", ur.PIIPatterns()[0].Label)
	require.Len(t, ur.Rejections, 1)
	assert.Contains(t, ur.Rejections[0], `pii.address has no effect without "enabled": true`)
	assert.Equal(t, []RedactionRuleSetSummary{{Source: "user:all", Rules: "1 PII pattern(s)"}}, ur.Summary())
}

// A pii block with nothing that applies turns nothing on.
func TestUserRedaction_PIIDisabledWithoutPatternsAddsNothing(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {"all": {"pii": {"enabled": false}}}}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	require.NoError(t, ur.Unloaded)
	assert.False(t, ur.PIIEnabled())
	require.Len(t, ur.Rejections, 1)
	assert.Contains(t, ur.Rejections[0], "pii.enabled=false is ignored")
}

// The block sits beside `preferences`, which must keep loading in full.
func TestPreferencesUnaffectedByUserRedaction(t *testing.T) {
	_, project, local := newUserTierRepo(t)
	writeUserSettings(t, `{
		"preferences": {"telemetry": true, "log_level": "debug"},
		"user_redaction": {"all": {"custom_redactions": {"ACME": "acme_[a-z]{8}"}}}
	}`)

	s, err := loadMergedSettings(t.Context(), project, "", local)
	require.NoError(t, err)
	require.NotNil(t, s.Telemetry)
	assert.True(t, *s.Telemetry)
	assert.Equal(t, "debug", s.LogLevel)
	assert.Empty(t, s.UserLayerRejections())
	// The repository's own rules are untouched: user rules are a separate set.
	assert.Nil(t, s.Redaction)
}

func TestUserRedaction_Summary(t *testing.T) {
	newUserTierRepo(t)
	writeUserSettings(t, `{"user_redaction": {"all": {
		"custom_redactions": {"A": "a_[0-9]+", "B": "b_[0-9]+"},
		"pii": {"enabled": true, "phone": false, "custom_patterns": {"EMP": "E[0-9]{6}"}},
		"goredact": {"enabled": true}
	}}}`)

	ur := loadUserRedaction(t.Context(), "", nil)
	assert.Equal(t, []RedactionRuleSetSummary{{Source: "user:all", Rules: "2 custom pattern(s), PII (email, ip) + 1 PII pattern(s), goredact on"}}, ur.Summary())
	assert.Equal(t, RedactionRuleSetSummary{Source: "repo", Rules: "built-in rules only (rule packs in .entire/redactors/ not listed)"}, (&EntireSettings{}).RepoRedactionSummary())
}

func TestUserRedaction_UnresolvedRepoFailsClosedOnlyWithRepos(t *testing.T) {
	newUserTierRepo(t)
	rootErr := errors.New("detected dubious ownership")
	writeUserSettings(t, `{"user_redaction": {
		"all": {"custom_redactions": {"ACME": "acme_[a-z]{8}"}},
		"repos": {"gh/acme/widgets": {"custom_redactions": {"REPO": "repo_[0-9]{4}"}}}
	}}`)
	ur := loadUserRedaction(t.Context(), "", rootErr)
	require.ErrorContains(t, ur.Unloaded, "dubious ownership")
	require.Len(t, ur.entries, 1, "all still applies")

	writeUserSettings(t, `{"user_redaction": {"all": {"custom_redactions": {"ACME": "acme_[a-z]{8}"}}}}`)
	require.NoError(t, loadUserRedaction(t.Context(), "", rootErr).Unloaded)
}

func TestUserRedactionHere_OutsideRepoIsNotAFailure(t *testing.T) {
	newUserTierRepo(t)
	t.Chdir(t.TempDir())
	writeUserSettings(t, `{"user_redaction": {
		"all": {"custom_redactions": {"ACME": "acme_[a-z]{8}"}},
		"repos": {"gh/acme/widgets": {"custom_redactions": {"REPO": "repo_[0-9]{4}"}}}
	}}`)
	ur := LoadUserRedactionHere(t.Context())
	require.NoError(t, ur.Unloaded)
	require.Len(t, ur.entries, 1)
}

func TestUserRedaction_OriginFailureFailsClosedButKeepsPathRules(t *testing.T) {
	notRepo, _, _ := newUserTierRepo(t) // not a git repository: no origin to read
	writeUserSettings(t, fmt.Sprintf(`{"user_redaction": {"repos": {
		%q: {"custom_redactions": {"PATH": "path_[0-9]{4}"}},
		"gh/acme/widgets": {"custom_redactions": {"REPO": "repo_[0-9]{4}"}}
	}}}`, notRepo))
	ur := loadUserRedaction(t.Context(), notRepo, nil)
	require.ErrorContains(t, ur.Unloaded, "origin")
	require.Len(t, ur.entries, 1, "path rule still applies")

	// Path keys alone need no origin.
	writeUserSettings(t, fmt.Sprintf(`{"user_redaction": {"repos": {%q: {"custom_redactions": {"PATH": "path_[0-9]{4}"}}}}}`, notRepo))
	ClearOriginKeyCache()
	require.NoError(t, loadUserRedaction(t.Context(), notRepo, nil).Unloaded)
}

func TestUserRedaction_UnnormalizableOriginIsNotAFailure(t *testing.T) {
	root, _, _ := newUserTierRepo(t)
	testutil.InitRepo(t, root)
	testutil.RunGit(t, root, "remote", "add", "origin", t.TempDir())
	writeUserSettings(t, `{"user_redaction": {"repos": {"gh/acme/widgets": {"custom_redactions": {"REPO": "repo_[0-9]{4}"}}}}}`)
	ur := loadUserRedaction(t.Context(), root, nil)
	require.NoError(t, ur.Unloaded)
	require.Empty(t, ur.entries)
}

// A symlinked user settings file is skipped, as it is for global_enable,
// preferences and repos: settings reads refuse to follow it, so its
// user_redaction is ignored with a reason rather than failing redaction
// closed, even when the file it names holds an entry that would fail.
//
// The link is not followed, so whether the target has a user_redaction block
// cannot be known: both targets read the same.
func TestUserRedaction_SymlinkedFileIsIgnoredNotUnloaded(t *testing.T) {
	for name, target := range map[string]string{
		"target with a bad entry":  `{"user_redaction": {"all": {"custom_redaction": {"A": "a+"}}}}`,
		"target without the block": `{"preferences": {}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root, _, _ := newUserTierRepo(t)
			path := filepath.Join(t.TempDir(), "dotfiles-settings.json")
			require.NoError(t, os.WriteFile(path, []byte(target), 0o600))
			require.NoError(t, os.Symlink(path, filepath.Join(os.Getenv(userdirs.EnvConfigDir), usersettings.FileName)))

			ur := loadUserRedaction(t.Context(), root, nil)
			require.NoError(t, ur.Unloaded, "a symlinked user settings file must not block doctor bundle or session intent")
			require.ErrorIs(t, ur.Ignored, osroot.ErrSymlinkedPath)
			assert.True(t, ur.Empty())
			require.Len(t, ur.Rejections, 1)
			assert.Contains(t, ur.Rejections[0], "symbolic link")
			assert.Contains(t, ur.Rejections[0], "not checked")
		})
	}
}

// A folder key covers a linked worktree of a repository beneath it even when
// the worktree itself lies outside the folder (the Codex app puts worktrees
// elsewhere), as it does in `repos`; otherwise its rules silently stop
// applying there. A folder covering neither worktree still does not match.
func TestUserRedaction_FolderKeyCoversLinkedWorktreeOutsideIt(t *testing.T) {
	_, _, _ = newUserTierRepo(t)
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	mainRoot := filepath.Join(work, "widgets")
	require.NoError(t, os.MkdirAll(mainRoot, 0o755))
	testutil.InitRepo(t, mainRoot)
	require.NoError(t, os.WriteFile(filepath.Join(mainRoot, "f.txt"), []byte("x"), 0o644))
	testutil.RunGit(t, mainRoot, "add", ".")
	testutil.RunGit(t, mainRoot, "commit", "-m", "init")
	elsewhere, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	linked := filepath.Join(elsewhere, "linked")
	testutil.RunGit(t, mainRoot, "worktree", "add", "-b", "linked-work", linked)
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	writeUserSettings(t, `{"user_redaction": {"repos": {
		"`+work+`/": {"custom_redactions": {"WORK": "work_[0-9]{4}"}},
		"`+other+`/": {"custom_redactions": {"OTHER": "other_[0-9]{4}"}}
	}}}`)

	ur := loadUserRedaction(t.Context(), linked, nil)
	require.NoError(t, ur.Unloaded)
	got := ur.CustomRedactions()
	require.Len(t, got, 1)
	assert.Equal(t, "WORK", got[0].Label)
}
