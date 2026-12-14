package settings

import (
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
