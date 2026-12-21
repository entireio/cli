package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	ulid "github.com/oklog/ulid/v2"
)

// Session refs: the personal store's record of a session started outside any
// repository, one ref per session and writer, written from the session's
// start on:
//
//	refs/entire/sessions/<shard>/<hash>/<logID>
//
// <hash> is the lowercase hex sha256 of the session's key, "<agent name>:<agent
// session ID>" (SessionRefKey), so neither appears in a ref name; <shard> is
// its first two characters. <logID> is a ULID the writer mints the first time
// it writes the session (ResolveSessionRef): a session resumed on another
// machine gets that machine's own ref, so each ref has exactly one writer, and
// refs/entire/sessions/<shard>/<hash>/ lists every copy. A month is not part
// of the name: a reader takes it from metadata.json's started_at. The tree is
// this package's own, not a checkpoint's:
//
//	metadata.json              SessionRefMetadata
//	prompt.txt                 the session's prompts, redacted
//	transcript/NNNNNN.jsonl    the redacted transcript, in order
//
// A ref written before the agent has a transcript (a session start) holds the
// metadata and an empty prompt.txt only; its first write with a transcript
// adds the chunks.
//
// Each write appends the lines added since the last one as a new chunk while
// the stored prefix still matches; a changed prefix, a new redaction rule set
// or more than maxSessionChunks chunks rewrites them all and bumps the
// metadata's revision. Each commit's parent is the previous tip, so the ref
// only fast-forwards.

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
	SessionID string          `json:"session_id"`
	Agent     types.AgentType `json:"agent,omitempty"`
	// EntireSessionID is the session's key, "<agent name>:<session ID>",
	// whose hash names the ref.
	EntireSessionID string `json:"entire_session_id"`
	// LogID is the ref's writer: the last component of its name.
	LogID string `json:"log_id"`
	// Revision counts the writes that rewrote stored chunks rather than
	// appending to them; 0 until the first rewrite. A tip whose metadata.json
	// cannot be read counts as 0.
	Revision   int               `json:"revision"`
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
	// FirstLine is set on a copy in a linked repository: the stored
	// transcript starts at this line of the session's transcript (0-based),
	// the turn the session first committed there.
	FirstLine int `json:"first_line,omitempty"`
}

// SessionRefContent is one write of a session ref. Prompt and Transcript are
// already redacted.
type SessionRefContent struct {
	SessionID string
	Agent     types.AgentType
	// AgentName and LogID name the ref with SessionID (SessionRefName).
	AgentName  types.AgentName
	LogID      string
	StartedAt  time.Time
	Turns      int
	TokenUsage *types.TokenUsage
	Ended      bool
	// EndedFromTip keeps the stored ended flag; Ended then applies only to a
	// ref with none yet. Hooks run in separate processes, so a turn's write
	// can land after the session end's: only a session start or end sets it.
	EndedFromTip bool
	// MetadataOnly writes no transcript: the stored transcript, prompt,
	// turns and token usage stay (none for a new ref). Prompt, Turns,
	// TokenUsage, Transcript and Ruleset are ignored.
	MetadataOnly bool
	Prompt       string
	Transcript   redact.RedactedBytes
	// Ruleset defaults to the configured redaction rules' fingerprint.
	Ruleset string
	// Now is the write time; zero means time.Now.
	Now time.Time
	// FirstLine is the metadata's first_line (a copy's).
	FirstLine int
	// Writer, when set, is recorded in each commit's Entire-Writer trailer:
	// who wrote the ref, so a writer can tell its own history from another's.
	Writer string
	// ParentlessRewrite makes a rewrite (changed prefix, rule set or chunk
	// cap) a commit with no parent, so the content it replaces stops being
	// reachable from the ref. Appends keep their parent either way. Copies
	// in linked repositories set it; the personal store does not.
	ParentlessRewrite bool
}

// SessionWriterTrailer is the commit trailer naming a session ref's writer.
const SessionWriterTrailer = "Entire-Writer"

