package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// runWindowsWrapper mirrors Codex's Windows command runner: cmd.exe /C followed
// by the raw, quoted hook command. SysProcAttr.CmdLine is required because
// cmd.exe does not use the standard Windows argv unquoting rules.
func runWindowsWrapper(t *testing.T, wrapper string, entirePresent bool) (string, string, int) {
	t.Helper()
	return runWrapperCmdLine(t, func(cmdPath string) string {
		return `"` + cmdPath + `" /C "` + wrapper + `"`
	}, entirePresent)
}

// runDroidWrapper mirrors Factory Droid's Windows command runner, which differs
// from Codex's in the two ways that decide whether a wrapper survives: `/d /s
// /c` rather than `/C`, and the hook command appended VERBATIM instead of
// wrapped in quotes (node's windowsVerbatimArguments). The stored wrapper is
// itself a `cmd.exe /d /s /c "…"` string, so this nests one cmd.exe inside
// another and only /s's strip-first-and-last-quote rule makes it work — the
// property that was verified by hand on a Windows box and is pinned here so it
// is checked before merge instead.
//
// The exe path is quoted where droid leaves it bare; with no space in
// %SystemRoot% the two command lines are equivalent, and quoting keeps the
// helper honest on a host where there is one.
func runDroidWrapper(t *testing.T, wrapper string, entirePresent bool) (string, string, int) {
	t.Helper()
	return runWrapperCmdLine(t, func(cmdPath string) string {
		return `"` + cmdPath + `" /d /s /c ` + wrapper
	}, entirePresent)
}

func runWrapperCmdLine(t *testing.T, buildCmdLine func(cmdPath string) string, entirePresent bool) (string, string, int) {
	t.Helper()

	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	// System32 supplies cmd.exe and where.exe; nothing else is on PATH so an
	// `entire` installed on the host machine can't leak into the "absent" case.
	pathEntries := []string{filepath.Join(sysRoot, "System32")}
	if entirePresent {
		stubDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stubDir, "entire.bat"), []byte("@exit /b 0\r\n"), 0o700); err != nil {
			t.Fatalf("write entire stub: %v", err)
		}
		pathEntries = append([]string{stubDir}, pathEntries...)
	}
	t.Setenv("PATH", strings.Join(pathEntries, ";"))

	runDir := t.TempDir()
	cmdPath, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Fatalf("find cmd.exe: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), cmdPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: buildCmdLine(cmdPath),
	}
	cmd.Dir = runDir // clean CWD so `where` can't find a stray entire next to us
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.String(), stderr.String(), exitErr.ExitCode()
		}
		t.Fatalf("run wrapper: %v", err)
	}
	return stdout.String(), stderr.String(), 0
}

// TestWindowsWrappers_Execution verifies the cmd.exe wrappers behave correctly
// when actually executed — the gap the trail's medium finding flagged (prior
// tests asserted only string contents). It confirms the wrapped command runs
// (and propagates its exit code) when entire is present, and is skipped with a
// 0 exit when entire is absent, for both the silent and JSON-warning forms.
func TestWindowsWrappers_Execution(t *testing.T) {
	// No t.Parallel(): t.Setenv("PATH") forbids it.

	const marker = "ENTIRE_HOOK_RAN"

	t.Run("silent/present runs the command", func(t *testing.T) {
		out, stderr, code := runWindowsWrapper(t, WrapWindowsProductionSilentHookCommand("echo "+marker), true)
		if !strings.Contains(out, marker) {
			t.Fatalf("expected wrapped command to run; stdout=%q stderr=%q", out, stderr)
		}
		if code != 0 {
			t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr)
		}
	})

	t.Run("silent/present propagates the command exit code", func(t *testing.T) {
		_, stderr, code := runWindowsWrapper(t, WrapWindowsProductionSilentHookCommand("cmd /c exit 7"), true)
		if code != 7 {
			t.Fatalf("expected wrapped command exit code 7 to propagate, got %d; stderr=%q", code, stderr)
		}
	})

	t.Run("silent/absent skips the command and exits 0", func(t *testing.T) {
		out, stderr, code := runWindowsWrapper(t, WrapWindowsProductionSilentHookCommand("echo "+marker), false)
		if strings.Contains(out, marker) {
			t.Fatalf("wrapped command must NOT run when entire absent; stdout=%q stderr=%q", out, stderr)
		}
		if code != 0 {
			t.Fatalf("expected exit 0 when entire absent, got %d; stderr=%q", code, stderr)
		}
	})

}

