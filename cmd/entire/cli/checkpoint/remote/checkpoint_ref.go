package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"

	"github.com/go-git/go-git/v6/plumbing"
)

// WriteProbeFetchBudget bounds the on-demand ref fetch performed by a
// BACKFILL's absence probe. Write paths run inside git hooks (post-commit,
// stop-time finalize) where a dead network must not stall the user's
// workflow for the read path's full fetch window; combined with the
// per-store failure memo in the git-refs store, a loop over N checkpoints
// pays a dead network once, briefly.
const WriteProbeFetchBudget = 15 * time.Second

// failedFetchProbeBudget bounds the ls-remote ClassifyFailedRefFetch runs after
// a fetch failed. A remote that answers does so in seconds; one that just
// failed the fetch must not hold the caller for another fetch window. A var
// so tests can shorten it.
var failedFetchProbeBudget = WriteProbeFetchBudget

// ReadFetchTimeout bounds each interactive read-candidate attempt. Exported
// because the cli-side read paths nest their own per-candidate budgets inside
// ReadChainBudget and the two must be sized against each other; when this was
// unexported those paths hardcoded their own 2-minute literals and the
// relationship below held only inside this package.
const ReadFetchTimeout = 2 * time.Minute

// readFetchTimeout is the unexported alias kept for this package's own call
// sites.
const readFetchTimeout = ReadFetchTimeout

// ReadChainBudget bounds a complete read-candidate chain — every candidate
// attempt inside it, and for blob hydration its fallback fetches too.
//
// Per-candidate budgets alone are not enough: they stop a hung leader from
// starving the legacy tier (which one shared budget did), but they make the
// worst-case stall scale with the number of candidates, and the read paths have
// no outer deadline to catch that — `entire resume` sets none, and main() uses
// context.WithCancel, not WithTimeout. Nesting per-candidate budgets inside this
// ceiling keeps both properties: every candidate gets its own window, and the
// total a user can wait stays bounded.
//
// Deliberately an absolute number rather than a multiple of ReadFetchTimeout and
// the tier count. Sized as "n tiers x one full window" it equals the loop's own
// worst case, so it cannot bind and buys nothing — the mistake this constant
// shipped with first: at 2 x ReadFetchTimeout with today's two tiers the chain
// could consume the entire ceiling and blob hydration's fallbacks inherited an
// already-expired context. An absolute ceiling binds for every chain of two or
// more candidates, leaves a single-candidate chain untouched (ReadFetchTimeout
// is below it), and does not silently go wrong when a third tier appears.
const ReadChainBudget = 3 * time.Minute

// WithReadChainBudget derives the ceiling context for one read-candidate chain.
// Callers nest their per-candidate budgets inside the returned context, so the
// rule and its rationale live here instead of being hand-rolled per read path.
func WithReadChainBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, ReadChainBudget)
}

// ReadChainLoopBudget is the slice of a chain ceiling a candidate loop may spend
// when its caller runs recovery work afterwards, leaving the remainder for that
// recovery. A fraction rather than a fixed duration so a smaller injected budget
// (tests) scales with it instead of going negative.
func ReadChainLoopBudget(chainBudget time.Duration) time.Duration {
	return chainBudget - chainBudget/6
}

// CheckpointFetchTarget returns the git remote (URL or name) that checkpoint
// data is fetched from. It prefers the effective URL resolved by FetchURL,
// which is the source of truth for checkpoint fetch location. If URL
// resolution fails, it falls back to the origin remote name so callers can
// still attempt a fetch.
func CheckpointFetchTarget(ctx context.Context) string {
	target, _ := checkpointFetchTarget(ctx)
	return target
}

