package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agentimport"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// importDevinScript is an agent that hands over session s1, or answers with
// $ANSWER. It keeps the request and the folder it was given.
const importDevinScript = `#!/bin/sh
case "$1" in
  info) echo '{"protocol_version":1,"name":"devin","type":"Devin","description":"x","protected_dirs":[],"hook_names":[],"capabilities":{"session_importer":'"${IMPORTER:-true}"'}}' ;;
  chunk-transcript) printf '{"chunks":["%s"]}' "$(base64 | tr -d '\n')" ;;
  import-sessions)
    cat >"$SEEN/request"
    dir=$(sed 's/.*"output_dir":"\([^"]*\)".*/\1/' "$SEEN/request")
    echo "$dir" >"$SEEN/dir"
    [ -z "$ANSWER" ] || { echo "$ANSWER"; exit; }
    printf '{"type":"user","id":"u1","text":"IMPORTED"}\n{"type":"assistant","text":"REPLY"}\n' >"$dir/s1.jsonl"
    echo '{"sessions":[{"session_id":"s1","session_file":"'"$dir"'/s1.jsonl","turns_left_out":1,"turns":[{"id":"u1","line_start":0,"line_end":'"${END:-2}"',"prompt":"IMPORTED"}]}],"left_out":['"$LEFT"']}' ;;
esac
`

