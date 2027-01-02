//go:build integration

package integration

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

// Devin's cloud fires every hook in the directory its repositories are cloned
// into. The hook has to record the session in each of them that has Entire
// enabled, which takes one process of the real binary per repository.
func TestDevinCloudHook_RecordsInEveryRepositoryBelow(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == windowsGOOS {
		t.Skip("the agent is a shell script")
	}
	const (
		sessionID = "devin-ccf794c6d08d4868afed1de0a458d51e"
		payload   = `{"session_id":"` + sessionID + `","prompt":"hi"}`
	)
	binDir := t.TempDir()
	runLog := filepath.Join(binDir, "ran")
	script := `#!/bin/sh
case "$1" in
  info) echo '{"protocol_version":1,"name":"devin","type":"Devin","description":"d","protected_dirs":[],"hook_names":["user-prompt-submit"],"capabilities":{"hooks":true}}' ;;
  parse-hook)
    echo "$(basename "$PWD") $* $(cat)" >> '` + runLog + `'
    echo '{"type":2,"session_id":"` + sessionID + `","session_ref":"` + filepath.Join(binDir, "transcript.jsonl") + `","prompt":"hi"}' ;;
  *) echo '{}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "entire-agent-devin"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	parent := t.TempDir()
	enabled := map[string]bool{"app": true, "off": false, "web": true, "zoo": true}
	for name, on := range enabled {
		dir := filepath.Join(parent, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		testutil.InitRepo(t, dir)
		testutil.WriteFile(t, dir, "a.txt", "a")
		testutil.GitAdd(t, dir, "a.txt")
		testutil.GitCommit(t, dir, "init")
		settings := `{"enabled":true,"external_agents":true}`
		if !on {
			settings = `{"enabled":false,"external_agents":true}`
		}
		testutil.WriteFile(t, dir, ".entire/settings.local.json", settings)
	}

	cmd := execx.NonInteractive(context.Background(), getTestBinary(), "hooks", "devin", "user-prompt-submit")
	cmd.Dir = parent
	cmd.Env = append(testutil.GitIsolatedEnv(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("hook failed: %v\n%s", err, stderr.String())
	}

	ran, err := os.ReadFile(runLog)
	if err != nil {
		t.Fatalf("the agent did not run: %v\n%s", err, stderr.String())
	}
	for name, on := range enabled {
		want := 0
		if on {
			want = 1
		}
		if got := strings.Count(string(ran), name+" parse-hook --hook user-prompt-submit "+payload+"\n"); got != want {
			t.Errorf("the hook ran %d times in %s, want %d:\n%s", got, name, want, ran)
		}
		_, err := os.Stat(filepath.Join(parent, name, ".git", "entire-sessions", sessionID+".json"))
		if recorded := err == nil; recorded != on {
			t.Errorf("session recorded in %s: %t, want %t\n%s", name, recorded, on, stderr.String())
		}
	}
}
