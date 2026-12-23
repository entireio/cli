package gitrepo

import (
	"slices"
	"strings"
	"testing"
)

func TestEnvWithoutRepoOverrides_StripsRepoSelectors(t *testing.T) {
	// Cannot be parallel: t.Setenv is process-global.
	t.Setenv("GIT_DIR", "/decoy/.git")
	t.Setenv("GIT_COMMON_DIR", "/decoy/.git")
	t.Setenv("GIT_WORK_TREE", "/decoy")
	t.Setenv("GIT_INDEX_FILE", "/decoy/.git/index")
	t.Setenv("ENTIRE_ENV_TEST_KEEP", "keep-me")

	env := EnvWithoutRepoOverrides()

	for _, banned := range []string{"GIT_DIR=", "GIT_COMMON_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE="} {
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, banned) }) {
			t.Errorf("EnvWithoutRepoOverrides kept %s", strings.TrimSuffix(banned, "="))
		}
	}

	if !slices.Contains(env, "ENTIRE_ENV_TEST_KEEP=keep-me") {
		t.Error("EnvWithoutRepoOverrides dropped an unrelated variable; it must only " +
			"strip git's repo selectors")
	}
}

// Windows environment names are case-insensitive, so git there honours a
// selector exported as Git_Dir; the filter must drop it too.
func TestEnvWithoutRepoOverrides_StripsSelectorsInAnyCase(t *testing.T) {
	t.Setenv("Git_Dir", "/decoy/.git")
	t.Setenv("git_index_file", "/decoy/.git/index")

	env := EnvWithoutRepoOverrides()

	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, "GIT_DIR") || strings.EqualFold(name, "GIT_INDEX_FILE") {
			t.Errorf("EnvWithoutRepoOverrides kept %s", name)
		}
	}
}

// TestEnvWithoutRepoOverrides_DoesNotStripPrefixMatches guards against a
// substring-style filter: GIT_DIRECTORY and GIT_INDEX_VERSION are not repo
// selectors and must survive. The filter compares whole variable names for
// exactly this reason.
func TestEnvWithoutRepoOverrides_DoesNotStripPrefixMatches(t *testing.T) {
	t.Setenv("GIT_DIRECTORY", "unrelated")
	t.Setenv("GIT_WORK_TREES_CACHE", "unrelated")

	env := EnvWithoutRepoOverrides()

	for _, want := range []string{"GIT_DIRECTORY=unrelated", "GIT_WORK_TREES_CACHE=unrelated"} {
		if !slices.Contains(env, want) {
			t.Errorf("EnvWithoutRepoOverrides stripped %q, which is not a repo selector", want)
		}
	}
}

// The store selectors go too, matched without regard to case.
func TestEnvWithoutRepoOrStoreOverrides(t *testing.T) {
	t.Setenv("Git_Object_Directory", "/elsewhere/objects")
	t.Setenv("GIT_NAMESPACE", "other")
	t.Setenv("Git_Dir", "/elsewhere/.git")
	t.Setenv("ENTIRE_KEEP_ME", "1")
	env := EnvWithoutRepoOrStoreOverrides()
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		for _, dropped := range []string{"GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE", "GIT_DIR"} {
			if strings.EqualFold(name, dropped) {
				t.Fatalf("%s kept", kv)
			}
		}
	}
	if !slices.Contains(env, "ENTIRE_KEEP_ME=1") {
		t.Fatal("an unrelated variable was dropped")
	}
}