// SessionRefKey is the session's key, "<agent name>:<session ID>", after
// validating both: the agent name is path-safe (no ":"), the session ID a
// valid session ID.
func SessionRefKey(agentName types.AgentName, sessionID string) (string, error) {
	if agentName == "" {
		return "", errors.New("agent name cannot be empty")
	}
	if err := validation.ValidateAgentID(string(agentName)); err != nil {
		return "", err //nolint:wrapcheck // names the agent
	}
	if err := validation.ValidateSessionID(sessionID); err != nil {
		return "", err //nolint:wrapcheck // names the session ID
	}
	return string(agentName) + ":" + sessionID, nil
}

// SessionRefDir is the key's ref directory, refs/entire/sessions/<shard>/<hash>/,
// under which every writer's ref for the session lies: a for-each-ref pattern
// that finds the session's ref without knowing its logID.
func SessionRefDir(agentName types.AgentName, sessionID string) (string, error) {
	key, err := SessionRefKey(agentName, sessionID)
	if err != nil {
		return "", err
	}
	return SessionRefDirForHash(SessionKeyHash(key)), nil
}

// SessionKeyHash is the hex sha256 of a session key (SessionRefKey): the
// directory its refs live under.
func SessionKeyHash(key string) string {
	return hashBytes([]byte(key))
}

// SessionRefDirForHash is the ref directory of the session whose key hashes
// to hash, ending in "/".
func SessionRefDirForHash(hash string) string {
	return SessionRefPrefix + hash[:2] + "/" + hash + "/"
}

// SessionRefKeyHash returns the key hash in a session ref's name, if name is
// one.
func SessionRefKeyHash(name plumbing.ReferenceName) (string, bool) {
	if !IsSessionRefName(name) {
		return "", false
	}
	return strings.Split(strings.TrimPrefix(name.String(), SessionRefPrefix), "/")[1], true
}

// SessionRefName is the ref of the session's writer logID, a canonical
// (uppercase) ULID.
func SessionRefName(agentName types.AgentName, sessionID, logID string) (plumbing.ReferenceName, error) {
	dir, err := SessionRefDir(agentName, sessionID)
	if err != nil {
		return "", err
	}
	if !isLogID(logID) {
		return "", fmt.Errorf("invalid session log ID %q", logID)
	}
	return plumbing.ReferenceName(dir + logID), nil
}

// isLogID reports whether s is a canonical (uppercase) ULID: ParseStrict
// alone accepts lowercase, which would name a second ref for one ULID.
func isLogID(s string) bool {
	u, err := ulid.ParseStrict(s)
	return err == nil && u.String() == s
}

// IsSessionRefName reports whether name has the session ref layout,
// refs/entire/sessions/<shard>/<hash>/<logID>. Anything else under
// SessionRefPrefix (a malformed leaf, or the month-named refs of unreleased
// builds) is not a session ref.
func IsSessionRefName(name plumbing.ReferenceName) bool {
	rest, ok := strings.CutPrefix(name.String(), SessionRefPrefix)
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	return len(parts) == 3 && len(parts[1]) == sha256.Size*2 && isLowerHex(parts[1]) &&
		parts[0] == parts[1][:2] && isLogID(parts[2])
}

func isLowerHex(s string) bool {
	return strings.Trim(s, "0123456789abcdef") == ""
}

// ResolveSessionRef returns this store's ref for the session and its logID:
// the one it already has, or one with a new logID. The local store at
// repoPath holds only refs this machine wrote (nothing fetches into its
// SessionRefPrefix; keep it so), so its ref is the persisted
// logID: nothing else records it, and a run that fails before writing the
// ref leaves nothing behind. Callers serialize runs for one session, so two
// refs never appear; if they did, the lowest is taken.
func ResolveSessionRef(ctx context.Context, repoPath string, agentName types.AgentName, sessionID string) (plumbing.ReferenceName, string, error) {
	dir, err := SessionRefDir(agentName, sessionID)
	if err != nil {
		return "", "", err
	}
	refs, err := gitrepo.ListRefs(ctx, repoPath, dir)
	if err != nil {
		return "", "", fmt.Errorf("look up the session ref: %w", err)
	}
	var found plumbing.ReferenceName
	for name := range refs {
		if IsSessionRefName(name) && (found == "" || name < found) {
			found = name
		}
	}
	if found != "" {
		return found, strings.TrimPrefix(found.String(), dir), nil
	}
	logID := ulid.Make().String()
	ref, err := SessionRefName(agentName, sessionID, logID)
	return ref, logID, err
}

