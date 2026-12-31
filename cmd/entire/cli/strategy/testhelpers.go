package strategy

import "context"

// ResetRedactionConfiguredForTest reinitializes the EnsureRedactionConfigured
// sync.Once so a test in another package can assert that a command's entry
// point configures redaction. Without it the Once may already be consumed by
// an earlier test in the same process, and the assertion passes or fails on
// test order rather than on the wiring under test.
func ResetRedactionConfiguredForTest() {
	resetRedactionConfiguredForTest()
}

// FailSessionStateSavesForTest makes the save that ends every
// MutateSessionState call fail with err, until the returned restore runs. The
// save is process-wide, so a test using it cannot run in parallel.
func FailSessionStateSavesForTest(err error) (restore func()) {
	saved := saveMutatedSessionState
	saveMutatedSessionState = func(context.Context, *SessionState) error { return err }
	return func() { saveMutatedSessionState = saved }
}
