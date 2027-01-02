package grokbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/entireio/cli/cmd/entire/cli/agent"
)

const (
	// chatKeyMarker precedes the chat ID in the key that starts a chat file.
	chatKeyMarker = ".transcript.replicas."
	// chatSchemaVersion is the only format this reader knows. Another one is
	// refused, so a format change can't record the wrong messages.
	chatSchemaVersion = 1
	maxChatFileBytes  = 64 << 20
	maxChatKeyBytes   = 4 << 10
	// The app writes a chat a moment after a message arrives.
	readAttempts = 6

	roleUser      = "user"
	roleAssistant = "assistant"
)

// retryDelay is a variable so tests don't wait.
var retryDelay = 500 * time.Millisecond

var (
	errChatNotFound    = errors.New("this Grok Bot chat isn't in the app's files on this Mac")
	errMessageNotSaved = errors.New("the Grok Bot app hasn't saved the current message yet")
	errFormatChanged   = errors.New("the Grok Bot app changed how it stores chats; update Entire")
)

type chatFile struct {
	SchemaVersion int `json:"schemaVersion"`
	Value         struct {
		Entries []entry `json:"entries"`
	} `json:"value"`
}

type entry struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Role        string  `json:"role"`
	Content     string  `json:"content"`
	RequestID   string  `json:"requestId"`
	Seq         int     `json:"seq"`
	TimestampMS int64   `json:"timestampMs"`
	Author      *author `json:"author"`
	FromAgent   any     `json:"fromAgent"`
	Message     struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	} `json:"message"`
}

type author struct {
	ID string `json:"id"`
}

func (e *entry) isRequest() bool { return e.Kind == "message" && e.Role == roleUser }

func (e *entry) authorID() string {
	if e.Author == nil {
		return ""
	}
	return e.Author.ID
}

// excerptFrom selects the messages behind a commit, waiting briefly for the app
// to save the current one.
func excerptFrom(ctx context.Context, dir, home, requestID string, req agent.CommitExcerptRequest) (agent.CommitExcerpt, error) {
	var err error
	for attempt := range readAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return agent.CommitExcerpt{}, fmt.Errorf("read Grok Bot chat: %w", ctx.Err())
			case <-time.After(retryDelay):
			}
		}
		var entries []entry
		if entries, err = readChat(dir, req.SessionID); err == nil {
			var excerpt agent.CommitExcerpt
			if excerpt, err = selectMessages(entries, home, requestID, req); err == nil {
				return excerpt, nil
			}
		}
		if errors.Is(err, errFormatChanged) {
			break
		}
	}
	// After a helper finishes, the Bot works on under a request ID that no
	// message has. By now a real message would have been saved.
	if errors.Is(err, errMessageNotSaved) {
		if entries, readErr := readChat(dir, req.SessionID); readErr == nil {
			if excerpt, resumeErr := selectResumed(entries, home, req); resumeErr == nil {
				return excerpt, nil
			}
		}
	}
	return agent.CommitExcerpt{}, err
}

// readChat returns the chat's entries in order.
func readChat(dir, chatID string) ([]entry, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errChatNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("open Grok Bot chats: %w", err)
	}
	defer root.Close()
	d, err := root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("list Grok Bot chats: %w", err)
	}
	files, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return nil, fmt.Errorf("list Grok Bot chats: %w", err)
	}

	var found []byte
	for _, f := range files {
		if !f.Type().IsRegular() {
			continue
		}
		data, ok, err := readIfChat(root, f.Name(), chatID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if found != nil {
			return nil, errors.New("the Grok Bot app has more than one copy of this chat")
		}
		found = data
	}
	if found == nil {
		return nil, errChatNotFound
	}
	return parseChat(found)
}