// FindSessionRef returns the store's existing ref for the session and its
// logID, or found false. Unlike ResolveSessionRef it never mints a logID: a
// reader of a store must not invent a writer.
func FindSessionRef(ctx context.Context, repoPath string, agentName types.AgentName, sessionID string) (ref plumbing.ReferenceName, logID string, found bool, err error) {
	dir, err := SessionRefDir(agentName, sessionID)
	if err != nil {
		return "", "", false, err
	}
	refs, err := gitrepo.ListRefs(ctx, repoPath, dir)
	if err != nil {
		return "", "", false, fmt.Errorf("look up the session ref: %w", err)
	}
	for name := range refs {
		if IsSessionRefName(name) && (ref == "" || name < ref) {
			ref = name
		}
	}
	if ref == "" {
		return "", "", false, nil
	}
	return ref, strings.TrimPrefix(ref.String(), dir), true, nil
}

// SessionRefSnapshot is a session ref's content at one commit.
type SessionRefSnapshot struct {
	Commit     plumbing.Hash
	Meta       SessionRefMetadata
	Prompt     string
	Transcript []byte
	// Writer is the commit's Entire-Writer trailer, or "".
	Writer string
}

// ReadSessionRefTip reads ref's tip: its metadata, prompts and the stored
// transcript, its chunks concatenated in order. ok is false when the ref
// does not exist.
func ReadSessionRefTip(repo *git.Repository, ref plumbing.ReferenceName) (snap SessionRefSnapshot, ok bool, err error) {
	r, err := repo.Reference(ref, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return SessionRefSnapshot{}, false, nil
	}
	if err != nil {
		return SessionRefSnapshot{}, false, fmt.Errorf("read %s: %w", ref, err)
	}
	snap, err = ReadSessionRefCommit(repo, r.Hash())
	return snap, err == nil, err
}

