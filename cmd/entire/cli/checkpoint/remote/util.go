package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/gitremote"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/settings"

	"github.com/go-git/go-git/v6"
)

const originRemote = "origin"

const (
	ProtocolSSH    = gitremote.ProtocolSSH
	ProtocolHTTPS  = gitremote.ProtocolHTTPS
	ProtocolHTTP   = gitremote.ProtocolHTTP
	ProtocolGit    = gitremote.ProtocolGit
	ProtocolEntire = gitremote.ProtocolEntire
)

// Info is an alias for gitremote.Info.
type Info = gitremote.Info

// FetchURLOptions configures FetchURL.
type FetchURLOptions struct {
	WorktreeRoot string

	// LeadReadRemote is the checkpoint read candidate the caller wants the
	// fetch URL derived from (the elected sync remote, or one entry of the
	// read-candidate chain while iterating it), supplied by cli/strategy
	// callers — this package cannot resolve the election itself. When set and
	// NO checkpoint_remote is configured, the base fetch URL is derived from
	// it instead of unconditionally from origin. The dedicated
	// checkpoint_remote derivation path ignores it entirely.
	LeadReadRemote string
}

// FetchURL returns the effective checkpoint fetch URL for the current repository.
// If strategy_options.checkpoint_remote is configured AND the ownership check
// confirms it is ours rather than inherited with the clone (see
// checkpointRemoteIsInherited), the returned URL is derived from the origin
// remote's protocol/host and the configured checkpoint repo. Otherwise, the
// caller-supplied read candidate or the origin remote URL is returned directly.
//
// If ENTIRE_CHECKPOINT_TOKEN is set and a checkpoint remote is configured, HTTPS is
// forced so the token can be used even when origin is configured via SSH.
func FetchURL(ctx context.Context, opts ...FetchURLOptions) (string, error) {
	url, _, err := fetchURLAuthoritative(ctx, opts...)
	return url, err
}

// ReadsDedicatedStore reports whether checkpoint READS resolve to the
// configured dedicated checkpoint_remote.
//
// leadReadRemote contributes an IDENTITY to the ownership vote, and nothing
// else: when a checkpoint_remote is configured the URL is always derived from
// origin, which is why FetchURLOptions.LeadReadRemote says the dedicated path
// "ignores it entirely". Pass the elected sync remote so the vote sees the
// same fork-shaped identity the push side sees.
//
// The read counterpart of PushURL's enabled bit, and deliberately a separate
// question: both require every identity to be owned by the checkpoint repo's
// owner, but the push identity set is origin plus the elected remote's PUSH
// URLs while the fetch set is origin plus leadReadRemote's FETCH URL — so a
// remote whose two URLs have different owners is eligible on one side and not
// the other. A caller reporting where checkpoints COME FROM must ask this
// one; PushURL answers where they would GO.
//
// False covers every reason reads do not land on the configured store, not
// only an inherited one: no checkpoint_remote configured, ownership not
// confirmed, unreadable settings, an origin URL that will not parse, or a
// protocol that maps to no checkpoint URL and no provider host. A caller that
// needs to explain WHY cannot read it off this bool; the reasons are logged
// where they are decided.
//
// Local-only, like FetchURL: git config and settings reads, no dialing. An
// error means no read URL resolves at all — distinct from false, which means
// reads resolve somewhere else.
func ReadsDedicatedStore(ctx context.Context, leadReadRemote string) (bool, error) {
	_, authoritative, err := fetchURLAuthoritative(ctx, FetchURLOptions{LeadReadRemote: leadReadRemote})
	return authoritative, err
}

// fetchURLAuthoritative is FetchURL plus whether the returned URL is
// authoritative for checkpoint refs. It is false exactly when a
// checkpoint_remote IS configured (or cannot be determined) but resolution
// fell back to the origin URL — a remote that by construction does not host
// the configured checkpoint refs. Callers that classify "ref absent on the
// remote" (FetchCheckpointRef's ls-remote probe) must not treat emptiness on
// a non-authoritative target as absence.
func fetchURLAuthoritative(ctx context.Context, opts ...FetchURLOptions) (string, bool, error) {
	url, authoritative, _, err := fetchURLResolved(ctx, opts...)
	return url, authoritative, err
}

// fetchURLResolved is fetchURLAuthoritative plus whether a CONFIGURED
// checkpoint_remote was rejected by the ownership vote, as distinct from being
// absent or unresolvable.
//
// The distinction exists for absence classification and nothing else. A VETOED
// store serves no reads, so the URL returned beside it is where writes went and
// where reads go, and emptiness there means the ref does not exist. An
// UNRESOLVABLE store leaves genuine uncertainty and the URL may be a remote
// that never hosts checkpoint refs, so emptiness there proves nothing.
//
// authoritative answers a third question — "is the dedicated store what serves
// reads" — and is false for both, which is why callers wanting the store's own
// verdict (FetchURL, ReadsDedicatedStore) use fetchURLAuthoritative and see no
// change.
func fetchURLResolved(ctx context.Context, opts ...FetchURLOptions) (string, bool, bool, error) {
	var opt FetchURLOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	getRemoteURL := GetRemoteURL
	if opt.WorktreeRoot != "" {
		ctx = settings.WithWorktreeRoot(ctx, opt.WorktreeRoot)
		getRemoteURL = func(ctx context.Context, remoteName string) (string, error) {
			return getRemoteURLInDirForVote(ctx, opt, remoteName)
		}
	}

	withToken := strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar)) != ""

	originURL, originErr := getRemoteURL(ctx, originRemote)
	if originErr != nil {
		originURL = ""
	}

	if originURL != "" && withToken {
		if tokenURL, ok := deriveTokenOriginURL(originURL); ok {
			originURL = tokenURL
		}
	}

	s, err := settings.Load(ctx)
	if err != nil {
		if originURL != "" {
			logFallback(ctx, "fetch", originURL, "load settings", err)
			// Settings unreadable → checkpoint_remote unknown; conservative:
			// do not certify origin as authoritative for checkpoint refs.
			return originURL, false, false, nil
		}
		return "", false, false, fmt.Errorf("load settings: %w", err)
	}

	config := s.GetCheckpointRemote()
	if !CheckpointReadsFollowElected(ctx, s) {
		url, authoritative, err := fetchURLFromReadCandidates(ctx, getRemoteURL, opt, originURL, originErr, withToken)
		return url, authoritative, false, err
	}

	// The push side confirms a configured checkpoint_remote is ours before
	// routing writes to it. Reads apply the same ownership rule, so an
	// inherited setting cannot select the repository that local checkpoint
	// refs are populated from. The fetch side's identity set is origin plus
	// the caller-supplied read candidate, and it reuses the push side's
	// predicate rather than a second one so the two directions cannot drift.
	// See fetchSideRefusal, which also refuses a malformed committed entry.
	ownershipURLs, ownershipErr := fetchOwnershipURLs(ctx, opt)
	inherited, reason, checkpointRepo := fetchSideRefusal(ctx, s, config, originURL, ownershipURLs, ownershipErr)
	if inherited {
		logFetchSideRefusal(ctx, config == nil, checkpointRepo, reason)
		fallbackURL, servedByCandidate, fallbackErr := fetchURLFromReadCandidates(ctx, getRemoteURL, opt, originURL, originErr, withToken)
		if fallbackErr != nil {
			return "", false, true, fallbackErr
		}
		// The refs are wherever the writes went, and writes go to the
		// candidate's PUSH destination — which remote.<name>.pushurl can point
		// at a different repository than its fetch url names. Reading the
		// fetch url queried the wrong repository, so a stale ref or a false
		// absence. The FIRST push url, matching the push side's own transport
		// derivation and the single destination checkpoint refs are sent to.
		if servedByCandidate && opt.LeadReadRemote != "" && len(ownershipURLs) == 0 {
			// A candidate was named and the vote could not resolve its push
			// destinations, so there is no identity to read from. Falling
			// through would use its FETCH url — the misroute this branch
			// exists to prevent — and the vote already treats an unresolvable
			// identity as inherited rather than dropping it, because dropping
			// it fails OPEN. Same reasoning, same answer.
			//
			// Named is the operative word: with no candidate the vote has no
			// URLs to produce and origin is the target by default, which is
			// the ordinary no-lead path rather than a failure.
			return "", false, true, fmt.Errorf("resolve push destination for read candidate %q: %w", opt.LeadReadRemote, ownershipErr)
		}
		if servedByCandidate && len(ownershipURLs) > 0 {
			// The very push destinations the vote just resolved, so the target
			// IS the identity the veto was decided on rather than a second
			// read of the same config that could in principle disagree with
			// it. The length is checked rather than inferred from the branch
			// above: the no-candidate path reaches here with none, and origin
			// is already the target there.
			fallbackURL = ownershipURLs[0]
			if withToken {
				if tokenURL, ok := deriveTokenOriginURL(fallbackURL); ok {
					fallbackURL = tokenURL
				}
			}
		}
		// Never authoritative: a checkpoint_remote IS configured, so this URL
		// is not the dedicated store.
		//
		// vetoed carries whether the CANDIDATE is serving, not merely that a
		// veto happened. It is what makes a caller treat emptiness as
		// absence, and that reasoning holds only where writes were routed:
		// when the candidate could not be resolved this falls back to origin,
		// which is reached BECAUSE the candidate was unusable, so writes never
		// went there and its emptiness proves nothing. fetchURLFromReadCandidates
		// already draws exactly that line.
		return fallbackURL, false, servedByCandidate, nil
	}

	if forgeTokenApplies(withToken, config) {
		host, ok := providerHost(config.Provider)
		if ok {
			checkpointURL, err := deriveCheckpointURLFromInfo(&Info{
				Protocol: ProtocolHTTPS,
				Host:     host,
			}, config)
			if err == nil {
				return checkpointURL, true, false, nil
			}
		}

		// In token-based execution path, short-circuit to avoid additional
		// change in protocol.
		if originURL != "" {
			return originURL, false, false, nil
		}
	}

	if originURL == "" {
		return "", false, false, fmt.Errorf("no fetch URL found: %w", originErr)
	}

	info, err := ParseURL(originURL)
	if err != nil {
		logFallback(ctx, "fetch", originURL, "parse origin remote URL", err)
		return originURL, false, false, nil
	}

	checkpointURL, err := deriveCheckpointURLFromInfo(info, config)
	if err != nil {
		// Origin's protocol can't be mapped to a checkpoint URL (e.g. file://,
		// or an entire:// mirror of a different forge than the configured
		// provider). Honor the configured checkpoint_remote by targeting the
		// provider's canonical host over HTTPS rather than falling back to origin.
		if providerURL, ok := resolveProviderCheckpointURL(ctx, config, opt.WorktreeRoot); ok {
			return providerURL, true, false, nil
		}
		logFallback(ctx, "fetch", originURL, "derive checkpoint remote URL", err)
		return originURL, false, false, nil
	}

	return checkpointURL, true, false, nil
}

