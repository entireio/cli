package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// MatchJSONLHistory consumes the stored records from the replacement in order.
// Returning the unused suffix lets a store check one chunk at a time without
// matching a repeated message twice. Compare stored bytes, before reinjecting
// assets. Neither transcript belongs in the error returned to the hook.
func MatchJSONLHistory(stored, replacement []byte) ([]byte, error) {
	// The usual case is an exact append. A chunk may end without a newline,
	// so require a record boundary even when its bytes match.
	if rest, ok := bytes.CutPrefix(replacement, stored); ok &&
		(len(rest) == 0 || len(stored) == 0 || stored[len(stored)-1] == '\n' || rest[0] == '\n') {
		return bytes.TrimPrefix(rest, []byte("\n")), nil
	}

	// Allow inserted records, blank lines and changes of line ending.
	for line := range bytes.Lines(stored) {
		record := bytes.TrimSpace(line)
		if len(record) == 0 {
			continue
		}
		// A mid-write snapshot can end inside an object. Only allow that
		// fragment to grow, never an already complete record.
		partial := line[len(line)-1] != '\n' && !json.Valid(record)
		for {
			if len(replacement) == 0 {
				return nil, errors.New("replacement transcript is missing previously captured JSONL records")
			}
			var next []byte
			next, replacement, _ = bytes.Cut(replacement, []byte("\n"))
			next = bytes.TrimSpace(next)
			if bytes.Equal(record, next) || (partial && bytes.HasPrefix(next, record) && json.Valid(next)) {
				break
			}
		}
	}
	return replacement, nil
}

func (s *treeWriter) verifyBackfill(ctx context.Context, opts UpdateOptions, existing *object.Tree, folder string, meta *Metadata, fetch BlobFetchFunc) error {
	if !opts.RequireJSONLHistory {
		return nil
	}
	if meta == nil || meta.SessionID != opts.SessionID {
		return errors.New("cannot verify transcript history for unmatched session")
	}
	tree, err := NewFetchingTree(ctx, existing, s.repo.Storer, fetch).Tree(folder)
	if err != nil {
		return err
	}
	return checkTranscriptHistory(ctx, tree, opts.Transcript.Bytes())
}

// checkTranscriptHistory runs inside the ref update, against the same session
// tree that will be replaced. Unlike a best-effort display read, it must never
// skip an unreadable chunk or silently accept a gap in the numbering.
func checkTranscriptHistory(ctx context.Context, tree *FetchingTree, replacement []byte) error {
	var names []string
	var legacy bool
	for _, entry := range tree.RawEntries() {
		if agent.ParseChunkIndex(entry.Name, paths.TranscriptFileName) >= 0 {
			names = append(names, entry.Name)
		}
		legacy = legacy || entry.Name == paths.TranscriptFileNameLegacy
	}
	if len(names) == 0 && legacy {
		names = append(names, paths.TranscriptFileNameLegacy)
	}
	for i, name := range agent.SortChunkFiles(names, paths.TranscriptFileName) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("verify transcript chunk %d: %w", i, err)
		}
		if name != paths.TranscriptFileNameLegacy && name != agent.ChunkFileName(paths.TranscriptFileName, i) {
			return fmt.Errorf("cannot verify transcript history at chunk %d", i)
		}
		file, err := tree.File(name)
		if err != nil {
			return fmt.Errorf("open provisional transcript chunk %d: %w", i, err)
		}
		chunk, err := readTranscriptFile(file)
		if err != nil {
			return err
		}
		replacement, err = MatchJSONLHistory(chunk, replacement)
		if err != nil {
			return err
		}
	}
	return nil
}