// ReadSessionRefCommit reads a session ref's content at commit hash.
func ReadSessionRefCommit(repo *git.Repository, hash plumbing.Hash) (SessionRefSnapshot, error) {
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return SessionRefSnapshot{}, fmt.Errorf("read session commit %s: %w", hash, err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return SessionRefSnapshot{}, fmt.Errorf("read session commit %s's tree: %w", hash, err)
	}
	snap := SessionRefSnapshot{Commit: hash, Writer: SessionRefWriter(commit.Message)}
	f, err := tree.File(sessionMetadataFile)
	if err != nil {
		return SessionRefSnapshot{}, fmt.Errorf("read session metadata: %w", err)
	}
	raw, err := f.Contents()
	if err != nil {
		return SessionRefSnapshot{}, fmt.Errorf("read session metadata: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &snap.Meta); err != nil {
		return SessionRefSnapshot{}, fmt.Errorf("decode session metadata: %w", err)
	}
	if f, err := tree.File(sessionPromptFile); err == nil {
		if snap.Prompt, err = f.Contents(); err != nil {
			return SessionRefSnapshot{}, fmt.Errorf("read session prompts: %w", err)
		}
	}
	sub, err := tree.Tree(sessionTranscriptDir)
	if err != nil {
		return SessionRefSnapshot{}, fmt.Errorf("read session transcript: %w", err)
	}
	// Tree entries are sorted by name, and chunk names are zero-padded, so
	// this is transcript order.
	var buf bytes.Buffer
	for _, e := range sub.Entries {
		f, err := sub.TreeEntryFile(&e)
		if err != nil {
			return SessionRefSnapshot{}, fmt.Errorf("read transcript chunk %s: %w", e.Name, err)
		}
		r, err := f.Reader()
		if err != nil {
			return SessionRefSnapshot{}, fmt.Errorf("read transcript chunk %s: %w", e.Name, err)
		}
		_, err = buf.ReadFrom(r)
		_ = r.Close() // read-only blob reader
		if err != nil {
			return SessionRefSnapshot{}, fmt.Errorf("read transcript chunk %s: %w", e.Name, err)
		}
	}
	snap.Transcript = buf.Bytes()
	return snap, nil
}

// SessionRefLinesBefore returns how many transcript lines ref held at its
// newest commit written before t, walking back from the tip; 0 when none
// was. It is where a copy starts: the session as it stood before a commit
// linked it, so earlier turns stay out of the copy. A commit whose metadata
// cannot be read is skipped.
func SessionRefLinesBefore(repo *git.Repository, ref plumbing.ReferenceName, t time.Time) (int, error) {
	r, err := repo.Reference(ref, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", ref, err)
	}
	hash := r.Hash()
	for range maxSessionHistoryWalk {
		commit, err := repo.CommitObject(hash)
		if err != nil {
			return 0, fmt.Errorf("read session commit %s: %w", hash, err)
		}
		if meta, ok := commitSessionMetadata(commit); ok && meta.UpdatedAt.Before(t) {
			return meta.Lines, nil
		}
		if commit.NumParents() == 0 {
			return 0, nil
		}
		hash = commit.ParentHashes[0]
	}
	// Starting at 0 would copy turns from before the link: refuse instead.
	return 0, fmt.Errorf("%s: no write before %s in its last %d commits", ref, t.Format(time.RFC3339), maxSessionHistoryWalk)
}

// maxSessionHistoryWalk bounds SessionRefLinesBefore's walk: one commit per
// turn end, so this is far past any real session.
const maxSessionHistoryWalk = 10000

func commitSessionMetadata(commit *object.Commit) (SessionRefMetadata, bool) {
	tree, err := commit.Tree()
	if err != nil {
		return SessionRefMetadata{}, false
	}
	f, err := tree.File(sessionMetadataFile)
	if err != nil {
		return SessionRefMetadata{}, false
	}
	raw, err := f.Contents()
	if err != nil {
		return SessionRefMetadata{}, false
	}
	var meta SessionRefMetadata
	if json.Unmarshal([]byte(raw), &meta) != nil {
		return SessionRefMetadata{}, false
	}
	return meta, true
}

// SessionRefWriter returns a session commit message's Entire-Writer trailer,
// or "".
func SessionRefWriter(message string) string {
	for _, line := range strings.Split(message, "\n") {
		if v, ok := strings.CutPrefix(line, SessionWriterTrailer+": "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// WriteSessionRef writes c to ref in repo and reports whether it committed:
// an unchanged tree commits nothing. It updates the ref as checkpoint refs
// are updated (updatePersistentRef): under the ref's writer lock, rebuilding
// from the tip it finds after a lost compare-and-swap.
func WriteSessionRef(ctx context.Context, repo *git.Repository, ref plumbing.ReferenceName, c SessionRefContent) (bool, error) {
	want, err := SessionRefName(c.AgentName, c.SessionID, c.LogID)
	if err != nil {
		return false, err
	}
	if want != ref {
		return false, fmt.Errorf("session content for %s written to %s", want, ref)
	}
	if len(c.Transcript.Bytes()) == 0 && !c.MetadataOnly {
		return false, errors.New("empty transcript")
	}
	var wrote bool
	err = updatePersistentRef(ctx, repo, ref, func() (plumbing.Hash, plumbing.Hash, error) {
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
	tip, err := readSessionTip(repo, ref)
	if err != nil {
		return plumbing.ZeroHash, plumbing.ZeroHash, err
	}
	if c.MetadataOnly {
		c = keepStoredContent(c, tip)
	}
	data := c.Transcript.Bytes()
	ruleset := c.Ruleset
	if ruleset == "" {
		ruleset = redactionFingerprint()
	}
	chunks, rewrote := tip.chunks, false
	if !c.MetadataOnly {
		if chunks, rewrote, err = sessionChunks(repo, tip, data, ruleset); err != nil {
			return plumbing.ZeroHash, plumbing.ZeroHash, err
		}
	}
	// The first write's start time stays: a resume recorded after its
	// pointer was collected starts again.
	started := c.StartedAt
	if !tip.meta.StartedAt.IsZero() {
		started = tip.meta.StartedAt
	}
	revision := tip.meta.Revision
	if rewrote {
		revision++
	}
	ended := c.Ended
	if c.EndedFromTip && !tip.commit.IsZero() {
		ended = tip.meta.Ended
	}
	meta := SessionRefMetadata{
		SessionID: c.SessionID, Agent: c.Agent, EntireSessionID: string(c.AgentName) + ":" + c.SessionID,
		LogID: c.LogID, Revision: revision, StartedAt: started.UTC(), UpdatedAt: tip.meta.UpdatedAt,
		Turns: c.Turns, TokenUsage: c.TokenUsage, Ended: ended, CLIVersion: versioninfo.Version,
		RedactionRuleset: ruleset, PrefixSHA256: hashBytes(data), Lines: countLines(data),
		FirstLine: c.FirstLine,
	}
	if c.MetadataOnly {
		// The stored transcript stays as it is described.
		meta.PrefixSHA256, meta.Lines = tip.meta.PrefixSHA256, tip.meta.Lines
		if tip.commit.IsZero() {
			meta.PrefixSHA256 = hashBytes(nil)
		}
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
	parentHash := tip.commit
	if rewrote && c.ParentlessRewrite {
		parentHash = plumbing.ZeroHash
	}
	message := "Session " + c.SessionID + "\n"
	if c.Writer != "" {
		message += "\n" + SessionWriterTrailer + ": " + c.Writer + "\n"
	}
	commit, err = CreateCommit(ctx, repo, tree, parentHash, message, name, email)
	return commit, tip.commit, err
}

// keepStoredContent fills a metadata-only write c with what tip stores: its
// prompt, turns, token usage and rule set (none for a new ref).
func keepStoredContent(c SessionRefContent, tip sessionTip) SessionRefContent {
	c.Prompt, c.Turns, c.TokenUsage, c.Ruleset = tip.prompt, tip.meta.Turns, tip.meta.TokenUsage, tip.meta.RedactionRuleset
	c.Transcript = redact.RedactedBytes{}
	return c
}

// SessionRefHasTranscript reports whether ref's tip in repo stores any
// transcript: false for a ref written before the agent had one, or none.
func SessionRefHasTranscript(repo *git.Repository, ref plumbing.ReferenceName) bool {
	tip, err := readSessionTip(repo, ref)
	return err == nil && len(tip.chunks) > 0
}

// sessionTip is a session ref's current state; zero when it has none.
type sessionTip struct {
	commit, tree plumbing.Hash
	meta         SessionRefMetadata
	prompt       string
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
	if f, err := tree.File(sessionPromptFile); err == nil {
		if raw, err := f.Contents(); err == nil {
			tip.prompt = raw
		}
	}
	if sub, err := tree.Tree(sessionTranscriptDir); err == nil {
		tip.chunks = sub.Entries
	}
	return tip, nil
}

// sessionChunks returns the transcript chunks for data: tip's chunks plus one
// of the lines added since, when tip's stored prefix still matches under the
// same rules and below the chunk cap; otherwise data rechunked whole, with
// rewrote set when tip had chunks.
func sessionChunks(repo *git.Repository, tip sessionTip, data []byte, ruleset string) (chunks []object.TreeEntry, rewrote bool, err error) {
	if end, ok := prefixEnd(data, tip.meta.Lines); ok && len(tip.chunks) > 0 && len(tip.chunks) < maxSessionChunks &&
		tip.meta.RedactionRuleset == ruleset && hashBytes(data[:end]) == tip.meta.PrefixSHA256 {
		chunks = tip.chunks
		if end < len(data) {
			entry, err := chunkEntry(repo, len(chunks), data[end:])
			if err != nil {
				return nil, false, err
			}
			chunks = append(chunks[:len(chunks):len(chunks)], entry)
		}
		return chunks, false, nil
	}
	for i, part := range splitSessionChunks(data, maxSessionChunkBytes) {
		entry, err := chunkEntry(repo, i, part)
		if err != nil {
			return nil, false, err
		}
		chunks = append(chunks, entry)
	}
	return chunks, len(tip.chunks) > 0, nil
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
