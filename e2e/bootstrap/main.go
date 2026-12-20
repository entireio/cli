// Package main provides a pre-test bootstrap command that runs agent-specific
// setup (auth config, warmup) before E2E tests. Usage: go run ./e2e/bootstrap [agent]
package main

import (
	"fmt"
	"os"

	"github.com/entireio/cli/e2e/agents"
)

func main() {
	// Optional: pass agent name as argument to bootstrap only that agent.
	filter := ""
	if len(os.Args) > 1 {
		filter = os.Args[1]
	}

	matched := false
	for _, a := range agents.All() {
		if filter != "" && a.Name() != filter {
			continue
		}
		matched = true
		fmt.Fprintf(os.Stderr, "bootstrapping %s...\n", a.Name())
		if err := a.Bootstrap(); err != nil {
			fmt.Fprintf(os.Stderr, "bootstrap %s: %v\n", a.Name(), err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "bootstrapping %s: done\n", a.Name())
	}
	// A name that matches no agent would otherwise skip bootstrap silently.
	if !matched {
		fmt.Fprintf(os.Stderr, "bootstrap: no agent named %q (unknown name, or its binary is not on PATH)\n", filter)
		os.Exit(1)
	}
}
