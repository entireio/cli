package settings

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/testutil"
)

const remotesWarning = "cannot read this repository's remotes"

// captureDefaultLog routes slog.Default, which logging falls back to when the
// context carries no logger, into a buffer for the rest of the test.
func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// brokenRepo is a repository whose remotes git cannot read.
func brokenRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	testutil.InitRepo(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[[[ not config\n"), 0o644))
	return repo
}

// `entire enable --global --org` run outside a repository has no remotes to
// read, so the org rule must not warn about them; a repository whose remotes
// cannot be read still warns, decided by the root evaluated rather than the
// current directory. Not parallel: uses t.Chdir and slog.SetDefault.
func TestOrgRuleExcludes_WarnsOnlyForARepository(t *testing.T) {
	overlay := &userOverlay{recordOrgsOK: true, recordOrgs: []string{"gh/acme"}}
	for name, tc := range map[string]struct {
		cwd, root func(t *testing.T) string
		warns     bool
	}{
		"outside":                  {cwd: tempDir, root: nil, warns: false},
		"inside, unreadable":       {cwd: brokenRepo, root: nil, warns: true},
		"cwd outside, root broken": {cwd: tempDir, root: brokenRepo, warns: true},
	} {
		t.Run(name, func(t *testing.T) {
			cwd := tc.cwd(t)
			t.Chdir(cwd)
			root := cwd
			if tc.root != nil {
				root = tc.root(t)
			}
			ClearOriginKeyCache()
			logs := captureDefaultLog(t)
			assert.NotEmpty(t, overlay.orgRuleExcludes(t.Context(), root))
			assert.Equal(t, tc.warns, strings.Contains(logs.String(), remotesWarning), logs.String())
		})
	}
}

func tempDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// Git translates its messages; the remotes call pins them to English so a
// localized machine outside a repository still stays quiet. Not parallel:
// uses t.Setenv.
func TestOrgRuleExcludes_NotARepositoryUnderALocale(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script git stub is Unix-only")
	}
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
if [ "$LC_ALL" = "C" ] && [ -z "$LANGUAGE" ]; then
  echo "fatal: not a git repository (or any of the parent directories): .git" >&2
else
  echo "fatal: Kein Git-Repository (oder irgendein Elternverzeichnis): .git" >&2
fi
exit 128
`), 0o755))
	t.Setenv("PATH", bin)
	ClearOriginKeyCache()
	logs := captureDefaultLog(t)
	overlay := &userOverlay{recordOrgsOK: true, recordOrgs: []string{"gh/acme"}}
	assert.NotEmpty(t, overlay.orgRuleExcludes(t.Context(), t.TempDir()))
	assert.NotContains(t, logs.String(), remotesWarning)
}
