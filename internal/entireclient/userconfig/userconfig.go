// Package userconfig manages the per-user config.json.
package userconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"

	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// FileName holds per-user CLI settings.
const FileName = "config.json"

// ErrBadConfig marks an unusable config.json.
var ErrBadConfig = errors.New("invalid Entire config")

// Keys config.json accepts, matched exactly.
const (
	tokenStoreKey   = "token_store"
	noAutoUpdateKey = "no_auto_update"
)

var knownKeys = []string{noAutoUpdateKey, tokenStoreKey}

// token_store values config.json accepts.
const (
	TokenStoreFile    = "file"
	TokenStoreKeyring = "keyring"
)

// Config is config.json's parsed contents.
type Config struct {
	// TokenStore is "" or a TokenStore value.
	TokenStore string
	// NoAutoUpdate turns off update checks.
	NoAutoUpdate bool
}

// FilePath is config.json's full path.
func FilePath() string {
	dir, _ := userdirs.ConfigDirChecked() //nolint:errcheck // display only
	return filepath.Join(dir, FileName)
}

// Check reports an unusable config.json.
func Check() error {
	_, err := Load()
	return err
}

// Load reads config.json; missing means zero.
func Load() (Config, error) {
	// Bad override: its consumers report it.
	if _, err := userdirs.ConfigDirChecked(); err != nil {
		return Config{}, nil //nolint:nilerr // see above
	}
	root, err := userdirs.ConfigRootForRead()
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, badConfig(err)
	}
	data, err := osroot.ReadFileNoFollow(root, FileName)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, badConfig(err)
	}
	return parse(data)
}

func parse(data []byte) (Config, error) {
	// A map, so keys match exactly.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return Config{}, badConfig(err)
	}
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if !slices.Contains(knownKeys, key) {
			return Config{}, badConfig(fmt.Errorf("unknown key %q", key))
		}
	}
	var cfg Config
	if raw, ok := keys[tokenStoreKey]; ok {
		if err := json.Unmarshal(raw, &cfg.TokenStore); err != nil {
			return Config{}, badConfig(fmt.Errorf("%s: %w", tokenStoreKey, err))
		}
	}
	switch cfg.TokenStore {
	case "", TokenStoreFile, TokenStoreKeyring:
	default:
		return Config{}, badConfig(fmt.Errorf("%s is %q, want %q or %q", tokenStoreKey, cfg.TokenStore, TokenStoreFile, TokenStoreKeyring))
	}
	if raw, ok := keys[noAutoUpdateKey]; ok {
		if err := json.Unmarshal(raw, &cfg.NoAutoUpdate); err != nil {
			return Config{}, badConfig(fmt.Errorf("%s: %w", noAutoUpdateKey, err))
		}
	}
	return cfg, nil
}

func badConfig(err error) error {
	return fmt.Errorf("%w %s: %w; fix or remove it", ErrBadConfig, FilePath(), err)
}

// RememberFileStore persists an explicit login choice. Never replace a
// configured keyring or silently repair a malformed configuration.
func RememberFileStore() error {
	root, err := userdirs.ConfigRoot()
	if err != nil {
		return fmt.Errorf("open CLI configuration: %w", err)
	}
	data, err := osroot.ReadFileNoFollow(root, FileName)
	if errors.Is(err, fs.ErrNotExist) {
		data = []byte("{}")
	} else if err != nil {
		return badConfig(err)
	}
	cfg, err := parse(data)
	if err != nil {
		return err
	}
	if cfg.TokenStore == TokenStoreKeyring {
		return errors.New("keyring already configured, leaving config.json unchanged")
	}
	if cfg.TokenStore == TokenStoreFile {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return badConfig(errors.New("expected an object"))
	}
	fields[tokenStoreKey] = json.RawMessage(`"file"`)
	data, err = jsonutil.MarshalIndentWithNewline(fields, "", "  ")
	if err == nil {
		err = jsonutil.WriteFileAtomicIn(root, FileName, data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("save file token store: %w", err)
	}
	return nil
}
