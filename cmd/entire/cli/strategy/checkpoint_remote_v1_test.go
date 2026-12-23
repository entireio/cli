package strategy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// An Entire checkpoint repository never holds the v1 branch, so a checkpoint
// read skips it without a fetch.
func TestFetchCheckpointRemoteMetadataBranch_EntireStoreHoldsNoV1(t *testing.T) {
	t.Parallel()
	err := FetchCheckpointRemoteMetadataBranch(context.Background(), "entire://aws-us-east-2.entire.io/et/proj/checkpoints")
	require.ErrorIs(t, err, ErrEntireStoreHoldsNoV1)
}
