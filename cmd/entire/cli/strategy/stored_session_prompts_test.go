package strategy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
)

// storedPromptsStore is a checkpoint with one entry per session.
type storedPromptsStore struct {
	checkpoint.PersistentStore

	readErr  error
	missing  bool // Read returns nil, nil
	sessions []storedPromptsSession
}

type storedPromptsSession struct {
	id, prompts         string
	metaErr, promptsErr error
}

func (s storedPromptsStore) Read(context.Context, id.CheckpointID) (*checkpoint.CheckpointSummary, error) {
	if s.readErr != nil || s.missing {
		return nil, s.readErr
	}
	return &checkpoint.CheckpointSummary{Sessions: make([]checkpoint.SessionFilePaths, len(s.sessions))}, nil
}

func (s storedPromptsStore) ReadSessionMetadata(_ context.Context, _ id.CheckpointID, i int) (*checkpoint.Metadata, error) {
	if err := s.sessions[i].metaErr; err != nil {
		return nil, err
	}
	return &checkpoint.Metadata{SessionID: s.sessions[i].id}, nil
}

func (s storedPromptsStore) ReadSessionPrompts(_ context.Context, _ id.CheckpointID, i int) (string, error) {
	return s.sessions[i].prompts, s.sessions[i].promptsErr
}

func TestStoredSessionPrompts(t *testing.T) {
	t.Parallel()
	errRead := errors.New("unreadable")
	other := storedPromptsSession{id: "other", prompts: "not mine"}
	mine := storedPromptsSession{id: "mine", prompts: "first" + checkpoint.PromptSeparator + "second"}

	tests := []struct {
		name  string
		store storedPromptsStore
		want  []string
	}{
		{"own session among others", storedPromptsStore{sessions: []storedPromptsSession{other, mine}}, []string{"first", "second"}},
		{"unreadable session before it", storedPromptsStore{sessions: []storedPromptsSession{{metaErr: errRead}, mine}}, []string{"first", "second"}},
		{"checkpoint not stored yet", storedPromptsStore{readErr: checkpoint.ErrCheckpointNotFound}, nil},
		{"no summary", storedPromptsStore{missing: true}, nil},
		{"checkpoint unreadable", storedPromptsStore{readErr: errRead}, nil},
		{"session not in it", storedPromptsStore{sessions: []storedPromptsSession{other}}, nil},
		{"own metadata unreadable", storedPromptsStore{sessions: []storedPromptsSession{{id: "mine", metaErr: errRead}}}, nil},
		{"prompts unreadable", storedPromptsStore{sessions: []storedPromptsSession{{id: "mine", promptsErr: errRead}}}, nil},
		{"no prompts", storedPromptsStore{sessions: []storedPromptsSession{{id: "mine"}}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, storedSessionPrompts(t.Context(), tt.store, id.MustCheckpointID("a1b2c3d4e5f6"), "mine"))
		})
	}
}