// checkpointFetchTarget is CheckpointFetchTarget plus whether the target is
// authoritative for checkpoint refs (see fetchURLAuthoritative). A resolved
// origin is also non-authoritative when checkpoint_push_remote elects another
// remote: it may still be probed as a fallback, but cannot certify absence.
func checkpointFetchTarget(ctx context.Context) (string, bool) {
	target, authoritative := checkpointFetchTargetFrom(ctx, "")
	if !authoritative {
		return target, false
	}

	s, err := settings.Load(ctx)
	if err != nil {
		return target, false
	}
	if s.HasCheckpointRemoteKey() {
		return target, s.GetCheckpointRemote() != nil
	}

	pushRemote := s.GetCheckpointPushRemote()
	return target, pushRemote == "" || pushRemote == originRemote
}

// CheckpointFetchTargetFrom is CheckpointFetchTarget for one checkpoint read
// candidate: when no checkpoint_remote is configured the target is derived
// from leadRemote instead of unconditionally from origin. The dedicated
// checkpoint_remote derivation is unchanged.
func CheckpointFetchTargetFrom(ctx context.Context, leadRemote string) string {
	target, _ := checkpointFetchTargetFrom(ctx, leadRemote)
	return target
}

// checkpointFetchTargetResolvedFrom is checkpointFetchTargetFrom plus whether a
// configured store was vetoed by the ownership vote, for the one caller that
// can act on the difference. See fetchURLResolved.
func checkpointFetchTargetResolvedFrom(ctx context.Context, leadRemote string) (target string, authoritative, vetoed bool) {
	url, authoritative, vetoed, err := fetchURLResolved(ctx, FetchURLOptions{LeadReadRemote: leadRemote})
	if err == nil && url != "" {
		return url, authoritative, vetoed
	}
	if leadRemote != "" {
		return leadRemote, false, false
	}
	return originRemote, false, false
}

// checkpointFetchTargetFrom resolves the fetch target for checkpoint data,
// honoring an optional read candidate (see FetchURLOptions.LeadReadRemote).
// The bare remote-name fallbacks are non-authoritative: they exist so a fetch
// can still be attempted, not to certify where checkpoint refs live.
func checkpointFetchTargetFrom(ctx context.Context, leadRemote string) (string, bool) {
	url, authoritative, err := fetchURLAuthoritative(ctx, FetchURLOptions{LeadReadRemote: leadRemote})
	if err == nil && url != "" {
		return url, authoritative
	}
	if leadRemote != "" {
		return leadRemote, false
	}
	return "origin", false
}

// FetchCheckpointRef fetches a single per-checkpoint ref
// (refs/entire/checkpoints/<shard>/<id>) from the checkpoint remote into the
// local ref of the same name, so the git-refs store can resolve a checkpoint
// written on another machine.
//
// Contract — absence is distinguishable from failure:
//   - The remote genuinely lacking the ref returns an error wrapping
//     plumbing.ErrReferenceNotFound (probed via ls-remote before fetching,
//     because `git fetch` of a missing refspec fails indistinguishably from a
//     transport error). Store probes classify this as "checkpoint not found",
//     which write routing may legitimately act on.
//   - Any transport-level failure (probe or fetch) is surfaced as a real
//     error, never mapped to absence — a false "absent" would misdirect a
//     backfill onto another backend instead of retrying.
//   - A repository with no git remotes at all and no checkpoint_remote
//     configured also returns an error wrapping plumbing.ErrReferenceNotFound
//     without probing: there is no remote that could host the ref.
func FetchCheckpointRef(ctx context.Context, ref plumbing.ReferenceName) error {
	ctx, cancel := context.WithTimeout(ctx, readFetchTimeout)
	defer cancel()

	fetchTarget, authoritative := checkpointFetchTarget(ctx)

	// A fully local repository — no git remotes at all and no
	// checkpoint_remote configured — has no remote that could host checkpoint
	// refs, so the ref's local absence is the final verdict. Without this,
	// the origin-name fallback below probes a remote git cannot resolve
	// ("'origin' does not appear to be a git repository", exit 128) and a
	// remoteless repo is misreported as a transport outage. Absence is only
	// ever classified on positive evidence; each escape below keeps today's
	// hard-failure probe:
	//   - dead caller context: every subprocess fails for reasons that say
	//     nothing about the repository
	//   - unreadable settings: a configured checkpoint remote cannot be
	//     ruled out
	//   - checkpoint_remote key present in any form, valid or malformed
	//     (see settings.HasCheckpointRemoteKey for why key presence, not
	//     GetCheckpointRemote, is the signal)
	//   - any remote listed, or the listing itself failing: checkpoint refs
	//     are pushed to whatever remote the pre-push hook fires for, so a
	//     repo with only non-origin remotes is NOT remoteless
	// The skipped-guard cases surface through the ordinary probe paths: a
	// missing origin fails the ls-remote probe as a transport error, and an
	// origin that merely lacks the ref hits the fallback-emptiness refusal
	// below — neither classifies as absence.
	if fetchTarget == originRemote && !authoritative && ctx.Err() == nil {
		s, loadErr := settings.Load(ctx)
		switch {
		case loadErr != nil:
			logging.Warn(ctx, "checkpoint probe: settings unreadable; cannot rule out a configured checkpoint remote, probing anyway",
				slog.String("error", loadErr.Error()))
		case !s.HasCheckpointRemoteKey() && RepoHasNoRemotes(ctx):
			logging.Debug(ctx, "checkpoint probe: repository has no git remotes; classifying ref as absent",
				slog.String("ref", ref.String()))
			return fmt.Errorf("checkpoint ref %s: repository has no git remotes to fetch from: %w", ref, plumbing.ErrReferenceNotFound)
		}
	}

	return probeAndFetchCheckpointRef(ctx, ref, fetchTarget, authoritative)
}

