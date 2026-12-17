package strategy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"time"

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
// A record stops the warning from repeating on every push, and a push to a
// recorded single-URL destination is skipped, because git refuses it every
// time. Checkpoints stay local and queued. A record lapses after
// formatMismatchRetryAfter, so the next push tries again and warns again if git
// still refuses. A successful push to the destination drops the record, and so
// does a setup check that finds the formats match.
const formatMismatchFileName = "entire-checkpoint-format-mismatch.json"

// formatMismatchRetryAfter is how long a recorded mismatch holds. A destination
// recreated in the right format at the same URL starts receiving checkpoints
// again within this time without anyone touching the record.
const formatMismatchRetryAfter = 24 * time.Hour

type formatMismatchFile struct {
	// Destinations maps a destination key, from destinationKey, to the
	// mismatch git reported for it. Lapsed entries are dropped on the next
	// save.
	Destinations map[string]formatMismatch `json:"destinations"`
}

type formatMismatch struct {
	// Format is the local object format git refused. A clone converted to the
	// other format does not match.
	Format     string    `json:"format"`
	RecordedAt time.Time `json:"recorded_at"`
}

// destinationKey names the destinations a push to target reaches and reports
// how many there are. A remote name stands for all of its push URLs, because
// git pushes a branch to each of them. Renaming the remote keeps the record and
// repointing any of its push URLs drops it.
//
// The key is a SHA-256 digest of the URLs, so a URL carrying credentials is
// not copied into the record.
func destinationKey(ctx context.Context, target string) (key string, urls int) {
	destinations := target
	urls = 1
	if !remote.IsURL(target) {
		if pushURLs, err := remote.GetPushURLs(ctx, target); err == nil {
			destinations = strings.Join(pushURLs, "\n")
			urls = len(pushURLs)
		}
	}
	sum := sha256.Sum256([]byte(destinations))
	return hex.EncodeToString(sum[:]), urls
}

func loadFormatMismatches(ctx context.Context) (*os.Root, formatMismatchFile) {
	f := formatMismatchFile{Destinations: map[string]formatMismatch{}}
	root, err := gitdir.Open(ctx)
	if err != nil {
		return nil, f
	}
	data, err := osroot.ReadFileNoFollow(root, formatMismatchFileName)
	if err != nil {
		return root, f
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Destinations == nil {
		return root, formatMismatchFile{Destinations: map[string]formatMismatch{}}
	}
	return root, f
}

func saveFormatMismatches(root *os.Root, f formatMismatchFile) error {
	maps.DeleteFunc(f.Destinations, func(_ string, entry formatMismatch) bool {
		return time.Since(entry.RecordedAt) > formatMismatchRetryAfter
	})
	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("encode checkpoint format mismatches: %w", err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, formatMismatchFileName, data, 0o600); err != nil {
		return fmt.Errorf("write checkpoint format mismatches: %w", err)
	}
	return nil
}

// formatMismatchRecorded reports whether git refused target for this
// repository's object format within formatMismatchRetryAfter, and whether a
// push to target should be skipped for it. A remote with several push URLs is
// never skipped, because the URLs in the right format still take the push.
// Fail-soft: an unreadable record reads as none, so the push runs and git
// decides.
func formatMismatchRecorded(ctx context.Context, target string) (recorded, skip bool) {
	_, f := loadFormatMismatches(ctx)
	if len(f.Destinations) == 0 {
		return false, false
	}
	key, urls := destinationKey(ctx, target)
	entry, ok := f.Destinations[key]
	if !ok || time.Since(entry.RecordedAt) > formatMismatchRetryAfter {
		return false, false
	}
	local, err := remote.LocalObjectFormat(ctx)
	if err != nil || local != entry.Format {
		return false, false
	}
	return true, urls == 1
}

// skipFormatMismatched reports whether a push to target is skipped for a
// recorded format mismatch.
func skipFormatMismatched(ctx context.Context, target string) bool {
	_, skip := formatMismatchRecorded(ctx, target)
	return skip
}

// reportFormatMismatch tells the user that target cannot take this
// repository's checkpoints and records it. A mismatch already on record is not
// reported again, so the warning appears once per destination until the
// record lapses.
func reportFormatMismatch(ctx context.Context, target string) {
	if recorded, _ := formatMismatchRecorded(ctx, target); recorded {
		return
	}
	local, err := remote.LocalObjectFormat(ctx)
	if err != nil {
		logging.Warn(ctx, "cannot read the local object format after a format mismatch",
			slog.String("error", err.Error()))
		return
	}
	key, urls := destinationKey(ctx, target)
	fmt.Fprintf(os.Stderr, "[entire] Warning: %s.\n",
		remote.ObjectFormatMismatchMessage(target, remote.OtherObjectFormat(local), local))
	if urls > 1 {
		fmt.Fprintln(os.Stderr, "[entire] The remote has several push URLs. Git stops at the first one in another format, so only the URLs before it receive checkpoints.")
	} else {
		fmt.Fprintln(os.Stderr, "[entire] Checkpoints stay local. Pushes skip this remote for a day, or until `entire configure` points checkpoints at a remote in the same format.")
	}
	root, f := loadFormatMismatches(ctx)
	if root == nil {
		return
	}
	f.Destinations[key] = formatMismatch{Format: local, RecordedAt: time.Now()}
	if err := saveFormatMismatches(root, f); err != nil {
		logging.Warn(ctx, "failed to record checkpoint format mismatch", slog.String("error", err.Error()))
	}
}

// clearFormatMismatchAfterPush drops the record for target once a push to it
// succeeded. Fail-soft, because the push itself is done.
func clearFormatMismatchAfterPush(ctx context.Context, target string) {
	if err := ClearCheckpointFormatMismatch(ctx, target); err != nil {
		logging.Warn(ctx, "failed to clear a checkpoint format mismatch record", slog.String("error", err.Error()))
	}
}

// ClearCheckpointFormatMismatch drops the record for target, after a check
// found that target and the repository use the same object format, or a push
// to it succeeded.
func ClearCheckpointFormatMismatch(ctx context.Context, target string) error {
	root, f := loadFormatMismatches(ctx)
	if root == nil || len(f.Destinations) == 0 {
		return nil
	}
	key, _ := destinationKey(ctx, target)
	if _, ok := f.Destinations[key]; !ok {
		return nil
	}
	delete(f.Destinations, key)
	return saveFormatMismatches(root, f)
}
