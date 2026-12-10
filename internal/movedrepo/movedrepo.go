// Package movedrepo reads core's answer for a GitHub address that a detach
// released: a 404 whose detail names the native repo the mirror became and
// the remote it is served at (entiredb core/coreapi/tombstone.go,
// movedGitHubAddress.message). It is shared by the CLI and git-remote-entire,
// which cannot import the CLI package.
//
// The detail is the only carrier (the problem has no structured field for
// it), so this is a parse of server prose, anchored at both ends. A detail
// that does not match is not a moved answer, and callers keep their plain
// rendering of it.
package movedrepo

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/gitremote"
)

const scheme = "entire://"

// answerRes match core's wording, and the sentence `entire repo clone`
// prints, so core can adopt that without a CLI release. Each yields the et/
// path, the remote's host and the remote's path. A repo name may hold dots,
// so the path ends at the ". Clone" or ". Update" that follows it, not at the
// first dot.
var answerRes = []*regexp.Regexp{
	regexp.MustCompile(`^\S+ was detached and moved to (` + gitremote.ForgeNative + `/\S+)\. Clone using "entire repo clone /\S+" or update your remote using "git remote set-url origin ` +
		scheme + `([^/\s"]+)/(` + gitremote.ForgeNative + `/[^\s"]+)"$`),
	regexp.MustCompile(`^\S+ moved to (` + gitremote.ForgeNative + `/\S+)\. Update your remote: git remote set-url origin ` +
		scheme + `([^/\s]+)/(` + gitremote.ForgeNative + `/\S+)$`),
}

// safePathRe and safeHostRe bound what Parse returns to characters that are
// safe to print. They are not the server's naming grammar: the CLI checks
// that on top, and git-remote-entire only prints. A host is a DNS name or
// IPv4 address, or a bracketed IPv6 literal, which the CLI's cluster host
// check also admits; its brackets are why commands quote the URL (ShellWord).
var (
	safePathRe = regexp.MustCompile(`^` + gitremote.ForgeNative + `/[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	safeHostRe = regexp.MustCompile(`^(?:[A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])(?::[0-9]{1,5})?$`)
	// shellSafeRe is what a POSIX shell, PowerShell and cmd.exe all read as
	// one literal word.
	shellSafeRe = regexp.MustCompile(`^[A-Za-z0-9._/:@%+=,-]+$`)
)

// Answer is the native repo a moved answer names.
type Answer struct {
	// Path is et/<project>/<repo>, without a .git suffix.
	Path string
	// Host is the cluster host of the remote core named.
	Host string
}

// Parse reads a moved answer from a 404's detail. ok is false for any other
// detail, for a remote that names another repo than the path, and for a path
// or host holding anything but plain name characters.
func Parse(detail string) (Answer, bool) {
	for _, re := range answerRes {
		m := re.FindStringSubmatch(detail)
		if m == nil {
			continue
		}
		if m[1] != m[3] || !safePathRe.MatchString(m[1]) || !safeHostRe.MatchString(m[2]) {
			return Answer{}, false
		}
		path, _ := gitremote.CutGitDirSuffix(m[1])
		return Answer{Path: path, Host: m[2]}, true
	}
	return Answer{}, false
}

// RemoteURL is the entire:// URL the moved repo is served at.
func (a Answer) RemoteURL() string {
	return scheme + a.Host + "/" + a.Path
}

// ShellWord renders s for a command the user is told to paste: as is when
// every shell reads it as one word, single-quoted otherwise (an IPv6 host's
// brackets are a glob in POSIX shells).
func ShellWord(s string) string {
	if shellSafeRe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Summary is the sentence every surface opens with, so `repo remote add` and a
// failed fetch describe the move the same way. from is the released address
// (gh/<owner>/<repo>) and a the repo it became.
func Summary(from string, a Answer) string {
	return fmt.Sprintf("%s was detached: it is now %s, an Entire repo that no longer mirrors GitHub.", from, a.Path)
}
