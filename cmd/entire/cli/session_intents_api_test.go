package cli

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Owners are named like the web console: the display name, then an @handle
// that is the Entire username or else the GitHub login. Google handles are
// made-up IDs and SSO handles are email addresses, so neither is ever shown.
func TestSessionIntentOwnerName(t *testing.T) {
	t.Parallel()
	github := func(handle string, primary bool) sessionIntentOwnerHandle {
		return sessionIntentOwnerHandle{Provider: "github", Handle: handle, IsPrimary: primary}
	}
	google := sessionIntentOwnerHandle{Provider: "google", Handle: "google-100482", IsPrimary: true}
	workos := sessionIntentOwnerHandle{Provider: "workos", Handle: "pat@corp.example", IsPrimary: true}
	for _, tc := range []struct {
		name  string
		owner *sessionIntentOwner
		want  string
	}{
		{"none", nil, ""},
		{"empty", &sessionIntentOwner{}, ""},
		{"name and github login", &sessionIntentOwner{DisplayName: "Victor", Handles: []sessionIntentOwnerHandle{github("gtrrz-victor", true)}}, "Victor (@gtrrz-victor)"},
		{"username wins over github login", &sessionIntentOwner{DisplayName: "Victor", Username: "vgutierrez", Handles: []sessionIntentOwnerHandle{github("gtrrz-victor", true)}}, "Victor (@vgutierrez)"},
		{"github login that is not primary", &sessionIntentOwner{DisplayName: "Victor", Handles: []sessionIntentOwnerHandle{google, github("gtrrz-victor", false)}}, "Victor (@gtrrz-victor)"},
		{"primary github login wins", &sessionIntentOwner{DisplayName: "Victor", Handles: []sessionIntentOwnerHandle{github("old-victor", false), github("gtrrz-victor", true)}}, "Victor (@gtrrz-victor)"},
		{"handle without name", &sessionIntentOwner{Handles: []sessionIntentOwnerHandle{github("samkeys", true)}}, "@samkeys"},
		{"username without name", &sessionIntentOwner{Username: "samkeys"}, "@samkeys"},
		{"name that is the handle", &sessionIntentOwner{DisplayName: "SamKeys", Username: "samkeys"}, "@samkeys"},
		{"google only", &sessionIntentOwner{DisplayName: "Pat Lee", Handles: []sessionIntentOwnerHandle{google}}, "Pat Lee"},
		{"sso only", &sessionIntentOwner{DisplayName: "Pat Lee", Handles: []sessionIntentOwnerHandle{workos}}, "Pat Lee"},
		{"no name and no showable handle", &sessionIntentOwner{Handles: []sessionIntentOwnerHandle{google, workos}}, ""},
		{"empty github login", &sessionIntentOwner{DisplayName: "Pat Lee", Handles: []sessionIntentOwnerHandle{github("", true)}}, "Pat Lee"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.owner.name())
		})
	}
}

// --json never carries the owner's handles, since an SSO handle is an email
// address, nor the account ID the overlap check matches against.
func TestSessionIntentOwnerJSONLeavesOutHandlesAndAccountID(t *testing.T) {
	t.Parallel()
	var owner sessionIntentOwner
	require.NoError(t, json.Unmarshal([]byte(`{"account_id":"01ACCOUNT","username":"pat","display_name":"Pat Lee","handles":[{"provider":"workos","handle":"pat@corp.example","is_primary":true}]}`), &owner))
	require.Len(t, owner.Handles, 1, "handles are read for the text list")
	require.Equal(t, "01ACCOUNT", owner.AccountID, "the account ID is read for the overlap check")
	data, err := json.Marshal(&owner)
	require.NoError(t, err)
	require.JSONEq(t, `{"username":"pat","display_name":"Pat Lee"}`, string(data))
}
