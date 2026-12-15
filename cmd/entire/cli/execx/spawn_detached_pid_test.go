package execx

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRecordDetachedPID_WritesFileWhenEnvSet(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DetachedPIDDirEnv, dir)

	recordDetachedPID(4242)

	info, err := os.Stat(filepath.Join(dir, "4242"))
	if err != nil {
		t.Fatalf("PID file not written: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("PID file size = %d, want 0", info.Size())
	}
}

func TestRecordDetachedPID_NoopWhenEnvUnset(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv(DetachedPIDDirEnv, "")

	recordDetachedPID(4242)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unexpected files written: %v", entries)
	}
}

// An existing entry is left alone: a reused PID name is a no-op, and a planted
// symlink must not truncate the file it points at.
func TestRecordDetachedPID_LeavesExistingEntryAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DetachedPIDDirEnv, dir)
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "4242")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	recordDetachedPID(4242)

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep" {
		t.Fatalf("symlink target = %q, want it untouched", data)
	}
}
