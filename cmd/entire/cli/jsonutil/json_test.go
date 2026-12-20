package jsonutil

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRequireEOF(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		wantErr string // empty: no error
	}{
		{"one value", `{"a":1}`, ""},
		{"trailing whitespace", "{\"a\":1}\n\r\n \t", ""},
		{"second value", `{"a":1}` + "\n" + `{"a":2}`, "multiple JSON values"},
		{"second scalar", `{"a":1} 2`, "multiple JSON values"},
		{"trailing garbage", `{"a":1}x`, "trailing data"},
		{"stray closing brace", `{"a":1}}`, "trailing data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dec := json.NewDecoder(bytes.NewReader([]byte(tt.input)))
			var first map[string]int
			if err := dec.Decode(&first); err != nil {
				t.Fatalf("decoding the first value: %v", err)
			}
			err := RequireEOF(dec)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("RequireEOF: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("RequireEOF error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// Decoding into a map keeps only the last of a repeated key; ObjectMembers
// returns every occurrence, in file order.
func TestObjectMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    []string // key=value pairs
		wantErr bool
	}{
		{name: "repeated key", input: `{"a":false, "b":{"c":1}, "a" : true}`, want: []string{"a=false", `b={"c":1}`, "a=true"}},
		{name: "empty object", input: ` {} `},
		{name: "null", input: `null`},
		{name: "not an object", input: `[1]`, wantErr: true},
		{name: "truncated", input: `{"a":`, wantErr: true},
		{name: "trailing value", input: `{"a":1} {}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			members, err := ObjectMembers([]byte(tt.input))

			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			var got []string
			for _, m := range members {
				got = append(got, m.Key+"="+string(m.Value))
			}
			if strings.Join(got, " ") != strings.Join(tt.want, " ") {
				t.Errorf("members = %v, want %v", got, tt.want)
			}
		})
	}
}
