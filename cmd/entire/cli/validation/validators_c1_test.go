package validation

import "testing"

// TestValidateSessionIDRejectsC1ControlsAndBidi is the write-time defense for
// terminal spoofing: C1 control characters (0x80-0x9F, which several terminals
// treat as introducers) and bidi format runes (used for visual reversal) must
// not pass ValidateSessionID, because values it accepts are stored and later
// rendered by readers that print session IDs. C0 controls are already
// rejected; this closes the same gap for the rest of the Unicode control
// planes.
func TestValidateSessionIDRejectsC1ControlsAndBidi(t *testing.T) {
	t.Parallel()

	for _, id := range []string{
		"sess\u009B40m",  // C1 CSI single-character introducer
		"sess\u009C",     // C1 ST (string terminator)
		"sess\u202Eevil", // bidi override: visual reversal
	} {
		if err := ValidateSessionID(id); err == nil {
			t.Errorf("ValidateSessionID(%q) = nil, want error (C1/bidi must be rejected at write time)", id)
		}
	}

	// ZWJ (U+200D) is Join_Control rather than Bidi_Control and is deliberately
	// accepted: it joins emoji sequences and cannot drive or reorder terminal
	// output. Maintain the project's policy distinction here.
	if err := ValidateSessionID("sess\u200Djoint"); err != nil {
		t.Errorf("ValidateSessionID(%q) = %v, want nil (ZWJ is accepted by policy)", "sess\u200Djoint", err)
	}
}
