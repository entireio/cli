package agent

import "context"

type readOnlyParseKey struct{}

// WithReadOnlyParse marks ctx for a ParseHookEvent that must not write
// anything: a hook fired outside any repository, where only a user-config
// pointer is recorded. Parsers that stage files (Pi's transcript capture)
// skip that step under it.
func WithReadOnlyParse(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyParseKey{}, true)
}

// IsReadOnlyParse reports whether ctx carries WithReadOnlyParse.
func IsReadOnlyParse(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyParseKey{}).(bool) //nolint:errcheck // absent means false
	return v
}
