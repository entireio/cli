package strategy

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeStoreAccessDenied(t *testing.T) {
	t.Parallel()
	const store = "entire://aws-us-east-2.entire.io/et/acme/checkpoints"
	for _, tc := range []struct {
		name   string
		target string
		err    error
		want   bool
	}{
		{"no access on a native store", store, errors.New("fatal: you do not have access to acme/checkpoints on aws-us-east-2.entire.io"), true},
		{"ci token rejected", store, errors.New("fatal: aws-us-east-2.entire.io rejected ENTIRE_TOKEN (token expired)"), true},
		{"login rejected", store, errors.New("aws-us-east-2.entire.io rejected your login. Run entire login"), true},
		{"non-fast-forward is not access", store, errors.New("! [rejected] (non-fast-forward)"), false},
		{"github mirror is not a native store", "entire://aws-us-east-2.entire.io/gh/acme/checkpoints", errors.New("you do not have access to acme/checkpoints"), false},
		{"github https", "https://github.com/acme/checkpoints.git", errors.New("you do not have access to"), false},
		{"nil error", store, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, nativeStoreAccessDenied(tc.target, tc.err))
		})
	}
}

func TestWriteNativeStoreAccessHint(t *testing.T) {
	t.Parallel()
	const store = "entire://aws-us-east-2.entire.io/et/acme/checkpoints"
	var ci bytes.Buffer
	writeNativeStoreAccessHint(&ci, store, 3, true)
	require.Contains(t, ci.String(), "Couldn't push checkpoints to et/acme/checkpoints")
	require.Contains(t, ci.String(), "A CI token issued for the code repository can't push to an Entire checkpoint repository")
	require.Contains(t, ci.String(), "3 checkpoint ref(s) stay queued")

	var user bytes.Buffer
	writeNativeStoreAccessHint(&user, store, 1, false)
	require.Contains(t, user.String(), "run `entire login` with an account that has it")
	require.NotContains(t, user.String(), "CI token")
}
