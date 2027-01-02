package agent_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// envReaders matches every way a package reads the environment. LookupEnv is
// included so the guard cannot be sidestepped by switching call.
var envReaders = regexp.MustCompile(`os\.(Getenv|LookupEnv)\(([^)]*)\)`)

// envReaderOwners are the two non-test files in the agent tree allowed to read
// an arbitrary environment variable, with the reason.
var envReaderOwners = map[string]string{
	"cmd/entire/cli/agent/home.go":           "agent.ResolveHome, the one implementation of relocation-variable policy",
	"cmd/entire/cli/agent/caller_session.go": "reads the caller-session IDs the agents publish, listed in callerSessionEnvVars",
}

// testOverrideConsts name ENTIRE_TEST_* overrides through a constant, so the
// literal prefix check cannot see them.
var testOverrideConsts = map[string]string{
	"piSessionDirEnvVar":         "ENTIRE_TEST_PI_SESSION_DIR",
	"cursorChatsDirEnv":          "ENTIRE_TEST_CURSOR_CHATS_DIR",
	"antigravityTestBrainDirEnv": "ENTIRE_TEST_ANTIGRAVITY_BRAIN_DIR",
	"configProbeEnvVar":          "ENTIRE_TEST_CLAUDE_CONFIG_PROBE",
}

// nonRelocationReads are environment reads that are not an agent relocation
// variable, with the reason. An entry here must not name where an agent keeps
// its per-user state; that belongs in relocationEnvVars.
var nonRelocationReads = map[string]string{
	"configDirEnv":                   "ENTIRE_ANTIGRAVITY_CONFIG_DIR, Entire's own override, refused when relative",
	"statusDirEnv":                   "ENTIRE_ANTIGRAVITY_STATUS_DIR, Entire's own snapshot cache override, refused when relative",
	`"OPENCODE_CONFIG_CONTENT"`:      "inline config merged into the generation config handed to opencode, not a location",
	`"CLAUDE_PROJECT_DIR"`:           "the Claude session's launch directory, exported to hooks; only decides which project settings file a user-level hook defers to",
	"ReviewHooksOwnSessionEnvVar":    "Entire's own marker for a review session whose injected settings carry Entire's hooks, not a location",
	"PluginFreshInstallEnvVar":       "Entire's own marker, set by its Claude Code plugin, that the plugin installed the CLI during this SessionStart, not a location",
	"PluginSessionContextFileEnvVar": "a file the Entire plugin's SessionStart script wrote for this hook, read bounded; not where Claude Code keeps state",
	"PluginRootEnvVar":               "CLAUDE_PLUGIN_ROOT, the Entire plugin's own installed directory Claude Code exports to plugin hooks; read only for the plugin manifest's version, not where Claude Code keeps state",
	`"SAND_AGENT"`:                   "set by the Grok Bot app in the commands it runs, to tell its chats from Cursor's",
	"chatIDEnvVar":                   "CURSOR_CONVERSATION_ID, the Grok Bot chat a command runs in",
	"requestIDEnvVar":                "CURSOR_REQUEST_ID, the Grok Bot message a command runs for",
	"adcCredentialsEnvVar":           "GOOGLE_APPLICATION_CREDENTIALS, a credential file agy reads, not where it keeps state; checked only so a value the user set is inherited unchanged",
}

// TestAgentEnvReadsGoThroughResolveHome pins that no agent reads a relocation
// variable on its own. agent.ResolveHome refuses a name missing from
// relocationEnvVars, which catches an agent that calls it with a new variable;
// this guard catches the other shape, an inline os.Getenv("NEW_AGENT_HOME")
// that never reaches the helper, which is how Copilot's COPILOT_HOME read
// looked before the shared resolver existed. Such a read silently escapes the
// static list the test harnesses scrub, and the failure is a test that passes
// on CI and fails on the one contributor who has the variable set.
//
// Allowed: the two owners above, and the ENTIRE_TEST_* overrides each agent
// keeps for its own tests, whether spelled as a literal or through one of the
// constants above, and the reads nonRelocationReads explains.
func TestAgentEnvReadsGoThroughResolveHome(t *testing.T) {
	t.Parallel()
	root, ok := testutil.GitGrepGuardRepoRoot(t)
	if !ok {
		return
	}
	out := testutil.GitGrepGuard(t, root, "-n", "-E", `os\.(Getenv|LookupEnv)\(`, "--", ":(glob)cmd/entire/cli/agent/**/*.go")

	checked := 0
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		path, rest, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("unparseable git grep line %q", line)
		}
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		checked++
		if _, owner := envReaderOwners[path]; owner {
			continue
		}
		m := envReaders.FindStringSubmatch(rest)
		if m == nil {
			t.Fatalf("%s: matched the grep but not the parser: %q", path, rest)
		}
		arg := strings.TrimSpace(m[2])
		switch {
		case strings.HasPrefix(arg, `"ENTIRE_TEST_`):
			continue
		case testOverrideConsts[arg] != "":
			continue
		case nonRelocationReads[arg] != "":
			continue
		}
		t.Errorf("%s reads %s directly; a relocation variable goes through agent.ResolveHome so it is listed in relocationEnvVars, a test override is spelled ENTIRE_TEST_*", path, arg)
	}
	if checked == 0 {
		t.Fatal("no environment reads found under cmd/entire/cli/agent, which cannot be right — the detection pattern has gone stale")
	}
}
