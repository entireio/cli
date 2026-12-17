package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/trail"

	"github.com/spf13/cobra"
)

// SSE control events for the trail-wide event stream. Domain events
// use public event names such as "review.started" or "comment.created".
const (
	sseEventReady     = "ready"
	sseEventReconnect = "reconnect"
	sseEventForbidden = "forbidden"
	sseEventError     = "error"
)

// reconnectBackoffInitial / reconnectBackoffCap bound the exponential backoff
// used after network errors. The server's max stream duration (~50s) closes
// cleanly with an `event: reconnect`; in that case we reconnect immediately
// with no backoff.
const (
	reconnectBackoffInitial = 500 * time.Millisecond
	reconnectBackoffCap     = 30 * time.Second
)

func newTrailWatchCmd(mode *trailMode) *cobra.Command {
	var (
		jsonOutput bool
		showPings  bool
		once       bool
		follow     bool
		branch     string
	)

	cmd := &cobra.Command{
		Use:   "watch [<trail>]",
		Short: mode.help("Tail a trail's events live", "Tail events for a trail's selected repository branch"),
		Long: mode.help(`Subscribe to the trail-wide SSE stream and print events as they arrive.
Reconnects automatically when the server caps the connection (~50s) and on
transient network errors. Stops once the Change has merged or closed, after
printing its history; pass --follow to keep watching.

<trail> may be a number, id, or branch name. If omitted, the trail for the
current branch is used.`, `Subscribe to the selected repository/branch's SSE stream and print events as they arrive.
Reconnects automatically when the server caps the connection (~50s) and on
transient network errors. Stops once the Change has merged or closed, after
printing its history; pass --follow to keep watching.

<trail> is a project trail number, ID, or <repo>/<number>. If omitted, the current branch's
parent is used. --repo and --branch select the working context; this does not
aggregate streams from every repository.`) + `

This command resolves the trail's id internally and streams
GET /api/v1/repos/<repo_id>/changes/<number>/events with Accept: text/event-stream.

Events emitted by the server:
  ready              initial frame, includes trail, cursor and latest event id
  <event_type>       trail domain event (reviews, findings, agent runs, monitors, ...)
  reconnect          server cap reached; re-establishing
  forbidden          access was revoked; stream ends
  error              server-side error; treated as reconnect`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			// Delegates to the shared trail-review resolver so number/id/branch
			// selectors and insecure-HTTP handling stay in one place.
			return runTrailReviewWatch(cmd, mode, selector, trailWatchOptions{JSON: jsonOutput, ShowPings: showPings, Once: once, Follow: follow})
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print each event as a single JSON line")
	cmd.Flags().BoolVar(&showPings, "show-pings", false, "Print SSE keepalive pings (otherwise suppressed)")
	cmd.Flags().BoolVar(&once, "once", false, "Open one SSE connection then exit instead of reconnecting")
	cmd.Flags().BoolVar(&follow, "follow", false, "Keep watching after the Change merges or closes")
	cmd.Flags().StringVar(&branch, "branch", "", mode.help(
		"Watch the trail for this branch instead of the current branch; cannot be combined with a trail selector",
		"Select a repository branch within the trail"))

	return cmd
}

// trailWatchOptions are the watch command's output and lifetime flags.
type trailWatchOptions struct {
	JSON      bool
	ShowPings bool
	Once      bool
	// Follow keeps watching after the Change merges or closes.
	Follow bool
}

func runTrailReviewWatch(cmd *cobra.Command, mode *trailMode, selector string, opts trailWatchOptions) error {
	client, target, err := mode.reviewTarget(cmd, selector, false)
	if err != nil {
		return err
	}
	return runTrailWatchResolved(cmd, client, trailWatchSubjectFor(target), opts)
}

// trailWatchSubject is what watch streams and how it names it.
type trailWatchSubject struct {
	TrailID     string
	Description string
	// StopLabel names the Change in the stop line, e.g. "cli/1909".
	StopLabel string
	// KnownStatus is merged or closed if the Change finished before watch started.
	KnownStatus trail.Status
}

func trailWatchSubjectFor(target trailReviewTarget) trailWatchSubject {
	description := trailWatchTargetDescription(target)
	stopLabel := description
	if target.Trail.Parent != nil && target.Trail.Number > 0 {
		stopLabel = fmt.Sprintf("%s/%d", target.Repo, target.Trail.Number)
	}
	return trailWatchSubject{
		TrailID:     target.Trail.ID,
		Description: description,
		StopLabel:   stopLabel,
		KnownStatus: finishedChangeStatus(target.Trail),
	}
}

func finishedChangeStatus(work api.TrailResource) trail.Status {
	switch status := trail.Status(work.Status); {
	case work.MergedAt != nil || status == trail.StatusMerged:
		return trail.StatusMerged
	case status == trail.StatusClosed:
		return trail.StatusClosed
	default:
		return ""
	}
}

// trailWatchTargetDescription labels the stream: the trail, plus the branch
// for a project change (a merged change keeps its name in original_branch).
func trailWatchTargetDescription(target trailReviewTarget) string {
	display := trailForDisplay(target.Trail)
	description := trailWatchDescription(target.Host, target.Owner, target.Repo, display.Number, display.ID)
	if target.Trail.Parent != nil {
		description += " / " + changeBranchName(target.Trail)
	}
	return description
}

func runTrailWatchResolved(cmd *cobra.Command, client *api.Client, subject trailWatchSubject, opts trailWatchOptions) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	errW := cmd.ErrOrStderr()
	streamPath := reviewEventsPath(subject.TrailID)

	fmt.Fprintf(errW, "Watching %s — Ctrl+C to stop\n", subject.Description)

	backoff := reconnectBackoffInitial
	lastEventID := ""
	var status *changeStatusTracker
	if !opts.Follow {
		status = &changeStatusTracker{status: subject.KnownStatus}
	}

	for {
		closeReason, lastSeenID, err := streamOnce(ctx, client, streamPath, lastEventID, opts.JSON, opts.ShowPings, w, errW, status)
		if lastSeenID != "" {
			lastEventID = lastSeenID
		}

		// Context cancelled (Ctrl+C) — exit cleanly.
		if ctx.Err() != nil {
			return nil //nolint:nilerr // ctx.Err() is the expected cancellation path; surface as clean exit
		}

		if closeReason == streamCloseFinished {
			fmt.Fprintf(errW, "● %s %s, watch stopped. Pass --follow to keep watching.\n", subject.StopLabel, status.finishedPhrase())
			return nil
		}

		if opts.Once {
			switch closeReason {
			case streamCloseTerminal:
				return err
			case streamCloseForbidden:
				return NewSilentError(errors.New("stream access revoked"))
			case streamCloseError:
				if err == nil {
					err = errors.New("stream error reported by server")
				}
				return NewSilentError(err)
			case streamCloseTransport:
				return err
			case streamCloseReconnect, streamCloseDone, streamCloseFinished:
				return nil
			}
		}

		switch closeReason {
		case streamCloseTerminal:
			return err
		case streamCloseDone, streamCloseFinished:
			return nil
		case streamCloseForbidden:
			return NewSilentError(errors.New("stream access revoked"))
		case streamCloseReconnect:
			// Clean server-initiated reconnect (max_duration). No backoff.
			backoff = reconnectBackoffInitial
			continue
		case streamCloseError:
			// Server emitted `event: error` — reconnect with backoff.
			fmt.Fprintf(errW, "stream error reported by server, reconnecting in %s\n", backoff)
		case streamCloseTransport:
			// Network/transport error.
			if err != nil {
				fmt.Fprintf(errW, "stream disconnected (%v), reconnecting in %s\n", err, backoff)
			}
		}

		// Sleep with cancellation.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > reconnectBackoffCap {
			backoff = reconnectBackoffCap
		}
	}
}

