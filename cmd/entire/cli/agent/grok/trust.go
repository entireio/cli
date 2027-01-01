package grok

import (
	"context"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/paths"
)

// ProjectTrusted reports whether Grok runs the current checkout's project
// hooks. Until the folder is trusted Grok skips them without saying so. Trust
// is per checkout: one nested in a trusted folder needs its own. False when
// Grok's records cannot be read.
func ProjectTrusted(ctx context.Context) bool {
	home, err := grokHome()
	if err != nil {
		return false
	}
	if os.Getenv("GROK_FOLDER_TRUST") == "0" {
		return true
	}
	var config struct {
		FolderTrust struct {
			Enabled *bool `toml:"enabled"`
		} `toml:"folder_trust"`
	}
	if readTOML(filepath.Join(home, "config.toml"), &config) && config.FolderTrust.Enabled != nil && !*config.FolderTrust.Enabled {
		return true
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return false
	}
	var records struct {
		Folders map[string]struct {
			Trusted bool `toml:"trusted"`
		} `toml:"folders"`
	}
	if !readTOML(filepath.Join(home, "trusted_folders.toml"), &records) {
		return false
	}
	root = resolveLinks(root)
	for folder, record := range records.Folders {
		if record.Trusted && filepath.Clean(folder) == root {
			return true
		}
	}
	return false
}

// AgentHostInUse reports whether Grok 2 has run with this Grok home. Unlike
// Grok 1, it also holds back the user's own hooks ($GROK_HOME/hooks) in an
// interactive session until the folder is trusted.
func AgentHostInUse() bool {
	home, err := grokHome()
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(home, agentHostDirName))
	return err == nil && info.IsDir()
}

func readTOML(path string, v any) bool {
	data, err := agent.UserConfigFile{Path: path}.Read()
	return err == nil && toml.Unmarshal(data, v) == nil
}
