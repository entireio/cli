package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// entire-api refuses an intent over 200 characters, counted as characters,
// and redaction can lengthen an intent the parser already capped.
func TestTrimSessionIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, in string
		want     int
	}{
		{"short", "ship it", 7},
		{"exactly the limit", strings.Repeat("a", 200), 200},
		{"ascii over", strings.Repeat("a", 260), 200},
		{"multibyte over", strings.Repeat("é", 260), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := trimSessionIntent(tc.in)
			require.True(t, utf8.ValidString(got))
			require.Equal(t, tc.want, utf8.RuneCountInString(got))
			require.True(t, strings.HasPrefix(tc.in, got))
		})
	}
}

// A deadline or cancellation while resolving origin is retried on the next
// turn, not treated as an origin Entire can never post for.
func TestOpenSessionIntentRepoClient_CanceledIsNotNoRepo(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := openSessionIntentRepoClient(ctx, false)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, errSessionIntentNoRepo)
}

// A git command that cannot answer (here: not a repository) is not a missing
// origin, so it does not hold the intent back.
func TestOpenSessionIntentRepoClient_GitFailureIsNotNoRepo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Chdir(dir)

	_, _, err := openSessionIntentRepoClient(t.Context(), false)
	require.Error(t, err)
	require.NotErrorIs(t, err, errSessionIntentNoRepo)
}