func trailWatchDescription(forge, owner, repo string, number int, trailID string) string {
	if number > 0 {
		return fmt.Sprintf("trail #%d (%s/%s/%s, id %s)", number, forge, owner, repo, trailID)
	}
	return fmt.Sprintf("trail %s (%s/%s/%s)", trailID, forge, owner, repo)
}

func reviewEventsPath(trailID string) string {
	return "/api/v1/trails/" + url.PathEscape(trailID) + "/events"
}

type streamCloseReason int

const (
	streamCloseTransport streamCloseReason = iota // network/transport error
	streamCloseReconnect                          // server `event: reconnect`
	streamCloseForbidden                          // server `event: forbidden`
	streamCloseError                              // server `event: error`
	streamCloseDone                               // context cancellation
	streamCloseTerminal                           // non-recoverable HTTP status (401/403/404/410)
	streamCloseFinished                           // the watched Change merged or closed
)

// terminalHTTPStatuses are HTTP response codes for which retrying the SSE
// stream cannot succeed: auth failures (401/403) and resource-not-found-style
// errors (404/410). 429 is intentionally *not* terminal — it's a transient
// rate-limit signal that should back off and retry.
var terminalHTTPStatuses = [...]int{
	http.StatusUnauthorized, // 401
	http.StatusForbidden,    // 403
	http.StatusNotFound,     // 404
	http.StatusGone,         // 410
}