// FetchCheckpointRefFrom is FetchCheckpointRef with an explicit ordered chain
// of checkpoint read-candidate remotes (elected sync remote first, then the
// legacy origin tier), supplied by cli/strategy callers — this package cannot
// resolve the election itself.
//
// Per-operation candidate semantics: candidates are tried in order, and only
// AUTHORITATIVE ABSENCE advances the chain. A transport-level failure aborts
// it: unlike the pure remote-tracking reads elsewhere in the read chain, this
// fetch installs the canonical LOCAL checkpoint ref (+ref:ref), checkpoint
// refs advance (backfills parent onto the tip), and hydration only runs when
// the local ref is absent — so serving from the legacy tier while the elected
// remote (the only remote writes confine to, hence the newest tip) is merely
// unreachable would permanently install a stale tip that later backfills
// parent onto. Only positive absence from every candidate wraps
// plumbing.ErrReferenceNotFound. A provably remoteless repository (below) also
// wraps plumbing.ErrReferenceNotFound.
//
// A configured checkpoint_remote keeps a single target either way; what the
// lead candidate changes is how that target is RESOLVED. It joins FetchURL's
// ownership vote, so the fork-shaped topology only its owner exposes is
// vetoed here as it is on the push side and reads land where the writes went.
// When ownership confirms the store, the lead changes nothing and the
// dedicated URL is still the target — the lead is never the target itself
// unless the store is vetoed. Resolution falls back to the lead-less target
// (FetchCheckpointRef) when settings or the election cannot be read, or when
// no valid dedicated configuration or lead candidate is available.
//
// An empty chain classifies the ref as absent only on positive evidence on
// every axis: a live caller context, readable settings without a
// checkpoint_remote key in any form, and a successful, empty `git remote`
// listing. Anything less surfaces an error — never a silent "absent". When
// electionErr is non-nil, the fail-open origin candidate may still satisfy a
// read, but its emptiness cannot certify global absence.
func FetchCheckpointRefFrom(ctx context.Context, ref plumbing.ReferenceName, readRemotes []string, electionErr error) error {
	return fetchCheckpointRefFrom(ctx, ref, readRemotes, readFetchTimeout, ReadChainBudget, electionErr)
}

