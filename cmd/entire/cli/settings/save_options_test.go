package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SaveOptionsToFile keeps the file's key order and appends keys it adds.
// Not parallel: uses t.Chdir.
func TestSaveOptionsToFile_PreservesKeyOrder(t *testing.T) {
	dir := newCheckpointsSettingsRepo(t)
	writeFile(t, dir, "settings.json", `{"telemetry": true, "enabled": true, "log_level": "info"}`)

	s, err := LoadFromFile(filepath.Join(dir, EntireSettingsFile))
	require.NoError(t, err)
	s.SummaryTimeoutSeconds = 30
	require.NoError(t, SaveOptionsToFile(t.Context(), s, EntireSettingsFile))

	data, err := os.ReadFile(filepath.Join(dir, EntireSettingsFile))
	require.NoError(t, err)
	assert.Equal(t, []string{"telemetry", "enabled", "log_level", "summary_timeout_seconds"}, topLevelKeyOrder(data))
}

func TestSaveOptionsToFile_RejectsUnknownTarget(t *testing.T) {
	newCheckpointsSettingsRepo(t)
	err := SaveOptionsToFile(t.Context(), &EntireSettings{}, "other.json")
	require.ErrorContains(t, err, `unknown settings target "other.json"`)
}

// Values keep <, > and & as written, like the other settings writers.
func TestSaveOptionsToFile_DoesNotEscapeHTML(t *testing.T) {
	dir := newCheckpointsSettingsRepo(t)
	s := &EntireSettings{LogLevel: "a<b>&c"}
	require.NoError(t, SaveOptionsToFile(t.Context(), s, EntireSettingsFile))

	data, err := os.ReadFile(filepath.Join(dir, EntireSettingsFile))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"log_level": "a<b>&c"`)
}

// A stored null "enabled" is dropped like a missing one, so an option change
// does not turn Entire on over the project file.
func TestSaveOptionsToFile_Enabled(t *testing.T) {
	for name, tc := range map[string]struct {
		local string
		want  any
	}{
		"null":                 {`{"enabled": null}`, nil},
		"null with whitespace": {"{\"enabled\": \n null \n}", nil},
		"absent":               {`{"log_level": "info"}`, nil},
		"true":                 {`{"enabled": true}`, true},
		"false":                {`{"enabled": false}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newCheckpointsSettingsRepo(t)
			writeFile(t, dir, "settings.json", `{"enabled": false}`)
			writeFile(t, dir, "settings.local.json", tc.local)

			localPath := filepath.Join(dir, EntireSettingsLocalFile)
			s, err := LoadFromFile(localPath)
			require.NoError(t, err)
			s.SummaryTimeoutSeconds = 30
			require.NoError(t, SaveOptionsToFile(t.Context(), s, EntireSettingsLocalFile))

			data, err := os.ReadFile(localPath)
			require.NoError(t, err)
			var saved map[string]any
			require.NoError(t, json.Unmarshal(data, &saved))
			got, stored := saved["enabled"]
			assert.Equal(t, tc.want != nil, stored)
			assert.Equal(t, tc.want, got)

			merged, err := Load(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.want == true, merged.Enabled)
			assert.Equal(t, 30, merged.SummaryTimeoutSeconds)
		})
	}
}

// The decoder reads the project file's "enabled" in any case and the local
// merge reads only the lowercase key, so an option change keeps the spelling
// that decided the value.
func TestSaveOptionsToFile_EnabledSpellings(t *testing.T) {
	for name, tc := range map[string]struct {
		file, project, local string
		wantKeys             map[string]any
		wantEnabled          bool
	}{
		"project false": {
			file: EntireSettingsFile, project: `{"Enabled": false}`,
			wantKeys: map[string]any{"Enabled": false},
		},
		"project true": {
			file: EntireSettingsFile, project: `{"ENABLED": true}`,
			wantKeys: map[string]any{"ENABLED": true}, wantEnabled: true,
		},
		"project null": {
			file: EntireSettingsFile, project: `{"Enabled": null}`,
			wantKeys: map[string]any{}, wantEnabled: true,
		},
		"project false then lowercase null": {
			file: EntireSettingsFile, project: `{"Enabled": false, "enabled": null}`,
			wantKeys: map[string]any{"Enabled": false},
		},
		"project last spelling wins": {
			file: EntireSettingsFile, project: `{"enabled": true, "Enabled": false}`,
			wantKeys: map[string]any{"Enabled": false},
		},
		"project repeated key ending in null": {
			file: EntireSettingsFile, project: `{"enabled": false, "enabled": null}`,
			wantKeys: map[string]any{"enabled": false},
		},
		"project repeated across spellings": {
			file: EntireSettingsFile, project: `{"enabled": true, "Enabled": false, "enabled": true}`,
			wantKeys: map[string]any{"enabled": true}, wantEnabled: true,
		},
		"local repeated key ending in null": {
			file: EntireSettingsLocalFile, project: `{"enabled": true}`, local: `{"enabled": false, "enabled": null}`,
			wantKeys: map[string]any{}, wantEnabled: true,
		},
		"local false": {
			file: EntireSettingsLocalFile, project: `{"enabled": true}`, local: `{"Enabled": false}`,
			wantKeys: map[string]any{"Enabled": false}, wantEnabled: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newCheckpointsSettingsRepo(t)
			writeFile(t, dir, "settings.json", tc.project)
			if tc.local != "" {
				writeFile(t, dir, "settings.local.json", tc.local)
			}
			before, err := Load(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.wantEnabled, before.Enabled)

			path := filepath.Join(dir, tc.file)
			s, err := LoadFromFile(path)
			require.NoError(t, err)
			s.SummaryTimeoutSeconds = 30
			require.NoError(t, SaveOptionsToFile(t.Context(), s, tc.file))

			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var saved map[string]any
			require.NoError(t, json.Unmarshal(data, &saved))
			delete(saved, "summary_timeout_seconds")
			assert.Equal(t, tc.wantKeys, saved)

			after, err := Load(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.wantEnabled, after.Enabled)
			assert.Equal(t, 30, after.SummaryTimeoutSeconds)
		})
	}
}
