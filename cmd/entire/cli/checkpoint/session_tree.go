package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
	"github.com/entireio/cli/redact"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// Session refs: the personal store's record of a session started outside any
// repository, one ref per session at refs/entire/sessions/<YYYYMM>/<hash>.
// <hash> is sha256 of the session ID, so the ID never appears in a ref name;
// <YYYYMM> is the month the session started, so a reader can list one month
// by prefix. The tree is this package's own, not a checkpoint's:
//
//	metadata.json              SessionRefMetadata
//	prompt.txt                 the session's prompts, redacted
//	transcript/NNNNNN.jsonl    the redacted transcript, in order
//
// Each write appends the lines added since the last one as a new chunk while
// the stored prefix still matches; a changed prefix, a new redaction rule set
// or more than maxSessionChunks chunks rewrites them all. Each commit's parent
// is the previous tip, so the ref only fast-forwards.

// SessionRefPrefix is the namespace of session refs.
const SessionRefPrefix = "refs/entire/sessions/"

const (
	sessionMetadataFile  = "metadata.json"
	sessionPromptFile    = "prompt.txt"
	sessionTranscriptDir = "transcript"
	// maxSessionChunkBytes bounds a chunk a full rewrite writes; a single
	// longer line is a chunk of its own.
	maxSessionChunkBytes = 16 << 20
)

// maxSessionChunks is the most chunks a session ref holds before the next
// write merges them. A variable so a test can lower it; production never
// assigns to it.
var maxSessionChunks = 256

// SessionRefMetadata is a session ref's metadata.json.
type SessionRefMetadata struct {
	SessionID  string            `json:"session_id"`
	Agent      types.AgentType   `json:"agent,omitempty"`
	StartedAt  time.Time         `json:"started_at"`
	UpdatedAt  time.Time         `json:"updated_at"`
	Turns      int               `json:"turns"`
	TokenUsage *types.TokenUsage `json:"token_usage,omitempty"`
	Ended      bool              `json:"ended,omitempty"`
	CLIVersion string            `json:"cli_version"`
	// RedactionRuleset identifies the rules the stored transcript was
	// redacted with; a different one rewrites it.
	RedactionRuleset string `json:"redaction_ruleset"`
	// PrefixSHA256 and Lines describe the redacted transcript stored so far.
	PrefixSHA256 string `json:"prefix_sha256"`
	Lines        int    `json:"lines"`
}

// SessionRefContent is one write of a session ref. Prompt and Transcript are
// already redacted.
type SessionRefContent struct {
	SessionID  string
	Agent      types.AgentType
	StartedAt  time.Time
	Turns      int
	TokenUsage *types.TokenUsage
	Ended      bool
	Prompt     string
	Transcript redact.RedactedBytes
	// Ruleset defaults to the configured redaction rules' fingerprint.
	Ruleset string
	// Now is the write time; zero means time.Now.
	Now time.Time
}

// SessionRefMonth formats t as a session ref's month component.
func SessionRefMonth(t time.Time) string {
	return t.UTC().Format("200601")
}

// sessionRefHash is a session ref's leaf: lowercase hex sha256 of the ID.
func sessionRefHash(sessionID string) string {
	return hashBytes([]byte(sessionID))
}

// SessionRefName is the ref of sessionID, started at startedAt.
func SessionRefName(sessionID string, startedAt time.Time) (plumbing.ReferenceName, error) {
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return "", err //nolint:wrapcheck // names the session ID
	}
	return plumbing.ReferenceName(SessionRefPrefix + SessionRefMonth(startedAt) + "/" + sessionRefHash(sessionID)), nil
}

// ResolveSessionRef returns the ref sessionID already has in the store at
// repoPath, under any month, or else its ref for startedAt. So a resumed
// session, or one that runs past a month boundary, keeps one ref.
func ResolveSessionRef(ctx context.Context, repoPath, sessionID string, startedAt time.Time) (plumbing.ReferenceName, error) {
	want, err := SessionRefName(sessionID, startedAt)
	if err != nil {
		return "", err
	}
	refs, err := gitrepo.ListRefs(ctx, repoPath, SessionRefPrefix+"*/"+sessionRefHash(sessionID))
	if err != nil {
		return "", fmt.Errorf("look up the session ref: %w", err)
	}
	var found plumbing.ReferenceName
	for name := range refs {
		if found == "" || name < found {
			found = name
		}
	}
	if found != "" {
		return found, nil
	}
	return want, nil
}

