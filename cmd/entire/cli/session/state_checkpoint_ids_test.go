package session

import (
	"encoding/json"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/stretchr/testify/require"
)

var (
	cpA = id.MustCheckpointID("aaaaaaaaaaaa")
	cpB = id.MustCheckpointID("bbbbbbbbbbbb")
	cpC = id.MustCheckpointID("01JD5M7Q8R9S0T1V2W3X4Y5Z6A") // ULIDs mix with 12-hex IDs
)

func TestState_RecordCheckpointID(t *testing.T) {
	t.Parallel()

	state := &State{}
	state.RecordCheckpointID(cpA)
	state.RecordCheckpointID(cpB)
	state.RecordCheckpointID(cpA) // rewrite/amend/retry of an earlier checkpoint
	state.RecordCheckpointID(id.EmptyCheckpointID)
	state.RecordCheckpointID(cpC)
	state.RecordCheckpointID(cpB)

	require.Equal(t, []id.CheckpointID{cpA, cpB, cpC}, state.CheckpointIDs,
		"each ID once, in first-recorded order; the empty ID is never listed")
}

func TestState_PreviousCheckpointIDFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		list []id.CheckpointID
		cid  id.CheckpointID
		want id.CheckpointID // empty: the session's first checkpoint
	}{
		{name: "first checkpoint of the session", cid: cpA, want: id.EmptyCheckpointID},
		{name: "new checkpoint follows the last entry", list: []id.CheckpointID{cpA, cpB}, cid: cpC, want: cpB},
		{name: "listed checkpoint follows the entry before it", list: []id.CheckpointID{cpA, cpB, cpC}, cid: cpB, want: cpA},
		{name: "listed first checkpoint", list: []id.CheckpointID{cpA, cpB}, cid: cpA, want: id.EmptyCheckpointID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := &State{CheckpointIDs: tt.list}
			require.Equal(t, tt.want, state.PreviousCheckpointIDFor(tt.cid))
		})
	}
}

// The key is what session metadata and older/newer CLIs read.
func TestState_CheckpointIDsJSON(t *testing.T) {
	t.Parallel()

	data, err := json.Marshal(&State{CheckpointIDs: []id.CheckpointID{cpA, cpC}})
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	require.JSONEq(t, `["aaaaaaaaaaaa","01JD5M7Q8R9S0T1V2W3X4Y5Z6A"]`, string(raw["checkpoint_ids"]))

	data, err = json.Marshal(&State{})
	require.NoError(t, err)
	require.NotContains(t, string(data), "checkpoint_ids")
}
