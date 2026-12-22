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