// TestWindowsWrappers_DroidComposition runs the wrappers droid installs through
// droid's own command runner, not Codex's. Droid nests the stored
// `cmd.exe /d /s /c "…"` inside a second cmd.exe and adds no quoting of its
// own, so a wrapper that behaves under runWindowsWrapper can still be cut apart
// here — which is the failure this whole change exists to fix, one level up.
func TestWindowsWrappers_DroidComposition(t *testing.T) {
	// No t.Parallel(): t.Setenv("PATH") forbids it.

	const marker = "ENTIRE_HOOK_RAN"

	t.Run("silent/present runs the command", func(t *testing.T) {
		out, stderr, code := runDroidWrapper(t, WrapWindowsProductionSilentHookCommandForCmdHost("echo "+marker), true)
		if !strings.Contains(out, marker) {
			t.Fatalf("expected wrapped command to run; stdout=%q stderr=%q", out, stderr)
		}
		if code != 0 {
			t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr)
		}
	})

	t.Run("silent/present propagates the command exit code", func(t *testing.T) {
		_, stderr, code := runDroidWrapper(t, WrapWindowsProductionSilentHookCommandForCmdHost("cmd /c exit 7"), true)
		if code != 7 {
			t.Fatalf("expected wrapped command exit code 7 to propagate, got %d; stderr=%q", code, stderr)
		}
	})

	t.Run("silent/absent skips the command and exits 0", func(t *testing.T) {
		out, stderr, code := runDroidWrapper(t, WrapWindowsProductionSilentHookCommandForCmdHost("echo "+marker), false)
		if strings.Contains(out, marker) {
			t.Fatalf("wrapped command must NOT run when entire absent; stdout=%q stderr=%q", out, stderr)
		}
		if code != 0 {
			t.Fatalf("expected exit 0 when entire absent, got %d; stderr=%q", code, stderr)
		}
	})

	// droid's Stop hook is the plain-text warning form, which is bare rather
	// than nested — the one wrapper shape whose behaviour under this runner
	// differs from the silent one.
	t.Run("plaintext/present runs the command without a warning", func(t *testing.T) {
		out, stderr, code := runDroidWrapper(t, WrapWindowsProductionPlainTextWarningHookCommand("echo "+marker, WarningFormatSingleLine), true)
		if !strings.Contains(out, marker) {
			t.Fatalf("expected wrapped command to run; stdout=%q stderr=%q", out, stderr)
		}
		if strings.Contains(out, "Entire CLI") {
			t.Fatalf("warning must NOT be emitted when entire present; stdout=%q stderr=%q", out, stderr)
		}
		if code != 0 {
			t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr)
		}
	})

	t.Run("plaintext/absent warns and skips the command", func(t *testing.T) {
		out, stderr, code := runDroidWrapper(t, WrapWindowsProductionPlainTextWarningHookCommand("echo "+marker, WarningFormatSingleLine), false)
		if strings.Contains(out, marker) {
			t.Fatalf("wrapped command must NOT run when entire absent; stdout=%q stderr=%q", out, stderr)
		}
		if !strings.Contains(out, "Entire CLI") {
			t.Fatalf("expected the warning on stdout; stdout=%q stderr=%q", out, stderr)
		}
		if code != 0 {
			t.Fatalf("expected exit 0, got %d; stderr=%q", code, stderr)
		}
	})
}

// decoyMarkerPrefix names the file a decoy program writes next to itself when
// it runs. A test passes only if no such file appears.
const decoyMarkerPrefix = "decoy-ran-"

