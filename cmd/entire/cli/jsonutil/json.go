// Package jsonutil provides JSON utilities with consistent formatting.
package jsonutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MarshalIndentWithNewline is like json.MarshalIndent but adds a trailing newline.
// This ensures JSON files have proper POSIX line endings.
func MarshalIndentWithNewline(v any, prefix, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, indent)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encoding JSON: %w", err)
	}
	return buf.Bytes(), nil
}

// MarshalWithNoHTMLEscape is like json.Marshal but disables HTML escaping.
func MarshalWithNoHTMLEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encoding JSON: %w", err)
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

// RequireEOF reports an error unless dec has nothing left but whitespace. Call
// it after decoding a document that must be exactly one JSON value: a second
// value (concatenated writes, an editor that appended) or stray characters
// would otherwise be ignored, and the document honored only in part.
func RequireEOF(dec *json.Decoder) error {
	var trailing json.RawMessage
	err := dec.Decode(&trailing)
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errors.New("multiple JSON values")
	default:
		return fmt.Errorf("trailing data: %w", err)
	}
}

// Member is one key of a JSON object and its value as written.
type Member struct {
	Key   string
	Value json.RawMessage
}

// ObjectMembers returns every member of the JSON object data in file order,
// each occurrence of a repeated key included: decoding into a map or struct
// keeps only the last one. A JSON null has no members; anything else that is
// not exactly one object is an error.
func ObjectMembers(data []byte) ([]Member, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("reading JSON object: %w", err)
	}
	if tok == nil {
		return nil, RequireEOF(dec)
	}
	if tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var members []Member
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("reading JSON object: %w", err)
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("not a JSON object")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("reading JSON object: %w", err)
		}
		members = append(members, Member{Key: key, Value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("reading JSON object: %w", err)
	}
	if err := RequireEOF(dec); err != nil {
		return nil, err
	}
	return members, nil
}
