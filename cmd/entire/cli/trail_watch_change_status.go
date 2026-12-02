package cli

import (
	"encoding/json"
	"strconv"
)

// changeStatusChangedEvent is recorded each time a Change moves between draft,
// open, closed and merged. Payload: {from, to, head_sha}; actor_id is null for
// forge changes, agents and the system.
const changeStatusChangedEvent = "change.status_changed"

const (
	changeStatusDraft  = "draft"
	changeStatusOpen   = "open"
	changeStatusClosed = "closed"
	changeStatusMerged = "merged"
)

// changeStatusLine renders a change.status_changed event, for example
// "change merged (open → merged, head 3f9c2a1b)".
func changeStatusLine(ev reviewStreamEvent) string {
	from := payloadString(ev.Payload, "from")
	to := payloadString(ev.Payload, "to")

	line := changeStatusVerb(from, to)
	if ev.ActorID != "" {
		line += " by " + ev.ActorID
	}
	detail := from + " → " + to
	if head := payloadString(ev.Payload, "head_sha"); head != "" {
		detail += ", head " + shortSHA(head)
	}
	return line + " (" + detail + ")"
}

func changeStatusVerb(from, to string) string {
	switch {
	case to == changeStatusMerged:
		return "change merged"
	case to == changeStatusClosed:
		return "change closed"
	case to == changeStatusDraft:
		return "change moved to draft"
	case from == changeStatusDraft && to == changeStatusOpen:
		return "change opened from draft"
	case from == changeStatusClosed && to == changeStatusOpen:
		return "change reopened"
	default:
		return "change status changed"
	}
}

// changeStatusTracker tells watch when the watched Change has merged or
// closed, so it can stop.
//
// Watch replays the Change's whole log, so a close seen during the replay may
// have been reopened since. The tracker only reports finished once it has read
// up to the newest event that existed when the stream opened (the ready
// frame's latest_event_id), and the last status it saw is merged or closed.
// Without a latest_event_id on the current connection's ready frame it cannot
// tell replay from live, so it never reports finished. A nil tracker never
// reports finished.
type changeStatusTracker struct {
	status    string
	latestID  int64
	hasLatest bool
	caughtUp  bool
}

// changeStatusReady is the part of the ready frame the tracker needs.
// LatestEventID is a pointer so a missing field is not read as 0.
type changeStatusReady struct {
	Cursor        int64  `json:"cursor"`
	LatestEventID *int64 `json:"latest_event_id"`
}

// observe records one SSE frame and reports whether watch should stop.
func (t *changeStatusTracker) observe(eventName, data, eventID string) bool {
	if t == nil {
		return false
	}
	switch eventName {
	case sseEventReady:
		var ready changeStatusReady
		t.hasLatest, t.caughtUp = false, false
		if err := json.Unmarshal([]byte(data), &ready); err == nil && ready.LatestEventID != nil {
			t.latestID = *ready.LatestEventID
			t.hasLatest = true
			t.caughtUp = ready.Cursor >= t.latestID
		}
	case changeStatusChangedEvent:
		if ev, ok := parseReviewStreamEvent(eventName, data); ok {
			if to := payloadString(ev.Payload, "to"); to != "" {
				t.status = to
			}
		}
	}
	if !t.hasLatest {
		return false
	}
	if id, err := strconv.ParseInt(eventID, 10, 64); err == nil && id >= t.latestID {
		t.caughtUp = true
	}
	return t.caughtUp && t.finished()
}

func (t *changeStatusTracker) finished() bool {
	return t.status == changeStatusMerged || t.status == changeStatusClosed
}

// finishedPhrase completes "● <change> …, watch stopped."
func (t *changeStatusTracker) finishedPhrase() string {
	if t.status == changeStatusClosed {
		return "closed without merging"
	}
	return t.status
}
