package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// subjectJWT builds an unsigned-signature JWT whose payload is payloadJSON:
// BearerSubject decodes claims without verifying them.
func subjectJWT(payloadJSON string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc([]byte(payloadJSON)) + ".sig"
}

// subjectSource hands out JWTs for svc_1, svc_2, ... and counts the calls.
type subjectSource struct {
	mu sync.Mutex
	n  int
}

func (s *subjectSource) Token(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return subjectJWT(fmt.Sprintf(`{"sub":"svc_%d"}`, s.n)), nil
}

func (*subjectSource) Unauthorized(string) {}

func (s *subjectSource) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func TestBearerSubject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		client  *Client
		want    string
		wantErr bool
	}{
		{name: "fixed token", client: NewClientWithBaseURL(subjectJWT(`{"sub":"01ACCOUNT"}`), "https://api.example"), want: "01ACCOUNT"},
		{name: "no bearer", client: NewClientWithBaseURL("", "https://api.example"), wantErr: true},
		{name: "opaque token", client: NewClientWithBaseURL("not-a-jwt", "https://api.example"), wantErr: true},
		{name: "no sub claim", client: NewClientWithBaseURL(subjectJWT(`{"iss":"https://auth.example"}`), "https://api.example"), wantErr: true},
		{name: "unsigned alg none", client: NewClientWithBaseURL(
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))+"."+base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"x"}`))+".",
			"https://api.example"), wantErr: true},
		{name: "zero client", client: &Client{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.client.BearerSubject()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("BearerSubject() = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("BearerSubject() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("BearerSubject() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestBearerSubject_TokenSource checks that with a token source the subject
// is the bearer of the last request the server accepted, and that reading it
// never asks the source for another token (for a service account secret that
// can be another exchange).
func TestBearerSubject_TokenSource(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reject") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	source := &subjectSource{}
	client := newTokenSourceTestClient(t, source, server)
	get := func(path string) {
		t.Helper()
		resp, err := client.Get(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	if got, err := client.BearerSubject(); err == nil {
		t.Fatalf("BearerSubject() before any request = %q, want an error", got)
	}
	get("/reject")
	if got, err := client.BearerSubject(); err == nil {
		t.Fatalf("BearerSubject() after only a rejected request = %q, want an error", got)
	}

	get("/ok")
	get("/reject")
	got, err := client.BearerSubject()
	if err != nil {
		t.Fatalf("BearerSubject() error = %v", err)
	}
	if got != "svc_2" {
		t.Fatalf("BearerSubject() = %q, want svc_2, the last accepted bearer", got)
	}
	if n := source.calls(); n != 3 {
		t.Fatalf("source asked %d times, want 3 (one per request, none by BearerSubject)", n)
	}
}