// fetchURLFromReadCandidates resolves the fetch URL when no configured
// checkpoint_remote applies (none is configured, or the configured one was
// rejected as inherited): the caller-supplied read candidate (the elected
// checkpoint sync remote, or the chain entry being tried) is the checkpoint
// host; without one, origin is.
func fetchURLFromReadCandidates(ctx context.Context, getRemoteURL func(context.Context, string) (string, error), opt FetchURLOptions, originURL string, originErr error, withToken bool) (string, bool, error) {
	if lead := opt.LeadReadRemote; lead != "" && lead != originRemote {
		leadURL, leadErr := getRemoteURL(ctx, lead)
		if leadErr == nil && leadURL == "" {
			leadErr = fmt.Errorf("remote %q has an empty URL", lead)
		}
		if leadErr == nil {
			if withToken {
				if tokenURL, ok := deriveTokenOriginURL(leadURL); ok {
					leadURL = tokenURL
				}
			}
			return leadURL, true, nil
		}
		if originURL != "" {
			// The lead candidate's URL could not be resolved; fall back to
			// origin but do not certify it as the checkpoint host.
			logFallback(ctx, "fetch", originURL, "resolve read candidate remote URL", leadErr,
				slog.String("read_candidate", lead))
			return originURL, false, nil
		}
		return "", false, fmt.Errorf("no fetch URL found for read candidate %q: %w", lead, leadErr)
	}
	if originURL == "" {
		return "", false, fmt.Errorf("no fetch URL found: %w", originErr)
	}
	return originURL, true, nil
}

// fetchOwnershipURLs returns the additional repo identities the fetch-side
// ownership check votes with, alongside origin: the caller-supplied read
// candidate, when one is named. It mirrors the push side's push-URL identity
// set.
//
// A candidate that fails to resolve is an error, never a silent omission: the
// ownership check requires EVERY identity to be confirmable, and dropping an
// unresolvable one from the set would let a transient failure skip the very
// identity that might have vetoed the checkpoint_remote. The caller treats
// the error as "ownership could not be confirmed" and falls back, the same
// verdict the predicate gives an identity whose owner cannot be determined.
func fetchOwnershipURLs(ctx context.Context, opt FetchURLOptions) ([]string, error) {
	lead := opt.LeadReadRemote
	if lead == "" {
		return nil, nil
	}
	// Exactly the push side's identity set: origin, which the caller supplies,
	// plus the candidate's PUSH destinations. Its FETCH url is deliberately
	// NOT here.
	//
	// The point of consulting the candidate at all is that reads must land
	// where writes went, and writes are decided by origin plus push urls
	// (PushURL -> checkpointRemoteIsInherited). Voting on the fetch url as
	// well was stricter than that, which is not safer — merely asymmetric in
	// the other direction: a remote fetching from another owner but pushing to
	// the checkpoint owner had writes use the store while reads vetoed it and
	// fell back to the fetch repo.
	//
	// origin is included for the same reason as every other case: its own
	// pushurl can name another owner, and the push side counts it.
	return pushOwnershipURLs(ctx, opt, lead)
}

// pushOwnershipURLs returns the push destinations of a read candidate, for the
// ownership vote.
//
// A failure is an error rather than a skip, matching the fetch URL beside it:
// an identity whose owner cannot be determined counts as inherited, because
// dropping it fails OPEN.
//
// Both halves of a vote must resolve in the same worktree, or they describe
// different repositories — so both reach git the same way: filtered when a
// directory is named, so cmd.Dir decides rather than agreeing by accident
// with what would override it, and ambient when none is, where the
// environment is the only thing naming a repository at all.
func pushOwnershipURLs(ctx context.Context, opt FetchURLOptions, lead string) ([]string, error) {
	pushURLs, err := gitremote.GetPushURLsInDir(ctx, opt.WorktreeRoot, voteEnv(opt), lead)
	if err != nil {
		return nil, fmt.Errorf("resolve read candidate push URLs for remote %q: %w", lead, err)
	}
	return pushURLs, nil
}

// ErrCheckpointRemoteUnroutable means a checkpoint_remote is configured and
// owned by this developer, but no push URL can be built for its provider. PushURL
// returns it instead of falling back to the push remote; callers keep checkpoint
// refs local (queued) until the configuration is fixed.
var ErrCheckpointRemoteUnroutable = errors.New("no URL can be derived for the configured checkpoint_remote")

