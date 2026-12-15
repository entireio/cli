package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/trail"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestChangeStatusLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, actor, from, to, head, want string
	}{
		{"merged by forge", "", "open", "merged", "3f9c2a1b7d", "change merged (open → merged, head 3f9c2a1b)"},
		{"closed by person", "01KZQR2A", "open", "closed", "9b01e44", "change closed by 01KZQR2A (open → closed, head 9b01e44)"},
		{"ready for review", "01KZQR2A", "draft", "open", "3f9c2a1b7d", "change opened from draft by 01KZQR2A (draft → open, head 3f9c2a1b)"},
		{"back to draft", "", "open", "draft", "3f9c2a1b7d", "change moved to draft (open → draft, head 3f9c2a1b)"},
		{"reopened", "01KZQR2A", "closed", "open", "", "change reopened by 01KZQR2A (closed → open)"},
		{"unknown status", "", "open", "archived", "", "change status changed (open → archived)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := map[string]any{"from": tc.from, "to": tc.to}
			if tc.head != "" {
				payload["head_sha"] = tc.head
			}
			got := changeStatusLine(reviewStreamEvent{ActorID: tc.actor, EventType: changeStatusChangedEvent, Payload: payload})
			require.Equal(t, tc.want, got)
		})
	}
}

func readyFrame(latest int) string {
	return fmt.Sprintf("event: ready\ndata: {\"trail_id\":\"trl_1\",\"cursor\":0,\"latest_event_id\":%d}\n\n", latest)
}

func statusFrame(id int, from, to string) string {
	return fmt.Sprintf("id: %d\nevent: change.status_changed\ndata: {\"id\":%d,\"trail_id\":\"trl_1\",\"actor_id\":null,\"event_type\":\"change.status_changed\",\"target_type\":\"change\",\"target_id\":\"trl_1\",\"payload\":{\"from\":%q,\"to\":%q,\"head_sha\":\"3f9c2a1b7d\"}}\n\n", id, id, from, to)
}

func gateFrame(id int) string {
	return fmt.Sprintf("id: %d\nevent: gate.updated\ndata: {\"id\":%d,\"trail_id\":\"trl_1\",\"event_type\":\"gate.updated\",\"target_type\":\"gate\",\"target_id\":\"g1\",\"payload\":{}}\n\n", id, id)
}

const reconnectFrame = "event: reconnect\ndata: {\"reason\":\"max_duration\"}\n\n"

func streamFramesTracking(t *testing.T, frames []string, status *changeStatusTracker) (streamCloseReason, string) {
	t.Helper()
	srv, _ := fakeSSEServer(t, frames)
	t.Cleanup(srv.Close)
	client := api.NewClientWithBaseURL("tok", srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	reason, _, err := streamOnce(ctx, client, "/stream", "", false, false, &out, &errOut, status)
	require.NoError(t, err)
	return reason, out.String()
}

func TestWatchStopsWhenChangeMergesLive(t *testing.T) {
	t.Parallel()
	reason, out := streamFramesTracking(t, []string{
		readyFrame(1),
		gateFrame(1),
		statusFrame(2, "open", "merged"),
		gateFrame(3),
		reconnectFrame,
	}, &changeStatusTracker{})
	require.Equal(t, streamCloseFinished, reason)
	require.True(t, strings.HasSuffix(out, "change merged (open → merged, head 3f9c2a1b)\n"), "watch stops right after the merge line, got %q", out)
}

func TestWatchPrintsReplayedHistoryBeforeStopping(t *testing.T) {
	t.Parallel()
	reason, out := streamFramesTracking(t, []string{
		readyFrame(3),
		statusFrame(1, "open", "merged"),
		gateFrame(2),
		gateFrame(3),
		reconnectFrame,
	}, &changeStatusTracker{})
	require.Equal(t, streamCloseFinished, reason)
	require.Contains(t, out, "change merged")
	require.Equal(t, 2, strings.Count(out, "gate.updated"), "the events after the merge in the replay still print")
}

func TestWatchKeepsGoingWhenReplayedCloseWasReopened(t *testing.T) {
	t.Parallel()
	reason, out := streamFramesTracking(t, []string{
		readyFrame(3),
		statusFrame(1, "open", "closed"),
		statusFrame(2, "closed", "open"),
		gateFrame(3),
		reconnectFrame,
	}, &changeStatusTracker{})
	require.Equal(t, streamCloseReconnect, reason)
	require.Contains(t, out, "change reopened")
}

func TestWatchFollowKeepsGoingAfterMerge(t *testing.T) {
	t.Parallel()
	reason, out := streamFramesTracking(t, []string{
		readyFrame(0),
		statusFrame(1, "open", "merged"),
		reconnectFrame,
	}, nil)
	require.Equal(t, streamCloseReconnect, reason)
	require.Contains(t, out, "change merged")
}

func TestWatchStopLineNamesTheOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ to, want string }{
		{"merged", "● r/7 merged, watch stopped. Pass --follow to keep watching.\n"},
		{"closed", "● r/7 closed without merging, watch stopped. Pass --follow to keep watching.\n"},
	} {
		t.Run(tc.to, func(t *testing.T) {
			t.Parallel()
			srv, _ := fakeSSEServer(t, []string{readyFrame(0), statusFrame(1, "open", tc.to), reconnectFrame})
			defer srv.Close()
			client := api.NewClientWithBaseURL("tok", srv.URL)
			client.SetTrailRoute("trl_1", "/api/v1/repos/repo_example/changes/7")

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			cmd := &cobra.Command{}
			cmd.SetContext(ctx)
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)

			err := runTrailWatchResolved(cmd, client, trailWatchSubject{TrailID: "trl_1", Description: "trail #7 (gh/o/r, id trl_1)", StopLabel: "r/7"}, trailWatchOptions{})
			require.NoError(t, err)
			require.Contains(t, errOut.String(), tc.want)
		})
	}
}

