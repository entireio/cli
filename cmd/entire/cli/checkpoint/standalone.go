package checkpoint

import (
	"context"
	"errors"

	"github.com/go-git/go-git/v6"
)

// NewStandaloneRefsStore returns a git-refs checkpoint store over repo for a
// writer that runs outside any CLI checkout, such as a server that writes a
// hosted session's checkpoints into a repository of its own and publishes the
// refs itself.
//
// Unlike Open, it reads no Entire settings and no ENTIRE_CHECKPOINTS_PRIMARY:
// checkpoints always go to per-checkpoint refs
// (refs/entire/checkpoints/<shard>/<id>). Its writes differ from a CLI
// checkout's in three ways:
//
//   - Commits are never signed. Signing would read the settings of whatever
//     repository the process's working directory is in, then the host's global
//     git signing configuration.
//   - Written refs are not added to the push queue. Only the CLI's pre-push
//     reads that queue, and a standalone caller publishes the refs itself.
//   - A write must carry its transcript in WriteOptions.Transcript, redacted
//     by the caller. A write that names WriteOptions.TranscriptPath instead is
//     refused, because that fallback reads a file on this host and applies the
//     working directory's image-drop setting.
//
// Reads are local only: the store has no blob, ref or remote-list fetcher.
func NewStandaloneRefsStore(repo *git.Repository) (PersistentStore, error) {
	if repo == nil {
		return nil, errors.New("standalone checkpoint store requires a repository")
	}
	store := newGitRefsStore(repo)
	store.standalone = true
	return store, nil
}

// errStandaloneTranscriptPath refuses a standalone write that would fall back
// to reading its transcript from a file (see NewStandaloneRefsStore).
var errStandaloneTranscriptPath = errors.New("standalone checkpoint store: pass the redacted transcript in WriteOptions.Transcript, not WriteOptions.TranscriptPath")

// standaloneWriteError reports why a standalone store refuses opts, or nil.
func standaloneWriteError(opts WriteOptions) error {
	if opts.TranscriptPath != "" && opts.Transcript.Len() == 0 {
		return errStandaloneTranscriptPath
	}
	return nil
}

type skipCommitSigningKey struct{}

// withoutCommitSigning marks ctx so SignCommitBestEffort leaves commits
// unsigned without reading settings or git configuration.
func withoutCommitSigning(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipCommitSigningKey{}, true)
}

// commitSigningSkipped reports whether ctx was marked by withoutCommitSigning.
func commitSigningSkipped(ctx context.Context) bool {
	skip, ok := ctx.Value(skipCommitSigningKey{}).(bool)
	return ok && skip
}
