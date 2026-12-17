package auth

import (
	"fmt"
	"io"
	"os"
	"sync/atomic"

	"github.com/entireio/auth-go/contexts"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// contextNoticeW receives the acting-login notice. Package-level for the same
// reason clusterdiscovery.autoSelectNoticeW is: the notice is written deep
// inside resolution, far from the cobra command that owns the streams.
var contextNoticeW io.Writer = os.Stderr

var (
	contextAnnounced atomic.Bool
	contextSilenced  atomic.Bool
)

// SilenceContextNotice suppresses the acting-login notice for the rest of this
// process.
//
// `entire agent-help` uses it. Its output is read by an agent, and the login it
// resolves there authenticates a background trail-enablement probe rather than
// work the user asked to have done as a particular identity — so naming the
// login is noise in a place that is expensive to be noisy in.
func SilenceContextNotice() { contextSilenced.Store(true) }

// announceContext names the acting login once per process.
//
// Only when several logins are saved: with one, the answer is obvious and the
// line would be noise on every command.
func announceContext(saved int, c *contexts.Context) {
	if c == nil {
		return
	}
	AnnounceContext(saved, c.Name)
}

// AnnounceContext is announceContext for a caller that resolved the login
// itself (`auth token`, `api --to core`): name is the acting context, saved the
// number stored.
func AnnounceContext(saved int, name string) {
	if contextSilenced.Load() {
		return
	}
	line := ContextNotice(saved, name)
	if line == "" || contextAnnounced.Swap(true) {
		return
	}
	fmt.Fprintln(contextNoticeW, line)
}

// ContextNotice is the line naming the acting login, or "" when none is due:
// fewer than two logins are saved, or the user named this one with
// `--context`/$ENTIRE_CONTEXT, so echoing it back is noise. A login chosen by
// the repository's entire.context is still named, marked "(this repo)".
func ContextNotice(saved int, name string) string {
	if name == "" || saved < 2 || contexts.Requested() {
		return ""
	}
	if boundHere(name) {
		return fmt.Sprintf("Using context '%s' (this repo).", name)
	}
	return fmt.Sprintf("Using context '%s'.", name)
}

func boundHere(name string) bool {
	f, err := contexts.Load(userdirs.Config())
	if err != nil {
		return false
	}
	sel, err := f.Active()
	return err == nil && sel.FromRepo() && sel.Context.Name == name
}

// announceLogin is announceContext for a login picked by host discovery.
func announceLogin(c *contexts.Context) {
	all, _, err := StoredContexts()
	if err != nil {
		return
	}
	announceContext(len(all), c)
}

// CaptureContextNoticeForTest redirects the notice into w and re-arms it.
func CaptureContextNoticeForTest(t interface {
	Helper()
	Cleanup(restore func())
}, w io.Writer,
) {
	t.Helper()
	prev := contextNoticeW
	contextNoticeW = w
	contextAnnounced.Store(false)
	contextSilenced.Store(false)
	t.Cleanup(func() {
		contextNoticeW = prev
		contextAnnounced.Store(false)
		contextSilenced.Store(false)
	})
}