// readIfChat reads the file's chat JSON when its key names chatID. The key is
// read first, so other chats are never loaded.
func readIfChat(root *os.Root, name, chatID string) ([]byte, bool, error) {
	f, err := root.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil // replaced while listing
	}
	if err != nil {
		return nil, false, fmt.Errorf("open Grok Bot chat: %w", err)
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, maxChatKeyBytes))
	if err != nil {
		return nil, false, fmt.Errorf("read Grok Bot chat: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(head))
	var key string
	if dec.Decode(&key) != nil {
		return nil, false, nil
	}
	_, id, ok := strings.Cut(key, chatKeyMarker)
	if !ok || id != chatID {
		return nil, false, nil
	}
	rest, err := io.ReadAll(io.LimitReader(f, maxChatFileBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read Grok Bot chat: %w", err)
	}
	if len(rest) > maxChatFileBytes {
		return nil, false, errors.New("this Grok Bot chat is too large to read")
	}
	return append(head[dec.InputOffset():], rest...), true, nil
}

func parseChat(data []byte) ([]entry, error) {
	var version struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &version); err != nil {
		return nil, errors.New("this Grok Bot chat couldn't be read") // no detail: it could quote the chat
	}
	var chat chatFile
	if version.SchemaVersion != chatSchemaVersion || json.Unmarshal(data, &chat) != nil {
		return nil, errFormatChanged
	}
	entries := chat.Value.Entries
	slices.SortStableFunc(entries, func(a, b entry) int { return a.Seq - b.Seq })
	return entries, nil
}

// selectMessages keeps the request the commit was made for, and the same
// person's earlier requests that name this repository and aren't recorded yet
// ("add hop.js in ~/repo", then "now commit it"), each with its replies.
// Everything else in the chat may be private and is left out.
func selectMessages(entries []entry, home, requestID string, req agent.CommitExcerptRequest) (agent.CommitExcerpt, error) {
	current := slices.IndexFunc(entries, func(e entry) bool { return e.isRequest() && e.RequestID == requestID })
	if current < 0 {
		return agent.CommitExcerpt{}, errMessageNotSaved
	}
	keep := map[string]bool{requestID: true}
	for _, e := range entries[:current] {
		if e.isRequest() && e.authorID() == entries[current].authorID() && names(&e, home, req) {
			keep[e.RequestID] = true
		}
	}

	var out agent.CommitExcerpt
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, e := range entries {
		if !keep[e.RequestID] {
			continue
		}
		line, ok := transcriptLine(e)
		if !ok {
			continue
		}
		if err := enc.Encode(line); err != nil {
			return agent.CommitExcerpt{}, fmt.Errorf("encode Grok Bot message: %w", err)
		}
		if e.isRequest() {
			out.Requests = append(out.Requests, e.Content)
		}
		out.End = e.Seq
	}
	out.Transcript = buf.Bytes()
	return out, nil
}

// selectResumed is for a Bot that went on working after a helper finished: its
// request ID matches no message, so the commit belongs to the latest unrecorded
// request that names this repository. Without one it refuses, and also when
// several people wrote in the chat, since nothing says whose request it was.
//
// A current message the app never saved looks the same. Then this keeps what
// selectMessages would have kept, minus that message, so nothing extra is saved.
func selectResumed(entries []entry, home string, req agent.CommitExcerptRequest) (agent.CommitExcerpt, error) {
	var latest *entry
	person := ""
	for i := range entries {
		e := &entries[i]
		if !e.isRequest() || e.FromAgent != nil {
			continue
		}
		if id := e.authorID(); id != "" { // older messages have none
			if person != "" && id != person {
				return agent.CommitExcerpt{}, errMessageNotSaved
			}
			person = id
		}
		if names(e, home, req) {
			latest = e
		}
	}
	if latest == nil {
		return agent.CommitExcerpt{}, errMessageNotSaved
	}
	return selectMessages(entries, home, latest.RequestID, req)
}

// names reports whether e is an unrecorded request naming this repository.
func names(e *entry, home string, req agent.CommitExcerptRequest) bool {
	return e.RequestID != "" && e.Seq > req.After && e.FromAgent == nil && namesFolder(e.Content, req.RepoRoot, home)
}

// transcriptLine renders a message as a Claude Code transcript line, the format
// Entire reads for agents without their own. The app's own entries hold only
// chat text, so nothing is lost. Permission cards and widgets are skipped.
func transcriptLine(e entry) (map[string]any, bool) {
	line := map[string]any{
		"uuid":      e.ID,
		"timestamp": time.UnixMilli(e.TimestampMS).UTC().Format(time.RFC3339Nano),
	}
	switch {
	case e.isRequest():
		line["type"] = roleUser
		line["message"] = map[string]any{"role": roleUser, "content": e.Content}
	case e.Kind == "send-message" && e.Message.Type == "text":
		line["type"] = roleAssistant
		line["message"] = map[string]any{
			"id": e.ID, "role": roleAssistant,
			"content": []map[string]string{{"type": "text", "text": e.Message.Content}},
		}
	default:
		return nil, false
	}
	return line, true
}

// namesFolder reports whether text names folder or something in it, and not a
// sibling whose name only starts the same way (repo and repo-off).
func namesFolder(text, folder, home string) bool {
	spellings := []string{folder}
	if rest, ok := strings.CutPrefix(folder, home+"/"); ok {
		spellings = append(spellings, "~/"+rest)
	}
	for _, s := range spellings {
		for from := 0; ; {
			i := strings.Index(text[from:], s)
			if i < 0 {
				break
			}
			from += i + len(s)
			if endsPathName(text[from:]) {
				return true
			}
		}
	}
	return false
}

// endsPathName reports whether a path name ends where rest begins. A dot ends
// it only as punctuation, not in "repo.git".
func endsPathName(rest string) bool {
	r, size := utf8.DecodeRuneInString(rest)
	if r == '.' {
		next, _ := utf8.DecodeRuneInString(rest[size:])
		return !isNameRune(next)
	}
	return !isNameRune(r)
}

func isNameRune(r rune) bool {
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_')
}
