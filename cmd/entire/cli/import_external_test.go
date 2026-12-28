package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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

	t.Setenv("LEFT", `{"session_id":"s2","reason":"belongs to another folder"},{"session_id":"s3","reason":"belongs to another folder"}`)
	out, err := run("--dry-run")
	want("dry run", out, err, "", "Would import 1 turn(s) from 1 session(s)", "Left out 1 turn that", "Left out 2 sessions: the session belongs to another folder.", "--session <id>")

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