func fetchCheckpointRefFrom(
	ctx context.Context,
	ref plumbing.ReferenceName,
	readRemotes []string,
	fetchTimeout time.Duration,
	chainBudget time.Duration,
	electionErr error,
) error {
	s, loadErr := settings.Load(ctx)
	if loadErr != nil || s.HasCheckpointRemoteKey() {
		// An entry that names no usable store (malformed committed, or null)
		// takes this path too: writes fell back to the elected remote for it,
		// so reads follow them there, classified as for a vetoed store
		// (fetchURLResolved).
		followsElected := loadErr == nil && CheckpointReadsFollowElected(ctx, s)
		if followsElected && electionErr == nil && len(readRemotes) > 0 && readRemotes[0] != "" {
			fetchCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
			defer cancel()
			target, authoritative, vetoed := checkpointFetchTargetResolvedFrom(fetchCtx, readRemotes[0])
			// A VETOED store serves no reads, and the single-remote gate has
			// already routed writes to this elected remote — so it is the
			// checkpoint destination, and a missing ref on it means the ref
			// does not exist. Classifying that as absence is what lets callers
			// distinguish "no such checkpoint" from "could not reach it".
			//
			// Scoped to this candidate-aware entry point on purpose. The
			// lead-less FetchCheckpointRef must keep refusing, because its
			// fallback is a remote that may never host the store's refs and it
			// has nothing else to consult — see
			// TestFetchCheckpointRef_FallbackTargetNeverClassifiesAbsence.
			//
			// Still a single target: the legacy origin tier is NOT retried
			// after this, so a stale tip there can never be installed as the
			// canonical local ref on the strength of an elected-remote miss.
			return probeAndFetchCheckpointRef(fetchCtx, ref, target, authoritative || vetoed)
		}
		return FetchCheckpointRef(ctx, ref)
	}

	if len(readRemotes) == 0 {
		if electionErr != nil {
			return fmt.Errorf("checkpoint ref %s: checkpoint remote election failed; no authoritative read candidate is available: %w", ref, electionErr)
		}
		probeCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
		defer cancel()
		if probeCtx.Err() == nil && !s.HasCheckpointRemoteKey() && RepoHasNoRemotes(probeCtx) {
			logging.Debug(probeCtx, "checkpoint probe: repository has no git remotes; classifying ref as absent",
				slog.String("ref", ref.String()))
			return fmt.Errorf("checkpoint ref %s: repository has no git remotes to fetch from: %w", ref, plumbing.ErrReferenceNotFound)
		}
		return fmt.Errorf("checkpoint ref %s: no checkpoint read candidates available and the repository is not provably remoteless; refusing to treat this as absence", ref)
	}

	// Per-candidate budgets nested inside one chain ceiling: a hung candidate
	// burns only its own window, and the total stall stays bounded (see
	// ReadChainBudget).
	chainCtx, cancelChain := context.WithTimeout(ctx, chainBudget)
	defer cancelChain()

	var firstErr error
	for i, remoteName := range readRemotes {
		candidateCtx, cancel := context.WithTimeout(chainCtx, fetchTimeout)
		target, authoritative := checkpointFetchTargetFrom(candidateCtx, remoteName)
		err := probeAndFetchCheckpointRef(candidateCtx, ref, target, authoritative)
		cancel()
		if err == nil {
			if i > 0 {
				// Tier observability: a hydration served by a later (legacy)
				// candidate installed the canonical local ref from somewhere
				// other than the elected remote — legitimate under
				// authoritative elected-absence, but must be diagnosable.
				logging.Debug(ctx, "checkpoint ref hydrated from a later read candidate",
					slog.String("ref", ref.String()),
					slog.String("candidate", remoteName),
					slog.Int("candidate_index", i))
			}
			return nil
		}
		if !errors.Is(err, plumbing.ErrReferenceNotFound) {
			// Transport uncertainty: a later (legacy) candidate must not
			// install a possibly-stale tip as the canonical local ref while
			// the authoritative candidate is merely unreachable.
			return err
		}
		if firstErr == nil {
			firstErr = err
		}
		if i+1 < len(readRemotes) {
			logging.Debug(ctx, "checkpoint ref fetch: candidate reports absence; trying next candidate",
				slog.String("ref", ref.String()),
				slog.String("candidate", remoteName),
				slog.String("error", err.Error()))
		}
	}
	if electionErr != nil && errors.Is(firstErr, plumbing.ErrReferenceNotFound) {
		return fmt.Errorf("checkpoint ref %s: checkpoint remote election failed; origin fallback cannot certify absence: %w", ref, electionErr)
	}
	return firstErr
}