// PushURL returns the effective checkpoint push URL for the current repository.
// Unlike FetchURL, it derives protocol from the requested push remote, not
// always origin.
//
// Both directions share one ownership rule: checkpoint remote use is skipped
// unless every repo identity is owned by the configured checkpoint repo's
// owner (see checkpointRemoteIsInherited). The push side votes with origin and
// EVERY push URL of the push remote; the fetch side votes with origin and the
// caller-supplied read candidate.
//
// If ENTIRE_CHECKPOINT_TOKEN is set, HTTPS is forced so the token can be used
// even when the push remote is configured via SSH.
//
// The boolean return value reports whether a dedicated checkpoint_remote is
// configured and should be used for push. When false, the returned URL is the
// repository's origin URL as a fallback, except when pushRemoteName is not a
// configured remote (such as a raw URL), which returns no URL. A configured,
// owned checkpoint_remote whose provider yields no URL returns
// ErrCheckpointRemoteUnroutable rather than a fallback.
func PushURL(ctx context.Context, pushRemoteName string) (string, bool, error) {
	originURL := ""
	if resolvedOriginURL, err := GetRemoteURL(ctx, originRemote); err == nil {
		originURL = resolvedOriginURL
	}

	s, err := settings.Load(ctx)
	if err != nil {
		fallbackURL, fallbackErr := resolvePushFallbackURL(ctx, pushRemoteName, originURL)
		if fallbackErr == nil {
			logFallback(ctx, "push", fallbackURL, "load settings", err,
				slog.String("push_remote", pushRemoteName),
			)
			return fallbackURL, false, nil
		}
		return "", false, fmt.Errorf("load settings: %w", err)
	}

	config := s.GetCheckpointRemote()
	if config == nil {
		notARemote, withheld := WithheldMalformedCheckpointRemoteForPush(ctx, s, pushRemoteName)
		if withheld != nil {
			return "", true, withheld
		}
		if notARemote {
			// A raw-URL push carries no checkpoints: no URL, no error, as
			// for a valid store.
			return "", false, nil
		}
		fallbackURL, fallbackErr := resolvePushFallbackURL(ctx, pushRemoteName, originURL)
		if fallbackErr != nil {
			return "", false, fmt.Errorf("no push URL found: %w", fallbackErr)
		}
		return fallbackURL, false, nil
	}

	// Every push URL, not just the first: git fans out to all of them on the
	// git-branch backend, so ownership has to hold for the whole set. The first
	// still drives transport derivation below, matching the single destination
	// resolveRefsPushDestination sends checkpoint refs to.
	pushRemoteURLs, err := GetPushURLs(ctx, pushRemoteName)
	if err != nil {
		// A push to a raw URL or an unknown remote never syncs checkpoints (the
		// pre-push gate skips it), so there is no destination to fall back to.
		logging.Debug(ctx, "checkpoint_remote not applied: push target is not a configured remote",
			slog.String("push_remote", RedactURLOrPath(pushRemoteName)),
			// git's error quotes the raw target, which may carry credentials.
			slog.String("error", strings.ReplaceAll(err.Error(), pushRemoteName, RedactURLOrPath(pushRemoteName))),
		)
		return "", false, nil
	}
	pushRemoteURL := pushRemoteURLs[0]

	// An Entire checkpoint repository is supported only for an Entire-native
	// code repository. Any other origin withholds checkpoints instead of
	// falling back to the push remote: the developer asked for them to go to
	// the checkpoint repository. Checked after the push target resolves: a
	// raw-URL push carries no checkpoints, so there is nothing to withhold.
	if err := entireStoreWithheld(config, originURL); err != nil {
		return "", true, err
	}

	// Whether to use the checkpoint remote at all is a question about ownership
	// ("is this checkpoint_remote mine, or did I inherit it by cloning?"), which
	// both remotes get a vote on: origin says which project this is, the push
	// destinations say which repos we are writing to. Any one of them owned by
	// somebody other than the checkpoint repo's owner means inherited. See
	// checkpointRemoteIsInherited.
	if verdict, reason := checkpointRemoteIsInherited(ctx, s, config, originURL, pushRemoteURLs); verdict.Refused() {
		fallbackURL, fallbackErr := resolvePushFallbackURL(ctx, pushRemoteName, originURL)
		if fallbackErr != nil {
			return "", false, fmt.Errorf("no push URL found: %w", fallbackErr)
		}
		logging.Warn(ctx, "checkpoint-remote: ignoring checkpoint_remote that appears to belong to another owner; pushing checkpoints to the push remote instead",
			slog.String("checkpoint_repo", config.Repo),
			slog.String("reason", reason),
			slog.String("hint", "if this checkpoint repo is yours, configure checkpoint_remote in .entire/settings.local.json"),
		)
		return fallbackURL, false, nil
	}

	if isEntireProvider(config.Provider) {
		return entireStorePushURL(ctx, originURL, config)
	}

	pushInfo, err := ParseURL(pushRemoteURL)
	if err != nil {
		// A push remote that is no URL at all (a bare filesystem path) only
		// passes the ownership vote from settings.local.json, so the store is
		// this developer's explicit choice. It has no transport to derive
		// from; origin's is the next best, which keeps a self-hosted origin's
		// store on its own host. Without one, route it like an unmappable
		// protocol below instead of handing checkpoints to origin.
		originInfo, originErr := ParseURL(originURL)
		if originErr != nil {
			return routeToProvider(ctx, config, err)
		}
		pushInfo = originInfo
	}
	withToken := strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar)) != ""
	if withToken && isDirectGitTransport(pushInfo.Protocol) {
		// Coerce a direct (ssh/https) remote to HTTPS so the token applies,
		// keeping the host so enterprise installations stay on their own host.
		// An entire:// remote carries a cluster host that isn't a usable HTTPS
		// host, so it's handled separately after the owner check below.
		//
		// Keep the port only when the source was already HTTPS. SSH ports
		// (e.g., :2222) don't map to HTTPS ports on the same host.
		port := ""
		if pushInfo.Protocol == ProtocolHTTPS {
			port = pushInfo.Port
		}
		pushInfo = &Info{
			Protocol: ProtocolHTTPS,
			Host:     pushInfo.Host,
			Port:     port,
			Owner:    pushInfo.Owner,
			Repo:     pushInfo.Repo,
		}
	}

	if withToken && pushInfo.Protocol == ProtocolEntire {
		// The checkpoint token is an HTTPS credential for the provider host;
		// it can't ride through the entire:// helper (which does its own
		// auth). Route to the provider over HTTPS instead of the mirror.
		if providerURL, ok := resolveProviderCheckpointURL(ctx, config, ""); ok {
			return providerURL, true, nil
		}
	}

	pushURL, err := deriveCheckpointURLFromInfo(pushInfo, config)
	if err != nil {
		// The push remote's protocol can't be mapped to a checkpoint URL
		// (e.g. file://, or an entire:// mirror of a different forge than the
		// configured provider).
		return routeToProvider(ctx, config, err)
	}

	return pushURL, true, nil
}

// routeToProvider resolves an owned checkpoint_remote whose URL cannot be
// derived from the push remote. It targets the provider's canonical host
// rather than misrouting checkpoints to the origin remote. When no URL exists
// for the provider (no known host to build one on) it withholds: the store
// passed the ownership vote, so it is this developer's explicit destination,
// and sending checkpoints to the push remote instead would publish them
// somewhere they chose not to, possibly a public code repository.
//
// The cause stays in the log: it can quote a remote URL verbatim, and the
// returned error is shown as-is by status, enable and attach.
func routeToProvider(ctx context.Context, config *settings.CheckpointRemoteConfig, cause error) (string, bool, error) {
	if providerURL, ok := resolveProviderCheckpointURL(ctx, config, ""); ok {
		return providerURL, true, nil
	}
	logging.Warn(ctx, "checkpoint-remote: no URL for the configured checkpoint_remote; withholding checkpoints",
		slog.String("provider", config.Provider),
		slog.String("cause", cause.Error()),
	)
	return "", true, fmt.Errorf("%w: provider %q has no host to push to from this repository's remotes; "+
		"set checkpoint_remote to a github or gitlab repository, or remove it, in .entire/settings.json or .entire/settings.local.json",
		ErrCheckpointRemoteUnroutable, config.Provider)
}

