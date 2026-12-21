package tokenstore

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckBackend(t *testing.T) {
	t.Parallel()

	dbusErr := errors.New("The name org.freedesktop.secrets was not provided by any .service files")
	other := errors.New("backend exploded")
	tests := []struct {
		name    string
		val     string
		err     error
		wantVal string
		wantIs  error
	}{
		{name: "found passes through", val: "tok", wantVal: "tok"},
		{name: "not found passes through", err: ErrNotFound, wantIs: ErrNotFound},
		{name: "other error passes through", err: other, wantIs: other},
		{name: "absent secret service becomes ErrNoKeyringService", err: dbusErr, wantIs: ErrNoKeyringService},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := checkBackend(tt.val, tt.err)
			if got != tt.wantVal {
				t.Errorf("val = %q, want %q", got, tt.wantVal)
			}
			if !errors.Is(err, tt.wantIs) || (tt.wantIs == nil && err != nil) {
				t.Errorf("err = %v, want match %v", err, tt.wantIs)
			}
			if errors.Is(err, ErrNoKeyringService) {
				// The remedy must be in the text the user reads, and the
				// raw backend error must stay reachable as the cause.
				if !strings.Contains(err.Error(), "ENTIRE_TOKEN_STORE=file") {
					t.Errorf("err = %v, want it to name ENTIRE_TOKEN_STORE=file", err)
				}
				if !errors.Is(err, dbusErr) {
					t.Errorf("err = %v, want the D-Bus cause preserved", err)
				}
			}
		})
	}
}
