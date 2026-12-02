package cli

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/api"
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
	reason, _, err := streamOnceTracking(ctx, client, "/stream", "", false, false, &out, &errOut, status)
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
		{"merged", "● trail #7 (gh/o/r, id trl_1) merged, watch stopped. Pass --follow to keep watching.\n"},
		{"closed", "● trail #7 (gh/o/r, id trl_1) closed without merging, watch stopped. Pass --follow to keep watching.\n"},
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

			err := runTrailWatchResolved(cmd, client, "trl_1", "trail #7 (gh/o/r, id trl_1)", trailWatchOptions{})
			require.NoError(t, err)
			require.Contains(t, errOut.String(), tc.want)
		})
	}
}