// fetchSideRefusal decides whether the fetch side refuses the checkpoint_remote
// in effect, and why. config is nil only for a malformed committed entry,
// which is refused outright, as the vote refuses a store it cannot confirm:
// the push side falls back to the push remote for it, so reads must follow
// those writes to the candidate's push destination, exactly as for a vetoed
// store. The plain no-config path would read the candidate's FETCH url and
// certify it, which queries the wrong repository when remote.<name>.pushurl
// points elsewhere. The malformed store itself is never contacted.
//
// A read candidate that fails to resolve counts as inherited rather than
// being silently omitted from the identity set: it is an identity whose
// owner cannot be determined, and omitting it would fail OPEN, trusting a
// checkpoint_remote that a healthy read of the same candidate might have
// vetoed.
func fetchSideRefusal(ctx context.Context, s *settings.EntireSettings, config *settings.CheckpointRemoteConfig, originURL string, ownershipURLs []string, ownershipErr error) (refused bool, reason, checkpointRepo string) {
	if config == nil {
		if reason := s.MalformedCheckpointRemote(); reason != "" {
			return true, reason, ""
		}
		return true, nullCheckpointRemoteReason, ""
	}
	if ownershipErr != nil {
		return true, ownershipErr.Error(), config.Repo
	}
	verdict, r := checkpointRemoteIsInherited(ctx, s, config, originURL, ownershipURLs)
	return verdict.Refused(), r, config.Repo
}

// nullCheckpointRemoteReason is fetchSideRefusal's reason for a null
// checkpoint_remote, which logFetchSideRefusal logs at debug level.
const nullCheckpointRemoteReason = "checkpoint_remote is null"

// logFetchSideRefusal explains why reads skip the configured checkpoint_remote.
// An entry that names no usable store (malformed committed, or null) gets its
// own message: its reason is not an ownership verdict, and the
// settings.local.json hint would be wrong for it, since a malformed entry
// there is withheld rather than used.
func logFetchSideRefusal(ctx context.Context, unusable bool, checkpointRepo, reason string) {
	if unusable && reason == nullCheckpointRemoteReason {
		// A null is how a developer unsets the project's store for their
		// clone: a supported choice, not a fault, so it must not warn on
		// every checkpoint read.
		logging.Debug(ctx, "checkpoint-remote: checkpoint_remote is null; reading checkpoints from the elected remote, where writes fell back to")
		return
	}
	if unusable {
		logging.Warn(ctx, "checkpoint-remote: checkpoint_remote names no usable store; reading checkpoints from the elected remote, where writes fell back to",
			slog.String("reason", reason),
		)
		return
	}
	logging.Warn(ctx, "checkpoint-remote: ignoring checkpoint_remote whose ownership could not be confirmed; reading checkpoints from the fallback remote instead",
		slog.String("checkpoint_repo", checkpointRepo),
		slog.String("reason", reason),
		slog.String("hint", "if this checkpoint repo is yours, configure checkpoint_remote in .entire/settings.local.json"),
	)
}

// CheckpointRemoteState classifies the checkpoint_remote in effect by what
// each direction does with it. Every routing predicate below derives from
// ClassifyCheckpointRemote, so parse, null and provenance are combined in one
// place and the callers cannot drift.
type CheckpointRemoteState int

const (
	// CheckpointRemoteAbsent: no checkpoint_remote key.
	CheckpointRemoteAbsent CheckpointRemoteState = iota
	// CheckpointRemoteUsable: a well-formed entry. The ownership vote then
	// decides whether it is used (committed) or trusted (developer-owned).
	CheckpointRemoteUsable
	// CheckpointRemoteNull: a JSON null, which names no store. In a
	// developer's own layer it unsets the project's store for their clone.
	// Writes fall back to the push remote.
	CheckpointRemoteNull
	// CheckpointRemoteMalformedFallsBack: a malformed entry that did not come
	// from a developer-owned file. Writes fall back to the push remote: that
	// is the anti-bypass rule, and withholding there would let a repository
	// switch off checkpoint sync for everyone who clones it.
	CheckpointRemoteMalformedFallsBack
	// CheckpointRemoteMalformedWithheld: a malformed entry the developer wrote
	// (OwnCheckpointRemoteSource). It is their explicit choice of a separate
	// store, so checkpoints stay local rather than go to a push remote that
	// may be a public code repository.
	CheckpointRemoteMalformedWithheld
)

// ClassifyCheckpointRemote reports the state of the checkpoint_remote in effect.
func ClassifyCheckpointRemote(ctx context.Context, s *settings.EntireSettings) CheckpointRemoteState {
	switch {
	case s == nil || !s.HasCheckpointRemoteKey():
		return CheckpointRemoteAbsent
	case s.GetCheckpointRemote() != nil:
		return CheckpointRemoteUsable
	case s.MalformedCheckpointRemote() == "":
		return CheckpointRemoteNull
	case s.OwnCheckpointRemoteSource(ctx) != "":
		return CheckpointRemoteMalformedWithheld
	default:
		return CheckpointRemoteMalformedFallsBack
	}
}

// CheckpointReadsFollowElected reports whether checkpoint reads resolve through
// the elected remote's ownership vote (FetchURL with a lead candidate): a
// usable store, or an unusable entry whose writes fell back there. With no
// entry, or one that is withheld, nothing was routed for it and reads keep
// the plain path.
func CheckpointReadsFollowElected(ctx context.Context, s *settings.EntireSettings) bool {
	switch ClassifyCheckpointRemote(ctx, s) {
	case CheckpointRemoteUsable, CheckpointRemoteNull, CheckpointRemoteMalformedFallsBack:
		return true
	case CheckpointRemoteAbsent, CheckpointRemoteMalformedWithheld:
		return false
	}
	return false
}

// MalformedCommittedCheckpointRemote reports whether the checkpoint_remote in
// effect is malformed and falls back (CheckpointRemoteMalformedFallsBack).
// This is the entry status, enable and pre-push name as ignored.
func MalformedCommittedCheckpointRemote(ctx context.Context, s *settings.EntireSettings) bool {
	return ClassifyCheckpointRemote(ctx, s) == CheckpointRemoteMalformedFallsBack
}

// WithheldMalformedCheckpointRemote returns ErrCheckpointRemoteUnroutable for a
// malformed checkpoint_remote the developer wrote themselves
// (CheckpointRemoteMalformedWithheld), and nil otherwise. It does not log:
// status asks it too, so the action site (PushURL) logs.
func WithheldMalformedCheckpointRemote(ctx context.Context, s *settings.EntireSettings) error {
	if ClassifyCheckpointRemote(ctx, s) != CheckpointRemoteMalformedWithheld {
		return nil
	}
	return fmt.Errorf("%w: %s; fix or remove strategy_options.checkpoint_remote in %s",
		ErrCheckpointRemoteUnroutable, s.MalformedCheckpointRemote(), s.OwnCheckpointRemoteSource(ctx))
}

// WithheldMalformedCheckpointRemoteForPush is WithheldMalformedCheckpointRemote
// for a push to pushRemoteName, shared by PushURL and pre-push so they report
// the same outcome. A push to a raw URL or an unknown remote never carries
// checkpoints, so nothing is withheld for it: notARemote is true and withheld
// nil. As the action site, it logs a withhold.
func WithheldMalformedCheckpointRemoteForPush(ctx context.Context, s *settings.EntireSettings, pushRemoteName string) (notARemote bool, withheld error) {
	err := WithheldMalformedCheckpointRemote(ctx, s)
	if err == nil {
		return false, nil
	}
	if _, urlErr := GetPushURLs(ctx, pushRemoteName); urlErr != nil {
		logging.Debug(ctx, "checkpoint_remote not withheld: push target is not a configured remote",
			slog.String("push_remote", RedactURLOrPath(pushRemoteName)),
			// git's error quotes the raw target, which may carry credentials.
			slog.String("error", strings.ReplaceAll(urlErr.Error(), pushRemoteName, RedactURLOrPath(pushRemoteName))),
		)
		return true, nil
	}
	logging.Warn(ctx, "checkpoint-remote: malformed checkpoint_remote in a developer-owned settings file; withholding checkpoints",
		slog.String("source", s.OwnCheckpointRemoteSource(ctx)),
		slog.String("reason", s.MalformedCheckpointRemote()),
	)
	return false, err
}

// Configured reports whether a structured checkpoint_remote is configured.
func Configured(ctx context.Context) bool {
	s, err := settings.Load(ctx)
	if err != nil {
		logging.Warn(ctx, "checkpoint remote configuration unavailable; treating as not configured",
			slog.String("error", err.Error()),
		)
		return false
	}
	return s.GetCheckpointRemote() != nil
}

