//go:build darwin || linux

package cli

import (
	"bytes"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/creack/pty"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localProgressRe matches git's own transfer meter, not the server's
// "remote: ..." sideband lines. Both are drawn with carriage returns.
var localProgressRe = regexp.MustCompile(`(?m)(^|\r)(Receiving|Unpacking) objects: `)

func TestRunGitClone_ShowsProgressOnTerminal(t *testing.T) {
	t.Parallel()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("cannot open a pty here: %v", err)
	}
	t.Cleanup(func() { _ = ptmx.Close() })

	var terminal bytes.Buffer
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(&terminal, ptmx) //nolint:errcheck // a closed pty ends the copy with EIO
	}()

	src, _ := newCloneSource(t)
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(tty)
	cmd.SetErr(tty)
	cloneErr := runGitClone(t.Context(), cmd, src, filepath.Join(t.TempDir(), "dst"))
	require.NoError(t, tty.Close())
	<-drained
	require.NoError(t, cloneErr)

	out := terminal.String()
	assert.Regexp(t, localProgressRe, out, "a clone on a terminal shows the transfer meter")
	assert.NotContains(t, out, "[new branch]")
	assert.NotContains(t, out, "refs/remotes/origin/", "porcelain ref updates belong on discarded stdout")
}
