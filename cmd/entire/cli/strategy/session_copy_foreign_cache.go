package strategy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
)

// The foreign-turn redaction of a session copy is kept between writes, one
// file per session and repository:
//
//	<data>/personal/foreign/<session key SHA>-<repository hash>.json
//
// Writes of one session run under its session lock, so a file has one
// writer at a time. The file holds redacted lines only, owner-only like the
// rest of the personal store, and goes when the session's targets file does.

// sessionCopyForeignDir holds the kept results inside personalStoreDir.
const sessionCopyForeignDir = "foreign"

// foreignCacheVersion changes when the kept result's meaning does.
const foreignCacheVersion = 1

// foreignCache names where one copy's foreign-turn result is kept. The zero
// value keeps nothing.
type foreignCache struct {
	keySHA, commonDir string
}

// foreignCacheEntry is what redactForeignTurns produced for the first
// SourceBytes bytes of a session (complete lines only).
type foreignCacheEntry struct {
	Version     int    `json:"version"`
	OwnKey      string `json:"own_key"`
	SourceBytes int    `json:"source_bytes"`
	SourceHash  string `json:"source_hash"`
	// Out is the redacted output for those bytes, dropped lines left out.
	Out []byte `json:"out"`
	// Cur is the owner of the last of those lines: the turn a next line
	// without a cwd belongs to.
	Cur string `json:"cur"`
	// Repos are the other repositories those lines ran in, with the rule
	// set each was redacted with.
	Repos map[string]foreignRepo `json:"repos"`
}

// foreignRepo is another repository a copy's lines ran in.
type foreignRepo struct {
	Dir     string `json:"dir"`
	Ruleset string `json:"ruleset"`
}

// foreignCacheName names the file of keySHA's copy into commonDir.
func foreignCacheName(keySHA, commonDir string) string {
	return keySHA + "-" + hashHex([]byte(commonDir))[:16] + ".json"
}

// foreignOwnKey identifies the repository a result was made for: lines of
// its own worktrees are classified against them.
func foreignOwnKey(own []string, ownCommonDir string) string {
	return hashHex([]byte(ownCommonDir + "\x00" + strings.Join(own, "\x00")))
}

func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// load returns the kept result when data still starts with the bytes it was
// made from, for the same repository.
func (c foreignCache) load(data []byte, ownKey string) (foreignCacheEntry, bool) {
	if c.keySHA == "" {
		return foreignCacheEntry{}, false
	}
	root, err := openSessionCopyForeignDir(false)
	if err != nil {
		return foreignCacheEntry{}, false
	}
	defer root.Close()
	raw, err := osroot.ReadFileNoFollow(root, foreignCacheName(c.keySHA, c.commonDir))
	if err != nil {
		return foreignCacheEntry{}, false
	}
	var e foreignCacheEntry
	if json.Unmarshal(raw, &e) != nil || e.Version != foreignCacheVersion || e.OwnKey != ownKey ||
		e.SourceBytes <= 0 || e.SourceBytes > len(data) || data[e.SourceBytes-1] != '\n' ||
		hashHex(data[:e.SourceBytes]) != e.SourceHash || e.Repos == nil {
		return foreignCacheEntry{}, false
	}
	return e, true
}

// store keeps e. Best effort: a result not kept is made again next time.
func (c foreignCache) store(e foreignCacheEntry) {
	if c.keySHA == "" {
		return
	}
	e.Version = foreignCacheVersion
	raw, err := json.Marshal(e)
	if err == nil {
		var root *os.Root
		if root, err = openSessionCopyForeignDir(true); err == nil {
			err = jsonutil.WriteFileAtomicIn(root, foreignCacheName(c.keySHA, c.commonDir), raw, 0o600)
			_ = root.Close()
		}
	}
	if err != nil {
		logging.Debug(logging.WithComponent(context.Background(), "session-copy"),
			"could not keep a session copy's foreign-turn redaction", slog.String("error", err.Error()))
	}
}

// removeForeignCaches removes every kept result of keySHA's copies. Best
// effort.
func removeForeignCaches(keySHA string) {
	root, err := openSessionCopyForeignDir(false)
	if err != nil {
		return
	}
	defer root.Close()
	for _, name := range firstDirNames(root, maxSessionCopyTargetFiles*maxSessionCopyTargets) {
		if strings.HasPrefix(name, keySHA+"-") {
			_ = osroot.RemoveNoSymlinks(root, name) //nolint:errcheck // best effort
		}
	}
}

// openSessionCopyForeignDir opens personal/foreign, creating it (0700) when
// create is set.
func openSessionCopyForeignDir(create bool) (*os.Root, error) {
	root, err := openPersonalStoreDir(create)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if create {
		if err := osroot.MkdirAllNoSymlink(root, sessionCopyForeignDir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", sessionCopyForeignDir, err)
		}
	}
	child, err := osroot.OpenChild(root, sessionCopyForeignDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("open %s: %w", sessionCopyForeignDir, err)
	}
	return child, err //nolint:wrapcheck // fs.ErrNotExist for callers
}