// GetRemoteURL returns the URL configured for the named git remote.
func GetRemoteURL(ctx context.Context, remoteName string) (string, error) {
	url, err := gitremote.GetRemoteURL(ctx, remoteName)
	if err != nil {
		return "", fmt.Errorf("get remote URL: %w", err)
	}
	return url, nil
}

// GetPushURLs returns every URL a push to remoteName delivers to, in the order
// git will use them. See gitremote.GetPushURLs for why this differs from
// GetRemoteURL.
func GetPushURLs(ctx context.Context, remoteName string) ([]string, error) {
	urls, err := gitremote.GetPushURLs(ctx, remoteName)
	if err != nil {
		return nil, fmt.Errorf("get push URLs: %w", err)
	}
	return urls, nil
}

// checkpointRemoteIsInherited reports whether the configured checkpoint_remote
// looks like it belongs to an upstream project rather than to this developer,
// along with a short reason for logging.
//
// checkpoint_remote is normally committed in .entire/settings.json, so anyone who
// forks or clones the project inherits it. Honoring it blindly would push a
// contributor's session data into the upstream project's checkpoint repo — which
// they typically cannot write to and should not be writing to. This is the check
// that guards against that (added in e8b589835 as "fork detection"). The fetch
// side applies the same check with its own identity set (origin plus the
// caller-supplied read candidate), so an inherited setting cannot select the
// repository that local checkpoint refs are populated from either.
//
// Ownership is decided from local signals only, no network:
//
//  1. A checkpoint_remote in .entire/settings.local.json is gitignored and
//     per-clone, so it cannot have been inherited — it is always ours.
//  2. Otherwise EVERY remote that identifies this repo must be owned by the
//     checkpoint repo's owner: origin (which project am I working in) and the
//     push destination (which repo am I actually writing to). A single
//     mismatch means inherited.
//
// Requiring both is what closes the "cloned the base repo, added my fork"
// topology. There are two ways to contribute to someone else's project:
//
//	fork first, clone the fork  -> origin <fork>/app          -> origin mismatches
//	clone the base, add a fork  -> origin <upstream>/app       -> origin MATCHES
//
// In the second, origin belongs to upstream rather than to us, so an
// origin-only check reads an inherited setting as ours and aims a
// contributor's transcripts at the upstream project's checkpoint repo. The push
// destination is the signal that disagrees: we are writing to <fork>/app.
//
// The cost, accepted deliberately: a repo of our own with a differently-owned
// secondary remote (a backup in another org) no longer routes checkpoints to
// our checkpoint repo on pushes to THAT remote — the two topologies are
// indistinguishable from local git config alone, since both are
// origin=<owner>/app plus a push destination owned by somebody else, and only
// the network could say which repo is ours. Pushes to the elected sync remote
// (normally origin) are unaffected, and ENT-1451's pre-push gate independently
// blocks checkpoint sync on pushes to a non-elected remote, so this costs
// nothing that the gate was not already stopping. Erring toward "not ours" is
// the safe direction: it never writes session transcripts to a repository we
// cannot confirm we own.
//
// A remote with several push URLs must have EVERY one of them owned by the
// checkpoint repo's owner. git fans out to all of them on the git-branch
// backend, so checking only the first would let a differently-owned mirror in
// second position read as ours.
//
// An identity whose owner cannot be determined (no remote at all, or a
// non-forge URL such as a bare local path or file://) counts as inherited: for
// a committed setting we cannot confirm ownership. For pushes that fallback
// matches the pre-check behavior; for fetches it is a deliberate narrowing,
// and it reaches beyond fork clones — self-hosted and on-prem setups whose
// origin is not a recognized forge URL lose the committed checkpoint_remote in
// both directions. settings.local.json is the escape hatch whenever the
// checkpoint repo is genuinely ours: owned by a different account or org, or
// behind an origin whose owner cannot be read at all.
// OwnershipVerdict separates the two ways a configured checkpoint_remote can be
// refused, because they deserve different treatment and the difference is not
// recoverable from the reason string.
//
// OwnershipDisproved means a remote named an owner and it was somebody else:
// positive evidence the store is not this developer's. Nothing should offer to
// adopt it.
//
// OwnershipUnprovable means no remote could establish an owner at all — a repo
// with no remotes, or a URL with no readable owner segment, which is ordinary
// on self-hosted git (git@host:repo.git, https://host/repo.git, a filesystem
// path). Refusing is still right non-interactively, since absence of evidence
// is not proof the store is ours. But a human at `entire enable` can settle in
// one answer what local git config cannot.
type OwnershipVerdict int

const (
	// OwnershipOurs: the store is not refused.
	OwnershipOurs OwnershipVerdict = iota
	// OwnershipUnprovable: ownership could not be established either way.
	OwnershipUnprovable
	// OwnershipDisproved: a remote's owner is demonstrably someone else.
	OwnershipDisproved
)

// Refused reports whether this verdict withholds the configured store.
func (v OwnershipVerdict) Refused() bool { return v != OwnershipOurs }

func checkpointRemoteIsInherited(ctx context.Context, s *settings.EntireSettings, config *settings.CheckpointRemoteConfig, originURL string, pushRemoteURLs []string) (OwnershipVerdict, string) {
	checkpointOwner := config.Owner()
	if checkpointOwner == "" {
		// No owner to compare. GetCheckpointRemote already rejects such a repo
		// field ("/attacker/loot"), so this is defense in depth: a value with
		// no owner proves nothing about who owns the store, and passing it
		// would let a committed setting skip the check entirely.
		return OwnershipUnprovable, "checkpoint_remote repo has no owner"
	}
	if settings.CheckpointRemoteIsLocalOnly(ctx) {
		return OwnershipOurs, ""
	}
	// The user settings file answers the same ownership question and needs no
	// probe to do it: a repository cannot deliver content to ~/.config, so the
	// destination found there is the developer's by construction. Only that
	// destination: one a later layer overrides it with is still checked below.
	if s.UserTierSuppliesCheckpointRemote(config) {
		return OwnershipOurs, ""
	}

	// Both identities when both exist. A repo with no origin has exactly one
	// identity — its push remote — and must not lose its configured checkpoint
	// remote just because nothing is named "origin".
	identities := make([]struct{ url, source string }, 0, 1+len(pushRemoteURLs))
	if originURL != "" {
		identities = append(identities, struct{ url, source string }{originURL, "origin"})
	}
	for _, pushRemoteURL := range pushRemoteURLs {
		if pushRemoteURL != "" && pushRemoteURL != originURL {
			identities = append(identities, struct{ url, source string }{pushRemoteURL, "push remote"})
		}
	}
	if len(identities) == 0 {
		return OwnershipUnprovable, "no remote to establish ownership"
	}

	// Every identity votes before deciding: an unreadable owner must not hide a
	// later remote that disproves ownership, because only Unprovable is offered
	// for adoption.
	unprovable := ""
	for _, id := range identities {
		info, err := ParseURL(id.url)
		if err != nil || info.Owner == "" {
			if unprovable == "" {
				unprovable = id.source + " URL owner could not be determined"
			}
			continue
		}
		if reason, cross := crossProviderIdentity(info, id.source, config.Provider); cross {
			if unprovable == "" {
				unprovable = reason
			}
			continue
		}
		if !strings.EqualFold(info.Owner, checkpointOwner) {
			return OwnershipDisproved, fmt.Sprintf("%s owner %q differs from checkpoint owner %q", id.source, info.Owner, checkpointOwner)
		}
	}
	if unprovable != "" {
		return OwnershipUnprovable, unprovable
	}
	return OwnershipOurs, ""
}

// identityForgeHost is the host whose namespace an ownership identity speaks
// for. For a direct remote that is its own host. For an entire:// remote it is
// the forge behind the mirror (the gh in entire://cluster/gh/owner/repo maps
// to github.com): Host there is the Entire cluster, which no provider owns, so
// checking it would let a same-named owner on one forge vouch for a store on
// another. known is false for an entire:// remote whose forge maps to no host;
// such an identity proves nothing about any provider's namespace.
func identityForgeHost(info *Info) (host string, known bool) {
	if info.Protocol != ProtocolEntire {
		return info.Host, true
	}
	return info.UpstreamHost()
}

