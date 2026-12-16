package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLabelFromMe(t *testing.T) {
	t.Parallel()
	const handles = `"kind":"user","sso_managed":false,"handles":[{"provider":"github","handle":"alice","providerUserId":"1","signs_in":true}]`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name: "username",
			body: `{"global":{"accountId":"a","createdAt":"2026-01-01T00:00:00Z","username":"john",` + handles + `,
				"provider_emails":{"google":"bob@gmail.com"}},"auth":{"provider":"google","providerUserId":"2"}}`,
			want: "john",
		},
		{
			name: "email of the provider signed in through",
			body: `{"global":{"accountId":"a","createdAt":"2026-01-01T00:00:00Z",` + handles + `,"email":"alice@example.com",
				"provider_emails":{"google":"bob@gmail.com","workos":"theodor@corp.com"}},"auth":{"provider":"workos","providerUserId":"3"}}`,
			want: "workos:theodor@corp.com",
		},
		{
			name: "no email for that provider",
			body: `{"global":{"accountId":"a","createdAt":"2026-01-01T00:00:00Z",` + handles + `,"email":"alice@example.com",
				"provider_emails":{"google":"bob@gmail.com"}},"auth":{"provider":"github","providerUserId":"1"}}`,
		},
		{
			name:   "server error",
			status: http.StatusInternalServerError,
			body:   `{"title":"Internal Server Error","status":500}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			if got := labelFromMe(t.Context(), srv.URL, "tok"); got != tc.want {
				t.Errorf("labelFromMe = %q, want %q", got, tc.want)
			}
		})
	}
}
