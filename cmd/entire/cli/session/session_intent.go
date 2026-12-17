package session

import "time"

// IntentStillHereInterval is how often a session whose intent was sent
// tells entire-api it is still running. entire-api lists a session as active
// only while it hears from it, so this must stay well inside that window.
const IntentStillHereInterval = 15 * time.Minute

// IntentState is what Entire has published, or still has to publish,
// of a session's intent. The intent text lives here and never on a command
// line, where other local users could read it.
type IntentState struct {
	// Text is the latest intent, redacted, and SetAt when the agent stated it.
	Text  string    `json:"text"`
	SetAt time.Time `json:"set_at"`
	// ReadAtTurnEnd records that Text was read from the turn's transcript at
	// turn end because no tool hook caught its echo. Only such an intent may
	// be replaced from a transcript again; a hook's write clears it.
	ReadAtTurnEnd bool `json:"read_at_turn_end,omitempty"`

	// SentText and SentSetAt are the intent and intent_at entire-api last
	// accepted; they differ from Text and SetAt while a send is pending or
	// failed. A resumed session keeps its text under a new SetAt. State from
	// a release that kept only SentText has no SentSetAt.
	SentText  string     `json:"sent_text,omitempty"`
	SentSetAt *time.Time `json:"sent_set_at,omitempty"`
	// SeenAt is when entire-api last accepted any send for the session.
	SeenAt *time.Time `json:"seen_at,omitempty"`

	// EndedAt is when a session with an intent ended, and EndedSent that
	// entire-api has been told. An end before the intent was confirmed sent
	// goes out with the intent.
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	EndedSent bool       `json:"ended_sent,omitempty"`

	// SpawnedAt is when a hook last started a sender, so the hooks of every
	// turn do not each start one while a send is failing.
	SpawnedAt *time.Time `json:"spawned_at,omitempty"`
	// BlockedUntil holds back sends after a refusal that retrying soon will
	// not fix: not logged in, or a repository entire-api does not know.
	BlockedUntil *time.Time `json:"blocked_until,omitempty"`

	// Attempt is the last send that may not have landed. entire-api treats a
	// write under an already-accepted Idempotency-Key as a retry that changes
	// nothing, so a retry of the same content resends this body under its key.
	Attempt *IntentAttempt `json:"attempt,omitempty"`
}

// IntentAttempt is one send's body and Idempotency-Key as sent.
type IntentAttempt struct {
	Key      string     `json:"key"`
	Intent   string     `json:"intent,omitempty"`
	IntentAt *time.Time `json:"intent_at,omitempty"`
	Branch   string     `json:"branch,omitempty"`
	EndedAt  *time.Time `json:"ended_at,omitempty"`
}

// SameContent reports whether a carries the same intent, branch and end as b,
// ignoring the key each was sent under.
func (a *IntentAttempt) SameContent(b *IntentAttempt) bool {
	return a.Intent == b.Intent && a.Branch == b.Branch && sameTime(a.IntentAt, b.IntentAt) && sameTime(a.EndedAt, b.EndedAt)
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// Pending reports whether the latest intent has not been accepted yet.
func (s *IntentState) Pending() bool {
	if s.Text == "" || s.Text != s.SentText {
		return s.Text != ""
	}
	return s.SentSetAt != nil && !s.SetAt.Equal(*s.SentSetAt)
}

// MayBeSent reports whether entire-api may hold the intent: it accepted one,
// or a send is in flight or went unanswered and may have landed. An attempt
// that carries an end counts too: an end is only sent for an intent entire-api
// may hold, and its attempt replaces the one that carried the intent.
func (s *IntentState) MayBeSent() bool {
	return s.SentText != "" || (s.Attempt != nil && (s.Attempt.Intent != "" || s.Attempt.EndedAt != nil))
}

// StillHereDue reports whether entire-api should hear that the session is
// still running.
func (s *IntentState) StillHereDue(now time.Time) bool {
	return s.SentText != "" && s.EndedAt == nil && (s.SeenAt == nil || now.Sub(*s.SeenAt) >= IntentStillHereInterval)
}

// EndedDue reports whether entire-api still has to hear the session ended.
func (s *IntentState) EndedDue() bool {
	return s.EndedAt != nil && !s.EndedSent
}

// Blocked reports whether sends are held back at now.
func (s *IntentState) Blocked(now time.Time) bool {
	return s.BlockedUntil != nil && now.Before(*s.BlockedUntil)
}

// SendDue reports whether a sender has anything to send at now.
func (s *IntentState) SendDue(now time.Time) bool {
	if s.Blocked(now) || s.EndedSent {
		return false
	}
	return s.Pending() || s.StillHereDue(now) || s.EndedDue()
}

// SendDueFor reports whether a sender has anything to send at now with
// session intent on or off. Off, the only send is the end of an intent
// entire-api may hold: no new intent and no "still here".
func (s *IntentState) SendDueFor(now time.Time, enabled bool) bool {
	return s.SendDue(now) && (enabled || (s.EndedDue() && s.MayBeSent()))
}