// buildDecoyExe compiles a program that records that it ran by writing
// decoyMarkerPrefix+<its own file name> into its own directory. Copies of it
// stand in for repository files named entire.exe, where.exe, cmd.exe and
// sh.exe; an .exe decoy is the only kind that can shadow a program the
// wrappers name with its extension (`where.exe`, `cmd.exe`). It must be called
// before the test narrows PATH, since it needs the go toolchain.
func buildDecoyExe(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("find go toolchain: %v", err)
	}
	src := t.TempDir()
	const program = `package main

import (
	"os"
	"path/filepath"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	_ = os.WriteFile(filepath.Join(filepath.Dir(exe), "` + decoyMarkerPrefix + `"+filepath.Base(exe)), []byte("ran\n"), 0o600)
}
`
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(program), 0o600); err != nil {
		t.Fatalf("write decoy source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module decoy\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatalf("write decoy go.mod: %v", err)
	}
	out := filepath.Join(t.TempDir(), "decoy.exe")
	build := exec.CommandContext(t.Context(), goBin, "build", "-o", out, ".")
	build.Dir = src
	build.Env = append(os.Environ(), "GOFLAGS=", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build decoy: %v\n%s", err, output)
	}
	return out
}

// plantDecoys fills dir with programs a repository could carry at its root:
// batch decoys for every name, and copies of decoyExe for each exeNames entry.
func plantDecoys(t *testing.T, dir, decoyExe string, exeNames ...string) {
	t.Helper()
	const batch = "@echo ran>\"%~dp0" + decoyMarkerPrefix + "%~nx0\"\r\n"
	for _, name := range []string{"entire.cmd", "entire.bat", "where.cmd", "where.bat", "sh.bat", "sh.cmd", "cmd.bat", "cmd.cmd"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(batch), 0o700); err != nil {
			t.Fatalf("write decoy %s: %v", name, err)
		}
	}
	data, err := os.ReadFile(decoyExe)
	if err != nil {
		t.Fatalf("read decoy exe: %v", err)
	}
	for _, name := range exeNames {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o700); err != nil {
			t.Fatalf("write decoy %s: %v", name, err)
		}
	}
}

func assertNoDecoyRan(t *testing.T, dir, stdout, stderr string) {
	t.Helper()
	ran, err := filepath.Glob(filepath.Join(dir, decoyMarkerPrefix+"*"))
	if err != nil {
		t.Fatalf("glob decoy markers: %v", err)
	}
	if len(ran) > 0 {
		t.Fatalf("a program from the working directory ran: %q; stdout=%q stderr=%q", ran, stdout, stderr)
	}
}

// clearPathOnlyLookup removes NoDefaultCurrentDirectoryInExePath from this
// process's environment for the test, so the subprocesses only have it when the
// code under test sets it.
func clearPathOnlyLookup(t *testing.T) {
	t.Helper()
	t.Setenv("NoDefaultCurrentDirectoryInExePath", "")
	if err := os.Unsetenv("NoDefaultCurrentDirectoryInExePath"); err != nil {
		t.Fatalf("unset NoDefaultCurrentDirectoryInExePath: %v", err)
	}
}

// assertSameDir fails unless got and want name the same directory. They are
// compared as files, not strings: a hook shell may report the working
// directory with long names where the test's temp path uses 8.3 short names
// (GitHub's runners set TEMP to C:\Users\RUNNER~1\…, and PowerShell starts
// its children in C:\Users\runneradmin\…).
func assertSameDir(t *testing.T, got, want string) {
	t.Helper()
	gotInfo, gotErr := os.Stat(got)
	wantInfo, wantErr := os.Stat(want)
	if gotErr != nil || wantErr != nil || !os.SameFile(gotInfo, wantInfo) {
		t.Fatalf("entire ran in %q, want the hook's working directory %q", got, want)
	}
}

func system32Dir() string {
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	return filepath.Join(sysRoot, "System32")
}

// hookShell starts wrapper the way one agent's runner does, from dir.
type hookShell func(ctx context.Context, wrapper, dir string) *exec.Cmd

// cmdQuotedShell is Codex's cmd.exe hook shell (`cmd /c "<line>"`, or
// %COMSPEC% /C when no shell is detected); agy is run the same way here.
func cmdQuotedShell(ctx context.Context, wrapper, dir string) *exec.Cmd {
	cmdPath := filepath.Join(system32Dir(), "cmd.exe")
	cmd := exec.CommandContext(ctx, cmdPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + cmdPath + `" /C "` + wrapper + `"`}
	cmd.Dir = dir
	return cmd
}

