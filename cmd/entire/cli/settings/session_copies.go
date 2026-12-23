package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// SessionCopiesKey is the top-level user settings block that controls
// session copies: a session started outside any repository that commits in a
// repository also writes its session ref into that repository, pushed where
// the repository's checkpoints go. Top level, like PersonalStoreKey, for the
// same v0.13.7 `preferences` decoding reason, and user settings only: a
// repository's settings never turn copies on.
const SessionCopiesKey = "session_copies"

// SessionCopies is the `session_copies` block.
type SessionCopies struct {
	// LinkedRepos turns copies off when false; absent means on.
	LinkedRepos *bool `json:"linked_repos,omitempty"`
	// AcknowledgedAt is when the user agreed that copies are shared with the
	// readers of the repositories they go to. Until then copies are written
	// locally and none is pushed.
	AcknowledgedAt *time.Time `json:"acknowledged_at,omitempty"`
}

// Enabled reports whether copies are written: on unless turned off.
func (c SessionCopies) Enabled() bool {
	return c.LinkedRepos == nil || *c.LinkedRepos
}

// Acknowledged reports whether copies may be pushed.
func (c SessionCopies) Acknowledged() bool {
	return c.Enabled() && c.AcknowledgedAt != nil && !c.AcknowledgedAt.IsZero()
}

// LoadSessionCopies reads the `session_copies` block; absent is the zero
// block (on, not acknowledged). An unreadable settings file or a malformed
// block is an error, which callers treat as off: copying is the riskier
// choice.
func LoadSessionCopies(ctx context.Context) (SessionCopies, error) {
	us, err := usersettings.Load(ctx)
	if err != nil {
		return SessionCopies{}, fmt.Errorf("read user settings: %w", err)
	}
	raw, ok := us.Block(SessionCopiesKey)
	if !ok || usersettings.IsJSONNull(raw) {
		return SessionCopies{}, nil
	}
	var c SessionCopies
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return SessionCopies{}, fmt.Errorf("%s: must be an object with linked_repos and acknowledged_at: %w", SessionCopiesKey, err)
	}
	return c, nil
}

// SessionCopiesOn reports whether copies are written, failing closed.
func SessionCopiesOn(ctx context.Context) bool {
	c, err := LoadSessionCopies(ctx)
	return err == nil && c.Enabled()
}

// SaveSessionCopies writes the block with linked_repos set to on and, when
// on, acknowledged at now (off clears the acknowledgement), keeping every
// other block.
func SaveSessionCopies(ctx context.Context, on bool, now time.Time) error {
	c := SessionCopies{LinkedRepos: &on}
	if on {
		at := now.UTC()
		c.AcknowledgedAt = &at
	}
	_, err := usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		value, err := json.Marshal(c)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", SessionCopiesKey, err)
		}
		blocks[SessionCopiesKey] = value
		return nil
	})
	if err != nil {
		return fmt.Errorf("save %s: %w", SessionCopiesKey, err)
	}
	return nil
}

// acceptSessionCopiesOption is the repository-level strategy option that
// refuses session copies: false keeps sessions from outside the repository
// to their marker checkpoints. A restriction only: true (or absent) never
// turns copies on against the user's setting.
const acceptSessionCopiesOption = "accept_session_copies"

// RefusesSessionCopies reports whether the repository's settings refuse
// session copies (strategy_options.accept_session_copies: false).
func (s *EntireSettings) RefusesSessionCopies() bool {
	if s == nil || s.StrategyOptions == nil {
		return false
	}
	v, ok := s.StrategyOptions[acceptSessionCopiesOption].(bool)
	return ok && !v
}
