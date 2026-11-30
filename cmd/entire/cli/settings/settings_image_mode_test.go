package settings

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// These tests use setupSettingsDir (t.Chdir) and t.Setenv, both process-global,
// so they cannot run in parallel.

// effectiveImageMode reports the mode the transcript pipeline acts on.
func effectiveImageMode(ctx context.Context) string {
	switch {
	case IsImageDropEnabled(ctx):
		return "drop"
	case IsImageExternalizationEnabled(ctx):
		return "externalize"
	default:
		return "inline"
	}
}

func TestImageMode(t *testing.T) {
	tests := []struct {
		name  string
		base  string
		local string
		env   string
		want  string
	}{
		{"unset means inline", `{"enabled": true}`, "", "", "inline"},
		{"images inline", `{"enabled": true, "redaction": {"images": "inline"}}`, "", "", "inline"},
		{"images externalize", `{"enabled": true, "redaction": {"images": "externalize"}}`, "", "", "externalize"},
		{"images drop", `{"enabled": true, "redaction": {"images": "drop"}}`, "", "", "drop"},
		{"local images drop", `{"enabled": true}`, `{"redaction": {"images": "drop"}}`, "", "drop"},
		{"local images externalize", `{"enabled": true}`, `{"redaction": {"images": "externalize"}}`, "", "externalize"},

		// Old keys keep their meaning.
		{"old drop_images", `{"enabled": true, "redaction": {"drop_images": true}}`, "", "", "drop"},
		{"old externalize_images", `{"enabled": true, "redaction": {"externalize_images": true}}`, "", "", "externalize"},
		{"old both on", `{"enabled": true, "redaction": {"drop_images": true, "externalize_images": true}}`, "", "", "drop"},

		// Both forms in one file: the stricter wins.
		{"inline vs old drop", `{"enabled": true, "redaction": {"images": "inline", "drop_images": true}}`, "", "", "drop"},
		{"externalize vs old drop", `{"enabled": true, "redaction": {"images": "externalize", "drop_images": true}}`, "", "", "drop"},
		{"inline vs old externalize", `{"enabled": true, "redaction": {"images": "inline", "externalize_images": true}}`, "", "", "externalize"},
		{"drop vs old false", `{"enabled": true, "redaction": {"images": "drop", "drop_images": false, "externalize_images": false}}`, "", "", "drop"},
		{"local inline vs old drop", `{"enabled": true}`, `{"redaction": {"images": "inline", "drop_images": true}}`, "", "drop"},
		{"local inline vs old externalize", `{"enabled": true}`, `{"redaction": {"images": "inline", "externalize_images": true}}`, "", "externalize"},

		// A local file can't undo a committed drop, in either key form.
		{"local images inline vs committed images drop", `{"enabled": true, "redaction": {"images": "drop"}}`, `{"redaction": {"images": "inline"}}`, "", "drop"},
		{"local images inline vs committed drop_images", `{"enabled": true, "redaction": {"drop_images": true}}`, `{"redaction": {"images": "inline"}}`, "", "drop"},
		{"local images externalize vs committed images drop", `{"enabled": true, "redaction": {"images": "drop"}}`, `{"redaction": {"images": "externalize"}}`, "", "drop"},
		{"local drop_images false vs committed images drop", `{"enabled": true, "redaction": {"images": "drop"}}`, `{"redaction": {"drop_images": false}}`, "", "drop"},

		// Otherwise the local file overrides the project file.
		{"local images inline overrides committed externalize", `{"enabled": true, "redaction": {"images": "externalize"}}`, `{"redaction": {"images": "inline"}}`, "", "inline"},
		{"local images inline overrides committed old externalize", `{"enabled": true, "redaction": {"externalize_images": true}}`, `{"redaction": {"images": "inline"}}`, "", "inline"},
		{"local old externalize false overrides committed externalize", `{"enabled": true, "redaction": {"images": "externalize"}}`, `{"redaction": {"externalize_images": false}}`, "", "inline"},
		{"local images externalize overrides committed inline", `{"enabled": true, "redaction": {"images": "inline"}}`, `{"redaction": {"images": "externalize"}}`, "", "externalize"},
		{"local drop_images false alone keeps committed externalize", `{"enabled": true, "redaction": {"images": "externalize"}}`, `{"redaction": {"drop_images": false}}`, "", "externalize"},
		{"local redaction without image keys keeps committed externalize", `{"enabled": true, "redaction": {"images": "externalize"}}`, `{"redaction": {"pii": {"enabled": true}}}`, "", "externalize"},

		// The env override turns externalization on; drop still wins.
		{"env on inline", `{"enabled": true, "redaction": {"images": "inline"}}`, "", "1", "externalize"},
		{"env vs images drop", `{"enabled": true, "redaction": {"images": "drop"}}`, "", "1", "drop"},
		{"env vs local images drop", `{"enabled": true}`, `{"redaction": {"images": "drop"}}`, "1", "drop"},

		// An invalid value fails the load, and a failed load with a redaction
		// block drops images.
		{"invalid committed value fails closed", `{"enabled": true, "redaction": {"images": "none"}}`, "", "", "drop"},
		{"invalid local value fails closed", `{"enabled": true}`, `{"redaction": {"images": "Drop"}}`, "", "drop"},
		{"empty value fails closed", `{"enabled": true, "redaction": {"images": ""}}`, "", "", "drop"},
		{"non-string value fails closed", `{"enabled": true, "redaction": {"images": true}}`, "", "", "drop"},
		{"invalid value fails closed despite env", `{"enabled": true, "redaction": {"images": "none"}}`, "", "1", "drop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupSettingsDir(t, tt.base, tt.local)
			t.Setenv("ENTIRE_EXTERNALIZE_IMAGES", tt.env)
			if got := effectiveImageMode(context.Background()); got != tt.want {
				t.Errorf("image mode = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImageMode_InvalidValueIsASettingsError(t *testing.T) {
	assertNamesAllowedValues := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected an error for an invalid redaction.images value")
		}
		for _, want := range []string{"redaction.images", `"none"`, "inline", "externalize", "drop"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %s", err, want)
			}
		}
	}

	t.Run("LoadFromBytes", func(t *testing.T) {
		_, err := LoadFromBytes([]byte(`{"enabled": true, "redaction": {"images": "none"}}`))
		assertNamesAllowedValues(t, err)
	})
	t.Run("committed file", func(t *testing.T) {
		setupSettingsDir(t, `{"enabled": true, "redaction": {"images": "none"}}`, "")
		_, err := Load(context.Background())
		assertNamesAllowedValues(t, err)
	})
	t.Run("local file", func(t *testing.T) {
		setupSettingsDir(t, `{"enabled": true}`, `{"redaction": {"images": "none"}}`)
		_, err := Load(context.Background())
		assertNamesAllowedValues(t, err)
	})
}

// The merged settings must not gain an "images" key no file set: older CLIs
// reject a settings file containing it, so saving the merged value back would
// stop their checkpoints.
func TestImageMode_MergeDoesNotIntroduceImagesKey(t *testing.T) {
	setupSettingsDir(t,
		`{"enabled": true, "redaction": {"drop_images": true}}`,
		`{"redaction": {"externalize_images": true}}`)
	s, err := Load(context.Background())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if strings.Contains(string(data), `"images"`) {
		t.Errorf("merged settings marshal an images key: %s", data)
	}
}