func isTerminalHTTPError(err error) bool {
	for _, code := range terminalHTTPStatuses {
		if api.IsHTTPErrorStatus(err, code) {
			return true
		}
	}
	return false
}

// streamOnce opens a single SSE connection, prints events until it closes for
// any reason, and returns the close reason plus the last `id:` observed (so
// the caller can pass it as `Last-Event-ID` on reconnect). It also closes with
// streamCloseFinished once status reports the Change merged or closed; a nil
// status never stops.
//
//nolint:cyclop,gocognit // SSE framing parser is naturally branchy; splitting hurts readability
func streamOnce(
	ctx context.Context,
	client *api.Client,
	path string,
	lastEventID string,
	jsonOutput, showPings bool,
	w, errW io.Writer,
	status *changeStatusTracker,
) (streamCloseReason, string, error) {
	headers := http.Header{}
	headers.Set("Accept", "text/event-stream")
	headers.Set("Cache-Control", "no-cache")
	if lastEventID != "" {
		headers.Set("Last-Event-ID", lastEventID)
	}

	resp, err := client.GetStream(ctx, path, headers)
	if err != nil {
		return streamCloseTransport, "", fmt.Errorf("open SSE stream: %w", err)
	}
	defer resp.Body.Close()

	if err := checkTrailResponse(resp); err != nil {
		// Terminal: surface the error and don't reconnect. 429 deliberately
		// falls through to streamCloseTransport so the caller backs off.
		if isTerminalHTTPError(err) {
			return streamCloseTerminal, "", err
		}
		return streamCloseTransport, "", err
	}

	scanner := bufio.NewScanner(resp.Body)
	// SSE frames can be larger than the default 64KiB scanner buffer when a
	// review event carries long comment bodies; bump to 1 MiB to match the API's
	// per-comment limits.
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)

	var (
		eventName  string
		dataLines  []string
		eventID    string // id of the in-progress frame (reset on flush)
		lastSeenID string // most recent SSE id from any frame that includes one
	)

	flush := func() (streamCloseReason, bool) {
		defer func() {
			eventName = ""
			dataLines = nil
			eventID = ""
		}()
		if eventName == "" && len(dataLines) == 0 {
			return streamCloseTransport, false
		}
		data := strings.Join(dataLines, "\n")
		printSSEEvent(w, errW, eventName, data, jsonOutput)

		if eventID != "" {
			lastSeenID = eventID
		}
		return frameCloseReason(eventName, data, eventID, status)
	}

	for scanner.Scan() {
		line := scanner.Text()

		// Blank line dispatches the event.
		if line == "" {
			if reason, done := flush(); done {
				return reason, lastSeenID, nil
			}
			continue
		}

		// Comment / keepalive line.
		if strings.HasPrefix(line, ":") {
			if showPings {
				fmt.Fprintln(errW, "ping:", strings.TrimSpace(strings.TrimPrefix(line, ":")))
			}
			continue
		}

		field, value := parseSSEField(line)
		switch field {
		case "event":
			eventName = value
		case "data":
			dataLines = append(dataLines, value)
		case "id":
			eventID = value
		case "retry":
			// Ignored — we manage backoff client-side.
		}
	}

	if err := scanner.Err(); err != nil {
		// Context cancellation surfaces here as a wrapped "context canceled".
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return streamCloseDone, lastSeenID, nil
		}
		return streamCloseTransport, lastSeenID, fmt.Errorf("read SSE stream: %w", err)
	}
	return streamCloseTransport, lastSeenID, nil
}

// frameCloseReason reports whether a dispatched frame ends the connection: a
// server control event, or the watched Change merging or closing.
func frameCloseReason(eventName, data, eventID string, status *changeStatusTracker) (streamCloseReason, bool) {
	switch eventName {
	case sseEventReconnect:
		return streamCloseReconnect, true
	case sseEventForbidden:
		return streamCloseForbidden, true
	case sseEventError:
		return streamCloseError, true
	}
	if status.observe(eventName, data, eventID) {
		return streamCloseFinished, true
	}
	return streamCloseTransport, false
}

