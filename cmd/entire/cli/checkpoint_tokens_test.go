package cli

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint/id"
)

func TestSaturatingIntAdd(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1

	if got := saturatingIntAdd(10, 25); got != 35 {
		t.Fatalf("got %d, want 35", got)
	}
	if got := saturatingIntAdd(maxInt, 1); got != maxInt {
		t.Fatalf("got %d, want %d", got, maxInt)
	}
	if got := saturatingIntAdd(minInt, -1); got != minInt {
		t.Fatalf("got %d, want %d", got, minInt)
	}
}

func TestFormatTokenClassList(t *testing.T) {
	if got := formatTokenClassList(nil); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
	if got := formatTokenClassList([]string{"output"}); got != "output" {
		t.Fatalf("got %q", got)
	}
	if got := formatTokenClassList([]string{"cache write", "output"}); got != "cache write and output" {
		t.Fatalf("got %q", got)
	}
	if got := formatTokenClassList([]string{"a", "b", "c"}); got != "a, b, and c" {
		t.Fatalf("got %q", got)
	}
}

func TestCheckpointTokenUsageFallback(t *testing.T) {
	metaUsage := &agent.TokenUsage{InputTokens: 10}
	summaryUsage := &agent.TokenUsage{InputTokens: 99}
	metas := []*checkpoint.Metadata{{TokenUsage: metaUsage}}
	summary := &checkpoint.CheckpointSummary{TokenUsage: summaryUsage}

	if got := checkpointTokenUsage(summary, metas, false); got == nil || got.InputTokens != metaUsage.InputTokens {
		t.Fatalf("expected session usage (%d), got %+v", metaUsage.InputTokens, got)
	}
	if got := checkpointTokenUsage(summary, metas, true); got != summaryUsage {
		t.Fatal("expected summary usage fallback when metadata warning is true")
	}
}

func TestBuildCheckpointMetricDelta(t *testing.T) {
	delta := buildCheckpointMetricDelta(100, 125)
	if delta.Change != 25 || delta.Direction != checkpointDeltaDirectionUp {
		t.Fatalf("unexpected delta: %+v", delta)
	}
	if delta.ChangePercent == nil || math.Abs(*delta.ChangePercent-25.0) > 1e-9 {
		t.Fatalf("unexpected ChangePercent: %v", delta.ChangePercent)
	}
}

func TestBuildCheckpointTokensReportAndWriters(t *testing.T) {
	var cpID id.CheckpointID
	summary := &checkpoint.CheckpointSummary{
		Branch:           "main",
		Sessions:         make([]checkpoint.SessionFilePaths, 1),
		CheckpointsCount: 1,
	}
	report := buildCheckpointTokensReport(cpID, summary, nil, 0)

	var textBuf, briefBuf bytes.Buffer
	writeCheckpointTokensText(&textBuf, report)
	if !strings.Contains(textBuf.String(), "Checkpoint tokens") {
		t.Fatalf("unexpected text output: %s", textBuf.String())
	}

	writeCheckpointTokensAgentBrief(&briefBuf, report)
	if !strings.Contains(briefBuf.String(), "Next best action:") {
		t.Fatalf("unexpected brief output: %s", briefBuf.String())
	}
}
