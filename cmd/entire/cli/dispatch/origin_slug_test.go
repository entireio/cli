package dispatch

import (
	"strings"
	"testing"
)

// TestResolveOriginRepoSlug pins that the origin-derived dispatch default names the
// forge the remote actually points at, so an Entire-native checkout dispatches
// as et/<project>/<repo> instead of being rejected as "not GitHub".
func TestResolveOriginRepoSlug(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		remote  string
		want    string
		wantErr string
	}{
		{name: "github https", remote: "https://github.com/acme/thing.git", want: "gh/acme/thing"},
		{name: "github scp", remote: "git@github.com:acme/thing.git", want: "gh/acme/thing"},
		{name: "entire mirror of github", remote: "entire://cell1.entire.io/gh/acme/thing", want: "gh/acme/thing"},
		{name: "entire native", remote: "entire://aws-us-east-2.entire.io/et/entirehq/entire-api", want: "et/entirehq/entire-api"},
		{name: "entire native with .git", remote: "entire://cell1.entire.io/et/audit1/foo.git", want: "et/audit1/foo"},
		{name: "whitespace trimmed", remote: "  entire://cell1.entire.io/et/audit1/foo \n", want: "et/audit1/foo"},
		{name: "other host", remote: "https://gitlab.com/acme/thing.git", wantErr: "gitlab.com"},
		{name: "entire unknown forge token", remote: "entire://cell1.entire.io/xx/acme/thing", wantErr: "gh/<owner>/<repo> or et/<project>/<repo>"},
		{name: "entire without forge token", remote: "entire://cell1.entire.io/acme/thing", wantErr: "resolve origin identity"},
		{name: "empty", remote: "", wantErr: "resolve origin identity"},
		{name: "unparseable", remote: "not a url", wantErr: "resolve origin identity"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveOriginRepoSlug(t.Context(), "", nil, tt.remote)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveOriginRepoSlug(%q) err = %v, want containing %q", tt.remote, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveOriginRepoSlug(%q): %v", tt.remote, err)
			}
			if got != tt.want {
				t.Fatalf("ResolveOriginRepoSlug(%q) = %q, want %q", tt.remote, got, tt.want)
			}
		})
	}
}

// TestResolveOriginRepoSlug_RoundTripsThroughRepoSlugValidation: every slug the
// origin produces must be one --repos would accept, or the implicit default
// would send something the explicit flag refuses.
func TestResolveOriginRepoSlug_RoundTripsThroughRepoSlugValidation(t *testing.T) {
	t.Parallel()

	for _, remote := range []string{
		"https://github.com/acme/thing.git",
		"entire://cell1.entire.io/et/audit1/foo",
	} {
		slug, err := ResolveOriginRepoSlug(t.Context(), "", nil, remote)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := normalizeRepoSlug(slug); err != nil {
			t.Fatalf("origin slug %q for %s is not a valid --repos value: %v", slug, remote, err)
		}
	}
}
