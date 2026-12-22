package jsonutil

import (
	"io/fs"
	"os"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/osroot"
)

// StaleTempAge is how long a CreateTempIn temp must go unmodified before a
// sweep treats it as the residue of an interrupted write.
//
// The modification time is the proof that no writer still owns the file: a
// writer streaming into its temp keeps bumping it, and the step after the last
// write (close, chmod, rename) takes microseconds. A temp untouched for an hour
// therefore belongs to a process that was killed, or failed and could not
// remove it. An hour is far beyond any hook budget and the slowest write of a
// multi-GiB transcript.
//
// The one live writer this can misjudge is a process suspended for over an
// hour mid-write (a stopped job, a host asleep with the hook in flight). Its
// rename then fails and that one write is lost, which no caller depends on:
// the session transcript is copied again at the next turn end, and a lost
// redaction-cache store costs one full redaction. That is why there is no
// ownership lock here, which every writer would have to take.
const StaleTempAge = time.Hour

// IsStaleTemp reports whether info describes a regular file that CreateTempIn
// produced and that has gone unmodified for at least StaleTempAge before now.
func IsStaleTemp(info fs.FileInfo, now time.Time) bool {
	return info.Mode().IsRegular() && IsTempName(info.Name()) && now.Sub(info.ModTime()) >= StaleTempAge
}

// RemoveStaleTemps deletes the stale CreateTempIn temps (see IsStaleTemp)
// directly inside dir, which the caller opened at a trusted directory, and
// reports how many it removed and their total size. Subdirectories, symlinks
// and every name IsTempName does not match are left alone, so a directory's
// real files are never at risk.
//
// An atomic write leaves its temp beside its target, and nothing else ever
// removes one that a killed hook left behind. In .entire/metadata/<session>
// such a temp is a partial copy of a multi-GiB transcript, and a session whose
// Stop hook keeps running out of time leaves one per turn.
//
// Best-effort: a file that cannot be inspected or removed is skipped, and only
// a failure to list dir is returned.
func RemoveStaleTemps(dir *os.Root, now time.Time) (removed int, freed int64, err error) {
	entries, err := osroot.ReadDir(dir, ".")
	if err != nil {
		return 0, 0, err //nolint:wrapcheck // the caller names the directory
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !IsTempName(entry.Name()) {
			continue
		}
		info, statErr := dir.Lstat(entry.Name())
		if statErr != nil || !IsStaleTemp(info, now) {
			continue
		}
		if osroot.Remove(dir, entry.Name()) == nil {
			removed++
			freed += info.Size()
		}
	}
	return removed, freed, nil
}
