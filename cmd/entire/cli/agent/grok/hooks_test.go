package grok

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// hookRepo makes a new repository the working directory, so its tests cannot
// run in parallel.
func hookRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.InitRepo(t, dir)
	t.Chdir(dir)
	return dir
}

func hooksPath(repo string) string { return filepath.Join(repo, ".grok", "hooks", "entire.json") }

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type installedHook struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// readHooks returns the hooks of each event in a hooks file.
func readHooks(t *testing.T, path string) map[string][]installedHook {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Hooks map[string][]struct {
			Hooks []installedHook `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("invalid hooks file: %v", err)
	}
	events := map[string][]installedHook{}
	for event, groups := range file.Hooks {
		for _, group := range groups {
			events[event] = append(events[event], group.Hooks...)
		}
	}
	return events
}

func TestInstallHooks(t *testing.T) {
	repo := hookRepo(t)
	g := &GrokAgent{}
	if got := g.CheckHookConfig(t.Context()); got != agent.HooksAbsent {
		t.Errorf("before install: CheckHookConfig = %v, want absent", got)
	}
	if n, err := g.InstallHooks(t.Context(), false); err != nil || n != len(hookInstallOrder) {
		t.Fatalf("InstallHooks = %d, %v", n, err)
	}
	events := readHooks(t, hooksPath(repo))
	if len(events) != len(g.HookNames()) {
		t.Errorf("%d events installed, want %d", len(events), len(g.HookNames()))
	}
	for _, verb := range g.HookNames() {
		hooks := events[grokEventForHook[verb]]
		if len(hooks) != 1 || !strings.Contains(hooks[0].Command, "entire hooks grok "+verb) || !agent.IsManagedHookCommand(hooks[0].Command) {
			t.Errorf("%s: hooks = %+v", verb, hooks)
			continue
		}
		if hooks[0].Timeout != hookTimeout(verb) {
			t.Errorf("%s: timeout = %d, want %d", verb, hooks[0].Timeout, hookTimeout(verb))
		}
	}
	if n, err := g.InstallHooks(t.Context(), false); err != nil || n != 0 {
		t.Errorf("second InstallHooks = %d, %v; want no change", n, err)
	}
	if got := g.CheckHookConfig(t.Context()); got != agent.HooksCurrent {
		t.Errorf("CheckHookConfig = %v, want current", got)
	}
	if err := g.UninstallHooks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(hooksPath(repo)); !os.IsNotExist(err) {
		t.Errorf("hooks file left behind: %v", err)
	}
	if err := g.UninstallHooks(t.Context()); err != nil {
		t.Errorf("second UninstallHooks: %v", err)
	}
}

// The file the external entire-agent-grok plugin writes, with the user's own
// hooks in it: Entire's entries are replaced, in both of the plugin's command
// shapes, and everything of the user's survives install and uninstall.
func TestInstallHooks_TakesOverExternalPluginFile(t *testing.T) {
	repo := hookRepo(t)
	external := func(binary, verb string) string {
		return `{"name":"entire-` + verb + `","type":"command","timeout":10000,"command":"sh -c 'if command -v ` + binary +
			` >/dev/null 2>&1; then ` + binary + ` hooks grok ` + verb + `; fi'"}`
	}
	testutil.WriteFile(t, repo, ".grok/hooks/entire.json", `{"note":"mine","hooks":{
		"Stop":[{"matcher":"","hooks":[`+external("entire", "stop")+`,{"type":"command","command":"make lint","timeout":7}]}],
		"PreToolUse":[{"matcher":"Bash","hooks":[`+external("/opt/homebrew/bin/entire", "pre-tool-use")+`]},{"matcher":"Bash","hooks":[{"type":"command","command":"./guard.sh"}]}],
		"Notification":[{"hooks":[`+external("entire", "notification")+`]}]}}`)

	g := &GrokAgent{}
	if got := g.CheckHookConfig(t.Context()); got != agent.HooksOutdated {
		t.Errorf("CheckHookConfig = %v, want outdated", got)
	}
	if _, err := g.InstallHooks(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if got := g.CheckHookConfig(t.Context()); got != agent.HooksCurrent {
		t.Errorf("after install: CheckHookConfig = %v, want current", got)
	}
	events := readHooks(t, hooksPath(repo))
	if hooks := events["Stop"]; len(hooks) != 2 || hooks[0].Command != "make lint" || hooks[0].Timeout != 7 || hooks[1].Name != "" {
		t.Errorf("Stop = %+v", hooks)
	}
	if hooks := events["PreToolUse"]; len(hooks) != 1 || hooks[0].Command != "./guard.sh" {
		t.Errorf("PreToolUse = %+v", hooks)
	}
	if hooks, ok := events["Notification"]; ok {
		t.Errorf("Notification = %+v, want none", hooks)
	}

	if err := g.UninstallHooks(t.Context()); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, hooksPath(repo))
	if strings.Contains(data, "hooks grok") {
		t.Errorf("Entire's hooks left behind: %s", data)
	}
	for _, mine := range []string{`"note": "mine"`, "make lint", "./guard.sh", `"matcher": "Bash"`} {
		if !strings.Contains(data, mine) {
			t.Errorf("uninstall lost %s: %s", mine, data)
		}
	}
}

func TestInstallHooks_KeepsUnparsableFile(t *testing.T) {
	repo := hookRepo(t)
	const broken = `{"hooks": oops`
	testutil.WriteFile(t, repo, ".grok/hooks/entire.json", broken)
	g := &GrokAgent{}
	if _, err := g.InstallHooks(t.Context(), true); err == nil {
		t.Error("InstallHooks succeeded on a file it cannot read")
	}
	if err := g.UninstallHooks(t.Context()); err == nil {
		t.Error("UninstallHooks succeeded on a file it cannot read")
	}
	if _, err := g.AreHooksInstalled(t.Context()); err == nil {
		t.Error("AreHooksInstalled reported an answer for a file it cannot read")
	}
	if got := readFile(t, hooksPath(repo)); got != broken {
		t.Errorf("file changed to %s", got)
	}
}

// Grok drops a hook that runs out of time without saying so, and gives all but
// its blocking gates 5 seconds, too short for the work a turn end does.
func TestHookTimeout_TurnEnds(t *testing.T) {
	t.Parallel()
	for verb, want := range map[string]int{
		HookNameStop: 0, HookNameSubagentStop: 0, // Grok's own default is 600s
		HookNameStopCancelled: turnEndTimeoutSeconds, HookNameStopFailure: turnEndTimeoutSeconds,
		HookNameSessionStart: hookTimeoutSeconds, HookNamePostToolUse: hookTimeoutSeconds,
	} {
		if got := hookTimeout(verb); got != want {
			t.Errorf("hookTimeout(%s) = %d, want %d", verb, got, want)
		}
	}
}

func TestUserHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "grok")
	t.Setenv("GROK_HOME", home)
	t.Setenv("ENTIRE_CONFIG_DIR", t.TempDir())
	g := &GrokAgent{}
	if _, err := g.EnsureUserHooks(t.Context(), nil); err == nil {
		t.Error("installed user hooks without a Grok home")
	}
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	install, err := g.EnsureUserHooks(t.Context(), nil)
	if err != nil || install.Changed == 0 {
		t.Fatalf("EnsureUserHooks = %+v, %v", install, err)
	}
	for event, hooks := range readHooks(t, filepath.Join(home, "hooks", "entire.json")) {
		if len(hooks) != 1 || !strings.Contains(hooks[0].Command, " hooks grok --scope=user/v1 ") {
			t.Errorf("%s = %+v", event, hooks)
		}
	}
	if report := g.InspectUserHooks(t.Context()); report.State != agent.UserHooksCurrent || report.Version != userHooksVersion {
		t.Errorf("InspectUserHooks = %+v", report)
	}
	if removed, _, err := g.RemoveUserHooks(t.Context()); err != nil || !removed {
		t.Errorf("RemoveUserHooks = %v, %v", removed, err)
	}
	if _, err := os.Lstat(filepath.Join(home, "hooks")); !os.IsNotExist(err) {
		t.Errorf("hooks directory Entire created was left behind: %v", err)
	}
}