func TestImportDevin(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	// Agents found on PATH stay registered, so other tests would see this one.
	const child = "ENTIRE_TEST_IMPORT_DEVIN"
	if os.Getenv(child) == "" {
		for _, importer := range []string{"true", "false", "none"} {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
			cmd.Env = append(os.Environ(), child+"=1", "IMPORTER="+importer)
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "PASS") {
				t.Errorf("session_importer %s: %v\n%s", importer, err, out)
			}
		}
		return
	}
	setupAttachTestRepo(t)
	t.Setenv("ENTIRE_TEST_TTY", "0")
	if err := os.WriteFile(filepath.Join(mustGetwd(t), ".entire", "settings.local.json"), []byte(`{"external_agents":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bin, seen := t.TempDir(), t.TempDir()
	t.Setenv("SEEN", seen)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if os.Getenv("IMPORTER") != "none" {
		if err := os.WriteFile(filepath.Join(bin, "entire-agent-devin"), []byte(importDevinScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		cmd := newImportCmd()
		cmd.SetArgs(append([]string{"devin"}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.Execute()
		if dir, readErr := os.ReadFile(filepath.Join(seen, "dir")); readErr == nil {
			if _, statErr := os.Stat(strings.TrimSpace(string(dir))); !os.IsNotExist(statErr) {
				t.Errorf("%v: the transcripts are still in %s", args, dir)
			}
		}
		return out.String(), err
	}
	want := func(step, out string, err error, wantErr string, texts ...string) {
		t.Helper()
		if (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%s: err = %v, want %q\n%s", step, err, wantErr, out)
		}
		for _, text := range texts {
			if !strings.Contains(out, text) {
				t.Errorf("%s: %q is missing:\n%s", step, text, out)
			}
		}
	}

	switch os.Getenv("IMPORTER") {
	case "none":
		out, err := run()
		want("no agent", out, err, "install entire-agent-devin")
		return
	case "false":
		out, err := run()
		want("older agent", out, err, "cannot import sessions; update it")
		return
	}

	t.Setenv("LEFT", `{"session_id":"s2","reason":"belongs to\u001b[31m another folder"},{"session_id":"s3","reason":"belongs to\u001b[31m another folder"}`)
	out, err := run("--dry-run")
	want("dry run", out, err, "", "Would import 1 turn(s) from 1 session(s)", "Left out 1 turn that", "Left out 2 sessions: the session belongs to another folder.", "--session <id>")
	data, err := os.ReadFile(filepath.Join(seen, "request"))
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Since time.Time `json:"since"`
	}
	if err := json.Unmarshal(data, &request); err != nil || time.Since(request.Since).Round(48*time.Hour) != agentimport.LookbackDays*24*time.Hour {
		t.Errorf("since = %v, %v", request.Since, err)
	}
	if strings.Contains(out, "git push") {
		t.Errorf("a dry run says where checkpoints go:\n%s", out)
	}
	out, err = run("--dry-run", "--session", "s1,s2")
	want("named dry run", out, err, "not every named session", "Would import 1 turn(s)", "Session s2 is not imported: the session belongs to another folder.")
	if strings.Contains(out, unreportedSessionWarning) {
		t.Errorf("a dry run asks:\n%s", out)
	}

	out, err = run("--session", "s1,s2")
	want("no consent", out, err, "needs the user's confirmation", "Session s2 is not imported", unreportedSessionWarning, "until the repository has a remote", "Nothing was changed")
	for _, empty := range [][]string{{"--session", ""}, {"--session="}, {"--session", "s1,"}} {
		out, err = run(empty...)
		want("empty name", out, err, "needs the ID of a session")
	}
	if request, readErr := os.ReadFile(filepath.Join(seen, "request")); readErr != nil || !strings.Contains(string(request), `"session_ids":["s1","s2"]`) {
		t.Errorf("request = %s, %v", request, readErr)
	}

	t.Setenv("END", "3")
	out, err = run()
	if err == nil && !strings.Contains(out, "Imported 0 turn(s)") {
		t.Errorf("a turn past the end of the file was imported:\n%s", out)
	}
	t.Setenv("END", "2")

	out, err = run("--session", "s1,s2", "--force")
	want("consent", out, err, "not every named session", "Imported 1 turn(s)")
	t.Setenv("LEFT", "")
	out, err = run()
	want("again", out, err, "", "Imported 0 turn(s) from 1 session(s) (1 already imported)")
	testutil.RunGit(t, mustGetwd(t), "remote", "add", "origin", "https://user:PASSWORD@github.com/acme/app.git")
	out, err = run()
	want("with a remote", out, err, "", "Your next git push sends the checkpoints to origin (https://github.com/acme/app.git)")

	t.Setenv("ANSWER", `{"sessions":[],"left_out":[{"session_id":"s9","reason":"is not on this machine"}]}`)
	out, err = run("--session", "s9", "--force")
	want("missing session", out, err, "no session was imported", "Session s9 is not imported: the session is not on this machine.")
}

// The transcripts are removed also when nobody reads the output any more.
func TestImportDevin_OutputClosed(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil || runtime.GOOS == "windows" {
		t.Skip("needs sh and SIGPIPE")
	}
	const child = "ENTIRE_TEST_IMPORT_CLOSED"
	if bin := os.Getenv(child); bin != "" {
		setupAttachTestRepo(t)
		testutil.WriteFile(t, mustGetwd(t), ".entire/settings.local.json", `{"external_agents":true}`)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmd := newImportCmd()
		cmd.SetArgs([]string{"devin"})
		cmd.SetOut(os.Stdout)
		cmd.SetErr(os.Stdout)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		testutil.WriteFile(t, os.Getenv("SEEN"), "finished", "")
		return
	}
	bin, seen, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "entire-agent-devin"), []byte(importDevinScript), 0o755); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	defer writer.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), child+"="+bin, "SEEN="+seen, "TMPDIR="+tmp)
	cmd.Stdout = writer
	_ = cmd.Run() //nolint:errcheck // the test binary cannot print its own result
	for _, name := range []string{"dir", "finished"} {
		if _, err := os.Stat(filepath.Join(seen, name)); err != nil {
			t.Errorf("the import did not get as far as %q: %v", name, err)
		}
	}
	if left, err := filepath.Glob(filepath.Join(tmp, "entire-import-*")); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

func TestCheckpointDestination(t *testing.T) {
	const origin = "https://user:PASSWORD@github.com/acme/app.git"
	for name, tc := range map[string]struct {
		settings string
		manual   bool
		want     string
	}{
		"origin":          {`{"enabled":true}`, false, "sends the checkpoints to origin (https://github.com/acme/app.git)"},
		"turned off":      {`{"enabled":true,"strategy_options":{"push_sessions":false}}`, false, "pushing sessions is turned off"},
		"separate remote": {`{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"acme/checkpoints"}}}`, false, "github.com/acme/checkpoints"},
		"held":            {`{"enabled":true}`, true, "until you upload them with 'entire checkpoint push'"},
	} {
		t.Run(name, func(t *testing.T) {
			setupAttachTestRepo(t)
			writeAttachTestSettings(t, tc.settings)
			testutil.RunGit(t, mustGetwd(t), "remote", "add", "origin", origin)
			if tc.manual {
				t.Setenv("ENTIRE_CHECKPOINTS_PRIMARY", "git-refs")
				if err := settings.SaveCheckpointPushPolicy(t.Context(), settings.CheckpointPushPolicyManual); err != nil {
					t.Fatal(err)
				}
			}
			if got := checkpointDestination(t.Context()); !strings.Contains(got, tc.want) || strings.Contains(got, "PASSWORD") {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCloudImportWarning_NobodyNamed(t *testing.T) {
	setupAttachTestRepo(t)
	resp := &agent.ImportSessionsResponse{Sessions: make([]agent.ImportedSession, 1)}
	if got := strings.Join(cloudImportWarning(t.Context(), resp), "\n"); !strings.Contains(got, "at least 1 person.") || !strings.Contains(got, "sessions of this repository.") {
		t.Error(got)
	}
}

// The name comes from the repository's origin, which can have any characters.
func TestCloudRepository_CannotControlTheTerminal(t *testing.T) {
	t.Parallel()
	if got := cloudRepository(&agent.ImportSessionsResponse{Repository: "acme/\x1b[31mapp"}); strings.Contains(got, "\x1b") || !strings.Contains(got, "acme/") {
		t.Errorf("cloudRepository = %q", got)
	}
}

const importDevinCloudScript = `#!/bin/sh
echo "$1 key=$DEVIN_API_KEY org=$DEVIN_ORG_ID" >>"$SEEN/env"
case "$1" in
  info) echo '{"protocol_version":1,"name":"devin","type":"Devin","description":"x","protected_dirs":[],"hook_names":[],"capabilities":{"session_importer":true,"cloud_session_importer":'"$CLOUD"'}}' ;;
  chunk-transcript) printf '{"chunks":["%s"]}' "$(base64 | tr -d '\n')" ;;
  import-sessions)
    cat >"$SEEN/request"
    dir=$(sed 's/.*"output_dir":"\([^"]*\)".*/\1/' "$SEEN/request")
    echo "$dir" >"$SEEN/dir"
    [ -z "$FAIL" ] || { echo partial >"$dir/x"; echo "refused" >&2; exit 1; }
    if ! grep -q session_ids "$SEEN/request"; then
      cat <<'EOF'
{"sessions":[],"left_out":[{"session_id":"devin-z","reason":"is still running"}],"available":[{"session_id":"devin-a","title":"Fix\u001b[31m it\nnow","updated_at":"2026-12-27T01:11:56Z"}],"repository":"acme/app"}
EOF
      exit
    fi
    printf '{"type":"user","id":"u1","text":"ASK %s"}\n{"type":"assistant","text":"REPLY %s"}\n' "$TOKEN" "$TOKEN" >"$dir/devin-a.jsonl"
    echo '{"sessions":[{"session_id":"devin-a","session_file":"'"$dir"'/devin-a.jsonl","turns":[{"id":"u1","line_start":0,"line_end":2,"prompt":"ASK '"$TOKEN"'"}]}],"left_out":[],"people":2,"repository":"acme/app"}' ;;
