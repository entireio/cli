package movedrepo

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, detail string
		want         Answer
		ok           bool
	}{
		{
			name:   "core's wording",
			detail: "gh/owner/repo moved to et/acme/repo. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/repo",
			want:   Answer{Path: "et/acme/repo", Host: "aws-us-east-2.entire.io"},
			ok:     true,
		},
		{
			name:   "repo clone's wording",
			detail: `gh/owner/repo was detached and moved to et/acme/entire-trails.el. Clone using "entire repo clone /et/acme/entire-trails.el" or update your remote using "git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/entire-trails.el"`,
			want:   Answer{Path: "et/acme/entire-trails.el", Host: "aws-us-east-2.entire.io"},
			ok:     true,
		},
		{
			name:   "a .git suffix is not part of the name",
			detail: "gh/owner/repo moved to et/acme/repo.git. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/repo.git",
			want:   Answer{Path: "et/acme/repo", Host: "aws-us-east-2.entire.io"},
			ok:     true,
		},
		{
			name:   "IPv6 cluster host",
			detail: "gh/owner/repo moved to et/acme/repo. Update your remote: git remote set-url origin entire://[::1]:8080/et/acme/repo",
			want:   Answer{Path: "et/acme/repo", Host: "[::1]:8080"},
			ok:     true,
		},
		{name: "unbracketed IPv6 host", detail: "gh/owner/repo moved to et/acme/repo. Update your remote: git remote set-url origin entire://::1/et/acme/repo"},
		{name: "plain not found", detail: "repo not found"},
		{name: "remote names another repo", detail: "gh/owner/repo moved to et/acme/repo. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/other"},
		{name: "control character in the path", detail: "gh/owner/repo moved to et/acme/re\x1bpo. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/re\x1bpo"},
		{name: "shell metacharacter in the path", detail: "gh/owner/repo moved to et/acme/re;po. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/re;po"},
		{name: "userinfo in the host", detail: "gh/owner/repo moved to et/acme/repo. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io@evil.example/et/acme/repo"},
		{name: "extra path segment", detail: "gh/owner/repo moved to et/acme/x/repo. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/x/repo"},
		{name: "trailing text", detail: "gh/owner/repo moved to et/acme/repo. Update your remote: git remote set-url origin entire://aws-us-east-2.entire.io/et/acme/repo (since 2026-10-01)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := Parse(tc.detail)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestAnswerText(t *testing.T) {
	t.Parallel()
	a := Answer{Path: "et/acme/repo", Host: "aws-us-east-2.entire.io"}
	require.Equal(t, "entire://aws-us-east-2.entire.io/et/acme/repo", a.RemoteURL())
	require.Equal(t, "gh/owner/repo was detached: it is now et/acme/repo, an Entire repo that no longer mirrors GitHub.", Summary("gh/owner/repo", a))
}

func TestShellWord(t *testing.T) {
	t.Parallel()
	require.Equal(t, "entire://aws-us-east-2.entire.io/et/acme/repo", ShellWord("entire://aws-us-east-2.entire.io/et/acme/repo"))
	require.Equal(t, "'entire://[::1]:8080/et/acme/repo'", ShellWord("entire://[::1]:8080/et/acme/repo"))
	require.Equal(t, `'it'\''s'`, ShellWord("it's"))
}