// User-level hooks step aside only for project hooks Grok will run.
func TestProjectHooksSupersede(t *testing.T) {
	repo := hookRepo(t)
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	t.Setenv("GROK_FOLDER_TRUST", "")
	g := &GrokAgent{}
	check := func(when string, want bool) {
		t.Helper()
		if got := g.ProjectHooksSupersede(t.Context()); got != want {
			t.Errorf("%s: ProjectHooksSupersede = %v, want %v", when, got, want)
		}
	}
	trust := func(folder, trusted string) {
		t.Helper()
		testutil.WriteFile(t, home, "trusted_folders.toml", "[folders."+strconvQuote(folder)+"]\ntrusted = "+trusted+"\ndecided_at = 1\n")
	}

	trust(resolveLinks(repo), "true")
	check("trusted, no project hooks", false)
	if _, err := g.InstallHooks(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	check("trusted", true)
	trust(resolveLinks(repo), "false")
	check("trust refused", false)
	trust(filepath.Dir(resolveLinks(repo)), "true")
	check("only the parent folder trusted", false)
	testutil.WriteFile(t, home, "config.toml", "[folder_trust]\nenabled = false\n")
	check("folder trust turned off", true)
}

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) } //nolint:errcheck,errchkjson // a string always encodes

func TestHookSessionID(t *testing.T) {
	t.Parallel()
	g := &GrokAgent{}
	if got := g.HookSessionID([]byte(`{"sessionId":"s1","session_id":"s1"}`)); got != "s1" {
		t.Errorf("HookSessionID = %q", got)
	}
	if got := g.HookSessionID([]byte(`{`)); got != "" {
		t.Errorf("HookSessionID of a broken payload = %q", got)
	}
}

// JSON null is an empty config, not a crash.
func TestMergeHooks_NullConfig(t *testing.T) {
	t.Parallel()
	for _, in := range []string{`null`, `{"hooks":null}`} {
		out, installed, err := mergeHooks([]byte(in), projectHookCommand(false))
		if err != nil || installed == 0 || !strings.Contains(string(out), "hooks grok stop") {
			t.Errorf("%s: installed %d, err %v", in, installed, err)
		}
	}
}
