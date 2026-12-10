package gitrepo

import (
	"os"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
)

// TestMain keeps the developer's global and system git config (a global
// excludes file, for one) out of every git subprocess these tests start. It is
// set process-wide rather than per test with t.Setenv so the tests that need it
// can still run in parallel.
func TestMain(m *testing.M) {
	gitenv.IsolateMain()
	os.Exit(m.Run())
}