// InheritedCheckpointRemote reports whether the configured checkpoint_remote
// is being ignored as inherited, with the checkpoint repo slug and the
// ownership reason, so interactive surfaces (`entire status`) can say WHY
// checkpoint traffic is not using it. Without this, the rejection lives only
// in a Warn log and a user experiences it as checkpoints silently vanishing
// in both directions. s is the caller's already-loaded settings.
//
// The identity set mirrors PushURL's: origin plus every push URL of
// pushRemoteName (skipped when empty). The fetch side votes with its read
// candidate instead, so in the topology where only the push destination
// mismatches (cloned the base, added a fork) this verdict can say "not in
// use" while a lead-less fetch still resolves the checkpoint remote — an
// accepted divergence of the same class computeCheckpointSyncInfo already
// documents. Reads local git config only, no network. Reports inherited=false
// when no checkpoint_remote is configured — status must not invent a warning
// it cannot substantiate.
func InheritedCheckpointRemote(ctx context.Context, s *settings.EntireSettings, pushRemoteName string) (repo, reason string, inherited bool) {
	if s == nil {
		return "", "", false
	}
	config := s.GetCheckpointRemote()
	if config == nil {
		return "", "", false
	}
	verdict, reason := InheritedCheckpointRemoteVerdict(ctx, s, pushRemoteName)
	return config.Repo, reason, verdict.Refused()
}

// InheritedCheckpointRemoteVerdict is InheritedCheckpointRemote with the reason
// KIND as well as its text, for the one caller that must tell the two apart:
// `entire enable` offers to adopt a store whose ownership is merely unprovable,
// and must never offer one a remote has demonstrably disowned. Reads local git
// config only, no network. Returns OwnershipOurs when no checkpoint_remote is
// configured.
func InheritedCheckpointRemoteVerdict(ctx context.Context, s *settings.EntireSettings, pushRemoteName string) (OwnershipVerdict, string) {
	if s == nil {
		return OwnershipOurs, ""
	}
	config := s.GetCheckpointRemote()
	if config == nil {
		return OwnershipOurs, ""
	}
	originURL := ""
	if url, urlErr := GetRemoteURL(ctx, originRemote); urlErr == nil {
		originURL = url
	}
	var pushURLs []string
	if pushRemoteName != "" {
		if urls, urlsErr := GetPushURLs(ctx, pushRemoteName); urlsErr == nil {
			pushURLs = urls
		}
	}
	return checkpointRemoteIsInherited(ctx, s, config, originURL, pushURLs)
}

// voteEnv is the child environment BOTH halves of an ownership vote must use,
// in one place because they have diverged twice.
//
// Filtered when opt names a directory: cmd.Dir must decide there, and git's
// repo-selector variables would outrank it. Ambient when it does not: nothing
// else names a repository then, so stripping GIT_DIR would silently retarget
// the child at the process working directory — inside a hook, a different
// repository than the other half resolves in. Filtering unconditionally fixes
// the first case and breaks the second, which is how the halves diverged the
// second time.
func voteEnv(opt FetchURLOptions) []string {
	if opt.WorktreeRoot == "" {
		return nil
	}
	return gitrepo.EnvWithoutRepoOverrides()
}

// getRemoteURLInDirForVote is gitremote.GetRemoteURLInDir under voteEnv, the
// origin half. Plain gitremote.GetRemoteURLInDir is left alone: its callers are
// user-invoked commands acting on the current directory, where a GIT_DIR the
// user exported is an instruction rather than contamination.
func getRemoteURLInDirForVote(ctx context.Context, opt FetchURLOptions, remoteName string) (string, error) {
	url, err := gitremote.GetRemoteURLInDirEnv(ctx, opt.WorktreeRoot, voteEnv(opt), remoteName)
	if err != nil {
		return "", fmt.Errorf("get remote URL: %w", err)
	}
	return url, nil
}

// ParseURL parses a git remote URL (SSH SCP-style or HTTPS) into its components.
func ParseURL(rawURL string) (*Info, error) {
	info, err := gitremote.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	return info, nil
}

// isDirectGitTransport reports whether the protocol talks to the git host
// directly over ssh/https (where the host is a usable HTTPS host for token
// auth), as opposed to a remote helper scheme like entire:// or a local
// file://.
func isDirectGitTransport(protocol string) bool {
	return protocol == ProtocolSSH || protocol == ProtocolHTTPS
}

// isTokenRewritableTransport reports whether an origin on this protocol may be
// rewritten into a token-bearing HTTPS URL. It is an allow-list because the
// returned URL is one a checkpoint token gets attached to: an unrecognized
// scheme must fail closed rather than inherit the rewrite.
//
// Every admitted scheme names the git host itself, so "https://<same host>" is
// the same repository reached over a transport the token can authenticate —
// the upgrade this function exists to perform. It is wider than
// isDirectGitTransport, which answers whether a remote is usable as configured
// and so excludes the two schemes that have to be upgraded first: http:// and
// git:// carry no credential of their own, and rewriting them moves the token
// onto HTTPS instead of that host's cleartext port.
//
// These are transports, not spellings. git's git+ssh:// and ssh+git:// arrive
// as ProtocolSSH (gitremote.normalizeProtocol) and so need no case of their
// own; a case here would admit them while every call site that switches on
// ProtocolSSH stayed blind to them.
//
// entire:// and file:// are the exclusions that matter. An entire:// host is an
// Entire cluster rather than a git endpoint, so the rewrite invents an HTTPS
// git URL on a host that serves none and sends the token there; file:// names
// no host at all.
func isTokenRewritableTransport(protocol string) bool {
	return gitremote.NamesGitHost(protocol)
}

func deriveCheckpointURLFromInfo(info *Info, config *settings.CheckpointRemoteConfig) (string, error) {
	if isEntireProvider(config.Provider) {
		// Entire repositories are reachable only through git-remote-entire;
		// the checkpoint repository is on the Entire-native remote's cluster.
		if !isNativeIdentity(info) || info.Host == "" {
			return "", errors.New("an entire checkpoint_remote needs an Entire-native remote (entire://<cluster>/et/<project>/<repo>)")
		}
		if !validEntireStoreRepo(config.Repo) {
			// git-remote-entire sends the path verbatim: a dot segment or an
			// extra name could reach another project's repository than the
			// one the ownership vote compared.
			return "", fmt.Errorf("entire checkpoint_remote repo %q is not <project>/<repo>", config.Repo)
		}
		return fmt.Sprintf("entire://%s/%s/%s", info.HostPort(), gitremote.ForgeNative, config.Repo), nil
	}
	if info.Protocol == ProtocolSSH || info.Protocol == ProtocolHTTPS {
		if err := checkPublicForgeMatchesProvider(info.Host, config.Provider); err != nil {
			return "", err
		}
	}
	switch info.Protocol {
	case ProtocolSSH:
		// SCP-style (git@host:repo) doesn't support ports. When a non-default
		// port is set (e.g., from ssh://git@host:2222/...), use the ssh:// URL form.
		if info.Port != "" {
			return fmt.Sprintf("ssh://git@%s/%s.git", info.HostPort(), config.Repo), nil
		}
		return fmt.Sprintf("git@%s:%s.git", info.Host, config.Repo), nil
	case ProtocolHTTPS:
		return fmt.Sprintf("https://%s/%s.git", info.HostPort(), config.Repo), nil
	case ProtocolEntire:
		// entire:// push-through mirrors are cluster-scoped: keep the cluster
		// host and forge segment, swap in the checkpoint repo. Only derivable
		// when the forge maps back to the configured provider's host, so a
		// github checkpoint_remote never routes through another forge's mirror.
		host, ok := providerHost(config.Provider)
		if !ok || !strings.EqualFold(info.CanonicalHost(), host) {
			return "", fmt.Errorf("entire:// remote forge %q does not match checkpoint provider %q", info.Forge, config.Provider)
		}
		return fmt.Sprintf("entire://%s/%s/%s", info.HostPort(), info.Forge, config.Repo), nil
	default:
		return "", fmt.Errorf("unsupported protocol %q in remote URL", info.Protocol)
	}
}

