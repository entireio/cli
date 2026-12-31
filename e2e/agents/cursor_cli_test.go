package agents

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The opt-out is what keeps `cursor-agent` the Cursor CLI on an account Cursor
// is moving to Grok Build; Cursor only checks that the file exists, in the
// "cursor" folder of XDG_CONFIG_HOME.
func TestCursorConfigDir_SeedsGrokSwitchOptOut(t *testing.T) {
	t.Parallel()

	dir, err := cursorConfigDir()
	if err != nil {
		t.Fatalf("cursorConfigDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	data, err := os.ReadFile(filepath.Join(dir, "cursor", "grok-switch-opt-out.json"))
	if err != nil {
		t.Fatalf("opt-out not seeded: %v", err)
	}
	var optOut struct {
		Schema     int    `json:"schema"`
		OptedOutAt string `json:"optedOutAt"`
	}
	if err := json.Unmarshal(data, &optOut); err != nil {
		t.Fatalf("opt-out is not JSON: %v\n%s", err, data)
	}
	if optOut.Schema != 1 || optOut.OptedOutAt == "" {
		t.Errorf("opt-out = %s, want schema 1 and an optedOutAt time", data)
	}
}

// cursorTrustPane is the Cursor CLI's workspace trust dialog, as
// 2026.12.29-c9d2c23 draws it.
const cursorTrustPane = `  ⚠ Workspace Trust Required

  Cursor Agent can execute code and access files in this directory.

  Do you trust the contents of this directory?

    /tmp/e2e-repo-2431192950

  ▶ [a] Trust this workspace
    [q] Quit

  Use arrow keys to navigate, Enter to select, or press the key shown`

// grokTrustPane is what the nightly smoke test captured once Cursor had
// switched the CI account: Grok Build 2.0.31's folder-trust dialog.
const grokTrustPane = `   master /tmp/e2e-repo-2431192950

                  Do you trust the contents of this directory?
                            /tmp/e2e-repo-2431192950

            Grok Build may run or modify contents in this directory,
                             posing security risks.

                         Yes, proceed                 y
                         No, quit                     n

                                                  Grok Build  2.0.31 [unified]`

// cursorGrokTipPane is the Cursor CLI's start screen in an already trusted
// workspace, as 2026.12.29-c9d2c23 draws it on an account offered the switch.
const cursorGrokTipPane = `  Cursor Agent
  v2026.12.29-c9d2c23

  Tip: Cursor CLI is now Grok Build! Run ` + "`cursor-agent update`" + ` to switch.

  → Plan, search, build anything

  Auto Balance                                                  Run Everything
  /tmp/e2e-repo-2522410282 · master`

func TestCursorStartupScreen(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		pane       string
		wantAccept bool
		wantErr    error
	}{
		{name: "cursor trust dialog", pane: cursorTrustPane, wantAccept: true},
		{name: "cursor prompt, already trusted", pane: "  → Plan, search, build anything\n\n  / commands"},
		{name: "cursor prompt with the switch tip", pane: cursorGrokTipPane},
		{name: "grok build trust dialog", pane: grokTrustPane, wantErr: errCursorIsGrokBuild},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			accept, err := cursorStartupScreen(tt.pane)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if accept != tt.wantAccept {
				t.Errorf("acceptTrust = %v, want %v", accept, tt.wantAccept)
			}
		})
	}
}

// Starting Grok Build again cannot help, so the scenario must not be retried.
func TestCursorCLI_GrokBuildIsNotTransient(t *testing.T) {
	t.Parallel()

	if (&CursorCLI{}).IsTransientError(Output{Stdout: grokTrustPane, ExitCode: -1}, errCursorIsGrokBuild) {
		t.Error("errCursorIsGrokBuild is treated as transient")
	}
}
