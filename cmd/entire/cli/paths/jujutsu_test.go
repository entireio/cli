package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsJujutsuWorkspace(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  bool
	}{
		{
			name:  "plain directory",
			setup: func(*testing.T, string) {},
			want:  false,
		},
		{
			name: "git repository without jj",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
		{
			// Colocated `jj git init --colocate` and secondary
			// `jj workspace add` checkouts both have a real .jj directory;
			// the secondary one holds a `repo` file rather than a repo/ dir.
			name: "jj workspace with repo file",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(dir, JujutsuDirName), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, JujutsuDirName, "repo"), []byte("../../main/.jj/repo"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
		{
			name: "jj metadata is a file, not a workspace root",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, JujutsuDirName), []byte("not a workspace"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tc.setup(t, dir)
			if got := IsJujutsuWorkspace(dir); got != tc.want {
				t.Errorf("IsJujutsuWorkspace(%q) = %v, want %v", dir, got, tc.want)
			}
		})
	}

	if IsJujutsuWorkspace("") {
		t.Error("IsJujutsuWorkspace(\"\") = true, want false")
	}
}