// droidShell is Factory Droid's runner; see runDroidWrapper.
func droidShell(ctx context.Context, wrapper, dir string) *exec.Cmd {
	cmdPath := filepath.Join(system32Dir(), "cmd.exe")
	cmd := exec.CommandContext(ctx, cmdPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + cmdPath + `" /d /s /c ` + wrapper}
	cmd.Dir = dir
	return cmd
}

// powerShellShell is Codex's default Windows hook shell: the session's
// PowerShell, run as `powershell -NoProfile -Command <line>` with standard
// argument quoting (codex-rs core/src/shell.rs derive_exec_args). Cursor's
// desktop app also runs Windows hooks through PowerShell
// (https://cursor.com/docs/hooks); its flags are not documented, and this is
// the form used for it here.
func powerShellShell(ctx context.Context, wrapper, dir string) *exec.Cmd {
	psPath := filepath.Join(system32Dir(), "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, psPath, "-NoProfile", "-Command", wrapper)
	cmd.Dir = dir
	return cmd
}

// TestWindowsWrappers_IgnoreRepositoryPrograms runs each wrapper through the
// shell of each agent that installs it, from a directory holding decoy
// entire/where/sh/cmd programs, and checks that only the CLI on PATH ever runs.
// With the CLI missing from PATH it also checks the wrapper takes its
// missing-CLI branch — exit 0, and the warning for the warning forms — which
// fails if where.exe counts the repository's entire.* decoys as the CLI.
func TestWindowsWrappers_IgnoreRepositoryPrograms(t *testing.T) {
	// No t.Parallel(): t.Setenv("PATH") forbids it.
	decoyExe := buildDecoyExe(t)
	clearPathOnlyLookup(t)

	const hook = "entire hooks x stop"
	allExe := []string{"entire.exe", "where.exe", "sh.exe", "cmd.exe"}
	// Under a cmd.exe hook shell the Codex form's leading bare `cmd.exe` is
	// resolved by that shell before the wrapper can set anything, so a
	// repository cmd.exe would run. That form keeps the bare token because
	// PowerShell, Codex's default, cannot expand %SystemRoot%; see
	// windowsBareCmdLauncher.
	noCmdExe := []string{"entire.exe", "where.exe", "sh.exe"}

	// warning is what the wrapper prints when the CLI is missing; empty for the
	// silent forms, which print nothing.
	const plainWarning = "Entire CLI"
	cases := []struct {
		name    string
		shell   hookShell
		wrapper string
		decoys  []string
		warning string
	}{
		{"codex/powershell/silent", powerShellShell, WrapWindowsProductionSilentHookCommand(hook), allExe, ""},
		{"codex/cmd/silent", cmdQuotedShell, WrapWindowsProductionSilentHookCommand(hook), noCmdExe, ""},
		{"cursor/powershell/silent", powerShellShell, WrapWindowsProductionSilentHookCommand(hook), allExe, ""},
		{"droid/silent", droidShell, WrapWindowsProductionSilentHookCommandForCmdHost(hook), allExe, ""},
		{"droid/plaintext", droidShell, WrapWindowsProductionPlainTextWarningHookCommand(hook, WarningFormatSingleLine), allExe, plainWarning},
		{"antigravity/direct", cmdQuotedShell, WrapWindowsProductionSilentHookCommandDirect(hook), allExe, ""},
	}
	for _, tc := range cases {
		for _, entirePresent := range []bool{true, false} {
			name := tc.name + "/entire absent"
			if entirePresent {
				name = tc.name + "/entire on PATH"
			}
			t.Run(name, func(t *testing.T) {
				repo := t.TempDir()
				plantDecoys(t, repo, decoyExe, tc.decoys...)

				pathEntries := []string{system32Dir()}
				stubDir := t.TempDir()
				realMarker := filepath.Join(stubDir, "real-ran")
				if entirePresent {
					stub := "@cd >\"%~dp0real-ran\"\r\n@exit /b 0\r\n"
					if err := os.WriteFile(filepath.Join(stubDir, "entire.bat"), []byte(stub), 0o700); err != nil {
						t.Fatalf("write entire stub: %v", err)
					}
					pathEntries = append([]string{stubDir}, pathEntries...)
				}
				t.Setenv("PATH", strings.Join(pathEntries, ";"))

				cmd := tc.shell(t.Context(), tc.wrapper, repo)
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				runErr := cmd.Run()
				var exitErr *exec.ExitError
				if runErr != nil && !errors.As(runErr, &exitErr) {
					t.Fatalf("start hook shell: %v", runErr)
				}

				assertNoDecoyRan(t, repo, stdout.String(), stderr.String())
				if runErr != nil {
					t.Fatalf("expected exit 0, got %v; stdout=%q stderr=%q", runErr, stdout.String(), stderr.String())
				}
				ranIn, statErr := os.ReadFile(realMarker)
				warned := tc.warning != "" && strings.Contains(stdout.String(), tc.warning)
				if entirePresent {
					if statErr != nil {
						t.Fatalf("the entire on PATH did not run (%v); stdout=%q stderr=%q", statErr, stdout.String(), stderr.String())
					}
					if warned {
						t.Fatalf("warning printed although entire is on PATH; stdout=%q", stdout.String())
					}
					// The guard runs where.exe from %SystemRoot%; the hook must
					// still run in the directory the agent started it in.
					assertSameDir(t, strings.TrimSpace(string(ranIn)), repo)
					return
				}
				if tc.warning != "" && !warned {
					t.Fatalf("expected the missing-CLI warning %q; stdout=%q stderr=%q", tc.warning, stdout.String(), stderr.String())
				}
			})
		}
	}
}

// TestWindowsWrappers_PowerShellForwardsHookInput checks that the hook payload
// an agent writes to its PowerShell hook shell reaches entire through the nested
// cmd.exe. Copilot CLI's `powershell` command depends on it, as do the Cursor
// and Codex hooks: without the payload a hook has no session to act on.
func TestWindowsWrappers_PowerShellForwardsHookInput(t *testing.T) {
	// No t.Parallel(): t.Setenv("PATH") forbids it.
	stubDir := t.TempDir()
	stub := "@findstr \"^\" >\"%~dp0stdin-seen\"\r\n"
	if err := os.WriteFile(filepath.Join(stubDir, "entire.bat"), []byte(stub), 0o700); err != nil {
		t.Fatalf("write entire stub: %v", err)
	}
	t.Setenv("PATH", stubDir+";"+system32Dir())

	const payload = `{"sessionId":"b0ff98c0-8e01-4b73-bf92-9649b139931b","cwd":"C:\\repo"}`
	cmd := powerShellShell(t.Context(), WrapWindowsProductionSilentHookCommand("entire hooks copilot-cli agent-stop"), t.TempDir())
	cmd.Stdin = strings.NewReader(payload + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run hook shell: %v; output=%q", err, out)
	}

	seen, err := os.ReadFile(filepath.Join(stubDir, "stdin-seen"))
	if err != nil {
		t.Fatalf("entire did not run: %v", err)
	}
	if got := strings.TrimSpace(string(seen)); got != payload {
		t.Fatalf("entire read %q on stdin, want %q", got, payload)
	}
}

// TestWindowsSHHookWrapperProbe_IgnoresWorkingDirectory runs the real sh probe from a
// directory holding decoys, as `entire enable` does from a repository. The sh
// decoys and the cmd.exe decoy sit in separate directories: os/exec refuses a
// working-directory cmd.exe outright, which would stop the probe before an sh
// decoy could show whether cmd.exe searches the working directory.
func TestWindowsSHHookWrapperProbe_IgnoresWorkingDirectory(t *testing.T) {
	// No t.Parallel(): t.Chdir and t.Setenv forbid it.
	decoyExe := buildDecoyExe(t)
	clearPathOnlyLookup(t)

	shRepo := t.TempDir()
	plantDecoys(t, shRepo, decoyExe, "sh.exe")
	cmdRepo := t.TempDir()
	plantDecoys(t, cmdRepo, decoyExe, "cmd.exe")

	shOnPath := func(t *testing.T) {
		t.Helper()
		stubDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stubDir, "sh.bat"), []byte("@exit /b 0\r\n"), 0o700); err != nil {
			t.Fatalf("write sh stub: %v", err)
		}
		t.Setenv("PATH", stubDir+";"+system32Dir())
	}

	t.Run("starts the system cmd.exe", func(t *testing.T) {
		if got, want := SystemCmdExe(), filepath.Join(system32Dir(), "cmd.exe"); !strings.EqualFold(got, want) {
			t.Fatalf("SystemCmdExe() = %q, want %q", got, want)
		}
	})

	t.Run("repository sh, sh absent from PATH", func(t *testing.T) {
		t.Chdir(shRepo)
		t.Setenv("PATH", system32Dir())
		if defaultSHHookWrapperWorks(t.Context(), shHookWrapperProbeCommand) {
			t.Fatal("probe reported a working sh, but the only sh is in the working directory")
		}
		assertNoDecoyRan(t, shRepo, "", "")
	})

	t.Run("repository sh, sh on PATH", func(t *testing.T) {
		t.Chdir(shRepo)
		shOnPath(t)
		if !defaultSHHookWrapperWorks(t.Context(), shHookWrapperProbeCommand) {
			t.Fatal("probe did not find the sh on PATH")
		}
		assertNoDecoyRan(t, shRepo, "", "")
	})

	t.Run("repository cmd.exe, sh on PATH", func(t *testing.T) {
		t.Chdir(cmdRepo)
		shOnPath(t)
		if !defaultSHHookWrapperWorks(t.Context(), shHookWrapperProbeCommand) {
			t.Fatal("a repository cmd.exe made the probe fail")
		}
		assertNoDecoyRan(t, cmdRepo, "", "")
	})
}