// checkpointPublicForgeProviders maps the public forge hosts providerHost knows
// back to their provider. Only these hosts are known to belong to one provider;
// any other host (GitHub Enterprise, self-managed GitLab) is the user's own
// installation and is trusted to serve the configured provider.
var checkpointPublicForgeProviders = map[string]string{
	"github.com": ProviderGitHub,
	"gitlab.com": ProviderGitLab,
}

// checkPublicForgeMatchesProvider refuses to derive a checkpoint URL on a
// public forge that belongs to a different provider than the configured one.
// SSH/HTTPS derivation keeps the remote's host so enterprise installations stay
// on their own host, but on a public forge that host is a statement about the
// provider: a gitlab checkpoint_remote derived from a github.com origin would
// send checkpoints, and with ENTIRE_CHECKPOINT_TOKEN set a GitLab token, to
// github.com. The error sends every caller to resolveProviderCheckpointURL,
// which builds the URL on the configured provider's own host — the same
// fallback the entire:// branch takes for a forge mismatch.
func checkPublicForgeMatchesProvider(host, provider string) error {
	forgeProvider, public := checkpointPublicForgeProviders[strings.ToLower(host)]
	if !public {
		return nil
	}
	if configured := strings.ToLower(strings.TrimSpace(provider)); configured != forgeProvider {
		return fmt.Errorf("remote host %q is %s, not checkpoint provider %q", host, forgeProvider, configured)
	}
	return nil
}

// resolveProviderCheckpointURL builds the checkpoint URL for the configured
// provider, choosing the transport from what's already configured for that
// endpoint. It is the fallback used when the push/origin remote's protocol can't
// be mapped to a git transport (e.g. entire://, file://): the configured
// checkpoint_remote names a concrete provider, so checkpoints go there rather
// than being misrouted to the origin remote.
//
// Transport precedence:
//  1. ENTIRE_CHECKPOINT_TOKEN set -> HTTPS on the provider host (the token is
//     the credential).
//  2. An existing remote already targets the provider host -> reuse its scheme,
//     so checkpoints use the same auth the user already has for that endpoint.
//  3. Otherwise SSH on the provider host.
//
// Returns ok=false when no transport can be determined (unknown provider with no
// usable signal), in which case the caller falls back to the origin remote.
func resolveProviderCheckpointURL(ctx context.Context, config *settings.CheckpointRemoteConfig, dir string) (string, bool) {
	repo, err := openRepoAt(ctx, dir)
	if err != nil {
		repo = nil // Fall back to env/provider-only signals.
	}

	info, ok := pickProviderTransport(repo, config)
	if !ok {
		return "", false
	}
	url, err := deriveCheckpointURLFromInfo(info, config)
	if err != nil {
		return "", false
	}
	return url, true
}

// pickProviderTransport returns the protocol/host/port to use when deriving a
// checkpoint URL, following the precedence documented on
// resolveProviderCheckpointURL.
func pickProviderTransport(repo *git.Repository, config *settings.CheckpointRemoteConfig) (*Info, bool) {
	host, hostOK := providerHost(config.Provider)

	// 1. Explicit token -> HTTPS on the provider host.
	if hostOK && strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar)) != "" {
		return &Info{Protocol: ProtocolHTTPS, Host: host}, true
	}

	// 2. An existing remote already targeting the provider host -> reuse scheme.
	if hostOK && repo != nil {
		if info, ok := findRemoteInfoForHost(repo, host); ok {
			return &Info{Protocol: info.Protocol, Host: info.Host, Port: info.Port}, true
		}
	}

	// 3. Default to SSH on the provider host.
	if hostOK {
		return &Info{Protocol: ProtocolSSH, Host: host}, true
	}

	return nil, false
}

// openRepoAt opens the git repository at dir (current directory when dir is
// empty). It routes through gitrepo, the single reftable-aware opener, so a
// reftable repository is opened via the git-CLI storer rather than rejected by
// go-git's extension check. gitrepo.OpenCurrent resolves the worktree root from
// the current directory (the walk-up equivalent of the previous DetectDotGit
// open) when no explicit root is given.
func openRepoAt(ctx context.Context, dir string) (*git.Repository, error) {
	if dir == "" {
		repo, err := gitrepo.OpenCurrent(ctx)
		if err != nil {
			return nil, fmt.Errorf("open git repository: %w", err)
		}
		return repo, nil
	}
	repo, err := gitrepo.OpenPath(dir)
	if err != nil {
		return nil, fmt.Errorf("open git repository: %w", err)
	}
	return repo, nil
}

// findRemoteInfoForHost returns the parsed Info of the first configured git
// remote (in deterministic name order) whose host matches host and whose
// protocol is a usable git transport (ssh/https). entire:// and other
// non-transport remotes are ignored.
func findRemoteInfoForHost(repo *git.Repository, host string) (*Info, bool) {
	cfg, err := repo.Config()
	if err != nil {
		return nil, false
	}
	names := make([]string, 0, len(cfg.Remotes))
	for name := range cfg.Remotes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, rawURL := range cfg.Remotes[name].URLs {
			info, err := gitremote.ParseURL(rawURL)
			if err != nil {
				continue
			}
			if strings.EqualFold(info.Host, host) && isDirectGitTransport(info.Protocol) {
				return info, true
			}
		}
	}
	return nil, false
}

func deriveTokenOriginURL(originURL string) (string, bool) {
	info, err := gitremote.ParseURL(originURL)
	if err != nil {
		return "", false
	}
	// The guard lives here rather than at the call sites because most callers
	// gate only on the token being set. resolveTargetForTokenAuth checks the
	// protocol before calling and stays correct with the check duplicated.
	// See COR-1892 for the analysis.
	if !isTokenRewritableTransport(info.Protocol) {
		return "", false
	}
	if info.Host == "" || info.Owner == "" || info.Repo == "" {
		return "", false
	}
	// Keep the port only when the source was already HTTPS. SSH ports
	// (e.g., :2222) don't map to HTTPS ports on the same host.
	hostPort := info.Host
	if info.Protocol == ProtocolHTTPS {
		hostPort = info.HostPort()
	}
	return fmt.Sprintf("https://%s/%s/%s.git", hostPort, info.Owner, info.Repo), true
}

// ProviderGitHub and ProviderGitLab are the checkpoint_remote provider values
// this package resolves (providerHost) and offers claim commands for.
const (
	ProviderGitHub = "github"
	ProviderGitLab = "gitlab"
	// ProviderEntire is an Entire-native repository (entire://<cluster>/et/
	// <project>/<repo>), supported only for an Entire-native origin.
	ProviderEntire = "entire"
)

// crossProviderIdentity reports an identity whose owner name cannot vouch for
// a store of the configured provider, with the reason.
//
// An owner name means nothing across forges: "alice" on github.com and
// "alice" on gitlab.com are unrelated accounts, and since the checkpoint URL
// is built on the CONFIGURED provider's host, a matching name here would
// vouch for a namespace this identity says nothing about. Only public forges
// are known to belong to one provider; an enterprise or self-managed host is
// the user's own installation and is trusted to serve whatever provider they
// configured. An entire:// mirror speaks for the forge behind it
// (identityForgeHost), and for none when that forge maps to no host. An
// Entire checkpoint repository's project is vouched for only
// by an Entire-native identity: a matching owner name on another forge,
// GitHub included, does not prove the same owner.
func crossProviderIdentity(info *Info, source, provider string) (string, bool) {
	if isEntireProvider(provider) {
		if isNativeIdentity(info) {
			return "", false
		}
		return source + " is not an Entire repository, so it cannot establish ownership of an Entire project", true
	}
	host, known := identityForgeHost(info)
	if !known {
		return fmt.Sprintf("%s is an entire:// mirror of forge %q, which names no known host", source, info.Forge), true
	}
	if forge, ok := checkpointPublicForgeProviders[strings.ToLower(host)]; ok &&
		!strings.EqualFold(forge, strings.TrimSpace(provider)) {
		return fmt.Sprintf("%s is on %s, which cannot establish ownership of a %q store", source, host, provider), true
	}
	return "", false
}

