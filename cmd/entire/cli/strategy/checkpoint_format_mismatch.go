package strategy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint/remote"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
)

// formatMismatchFileName is the per-clone record of checkpoint destinations
// that git refused because they use another object format. It lives in the git
// common dir beside the push queue.
//
// The record only stops the warning. A push to a recorded destination is
// skipped, because git refuses it every time. Checkpoints stay local and
// queued. Setup clears the record when its own check finds the formats match.
const formatMismatchFileName = "entire-checkpoint-format-mismatch.json"

type formatMismatchFile struct {
	// Destinations maps a destination URL to the local object format that git
	// refused for it. A clone converted to the other format does not match.
	Destinations map[string]string `json:"destinations"`
}

// destinationKey is the URL a push target names. A remote name resolves to its
// first push URL, the same URL setup asks. Renaming the remote keeps the record
// and repointing its push URL drops it.
func destinationKey(ctx context.Context, target string) string {
	if remote.IsURL(target) {
		return target
	}
	urls, err := remote.GetPushURLs(ctx, target)
	if err != nil {
		return target
	}
	return urls[0]
}

func loadFormatMismatches(ctx context.Context) (*os.Root, formatMismatchFile) {
	f := formatMismatchFile{Destinations: map[string]string{}}
	root, err := gitdir.Open(ctx)
	if err != nil {
		return nil, f
	}
	data, err := osroot.ReadFileNoFollow(root, formatMismatchFileName)
	if err != nil {
		return root, f
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Destinations == nil {
		return root, formatMismatchFile{Destinations: map[string]string{}}
	}
	return root, f
}

func saveFormatMismatches(root *os.Root, f formatMismatchFile) error {
	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("encode checkpoint format mismatches: %w", err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, formatMismatchFileName, data, 0o600); err != nil {
		return fmt.Errorf("write checkpoint format mismatches: %w", err)
	}
	return nil
}

// formatMismatchRecorded reports whether git already refused target for
// this repository's object format. Fail-soft: an unreadable record reads as
// none, so the push runs and git decides.
func formatMismatchRecorded(ctx context.Context, target string) bool {
	_, f := loadFormatMismatches(ctx)
	recorded, ok := f.Destinations[destinationKey(ctx, target)]
	if !ok {
		return false
	}
	local, err := remote.LocalObjectFormat(ctx)
	return err == nil && local == recorded
}

// reportFormatMismatch tells the user that target cannot take this
// repository's checkpoints and records it. Later pushes find the record and
// skip target without a word, so the warning appears once per destination.
func reportFormatMismatch(ctx context.Context, target string) {
	local, err := remote.LocalObjectFormat(ctx)
	if err != nil {
		logging.Warn(ctx, "cannot read the local object format after a format mismatch",
			slog.String("error", err.Error()))
		return
	}
	fmt.Fprintf(os.Stderr, "[entire] Warning: %s\n",
		remote.ObjectFormatMismatchMessage(target, remote.OtherObjectFormat(local), local))
	fmt.Fprintln(os.Stderr, "[entire] Checkpoints stay local. Later pushes skip this remote until `entire configure` points checkpoints at a remote in the same format.")
	root, f := loadFormatMismatches(ctx)
	if root == nil {
		return
	}
	f.Destinations[destinationKey(ctx, target)] = local
	if err := saveFormatMismatches(root, f); err != nil {
		logging.Warn(ctx, "failed to record checkpoint format mismatch", slog.String("error", err.Error()))
	}
}

// ClearCheckpointFormatMismatch drops the record for target, after a check
// found that target and the repository use the same object format.
func ClearCheckpointFormatMismatch(ctx context.Context, target string) error {
	root, f := loadFormatMismatches(ctx)
	key := destinationKey(ctx, target)
	if root == nil {
		return nil
	}
	if _, ok := f.Destinations[key]; !ok {
		return nil
	}
	delete(f.Destinations, key)
	return saveFormatMismatches(root, f)
}