func TestWatchDoesNotStopWithoutLatestEventID(t *testing.T) {
	t.Parallel()
	reason, out := streamFramesTracking(t, []string{
		"event: ready\ndata: {\"trail_id\":\"trl_1\",\"cursor\":0}\n\n",
		statusFrame(1, "open", "closed"),
		statusFrame(2, "closed", "open"),
		reconnectFrame,
	}, &changeStatusTracker{})
	require.Equal(t, streamCloseReconnect, reason, "without latest_event_id watch can't tell replay from live")
	require.Contains(t, out, "change closed")
}

func TestWatchStopsOnMergeAfterReconnect(t *testing.T) {
	t.Parallel()
	var lastEventIDs []string
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		lastEventIDs = append(lastEventIDs, r.Header.Get("Last-Event-ID"))
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			// Replay ends with the Change reopened, then the server caps the connection.
			_, _ = fmt.Fprint(w, readyFrame(2)+statusFrame(1, "open", "closed")+statusFrame(2, "closed", "open")+reconnectFrame)
			return
		}
		_, _ = fmt.Fprint(w, "event: ready\ndata: {\"trail_id\":\"trl_1\",\"cursor\":2,\"latest_event_id\":2}\n\n"+gateFrame(3)+statusFrame(4, "open", "merged")+gateFrame(5)+reconnectFrame)
	}))
	defer srv.Close()
	client := api.NewClientWithBaseURL("tok", srv.URL)
	client.SetTrailRoute("trl_1", "/api/v1/repos/repo_example/changes/7")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)

	require.NoError(t, runTrailWatchResolved(cmd, client, trailWatchSubject{TrailID: "trl_1", Description: "trail #7", StopLabel: "trail #7"}, trailWatchOptions{}))
	require.Equal(t, 2, requests, "the replayed close was reopened, so watch reconnects")
	require.Equal(t, []string{"", "2"}, lastEventIDs)
	require.True(t, strings.HasSuffix(out.String(), "change merged (open → merged, head 3f9c2a1b)\n"), "got %q", out.String())
	require.Contains(t, errOut.String(), "● trail #7 merged, watch stopped.")
}

func TestWatchStopsForChangeThatFinishedBeforeStatusEvents(t *testing.T) {
	t.Parallel()
	reason, out := streamFramesTracking(t, []string{
		readyFrame(2),
		gateFrame(1),
		gateFrame(2),
		reconnectFrame,
	}, &changeStatusTracker{status: trail.StatusMerged})
	require.Equal(t, streamCloseFinished, reason)
	require.Equal(t, 2, strings.Count(out, "gate.updated"), "the replay prints before watch stops")
}

func TestWatchKnownCloseIsOverriddenByReplayedReopen(t *testing.T) {
	t.Parallel()
	reason, _ := streamFramesTracking(t, []string{
		readyFrame(1),
		statusFrame(1, "closed", "open"),
		reconnectFrame,
	}, &changeStatusTracker{status: trail.StatusClosed})
	require.Equal(t, streamCloseReconnect, reason)
}

func TestTrailWatchSubjectFor(t *testing.T) {
	t.Parallel()
	merged := time.Now()
	change := trailWatchSubjectFor(trailReviewTarget{
		Host: "gh", Owner: "entireio", Repo: "cli",
		Trail: api.TrailResource{ID: "trl_c", Number: 1909, Branch: "b", MergedAt: &merged, Parent: &api.TrailParentReference{ID: "trl_p", Number: 3034}},
	})
	require.Equal(t, "cli/1909", change.StopLabel)
	require.Equal(t, trail.StatusMerged, change.KnownStatus)

	plain := trailWatchSubjectFor(trailReviewTarget{
		Host: "gh", Owner: "entireio", Repo: "cli",
		Trail: api.TrailResource{ID: "trl_x", Number: 12, Status: "open"},
	})
	require.Equal(t, plain.Description, plain.StopLabel)
	require.Empty(t, plain.KnownStatus)
}
