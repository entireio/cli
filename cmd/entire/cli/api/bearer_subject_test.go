package api

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
)

// subjectJWT builds an unsigned-signature JWT whose payload is payloadJSON:
// BearerSubject decodes claims without verifying them.
func subjectJWT(payloadJSON string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc([]byte(payloadJSON)) + ".sig"
}

// fixedSource hands out one token, or err.
type fixedSource struct {
	token string
	err   error
}

func (s fixedSource) Token(context.Context) (string, error) { return s.token, s.err }
func (fixedSource) Unauthorized(string)                     {}

func TestBearerSubject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		client  *Client
		want    string
		wantErr bool
	}{
		{name: "fixed token", client: NewClientWithBaseURL(subjectJWT(`{"sub":"01ACCOUNT"}`), "https://api.example"), want: "01ACCOUNT"},
		{name: "token source", client: NewClientWithTokenSource(fixedSource{token: subjectJWT(`{"sub":"svc_01X"}`)}, "https://api.example"), want: "svc_01X"},
		{name: "no bearer", client: NewClientWithBaseURL("", "https://api.example"), wantErr: true},
		{name: "opaque token", client: NewClientWithBaseURL("not-a-jwt", "https://api.example"), wantErr: true},
		{name: "no sub claim", client: NewClientWithBaseURL(subjectJWT(`{"iss":"https://auth.example"}`), "https://api.example"), wantErr: true},
		{name: "unsigned alg none", client: NewClientWithBaseURL(
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))+"."+base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"x"}`))+".",
			"https://api.example"), wantErr: true},
		{name: "source error", client: NewClientWithTokenSource(fixedSource{err: errors.New("expired")}, "https://api.example"), wantErr: true},
		{name: "zero client", client: &Client{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.client.BearerSubject(context.Background())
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
