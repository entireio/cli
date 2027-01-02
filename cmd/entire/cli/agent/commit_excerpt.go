package agent

import (
	"context"
	"os"
)

// CommitExcerpter is implemented by agents whose sessions cover far more than
// one repository's work, so attach must store only the messages behind a
// commit instead of the whole transcript (Grok Bot: one chat holds anything
// the user talks about).
type CommitExcerpter interface {
	Agent

	// ExcerptForCommit returns the messages behind the commit being attached.
	// It must fail rather than guess. Errors are shown to the user.
	ExcerptForCommit(ctx context.Context, req CommitExcerptRequest) (CommitExcerpt, error)
}

// CommitExcerptRequest identifies the messages to select.
type CommitExcerptRequest struct {
	SessionID string
	RepoRoot  string
	// After is the End of this repository's previous excerpt of the session, 0
	// when there is none.
	After int
}

// CommitExcerpt is a self-contained transcript of the selected messages.
type CommitExcerpt struct {
	Transcript []byte
	// Requests are the user messages in it, to tell the user what was saved.
	Requests []string
	// End is the position of its last message, in the agent's own count.
	End int
}

// AsCommitExcerpter returns ag as a CommitExcerpter. Built-in agents only.
func AsCommitExcerpter(ag Agent) (CommitExcerpter, bool) {
	return nonDeclarerCapability[CommitExcerpter](ag)
}

// InGrokBot reports whether the Grok Bot app spawned this process. The app is
// built on Cursor and sets Cursor's variables too, so this tells them apart.
func InGrokBot() bool { return os.Getenv("SAND_AGENT") == "1" }