// WriteSessionRef writes c to ref in repo and reports whether it committed:
// an unchanged tree commits nothing. It updates the ref as checkpoint refs
// are updated (updatePersistentRef): under the ref's writer lock, rebuilding
// from the tip it finds after a lost compare-and-swap.
func WriteSessionRef(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName, c SessionRefContent) (bool, error) {
	if err := validation.ValidateSessionID(c.SessionID); err != nil {
		return false, err //nolint:wrapcheck // names the session ID
	}
	if len(c.Transcript.Bytes()) == 0 {
		return false, errors.New("empty transcript")
	}
	var wrote bool
	err := updatePersistentRef(ctx, repo, ref, func() (plumbing.Hash, plumbing.Hash, error) {
		commit, tip, err := buildSessionCommit(ctx, repo, ref, c)
		wrote = commit != tip
		return commit, tip, err
	})
	if err != nil {
		return false, err
	}
	return wrote, nil
}

// buildSessionCommit builds c's commit on ref's current tip and returns it
// with that tip; the tip itself when the tree would not change.
func buildSessionCommit(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName, c SessionRefContent) (commit, parent plumbing.Hash, err error) {
	data := c.Transcript.Bytes()
	ruleset := c.Ruleset
	if ruleset == "" {
		ruleset = redactionFingerprint()
	}
	tip, err := readSessionTip(repo, ref)
	if err != nil {
		return plumbing.ZeroHash, plumbing.ZeroHash, err
	}
	chunks, err := sessionChunks(repo, tip, data, ruleset)
	if err != nil {
		return plumbing.ZeroHash, plumbing.ZeroHash, err
	}
	// The first write's start time stays: a resume recorded after its
	// pointer was collected starts again.
	started := c.StartedAt
	if !tip.meta.StartedAt.IsZero() {
		started = tip.meta.StartedAt
	}
	meta := SessionRefMetadata{
		SessionID: c.SessionID, Agent: c.Agent, StartedAt: started.UTC(), UpdatedAt: tip.meta.UpdatedAt,
		Turns: c.Turns, TokenUsage: c.TokenUsage, Ended: c.Ended, CLIVersion: versioninfo.Version,
		RedactionRuleset: ruleset, PrefixSHA256: hashBytes(data), Lines: countLines(data),
	}
	tree, err := buildSessionTree(ctx, repo, meta, c.Prompt, chunks)
	if err != nil {
		return plumbing.ZeroHash, plumbing.ZeroHash, err
	}
	if !tip.commit.IsZero() && tree == tip.tree {
		return tip.commit, tip.commit, nil
	}
	meta.UpdatedAt = c.Now
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = time.Now()
	}
	meta.UpdatedAt = meta.UpdatedAt.UTC()
	if tree, err = buildSessionTree(ctx, repo, meta, c.Prompt, chunks); err != nil {
		return plumbing.ZeroHash, plumbing.ZeroHash, err
	}
	name, email := GetGitAuthorFromRepo(repo)
	commit, err = CreateCommit(ctx, repo, tree, tip.commit, "Session "+c.SessionID+"\n", name, email)
	return commit, tip.commit, err
}

// sessionTip is a session ref's current state; zero when it has none.
type sessionTip struct {
	commit, tree plumbing.Hash
	meta         SessionRefMetadata
	chunks       []object.TreeEntry
}

func readSessionTip(repo *git.Repository, ref plumbing.ReferenceName) (sessionTip, error) {
	r, err := repo.Reference(ref, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return sessionTip{}, nil
	}
	if err != nil {
		return sessionTip{}, fmt.Errorf("read %s: %w", ref, err)
	}
	commit, err := repo.CommitObject(r.Hash())
	if err != nil {
		return sessionTip{}, fmt.Errorf("read %s: %w", ref, err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return sessionTip{}, fmt.Errorf("read %s's tree: %w", ref, err)
	}
	tip := sessionTip{commit: commit.Hash, tree: tree.Hash}
	// An unreadable metadata.json or transcript leaves the tip's history in
	// place and rewrites its content: the next commit still fast-forwards.
	if f, err := tree.File(sessionMetadataFile); err == nil {
		if raw, err := f.Contents(); err == nil {
			_ = json.Unmarshal([]byte(raw), &tip.meta) //nolint:errcheck // a zero metadata rewrites
		}
	}
	if sub, err := tree.Tree(sessionTranscriptDir); err == nil {
		tip.chunks = sub.Entries
	}
	return tip, nil
}

// sessionChunks returns the transcript chunks for data: tip's chunks plus one
// of the lines added since, when tip's stored prefix still matches under the
// same rules and below the chunk cap; otherwise data rechunked whole.
func sessionChunks(repo *git.Repository, tip sessionTip, data []byte, ruleset string) ([]object.TreeEntry, error) {
	if end, ok := prefixEnd(data, tip.meta.Lines); ok && len(tip.chunks) > 0 && len(tip.chunks) < maxSessionChunks &&
		tip.meta.RedactionRuleset == ruleset && hashBytes(data[:end]) == tip.meta.PrefixSHA256 {
		chunks := tip.chunks
		if end < len(data) {
			entry, err := chunkEntry(repo, len(chunks), data[end:])
			if err != nil {
				return nil, err
			}
			chunks = append(chunks[:len(chunks):len(chunks)], entry)
		}
		return chunks, nil
	}
	var chunks []object.TreeEntry
	for i, part := range splitSessionChunks(data, maxSessionChunkBytes) {
		entry, err := chunkEntry(repo, i, part)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, entry)
	}
	return chunks, nil
}

