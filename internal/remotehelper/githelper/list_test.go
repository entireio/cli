package githelper

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleList(t *testing.T) {
	t.Parallel()

	const (
		headSHA = testHeadSHA
		mainSHA = testHeadSHA
		fooSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	sha256Main := strings.Repeat("a", 64)
	sha256Foo := strings.Repeat("b", 64)

	tests := []struct {
		name     string
		forPush  bool
		service  string
		firstRef string
		more     []string
		want     string
	}{
		{
			name:     "list with HEAD symref",
			service:  serviceUploadPack,
			firstRef: headSHA + " HEAD\x00multi_ack symref=HEAD:refs/heads/main object-format=sha1\n",
			more: []string{
				mainSHA + " refs/heads/main\n",
				fooSHA + " refs/heads/foo\n",
			},
			want: ":object-format sha1\n" +
				mainSHA + " refs/heads/main\n" +
				fooSHA + " refs/heads/foo\n" +
				"@refs/heads/main HEAD\n\n",
		},
		{
			name:     "list for-push hits receive-pack",
			forPush:  true,
			service:  serviceReceivePack,
			firstRef: mainSHA + " refs/heads/main\x00report-status delete-refs object-format=sha1\n",
			more: []string{
				fooSHA + " refs/heads/foo\n",
			},
			want: ":object-format sha1\n" +
				mainSHA + " refs/heads/main\n" +
				fooSHA + " refs/heads/foo\n\n",
		},
		{
			name:     "detached HEAD",
			service:  serviceUploadPack,
			firstRef: headSHA + " HEAD\x00multi_ack object-format=sha1\n",
			more: []string{
				mainSHA + " refs/heads/main\n",
			},
			want: ":object-format sha1\n" +
				mainSHA + " refs/heads/main\n" +
				headSHA + " HEAD\n\n",
		},
		{
			name:     "multiple symrefs",
			service:  serviceUploadPack,
			firstRef: headSHA + " HEAD\x00multi_ack symref=HEAD:refs/heads/main symref=refs/remotes/origin/HEAD:refs/remotes/origin/main object-format=sha1\n",
			more: []string{
				mainSHA + " refs/heads/main\n",
				fooSHA + " refs/remotes/origin/HEAD\n",
				fooSHA + " refs/remotes/origin/main\n",
			},
			want: ":object-format sha1\n" +
				mainSHA + " refs/heads/main\n" +
				"@refs/remotes/origin/main refs/remotes/origin/HEAD\n" +
				fooSHA + " refs/remotes/origin/main\n" +
				"@refs/heads/main HEAD\n\n",
		},
		{
			name:     "empty repo with unborn HEAD",
			service:  serviceUploadPack,
			firstRef: "0000000000000000000000000000000000000000 capabilities^{}\x00symref=HEAD:refs/heads/main object-format=sha1 multi_ack\n",
			more:     nil,
			want: ":object-format sha1\n" +
				"@refs/heads/main HEAD\n\n",
		},
		{
			name:     "SHA-256 refs",
			forPush:  true,
			service:  serviceReceivePack,
			firstRef: sha256Main + " refs/heads/main\x00report-status delete-refs object-format=sha256\n",
			more: []string{
				sha256Foo + " refs/heads/foo\n",
			},
			want: ":object-format sha256\n" +
				sha256Main + " refs/heads/main\n" +
				sha256Foo + " refs/heads/foo\n\n",
		},
		{
			name:     "empty SHA-256 repo",
			forPush:  true,
			service:  serviceReceivePack,
			firstRef: strings.Repeat("0", 64) + " capabilities^{}\x00report-status delete-refs object-format=sha256\n",
			want:     ":object-format sha256\n\n",
		},
		{
			// Git reads a listing with no object-format line as SHA-1, so
			// the helper must not make one up for a server that names none.
			name:     "server without object-format",
			forPush:  true,
			service:  serviceReceivePack,
			firstRef: mainSHA + " refs/heads/main\x00report-status delete-refs\n",
			want:     mainSHA + " refs/heads/main\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("service"); got != tt.service {
					t.Errorf("service = %s, want %s", got, tt.service)
				}
				var b bytes.Buffer
				b.WriteString(pktLine("# service=" + tt.service + "\n"))
				b.WriteString("0000")
				b.WriteString(pktLine(tt.firstRef))
				for _, ref := range tt.more {
					b.WriteString(pktLine(ref))
				}
				b.WriteString("0000")
				w.Header().Set("Content-Type", "application/x-"+tt.service+"-advertisement")
				_, _ = w.Write(b.Bytes()) //nolint:errcheck // test
			}))
			defer server.Close()

			var out bytes.Buffer
			if err := handleList(context.Background(), testTransport(server), &refAdvCache{}, tt.forPush, &out); err != nil {
				t.Fatalf("handleList: %v", err)
			}
			if out.String() != tt.want {
				t.Errorf("got %q, want %q", out.String(), tt.want)
			}
		})
	}
}
