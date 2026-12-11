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