// parseSSEField splits an SSE line into its field and value.
func parseSSEField(line string) (string, string) {
	field, value, ok := strings.Cut(line, ":")
	if !ok {
		// Field-only line (no colon) — per spec the value is empty.
		return line, ""
	}
	// Per SSE spec: a single leading space after the colon is ignored.
	return field, strings.TrimPrefix(value, " ")
}

// printSSEEvent renders a single SSE event in either human-readable or
// json-line form. `data` may be empty (e.g. for the rare frame with only an
// `event:` line) — we still print something so the caller sees it.
func printSSEEvent(w, errW io.Writer, eventName, data string, jsonOutput bool) {
	if jsonOutput {
		// Emit a JSON envelope so consumers can reliably parse with
		// `jq`/scripts. The data field is preserved verbatim if it isn't
		// valid JSON; otherwise it's inlined as a sub-object.
		envelope := map[string]any{"event": eventName}
		if data != "" {
			var sub any
			if err := json.Unmarshal([]byte(data), &sub); err == nil {
				envelope["data"] = sub
			} else {
				envelope["data"] = data
			}
		}
		out, err := json.Marshal(envelope)
		if err != nil {
			fmt.Fprintf(errW, "failed to marshal event: %v\n", err)
			return
		}
		fmt.Fprintln(w, string(out))
		return
	}

	switch eventName {
	case sseEventReady:
		printReadyEvent(w, data)
		return
	case sseEventReconnect:
		fmt.Fprintln(errW, "↻ server requested reconnect")
		return
	case sseEventForbidden:
		fmt.Fprintln(errW, "✖ stream access revoked")
		return
	case sseEventError:
		printStreamError(errW, data)
		return
	}

	if ev, ok := parseReviewStreamEvent(eventName, data); ok {
		printReviewStreamEvent(w, ev)
		return
	}

	// Fallback for unknown events or unparseable payloads: print raw.
	fmt.Fprintf(w, "%s: %s\n", eventName, truncateForLog(data, 500))
}

type reviewReadyPayload struct {
	TrailID string `json:"trail_id"`
	Cursor  int64  `json:"cursor"`
}

type reviewStreamEvent struct {
	ID              any            `json:"id"`
	TrailID         string         `json:"trail_id"`
	ReviewSessionID *string        `json:"review_id"`
	ActorID         string         `json:"actor_id"`
	EventType       string         `json:"event_type"`
	TargetType      string         `json:"target_type"`
	TargetID        string         `json:"target_id"`
	Payload         map[string]any `json:"payload"`
	CreatedAt       time.Time      `json:"created_at"`
}

func printReadyEvent(w io.Writer, data string) {
	var p reviewReadyPayload
	if err := json.Unmarshal([]byte(data), &p); err == nil {
		parts := []string{"● connected"}
		if p.TrailID != "" {
			parts = append(parts, "to trail "+p.TrailID)
		}
		if p.Cursor > 0 {
			parts = append(parts, fmt.Sprintf("after event %d", p.Cursor))
		}
		fmt.Fprintln(w, strings.Join(parts, " "))
		return
	}
	fmt.Fprintf(w, "ready: %s\n", truncateForLog(data, 500))
}

func printStreamError(errW io.Writer, data string) {
	var p struct {
		Message string `json:"message"`
	}
	if jerr := json.Unmarshal([]byte(data), &p); jerr != nil {
		// Best-effort: server payload may be missing or malformed; we still
		// want to surface that an error event arrived.
		fmt.Fprintf(errW, "Warning: malformed error payload: %v\n", jerr)
	}
	if p.Message != "" {
		fmt.Fprintf(errW, "✖ stream error: %s\n", p.Message)
	} else {
		fmt.Fprintln(errW, "✖ stream error")
	}
}

func parseReviewStreamEvent(eventName, data string) (reviewStreamEvent, bool) {
	var ev reviewStreamEvent
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return ev, false
	}
	if ev.EventType == "" {
		ev.EventType = eventName
	}
	if ev.EventType == "" && ev.TargetType == "" && ev.TargetID == "" {
		return ev, false
	}
	return ev, true
}

