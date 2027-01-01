package usersettings

import (
	"os"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/testutil/gitenv"
)

// TestMain keeps the developer's git config out of every git process these
// tests start, and every one the code under test starts; see gitenv.IsolateMain.
func TestMain(m *testing.M) {
	gitenv.IsolateMain()
	os.Exit(m.Run())
}