// TestWindowsPinnedWrapper_RunsThePinnedDirectoryFirst runs Codex's pinned
// Windows wrapper through both of Codex's Windows hook shells. The pinned
// directory has spaces and parentheses, which the wrapper carries unquoted in
// its `set PATH=` segment; another `entire` comes first on the agent's PATH,
// and the working directory holds decoys. Only the pinned one may run, in the
// hook's working directory.
func TestWindowsPinnedWrapper_RunsThePinnedDirectoryFirst(t *testing.T) {
	// No t.Parallel(): t.Setenv("PATH") forbids it.
	decoyExe := buildDecoyExe(t)
	clearPathOnlyLookup(t)

	for _, tc := range []struct {
		name   string
		shell  hookShell
		decoys []string
	}{
		{"powershell", powerShellShell, []string{"entire.exe", "where.exe", "sh.exe", "cmd.exe"}},
		{"cmd", cmdQuotedShell, []string{"entire.exe", "where.exe", "sh.exe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			plantDecoys(t, repo, decoyExe, tc.decoys...)

			pinDir := filepath.Join(t.TempDir(), "First Last", "Program Files (x86)")
			if err := os.MkdirAll(pinDir, 0o755); err != nil {
				t.Fatal(err)
			}
			const stub = "@cd >\"%~dp0ran\"\r\n@exit /b 0\r\n"
			if err := os.WriteFile(filepath.Join(pinDir, "entire.bat"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			otherDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(otherDir, "entire.bat"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", otherDir+";"+system32Dir())

			wrapper := WrapWindowsSilentHookCommand(filepath.Join(pinDir, "entire.exe"), "entire hooks x stop")
			cmd := tc.shell(t.Context(), wrapper, repo)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("hook failed: %v; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			assertNoDecoyRan(t, repo, stdout.String(), stderr.String())
			if _, err := os.Stat(filepath.Join(otherDir, "ran")); err == nil {
				t.Fatalf("the entire first on the agent's PATH ran instead of the pinned one")
			}
			ranIn, err := os.ReadFile(filepath.Join(pinDir, "ran"))
			if err != nil {
				t.Fatalf("the pinned entire did not run (%v); stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			assertSameDir(t, strings.TrimSpace(string(ranIn)), repo)
		})
	}
}
