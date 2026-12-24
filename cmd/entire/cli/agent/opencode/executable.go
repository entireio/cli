package opencode

import (
	"context"
	"slices"

	"github.com/entireio/cli/cmd/entire/cli/agent"

	"golang.org/x/mod/semver"
)

// openCodeInstalls returns the OpenCode binaries on this machine: the
// `opencode` on PATH first, then the ones OpenCode installs off PATH
// (~/.opencode/bin, the macOS desktop app's bundled CLI; see
// agent.CLIInstalls). Every install reads the same session database, so any
// of them can export a session another one recorded, as long as it
// understands the database's schema.
func openCodeInstalls() []string {
	return agent.CLIInstalls(openCodeBinary)
}

// openCodeExecutable returns the binary OpenCode commands run: the first of
// openCodeInstalls, which is also the one agent.SummaryCLIPath reports, else
// the bare name, so the command fails with its own not-found error.
func openCodeExecutable() string {
	if installs := openCodeInstalls(); len(installs) > 0 {
		return installs[0]
	}
	return openCodeBinary
}

// newestOpenCodeFirst orders installs by their reported version, newest first;
// an install whose version is unreadable goes last. A database migrated by a
// newer OpenCode is readable only by that OpenCode or a later one.
func newestOpenCodeFirst(ctx context.Context, installs []string) []string {
	versions := make(map[string]string, len(installs))
	for _, bin := range installs {
		versions[bin] = detectOpenCodeCLI(ctx, bin).version
	}
	sorted := slices.Clone(installs)
	slices.SortStableFunc(sorted, func(a, b string) int {
		// semver.Compare ranks an invalid ("") version below every valid one.
		return semver.Compare(versions[b], versions[a])
	})
	return sorted
}