func printReviewStreamEvent(w io.Writer, ev reviewStreamEvent) {
	prefix := ""
	if !ev.CreatedAt.IsZero() {
		prefix = "[" + ev.CreatedAt.Local().Format("15:04:05") + "] "
	}
	actor := ev.ActorID
	if actor == "" {
		actor = "unknown actor"
	}

	switch ev.EventType {
	case "code_version.created":
		fmt.Fprintf(w, "%scode version %s created (head %s)\n", prefix, ev.TargetID, payloadString(ev.Payload, "head_sha"))
	case "code_version.base_sha_set":
		fmt.Fprintf(w, "%scode version %s base set to %s\n", prefix, ev.TargetID, payloadString(ev.Payload, "base_sha"))
	case "review.started":
		fmt.Fprintf(w, "%ssession started by %s (code version %s)\n", prefix, actor, payloadString(ev.Payload, "code_version_id"))
	case "session.ended":
		reason := payloadString(ev.Payload, "reason")
		if reason != "" {
			fmt.Fprintf(w, "%ssession ended by %s (%s)\n", prefix, actor, reason)
		} else {
			fmt.Fprintf(w, "%ssession ended by %s\n", prefix, actor)
		}
	case "comment.created":
		file := payloadString(ev.Payload, "file_path")
		severity := payloadString(ev.Payload, "severity")
		switch {
		case file != "" && severity != "":
			fmt.Fprintf(w, "%sfinding created by %s on %s (%s) — %s\n", prefix, actor, file, severity, ev.TargetID)
		case file != "":
			fmt.Fprintf(w, "%sfinding created by %s on %s — %s\n", prefix, actor, file, ev.TargetID)
		default:
			fmt.Fprintf(w, "%sfinding created by %s — %s\n", prefix, actor, ev.TargetID)
		}
	case "comment.status_changed":
		fmt.Fprintf(w, "%sfinding %s status %s → %s\n", prefix, ev.TargetID, payloadString(ev.Payload, "from"), payloadString(ev.Payload, "to"))
	case "comment.updated":
		fmt.Fprintf(w, "%sfinding %s updated by %s\n", prefix, ev.TargetID, actor)
	case changeStatusChangedEvent:
		fmt.Fprintf(w, "%s%s\n", prefix, changeStatusLine(ev))
	case "comment.stale_checked":
		fmt.Fprintf(w, "%sfinding %s marked %s (%s)\n", prefix, ev.TargetID, payloadString(ev.Payload, "outcome"), payloadString(ev.Payload, "reason"))
	case "suggested_change.created":
		fmt.Fprintf(w, "%ssuggested change %s created for finding %s (%s)\n", prefix, ev.TargetID, payloadString(ev.Payload, "review_comment_id"), payloadString(ev.Payload, "change_type"))
	case "suggested_change.updated":
		fmt.Fprintf(w, "%ssuggested change %s updated by %s\n", prefix, ev.TargetID, actor)
	case "suggested_change.check_result", "suggested_change.apply_result":
		fmt.Fprintf(w, "%s%s for %s: %s\n", prefix, ev.EventType, payloadString(ev.Payload, "suggested_change_id"), payloadString(ev.Payload, "status"))
	case "discussion.created":
		fmt.Fprintf(w, "%sdiscussion %s created for finding %s\n", prefix, ev.TargetID, payloadString(ev.Payload, "review_comment_id"))
	case "discussion.message_added":
		fmt.Fprintf(w, "%sdiscussion message %s added by %s\n", prefix, ev.TargetID, actor)
	case "discussion.message_edited":
		fmt.Fprintf(w, "%sdiscussion message %s edited by %s\n", prefix, ev.TargetID, actor)
	case "comment.linked":
		fmt.Fprintf(w, "%sfinding link created: %s → %s\n", prefix, payloadString(ev.Payload, "source_comment_id"), payloadString(ev.Payload, "target_comment_id"))
	case "auto_merge.enabled", "auto_merge.disabled":
		fmt.Fprintf(w, "%s%s\n", prefix, autoMergeWatchLine(ev))
	case "comment.unlinked":
		fmt.Fprintf(w, "%sfinding link removed: %s → %s\n", prefix, payloadString(ev.Payload, "source_comment_id"), payloadString(ev.Payload, "target_comment_id"))
	default:
		fmt.Fprintf(w, "%s%s %s/%s by %s\n", prefix, ev.EventType, ev.TargetType, ev.TargetID, actor)
	}
}

func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	v, ok := payload[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return fmt.Sprint(t)
	}
}

// truncateForLog clips body text on a rune boundary so a single multi-line
// payload doesn't blow up the watch view. Newlines collapse to spaces.
func truncateForLog(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes]) + "…"
}
