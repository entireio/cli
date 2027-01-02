package strategy

import (
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/stretchr/testify/require"
)

func TestIsHookAuthor(t *testing.T) {
	t.Parallel()
	author := object.Signature{
		Name:  "Test User",
		Email: "test@example.com",
		When:  time.Unix(1798899544, 0).In(time.FixedZone("", 3600)),
	}
	tests := []struct {
		name              string
		authorName, email string
		date              string
		want              bool
	}{
		{name: "the author git exports on an amend", authorName: author.Name, email: author.Email, date: "@1798899544 +0100", want: true},
		{name: "another second", authorName: author.Name, email: author.Email, date: "@1798899545 +0100"},
		{name: "another zone", authorName: author.Name, email: author.Email, date: "@1798899544 +0000"},
		{name: "another name", authorName: "Someone Else", email: author.Email, date: "@1798899544 +0100"},
		{name: "another email", authorName: author.Name, email: "else@example.com", date: "@1798899544 +0100"},
		{name: "no zone", authorName: author.Name, email: author.Email, date: "@1798899544"},
		{name: "not git's form", authorName: author.Name, email: author.Email, date: "2027-01-02T09:19:04+01:00"},
		{name: "unset", authorName: author.Name, email: author.Email},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isHookAuthor(author, tt.authorName, tt.email, tt.date))
		})
	}
}

func TestIdentEmail(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"Test User <test@example.com> 1798899544 +0100": "test@example.com",
		"Angle <Bracket> Name <a@b.c> 1 +0000\n":        "a@b.c",
		"<> 1798899544 +0100":                           "",
		"no email here":                                 "",
		"":                                              "",
	}
	for ident, want := range tests {
		t.Run(ident, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, want, identEmail(ident))
		})
	}
}