// probeAndFetchCheckpointRef runs the ls-remote existence probe and, on a hit,
// fetches ref from fetchTarget into the name this clone stores it under (see
// localCheckpointRefName). It carries FetchCheckpointRef's absence-vs-failure
// contract for a single target.
func probeAndFetchCheckpointRef(ctx context.Context, ref plumbing.ReferenceName, fetchTarget string, authoritative bool) error {
	out, err := LsRemoteInDir(ctx, "", fetchTarget, ref.String())
	if err != nil {
		// Redact: fetchTarget can be a remote URL with embedded credentials
		// (CI origin URLs), and this error is logged and shown to users.
		return fmt.Errorf("probe checkpoint ref %s on %s: %w", ref, RedactURLOrPath(fetchTarget), err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		if !authoritative {
			// The probe hit an origin FALLBACK while a checkpoint_remote is
			// configured (or undeterminable) — a remote that may simply never
			// host the configured checkpoint refs. Emptiness there proves
			// nothing; classifying it as absence would silently drop backfills
			// for checkpoints that exist on the real checkpoint remote.
			return fmt.Errorf("checkpoint ref %s not visible on fallback remote %s, and the configured checkpoint remote could not be resolved; refusing to treat this as absence", ref, RedactURLOrPath(fetchTarget))
		}
		return fmt.Errorf("checkpoint ref %s not found on %s: %w", ref, RedactURLOrPath(fetchTarget), plumbing.ErrReferenceNotFound)
	}

	refSpec := "+" + ref.String() + ":" + localCheckpointRefName(ctx, ref).String()
	if fetchOut, err := Fetch(ctx, FetchOptions{
		Remote:   fetchTarget,
		RefSpecs: []string{refSpec},
		NoTags:   true,
	}); err != nil {
		// Fold git's own output into the error (redacted): a bare
		// "exit status 128" is undebuggable in hook Warn logs.
		msg := strings.TrimSpace(string(fetchOut))
		safeTarget := RedactURLOrPath(fetchTarget)
		msg = strings.ReplaceAll(msg, fetchTarget, safeTarget)
		if msg != "" {
			return fmt.Errorf("fetch checkpoint ref %s from %s: %s: %w", ref, safeTarget, msg, err)
		}
		return fmt.Errorf("fetch checkpoint ref %s from %s: %w", ref, safeTarget, err)
	}
	return nil
}

// ClassifyFailedRefFetch is called after a fetch of ref from target failed.
// git fails the same way whether the remote lacks ref or could not be read,
// so it asks the remote with ls-remote: when the remote answers without
// listing ref, the returned error wraps plumbing.ErrReferenceNotFound;
// otherwise fetchErr is returned unchanged.
//
// The check is skipped when the fetch already answered the question: a fetch
// that stalled (ErrFetchStalled) or hit a context deadline showed the remote
// hangs, and one ssh refused showed it cannot be read, so asking again would
// only cost another connection and another key prompt. A caller whose fetch
// reports running out of time with an error of its own must skip the call
// itself. failedFetchProbeBudget bounds the check otherwise.
func ClassifyFailedRefFetch(ctx context.Context, target string, ref plumbing.ReferenceName, fetchErr error) error {
	if ctx.Err() != nil || errors.Is(fetchErr, ErrFetchStalled) || errors.Is(fetchErr, context.DeadlineExceeded) ||
		LooksLikeSSHAuthFailure(fetchErr.Error()) {
		return fetchErr
	}
	probeCtx, cancel := context.WithTimeout(ctx, failedFetchProbeBudget)
	defer cancel()
	out, err := LsRemoteInDir(probeCtx, "", target, ref.String())
	if err != nil || len(bytes.TrimSpace(out)) > 0 {
		return fetchErr
	}
	return fmt.Errorf("%s not found on %s: %w", ref, RedactURLOrPath(target), plumbing.ErrReferenceNotFound)
}

// localCheckpointRefName returns the name a fetched checkpoint ref is stored
// under locally, by the same rule as the store's writes
// (checkpoint.LocalRefNameIn). The remote keeps the canonical name. The
// repository is the current directory's, where Fetch writes. A repository that
// cannot be opened keeps ref, the name every earlier CLI fetched into.
func localCheckpointRefName(ctx context.Context, ref plumbing.ReferenceName) plumbing.ReferenceName {
	cid, ok := checkpoint.ParseRef(ref)
	if !ok {
		return ref
	}
	repo, err := openRepoAt(ctx, "")
	if err != nil {
		return ref
	}
	defer repo.Close()
	local, err := checkpoint.LocalRefNameIn(repo, cid)
	if err != nil {
		return ref
	}
	return local
}

// RepoHasNoRemotes reports whether the repository at the current directory
// definitively has no git remotes configured. Only a successful, empty
// `git remote` listing counts as proof; any error (dead context, missing git
// binary, not a repository) returns false so the caller falls through to the
// probe instead of classifying absence off an undifferentiated failure.
func RepoHasNoRemotes(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "git", "remote").Output()
	return err == nil && len(bytes.TrimSpace(out)) == 0
}

