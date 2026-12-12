package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
)

// PersonalStoreKey is the top-level user settings block naming the private
// Entire repository the personal checkpoint store uploads to.
//
// Top level, not under `preferences`: v0.13.7 decodes `preferences` with
// DisallowUnknownFields and would drop the whole block (telemetry, review
// profiles) on a key it does not know, while unknown top-level blocks are kept.
// The user settings file is the only place it may live: a repository's
// settings must never choose where a developer's sessions are sent.
const PersonalStoreKey = "personal_store"

// PersonalStoreProviderEntire is the only provider the personal store accepts:
// an Entire-native repository.
const PersonalStoreProviderEntire = "entire"

// personalStoreRepoRe is <project>/<repo>, with the server's name grammar
// (see the native clone ref): a project of 3-32 letters, digits and '-', a
// repo of 1-100 letters, digits, '.', '_' and '-'.
var personalStoreRepoRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{1,30}[A-Za-z0-9])/[A-Za-z0-9_](?:[A-Za-z0-9._-]{0,98}[A-Za-z0-9_])?$`)

// PersonalStore is the `personal_store` block.
type PersonalStore struct {
	Provider string `json:"provider"`
	// Repo is the repository as <project>/<repo>, for display.
	Repo string `json:"repo"`
	// RepoID is the repository's Entire ID, checked when the block was set.
	// Uploads resolve the repository by this ID, so a rename or a new
	// repository taking the old name never redirects them.
	RepoID string `json:"repo_id"`
	// AllowShared records that the user accepted a repository others can
	// read (`personal-repo set --allow-shared`). Without it every upload
	// re-checks who can read the repository and holds back if anyone else can.
	AllowShared bool `json:"allow_shared,omitempty"`
}

// Validate reports why ps cannot be used, or nil.
func (ps PersonalStore) Validate() error {
	if ps.Provider != PersonalStoreProviderEntire {
		return fmt.Errorf("%s.provider must be %q, got %q", PersonalStoreKey, PersonalStoreProviderEntire, ps.Provider)
	}
	if !personalStoreRepoRe.MatchString(ps.Repo) || strings.Contains(ps.Repo, "..") {
		return fmt.Errorf("%s.repo must be <project>/<repo>, got %q", PersonalStoreKey, ps.Repo)
	}
	if strings.TrimSpace(ps.RepoID) == "" {
		return fmt.Errorf("%s.repo_id is empty", PersonalStoreKey)
	}
	return nil
}

// LoadPersonalStore returns the configured personal store, or nil when none is
// set. A block that is present but unusable is an error: uploads stay queued
// rather than go anywhere the developer did not choose.
func LoadPersonalStore(ctx context.Context) (*PersonalStore, error) {
	us, err := usersettings.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("read user settings: %w", err)
	}
	raw, ok := us.Block(PersonalStoreKey)
	if !ok || usersettings.IsJSONNull(raw) {
		return nil, nil //nolint:nilnil // nil, nil is "not configured"
	}
	ps, err := decodePersonalStore(raw)
	if err != nil {
		return nil, err
	}
	return &ps, nil
}

func decodePersonalStore(raw json.RawMessage) (PersonalStore, error) {
	var ps PersonalStore
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ps); err != nil {
		return PersonalStore{}, fmt.Errorf("%s: must be an object with provider, repo and repo_id: %w", PersonalStoreKey, err)
	}
	if err := ps.Validate(); err != nil {
		return PersonalStore{}, err
	}
	return ps, nil
}

// SavePersonalStore writes ps as the `personal_store` block, keeping every
// other block.
func SavePersonalStore(ctx context.Context, ps PersonalStore) error {
	if err := ps.Validate(); err != nil {
		return err
	}
	_, err := usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		value, err := json.Marshal(ps)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", PersonalStoreKey, err)
		}
		blocks[PersonalStoreKey] = value
		return nil
	})
	if err != nil {
		return fmt.Errorf("save %s: %w", PersonalStoreKey, err)
	}
	return nil
}

// ErrNoPersonalStore is ClearPersonalStore's error when no block was set.
var ErrNoPersonalStore = errors.New("no personal store is configured")

// ClearPersonalStore removes the `personal_store` block, keeping every other
// block.
func ClearPersonalStore(ctx context.Context) error {
	_, err := usersettings.Modify(ctx, func(blocks map[string]json.RawMessage) error {
		if _, ok := blocks[PersonalStoreKey]; !ok {
			return ErrNoPersonalStore
		}
		delete(blocks, PersonalStoreKey)
		return nil
	})
	if err != nil {
		return fmt.Errorf("clear %s: %w", PersonalStoreKey, err)
	}
	return nil
}
