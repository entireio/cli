package strategy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/validation"
)

// OverlapCheckCacheMaxBytes caps the overlap check cache. It holds other
// people's text, so a tampered file must not feed unbounded text onward. The
// most rows a cache holds (settings.MaxOverlapCheckMaxSessions), each field at
// its rendered length and every rune JSON-escaped, stay well under it.
const OverlapCheckCacheMaxBytes = 256 << 10

// overlapCheckCacheSuffix names the cache beside the session's state. It must
// not end in ".json": the state store reads every "<name>.json" in the
// directory as a session, and would list the cache as one and delete it as
// stale. The "<session-id>." prefix is what session cleanup removes.
const overlapCheckCacheSuffix = ".overlap"

// ErrOverlapCheckCacheTooLarge reports a cache over OverlapCheckCacheMaxBytes.
var ErrOverlapCheckCacheTooLarge = errors.New("overlap check cache is too large")

// StoreOverlapCheckCache writes the overlap check cache for sessionID
// (.git/entire-sessions/<session-id>.overlap), atomically and readable only
// by its owner.
func StoreOverlapCheckCache(ctx context.Context, sessionID string, data []byte) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}
	if len(data) > OverlapCheckCacheMaxBytes {
		return ErrOverlapCheckCacheTooLarge
	}
	root, err := openSessionStateRoot(ctx)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := jsonutil.WriteFileAtomicIn(root, sessionID+overlapCheckCacheSuffix, data, 0o600); err != nil {
		return fmt.Errorf("write overlap check cache: %w", err)
	}
	return nil
}

// LoadOverlapCheckCache reads the overlap check cache for sessionID. found is
// false, with no error, when there is none. A symlink or a file over
// OverlapCheckCacheMaxBytes is refused.
func LoadOverlapCheckCache(ctx context.Context, sessionID string) (data []byte, found bool, err error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return nil, false, fmt.Errorf("invalid session ID: %w", err)
	}
	root, err := openSessionStateRootForRead(ctx)
	if err != nil || root == nil {
		return nil, false, err
	}
	defer root.Close()
	f, err := osroot.OpenNoFollow(root, sessionID+overlapCheckCacheSuffix)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open overlap check cache: %w", err)
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, OverlapCheckCacheMaxBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read overlap check cache: %w", err)
	}
	if len(data) > OverlapCheckCacheMaxBytes {
		return nil, false, ErrOverlapCheckCacheTooLarge
	}
	return data, true, nil
}

// RemoveOverlapCheckCache removes the overlap check cache for sessionID. A
// missing cache is not an error.
func RemoveOverlapCheckCache(ctx context.Context, sessionID string) error {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}
	root, err := openSessionStateRootForRead(ctx)
	if err != nil || root == nil {
		return err
	}
	defer root.Close()
	if err := osroot.RemoveNoSymlinks(root, sessionID+overlapCheckCacheSuffix); err != nil {
		return fmt.Errorf("remove overlap check cache: %w", err)
	}
	return nil
}