// HookCheckpointRefFetcher returns the write-probe fetcher for git-hook
// contexts (post-commit condensation, stop-time transcript finalize): the
// bounded budget plus BatchMode SSH, so a passphrase-protected key can never
// prompt — or invisibly hang — inside a hook the user's git command is
// waiting on.
//
// Deliberately single-target (FetchCheckpointRef, not FetchCheckpointRefFrom):
// these are write-side hook probes whose target the push flow already
// confines, so the read-candidate chain does not apply here.
func HookCheckpointRefFetcher() func(context.Context, plumbing.ReferenceName) error {
	bounded := BoundedCheckpointRefFetcher(WriteProbeFetchBudget)
	return func(ctx context.Context, ref plumbing.ReferenceName) error {
		return bounded(WithNonInteractiveSSH(ctx), ref)
	}
}

// HookCheckpointRefFetcherFrom is HookCheckpointRefFetcher over the
// read-candidate chain (see FetchCheckpointRefFrom), with the whole chain under
// one write-probe budget. A hook about to seed a local checkpoint ref from v1
// needs the elected remote to prove the ref absent: once checkpoint_push_remote
// elects a remote other than origin, the single-target probe asks origin, which
// cannot certify absence, and the hook would never go ahead.
func HookCheckpointRefFetcherFrom(readRemotes []string, electionErr error) func(context.Context, plumbing.ReferenceName) error {
	return func(ctx context.Context, ref plumbing.ReferenceName) error {
		ctx, cancel := context.WithTimeout(WithNonInteractiveSSH(ctx), WriteProbeFetchBudget)
		defer cancel()
		return fetchCheckpointRefFrom(ctx, ref, readRemotes, WriteProbeFetchBudget, WriteProbeFetchBudget, electionErr)
	}
}

// BoundedCheckpointRefFetcher returns a RefFetchFunc-shaped fetcher whose
// per-call budget is capped at d, for wiring into write-path checkpoint
// stores (see WriteProbeFetchBudget).
func BoundedCheckpointRefFetcher(d time.Duration) func(context.Context, plumbing.ReferenceName) error {
	return func(ctx context.Context, ref plumbing.ReferenceName) error {
		ctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return FetchCheckpointRef(ctx, ref)
	}
}
