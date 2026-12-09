package strategy

import (
	"context"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
	"github.com/entireio/cli/cmd/entire/cli/settings"
)

// EnsureCheckpointBackendDecided settles, once per clone, which backend a
// repository with no backend setting writes to. See
// settings.EnsureCheckpointBackendDecided.
func EnsureCheckpointBackendDecided(ctx context.Context) {
	settings.EnsureCheckpointBackendDecided(ctx)
}

// GenerateCheckpointID mints a checkpoint ID after settling the backend, so
// a repository with no backend setting decides before its first checkpoint
// and the ID format matches the store it is written to.
func GenerateCheckpointID(ctx context.Context) (id.CheckpointID, error) {
	EnsureCheckpointBackendDecided(ctx)
	return checkpoint.GenerateCheckpointID(ctx) //nolint:wrapcheck // dispatcher
}
