package strategy

import (
	"context"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
)

type CheckpointPushVerificationStatus string

const (
	CheckpointPushConfirmed           CheckpointPushVerificationStatus = "confirmed"
	CheckpointPushNotAdvertised       CheckpointPushVerificationStatus = "not_advertised"
	CheckpointPushDifferentTip        CheckpointPushVerificationStatus = "different_tip"
	CheckpointPushVerificationUnknown CheckpointPushVerificationStatus = "unknown"
	checkpointPushVerificationTimeout                                  = 15 * time.Second
)

// CheckpointPushVerification reports a point-in-time observation of the
// canonical ref at the currently configured write destination.
type CheckpointPushVerification struct {
	Status       CheckpointPushVerificationStatus `json:"status"`
	RemoteCommit string                           `json:"remote_commit,omitempty"`
	Error        string                           `json:"error,omitempty"`
}

func verifyCheckpointAtPushDestination(ctx context.Context, ps pushSettings, request CheckpointPushRequest) *CheckpointPushVerification {
	ctx, cancel := context.WithTimeout(ctx, checkpointPushVerificationTimeout)
	defer cancel()
	refspec := request.Commit.String() + ":" + canonicalCheckpointRefKey(request.Ref).String()
	// Ask Git what the same push would do. A fetch-side lookup of the
	// expanded push URL can reapply Git URL rewrites or use different auth.
	// Force only the dry run so a divergent tip has a machine-readable flag
	// regardless of Git's language or whether the remote object is local.
	probe, err := remote.PushWithOptions(ctx, remote.PushOptions{
		Remote:    resolveRefsPushDestination(ctx, ps).target,
		RefSpecs:  []string{refspec},
		ExtraArgs: []string{"--force"},
		DryRun:    true,
	})
	if err != nil {
		// Git diagnostics can echo credentials from a resolved push URL.
		return &CheckpointPushVerification{
			Status: CheckpointPushVerificationUnknown,
			Error:  "Git could not query the checkpoint push destination",
		}
	}
	status := checkpointPushVerificationStatus(probe.Output, refspec)
	result := &CheckpointPushVerification{Status: status}
	switch status {
	case CheckpointPushConfirmed:
		result.RemoteCommit = request.Commit.String()
	case CheckpointPushVerificationUnknown:
		result.Error = "Git returned no usable status for the checkpoint ref"
	case CheckpointPushNotAdvertised, CheckpointPushDifferentTip:
		// The status describes the observation without extra details.
	}
	return result
}

func checkpointPushVerificationStatus(output, refspec string) CheckpointPushVerificationStatus {
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || fields[1] != refspec {
			continue
		}
		switch fields[0] {
		case "=":
			return CheckpointPushConfirmed
		case "*":
			return CheckpointPushNotAdvertised
		case " ", "+":
			return CheckpointPushDifferentTip
		}
	}
	return CheckpointPushVerificationUnknown
}