esac
`

func TestImportDevin_Cloud(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	const child, key = "ENTIRE_TEST_IMPORT_CLOUD", "cog_TESTKEY"
	if os.Getenv(child) == "" {
		for _, cloud := range []string{"true", "false"} {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
			cmd.Env = append(os.Environ(), child+"=1", "CLOUD="+cloud)
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "PASS") {
				t.Errorf("cloud_session_importer %s: %v\n%s", cloud, err, out)
			}
		}
		return
	}
	importLoggedIn = func() bool { return false } // in the child process only
	setupAttachTestRepo(t)
	t.Setenv("ENTIRE_TEST_TTY", "0")
	repo, bin, seen := mustGetwd(t), t.TempDir(), t.TempDir()
	write := func(path, content string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(seen, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write(filepath.Join(repo, ".entire", "settings.local.json"), `{"external_agents":true}`, 0o600)
	write(filepath.Join(bin, "entire-agent-devin"), importDevinCloudScript, 0o755)
	// Git runs this hook when the import writes a checkpoint.
	write(filepath.Join(repo, ".git", "hooks", "reference-transaction"), "#!/bin/sh\necho \"hook key=$DEVIN_API_KEY\" >>\"$SEEN/env\"\n", 0o755)
	testutil.RunGit(t, repo, "remote", "add", "origin", "https://user:PASSWORD@github.com/acme/app.git")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(bin, "git"), "#!/bin/sh\necho \"git key=$DEVIN_API_KEY\" >>\"$SEEN/env\"\nexec '"+git+"' \"$@\"\n", 0o755)
	t.Setenv("SEEN", seen)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	token := "ghp_" + strings.Repeat("aB3dE6gH9", 4)
	t.Setenv("TOKEN", token)
	run := func(args ...string) (string, error) {
		t.Setenv("DEVIN_API_KEY", key)
		t.Setenv("DEVIN_ORG_ID", "org-1")
		cmd := NewRootCmd() // with what runs before every command
		cmd.SetArgs(append([]string{"import", "devin", "--cloud"}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.Execute()
		if strings.Contains(out.String(), key) || strings.Contains(out.String(), "PASSWORD") {
			t.Errorf("a secret is in the output:\n%s", out.String())
		}
		if os.Getenv("CLOUD") == "true" {
			if _, statErr := os.Stat(strings.TrimSpace(read("dir"))); !os.IsNotExist(statErr) {
				t.Errorf("%v: the transcripts are still there", args)
			}
			if strings.Contains(read("request"), key) {
				t.Error("the key is in the request")
			}
		}
		return out.String(), err
	}
	stored := func() string {
		return testutil.RunGit(t, repo, "for-each-ref", "--format=%(refname) %(objectname)")
	}
	want := func(out string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if !strings.Contains(out, text) {
				t.Errorf("%q is missing:\n%s", text, out)
			}
		}
	}

	if os.Getenv("CLOUD") == "false" {
		if _, err := run(); err == nil || !strings.Contains(err.Error(), "cannot import cloud sessions; update it") {
			t.Errorf("err = %v", err)
		}
		if strings.Contains(read("env"), "import-sessions") {
			t.Error("an agent that does not know cloud sessions was asked for them")
		}
		return
	}

	before := stored()
	out, err := run()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want(out, "1 session of acme/app in the cloud", cloudSavedTwice, "  devin-a  2026-12-27  Fix it now\n", "Left out 1 session: the session is still running.", "Nothing was imported")
	want(read("request"), `"cloud":true`)

	out, err = run("--session", "devin-a")
	if err == nil {
		t.Errorf("imported without agreement:\n%s", out)
	}
	want(out, "1 session from the cloud", "at least 2 different people", "sessions of acme/app. The answer does not say on which Git host", cloudSavedTwice, "other repositories", "origin (https://github.com/acme/app.git)", "Nothing was changed")

	t.Setenv("FAIL", "1")
	if out, err := run("--session", "devin-a", "--force"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("err = %v\n%s", err, out)
	}
	t.Setenv("FAIL", "")
	if after := stored(); after != before {
		t.Errorf("something was stored:\n%s", after)
	}

	out, err = run("--session", "devin-a", "--force")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want(out, "Imported 1 turn(s)", "Git pushes are separate from the dashboard.\nYour next git push sends")
	var content strings.Builder
	for _, ref := range strings.Fields(testutil.RunGit(t, repo, "for-each-ref", "--format=%(refname)")) {
		for _, file := range strings.Fields(testutil.RunGit(t, repo, "ls-tree", "-r", "--name-only", ref)) {
			content.WriteString(testutil.RunGit(t, repo, "show", ref+":"+file))
		}
	}
	want(content.String(), "REPLY")
	if strings.Contains(content.String(), token) || strings.Contains(content.String(), key) {
		t.Error("a secret was stored")
	}
	for _, line := range strings.Split(strings.TrimSpace(read("env")), "\n") {
		if got := strings.Contains(line, "key="+key); got != strings.HasPrefix(line, "import-sessions ") {
			t.Errorf("who has the key: %s", line)
		}
	}
	want(read("env"), "hook key=\n", "git key=\n", "info key= ")
}