// forgeTokenApplies reports whether ENTIRE_CHECKPOINT_TOKEN (an HTTPS
// credential for a forge) is used for this checkpoint_remote. An Entire
// checkpoint repository authenticates through git-remote-entire instead.
func forgeTokenApplies(withToken bool, config *settings.CheckpointRemoteConfig) bool {
	return withToken && !isEntireProvider(config.Provider)
}

// entireStoreWithheld returns why an Entire checkpoint repository is withheld
// for this origin, wrapped in ErrCheckpointRemoteUnroutable; nil for other
// providers and an Entire-native origin.
// ErrEntireStoreNeedsGitRefs is why an Entire checkpoint repository is
// withheld on the git-branch backend: it takes only refs/entire/checkpoints/*
// refs, never the entire/checkpoints/v1 branch.
var ErrEntireStoreNeedsGitRefs = errors.New("an Entire checkpoint repository takes only the git-refs checkpoint backend")

// EntireStoreNeedsGitRefsError is the withheld error for an Entire checkpoint
// repository on the git-branch backend, wrapped in
// ErrCheckpointRemoteUnroutable, with the way out: convert existing
// checkpoints while git-branch is still primary, then switch.
func EntireStoreNeedsGitRefsError(repo string) error {
	return fmt.Errorf("%w: %s/%s: %w, not the entire/checkpoints/v1 branch this repository uses; run `entire doctor migrate-checkpoints` to convert existing checkpoints first (it converts them only while git-branch is the primary backend), then `entire configure --checkpoint-backend %s`",
		ErrCheckpointRemoteUnroutable, gitremote.ForgeNative, repo, ErrEntireStoreNeedsGitRefs, checkpoint.BackendTypeGitRefs)
}

// primaryBackendIsGitRefs reports whether git-refs is the primary checkpoint
// backend in effect. An unreadable checkpoints config is not git-refs, as
// pre-push reads it; that error surfaces when checkpoints are opened.
func primaryBackendIsGitRefs(ctx context.Context) bool {
	cfg, err := settings.LoadCheckpointsConfig(ctx)
	return err == nil && checkpoint.PrimaryIsRefs(cfg)
}

func entireStoreWithheld(config *settings.CheckpointRemoteConfig, originURL string) error {
	if !isEntireProvider(config.Provider) {
		return nil
	}
	if err := entireStoreOriginError(originURL); err != nil {
		return fmt.Errorf("%w: %w", ErrCheckpointRemoteUnroutable, err)
	}
	return nil
}

// entireStorePushURL is PushURL's answer for an Entire checkpoint repository
// once origin is known to be Entire-native and the ownership vote passed: the
// repository on origin's cluster, withheld unless git-refs is the primary
// backend (EntireStoreNeedsGitRefsError). Deciding that here, not only in
// pre-push, gives pre-push, `entire status` and `entire enable` one answer.
func entireStorePushURL(ctx context.Context, originURL string, config *settings.CheckpointRemoteConfig) (string, bool, error) {
	if !primaryBackendIsGitRefs(ctx) {
		return "", true, EntireStoreNeedsGitRefsError(config.Repo)
	}
	originInfo, err := ParseURL(originURL)
	if err != nil {
		return "", true, fmt.Errorf("%w: %w", ErrCheckpointRemoteUnroutable, err)
	}
	storeURL, err := deriveCheckpointURLFromInfo(originInfo, config)
	if err != nil {
		return "", true, fmt.Errorf("%w: %w", ErrCheckpointRemoteUnroutable, err)
	}
	return storeURL, true, nil
}

// validEntireStoreRepo reports whether repo is exactly <project>/<repo> with
// names git-remote-entire cannot read as another path: two segments of
// [A-Za-z0-9._-], neither a dot segment nor containing "..".
func validEntireStoreRepo(repo string) bool {
	if !claimRepoPattern.MatchString(repo) {
		return false
	}
	for _, name := range strings.Split(repo, "/") {
		if name == "." || strings.Contains(name, "..") {
			return false
		}
	}
	return true
}

// isEntireProvider reports whether provider names an Entire checkpoint
// repository.
func isEntireProvider(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), ProviderEntire)
}

// IsNativeURL reports whether url addresses an Entire-native repository
// (entire://<cluster>/et/<project>/<repo>).
func IsNativeURL(url string) bool {
	info, err := ParseURL(url)
	return err == nil && isNativeIdentity(info)
}

// isNativeIdentity reports whether info names an Entire-native repository.
func isNativeIdentity(info *Info) bool {
	return info.Protocol == ProtocolEntire && info.Forge == gitremote.ForgeNative
}

// ErrEntireStoreNeedsNativeOrigin is why an entire checkpoint_remote is
// refused or withheld: for now it is supported only when the code repository
// is itself Entire-native. An owner name matched across forges does not prove
// the same owner, so entire-api does not link a GitHub code repository to an
// Entire checkpoint repository either.
var ErrEntireStoreNeedsNativeOrigin = errors.New("an entire checkpoint_remote is supported only for Entire-native code repositories for now")

// EntireStoreOriginError returns nil when origin is an Entire-native
// repository and an error wrapping ErrEntireStoreNeedsNativeOrigin otherwise.
// It never includes origin's URL, which can carry credentials.
func EntireStoreOriginError(ctx context.Context) error {
	originURL, err := GetRemoteURL(ctx, originRemote)
	if err != nil {
		originURL = ""
	}
	return entireStoreOriginError(originURL)
}

func entireStoreOriginError(originURL string) error {
	if originURL == "" {
		return fmt.Errorf("%w, and this repository has no origin", ErrEntireStoreNeedsNativeOrigin)
	}
	if info, err := ParseURL(originURL); err == nil && isNativeIdentity(info) {
		return nil
	}
	return fmt.Errorf("%w, and origin is not an Entire repository (entire://<cluster>/et/<project>/<repo>)", ErrEntireStoreNeedsNativeOrigin)
}

func providerHost(provider string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderGitHub:
		return "github.com", true
	case ProviderGitLab:
		return "gitlab.com", true
	default:
		return "", false
	}
}

// RedactURL removes credentials and query parameters from a URL for safe logging.
func RedactURL(rawURL string) string {
	return gitremote.RedactURL(rawURL)
}

// RedactURLOrPath is RedactURL for values that may be a remote name or a local
// path rather than a URL. See gitremote.RedactURLOrPath.
func RedactURLOrPath(target string) string {
	return gitremote.RedactURLOrPath(target)
}

func logFallback(ctx context.Context, operation, fallbackURL, reason string, err error, attrs ...any) {
	logAttrs := []any{
		slog.String("operation", operation),
		slog.String("fallback_url", RedactURL(fallbackURL)),
		slog.String("reason", reason),
		slog.String("error", err.Error()),
	}
	logAttrs = append(logAttrs, attrs...)
	logging.Warn(ctx, "checkpoint remote URL resolution fell back to alternate remote URL", logAttrs...)
}

func resolvePushFallbackURL(ctx context.Context, pushRemoteName, originURL string) (string, error) {
	if originURL != "" {
		if strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar)) != "" {
			if tokenURL, ok := deriveTokenOriginURL(originURL); ok {
				return tokenURL, nil
			}
		}
		return originURL, nil
	}
	if pushRemoteName == "" {
		return "", fmt.Errorf("no push remote specified and remote %q not found", originRemote)
	}
	if pushRemoteName == originRemote {
		return "", fmt.Errorf("remote %q not found", originRemote)
	}
	pushURL, err := GetRemoteURL(ctx, pushRemoteName)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(os.Getenv(CheckpointTokenEnvVar)) != "" {
		if tokenURL, ok := deriveTokenOriginURL(pushURL); ok {
			return tokenURL, nil
		}
	}
	return pushURL, nil
}