func chunkEntry(repo *git.Repository, index int, data []byte) (object.TreeEntry, error) {
	hash, err := CreateBlobFromContent(repo, data)
	if err != nil {
		return object.TreeEntry{}, err
	}
	return object.TreeEntry{Name: fmt.Sprintf("%06d.jsonl", index), Mode: filemode.Regular, Hash: hash}, nil
}

func buildSessionTree(ctx context.Context, repo *git.Repository, meta SessionRefMetadata, prompt string, chunks []object.TreeEntry) (plumbing.Hash, error) {
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("encode session metadata: %w", err)
	}
	entries := make(map[string]object.TreeEntry, len(chunks)+2)
	for name, content := range map[string][]byte{sessionMetadataFile: metaJSON, sessionPromptFile: []byte(prompt)} {
		hash, err := CreateBlobFromContent(repo, content)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries[name] = object.TreeEntry{Mode: filemode.Regular, Hash: hash}
	}
	for _, e := range chunks {
		entries[sessionTranscriptDir+"/"+e.Name] = e
	}
	return BuildTreeFromEntries(ctx, repo, entries)
}

// countLines counts data's lines; a last line without a newline counts.
func countLines(data []byte) int {
	n := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// prefixEnd is the offset just past data's first n lines, and whether data
// has that many.
func prefixEnd(data []byte, n int) (int, bool) {
	end := 0
	for range n {
		if end >= len(data) {
			return 0, false
		}
		i := bytes.IndexByte(data[end:], '\n')
		if i < 0 {
			end = len(data)
			continue
		}
		end += i + 1
	}
	return end, true
}

// splitSessionChunks splits data at line ends into chunks of at most maxBytes;
// a longer line is a chunk of its own.
func splitSessionChunks(data []byte, maxBytes int) [][]byte {
	var chunks [][]byte
	start := 0
	for start < len(data) {
		end := start
		for end < len(data) {
			next := len(data)
			if i := bytes.IndexByte(data[end:], '\n'); i >= 0 {
				next = end + i + 1
			}
			if next-start > maxBytes && end > start {
				break
			}
			end = next
		}
		chunks = append(chunks, data[start:end])
		start = end
	}
	return chunks
}

// RebaseSessionRef writes ref's current tree as one commit whose parent is
// onto, the remote's tip, and returns it: how an upload recovers when the
// local store lost the history the remote already has. The local tree is
// complete, so nothing of the remote's is replayed; the remote's commits stay
// as ancestors and the next push fast-forwards. It runs under the ref's writer
// lock, rebuilding from the tip it finds after a lost compare-and-swap.
func RebaseSessionRef(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName, onto plumbing.Hash) (plumbing.Hash, error) {
	var commit plumbing.Hash
	err := updatePersistentRef(ctx, repo, ref, func() (plumbing.Hash, plumbing.Hash, error) {
		tip, err := readSessionTip(repo, ref)
		if err != nil {
			return plumbing.ZeroHash, plumbing.ZeroHash, err
		}
		if tip.commit.IsZero() {
			return plumbing.ZeroHash, plumbing.ZeroHash, fmt.Errorf("no local %s to recover", ref)
		}
		name, email := GetGitAuthorFromRepo(repo)
		commit, err = CreateCommit(ctx, repo, tip.tree, onto, "Session "+tip.meta.SessionID+" (recovered onto the remote tip)\n", name, email)
		return commit, tip.commit, err
	})
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return commit, nil
}
