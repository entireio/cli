package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// ReadTranscriptFile reads a transcript path while preserving the .entire
// boundary for agents whose stable transcript cache lives there (OpenCode and
// Pi). Agent-owned transcript stores remain explicit external paths and retain
// their existing behavior.
func ReadTranscriptFile(filePath string) ([]byte, error) {
	root, name, err := transcriptRoot(filePath)
	if err != nil {
		return nil, err
	}
	if root == nil {
		//nolint:gosec,wrapcheck // external agent transcript path is the caller's selected input; os error carries op and path
		return os.ReadFile(filePath)
	}
	return entiredir.ReadFile(root, name) //nolint:wrapcheck // preserve os.IsNotExist classification at call sites
}

// transcriptRoot returns the .entire root holding filePath and its name in
// that root, or a nil root for a path outside .entire.
func transcriptRoot(filePath string) (*os.Root, string, error) {
	if _, _, underEntire := entiredir.Split(filePath); !underEntire {
		return nil, "", nil
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve transcript path %s: %w", filePath, err)
	}
	root, name, err := entiredir.OpenPathForRead(abs)
	if err != nil {
		// Unwrapped when the directory is simply absent. OpenPathForRead
		// already returns an *fs.PathError there, and os.IsNotExist — unlike
		// errors.Is — does not unwrap a %w, so adding context here would tell
		// every caller that tests it (opencode PrepareTranscript,
		// pi GetTranscriptPosition) that a missing .entire is a hard failure.
		if os.IsNotExist(err) {
			return nil, "", err //nolint:wrapcheck // see comment: os.IsNotExist does not unwrap
		}
		return nil, "", fmt.Errorf("open %s for transcript %s: %w", paths.EntireDir, filePath, err)
	}
	return root, name, nil
}

// TranscriptHeadSize is how much of a transcript the head readers return. It
// is enough for any TranscriptFormatChecker to judge the format.
const TranscriptHeadSize = 64 << 10

// ReadTranscriptHead reads the first TranscriptHeadSize bytes of a transcript,
// opening it as ReadTranscriptFile does. A missing file satisfies
// os.IsNotExist.
func ReadTranscriptHead(filePath string) ([]byte, error) {
	f, err := openTranscriptFile(filePath)
	if err != nil {
		return nil, err
	}
	return readHead(f)
}

// ReadStoredTranscriptHead is ReadTranscriptHead for Entire's own copy, named
// relative to the .entire root.
func ReadStoredTranscriptHead(root *os.Root, name string) ([]byte, error) {
	f, err := osroot.OpenNoFollow(root, name)
	if err != nil {
		return nil, err //nolint:wrapcheck // preserve os.IsNotExist classification at call sites
	}
	return readHead(f)
}

func readHead(f *os.File) ([]byte, error) {
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, TranscriptHeadSize)) //nolint:wrapcheck // os error carries op and path
}

func openTranscriptFile(filePath string) (*os.File, error) {
	root, name, err := transcriptRoot(filePath)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return os.Open(filePath) //nolint:gosec,wrapcheck // external agent transcript path is the caller's selected input; os error carries op and path
	}
	return osroot.OpenNoFollow(root, name) //nolint:wrapcheck // preserve os.IsNotExist classification at call sites
}

// StatTranscriptFile is the metadata-only counterpart to ReadTranscriptFile.
// Lstat is intentional under .entire: a dangling or redirected transcript link
// is not the cached file whose existence the caller is testing.
func StatTranscriptFile(filePath string) (os.FileInfo, error) {
	if _, _, underEntire := entiredir.Split(filePath); !underEntire {
		//nolint:wrapcheck // external agent transcript path is the caller's selected input; os error carries op and path
		return os.Stat(filePath)
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve transcript path %s: %w", filePath, err)
	}
	root, name, err := entiredir.OpenPathForRead(abs)
	if err != nil {
		// Unwrapped when the directory is simply absent. OpenPathForRead
		// already returns an *fs.PathError there, and os.IsNotExist — unlike
		// errors.Is — does not unwrap a %w, so adding context here would tell
		// every caller that tests it (opencode PrepareTranscript,
		// pi GetTranscriptPosition) that a missing .entire is a hard failure.
		if os.IsNotExist(err) {
			return nil, err //nolint:wrapcheck // see comment: os.IsNotExist does not unwrap
		}
		return nil, fmt.Errorf("open %s for transcript %s: %w", paths.EntireDir, filePath, err)
	}
	info, err := osroot.LstatNoSymlinks(root, name)
	if err != nil {
		return nil, err //nolint:wrapcheck // preserve missing-file classification
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", name, osroot.ErrSymlinkedPath)
	}
	return info, nil
}

// CheckTranscriptReadable reports whether ReadTranscriptFile can be expected
// to succeed, without reading the transcript: an external path is opened and
// closed, so a permission failure is caught as well as a missing file, and a
// directory is rejected. Under .entire it falls back to StatTranscriptFile —
// those caches are Entire's own, written readable.
func CheckTranscriptReadable(filePath string) error {
	if _, _, underEntire := entiredir.Split(filePath); underEntire {
		_, err := StatTranscriptFile(filePath)
		return err
	}
	f, err := os.Open(filePath) //nolint:gosec // external agent transcript path is the caller's selected input
	if err != nil {
		return err //nolint:wrapcheck // os error carries op and path
	}
	info, statErr := f.Stat()
	closeErr := f.Close()
	if statErr != nil {
		return statErr //nolint:wrapcheck // os error carries op and path
	}
	if info.IsDir() {
		return fmt.Errorf("%s: %w", filePath, errTranscriptIsDirectory)
	}
	return closeErr //nolint:wrapcheck // os error carries op and path
}

var errTranscriptIsDirectory = errors.New("transcript path is a directory")
