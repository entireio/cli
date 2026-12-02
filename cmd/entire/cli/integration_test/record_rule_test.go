//go:build integration && (linux || darwin)

package integration

import (
	"path/filepath"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// A repository under a folder rule with enabled:false records nothing under
// global enable: neither its agent hooks nor its git hooks act there.
func TestRecordRule_ExcludedFolderRecordsNothing(t *testing.T) {
	t.Parallel()
	env := newNeverEnabledRepo(t)
	folder := filepath.ToSlash(filepath.Dir(env.RepoDir)) + "/"
	extra, _ := userTierEnv(t, `{"global_enable": true, "repos": {"`+folder+`": {"enabled": false}}}`)
	env.ExtraEnv = extra

	runClaudeTurn(t, env, "feature.go", "package feature\n")

	if cpID := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()); cpID != "" {
		t.Errorf("commit linked to checkpoint %s in a repository under an excluded folder", cpID)
	}
	if state := strategy.CheckGitHookStateInDir(t.Context(), env.RepoDir); state != strategy.GitHooksAbsent {
		t.Errorf("Entire git hooks installed under an excluded folder (state = %v)", state)
	}
	if env.FileExists(".entire/.gitignore") {
		t.Error(".entire/.gitignore written under an excluded folder")
	}
}

// The org rule matches any remote: a fork cloned from the developer's account
// (origin) with the org's repository as upstream is recorded through the real
// hook path, where git exports GIT_DIR to the hooks.
func TestRecordRule_OrgRuleMatchesUpstreamOfFork(t *testing.T) {
	t.Parallel()
	env := newNeverEnabledRepo(t)
	testutil.RunGit(t, env.RepoDir, "remote", "add", "origin", "https://github.com/me/widgets.git")
	testutil.RunGit(t, env.RepoDir, "remote", "add", "upstream", "git@github.com:acme/widgets.git")
	env.setGitConfigBaseline()
	extra, _ := userTierEnv(t, `{"global_enable": true, "record_orgs": ["github.com/acme"]}`)
	env.ExtraEnv = extra

	runClaudeTurn(t, env, "feature.go", "package feature\n")

	if cpID := env.GetCheckpointIDFromCommitMessage(env.GetHeadHash()); cpID == "" {
		t.Fatalf("fork with an upstream in the org not recorded:\n%s", env.GetCommitMessage(env.GetHeadHash()))
	}
}
