// Package settings provides configuration loading for Entire.
// This package is separate from cli to allow strategy package to import it
// without creating an import cycle (cli imports strategy).
package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/gitdir"
	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings/usersettings"
	"github.com/entireio/cli/redact"
)

const (
	// EntireSettingsFile is the path to the Entire settings file
	EntireSettingsFile = ".entire/settings.json"
	// EntireSettingsLocalFile is the path to the local settings override file (not committed)
	EntireSettingsLocalFile = ".entire/settings.local.json"

	// SettingsName and SettingsLocalName name the same two files relative to
	// the .entire root, which is the coordinate every read and write of them
	// uses. The repo-relative spellings above stay for display, git paths, and
	// tracked-file checks.
	SettingsName      = "settings.json"
	SettingsLocalName = "settings.local.json"
	// ClonePreferencesFile is the path inside the git common dir for clone-local preferences.
	ClonePreferencesFile = "entire/preferences.json"
)

type worktreeRootContextKey struct{}

// WithWorktreeRoot returns a context that makes settings.Load resolve project
// and clone-local settings relative to worktreeRoot instead of the process cwd.
func WithWorktreeRoot(ctx context.Context, worktreeRoot string) context.Context {
	if worktreeRoot == "" {
		return ctx
	}
	return context.WithValue(ctx, worktreeRootContextKey{}, filepath.Clean(worktreeRoot))
}

// WorktreeRoot returns the explicit worktree root carried by ctx. Consumers
// that combine settings resolution with repo-local git commands use this to
// keep both operations scoped to the same repository.
func WorktreeRoot(ctx context.Context) (string, bool) {
	return worktreeRootFromContext(ctx)
}

func worktreeRootFromContext(ctx context.Context) (string, bool) {
	root, ok := ctx.Value(worktreeRootContextKey{}).(string)
	return root, ok && root != ""
}

// Commit linking mode constants.
const (
	// CommitLinkingAlways auto-links commits to sessions without prompting.
	CommitLinkingAlways = "always"
	// CommitLinkingPrompt prompts the user on each commit (default for existing users).
	CommitLinkingPrompt = "prompt"
)

// EntireSettings represents the .entire/settings.json configuration
type EntireSettings struct {
	// localLayerRejection records why .entire/settings.local.json was ignored.
	// Unexported so it never serializes. Surfaced via LocalLayerRejection.
	localLayerRejection string

	// symlinkedAgentDirsRejection records why some or all of
	// allow_symlinked_agent_dirs was dropped.
	symlinkedAgentDirsRejection string

	// externalAgentsRejection records why an external_agents grant was
	// dropped by the trust gate, for the consumer to report. Unexported so it
	// never serializes — a rejected grant must not be written back to disk as
	// if the user had turned it off. See enforceExternalAgentsTrust.
	externalAgentsRejection string

	// agentPromptRejections records agent instruction fields dropped by the
	// trust gate, for the consumers to report. Unexported so they never
	// serialize — a rejected instruction must not be written back to disk as
	// if the user had removed it. See enforceAgentPromptTrust.
	agentPromptRejections []AgentPromptRejection

	// userPromptOwnership records which agent instruction fields the user
	// settings file supplied, so enforceAgentPromptTrust can recognise them.
	// That file cannot be written by a repository, so it is a trusted source
	// exactly as clone preferences are — but the gate only knew about two
	// layers, and an unrecognised source is dropped.
	userPromptOwnership userPromptOwnership

	// userCheckpointRemote is the checkpoint_remote this repository's `repos`
	// entry in the user settings file supplied, or nil. Recorded so the
	// ownership check can recognise it without re-reading that file. See
	// UserTierSuppliesCheckpointRemote.
	userCheckpointRemote *CheckpointRemoteConfig

	// userLayerRejections records preference blocks (or this repository's
	// repos entries) dropped from the user settings file, one human-readable
	// line each. Unexported for the same reason as its siblings: a block that
	// was ignored must not be written back as if the user had removed it.
	// Surfaced via UserLayerRejections.
	userLayerRejections []string

	// enabledOnlyByGlobal and committedKeysIgnoredForGlobalEnable record that
	// this repository is on only through `global_enable`, and which committed
	// keys were set aside because of it. Unexported so they never serialize.
	// See EnabledOnlyByGlobal.
	enabledOnlyByGlobal                 bool
	unclaimedByDeveloper                bool
	committedKeysIgnoredForGlobalEnable []string
	// notRecordedReason is why the developer's own settings leave this
	// repository unrecorded (their org rule, or a `repos` entry or folder
	// rule with enabled:false). See NotRecordedReason.
	notRecordedReason string
	// repoRule is how the developer's own settings decide this repository.
	// See RepoRule.
	repoRule RepoRule
	// sessionIntentOff and sessionIntentBy are the session intent answer
	// across every layer, and the layer that decided it. See
	// resolveSessionIntent.
	sessionIntentOff bool
	sessionIntentBy  string
	// overlapCheckOn and overlapCheckBy are the overlap check answer and the
	// layer that decided it. See resolveOverlapCheck.
	overlapCheckOn bool
	overlapCheckBy string
	// overlapCheckMaxSessions is the resolved overlap_check_max_sessions;
	// see resolveOverlapCheckMaxSessions. Zero outside a merged load.
	overlapCheckMaxSessions int

	// Enabled indicates whether Entire is active. When false, CLI commands
	// show a disabled message and hooks exit silently. Defaults to true.
	Enabled bool `json:"enabled"`

	// Deprecated: no longer used, and deliberately not read anywhere — not even
	// merged from an override (see mergeScalarFields). Kept so the strict loader
	// (DisallowUnknownFields) still accepts a "local_dev" key in settings files
	// written before it was removed.
	//
	// It let a tracked settings file decide that hooks run repo content; see
	// agent.LegacyLocalDevHookScript for the full rationale. Do not reintroduce a
	// setting that influences hook command generation.
	LocalDev bool `json:"local_dev,omitempty"`

	// LogLevel sets the logging verbosity (debug, info, warn, error).
	// Can be overridden by ENTIRE_LOG_LEVEL environment variable.
	// Defaults to "info".
	LogLevel string `json:"log_level,omitempty"`

	// StrategyOptions contains strategy-specific configuration
	StrategyOptions map[string]any `json:"strategy_options,omitempty"`

	// AbsoluteGitHookPath embeds the full binary path in git hooks instead of
	// bare "entire". This is needed for GUI git clients (Xcode, Tower, etc.)
	// that don't source shell profiles and can't find "entire" on PATH.
	AbsoluteGitHookPath bool `json:"absolute_git_hook_path,omitempty"`

	// Telemetry controls anonymous usage analytics.
	// nil = not asked yet (show prompt), true = opted in, false = opted out
	Telemetry *bool `json:"telemetry,omitempty"`

	// Redaction configures PII redaction behavior for transcripts and metadata.
	Redaction *RedactionSettings `json:"redaction,omitempty"`

	// ReviewProfiles maps profile names (e.g. "general", "security") to
	// named review setups. `entire review` runs one profile: its canonical task
	// is fanned out to the configured agents, then an optional master agent
	// consolidates the worker reports.
	ReviewProfiles map[string]ReviewProfileConfig `json:"review_profiles,omitempty"`

	// ReviewDefaultProfile is the profile used by `entire review` when no
	// profile is supplied. If empty, `general` is used when present, otherwise
	// the single configured profile is used.
	ReviewDefaultProfile string `json:"review_default_profile,omitempty"`

	// Deprecated: legacy pre-profile review settings. Kept so old config files
	// still parse. `entire review` reads this only as a compatibility fallback
	// when no review_profiles are configured, exposing it as the general profile.
	Review map[string]ReviewConfig `json:"review,omitempty"`

	// ReviewFixAgent is a legacy saved fix-agent preference. The `entire review
	// --fix` flow has been removed; this field is retained only so older
	// settings/preferences files still parse. It is no longer read by
	// `entire review`.
	ReviewFixAgent string `json:"review_fix_agent,omitempty"`

	// Deprecated: `entire investigate` moved to the entire-investigate plugin,
	// which owns its configuration in .entire/investigate.local.json. This
	// field is no longer read by anything.
	//
	// It is kept, and kept as a raw message, so the strict loader
	// (DisallowUnknownFields) still accepts an "investigate" key left behind in
	// an existing settings file. Dropping it outright would make settings
	// unloadable — and so the whole CLI unusable — in every repository that
	// still has one. Same reasoning as LocalDev above. Do not reintroduce a
	// typed struct here: the plugin parses its own file.
	//
	// Any well-formed JSON value is accepted and none of it is interpreted.
	// That is the whole contract — the shape of an old investigate block is
	// not this CLI's business any more, and validating it would re-couple the
	// two. Well-formed is not a promise this field makes, it is one the
	// decoder has already kept: a json.RawMessage is only ever populated by a
	// decoder that scanned the value to find its end, so malformed content
	// fails the surrounding settings parse long before it reaches here.
	Investigate json.RawMessage `json:"investigate,omitempty"`

	// CommitLinking controls how commits are linked to agent sessions.
	// "always" = auto-link without prompting, "prompt" = ask on each commit.
	// Defaults to "prompt" (preserves existing user behavior).
	CommitLinking string `json:"commit_linking,omitempty"`

	// ExternalAgents enables discovery and registration of external agent
	// plugins (entire-agent-* binaries on $PATH). Defaults to false.
	//
	// Discovery executes what it finds, so Load() honors a true value only
	// when it is developer-owned — set in an untracked
	// .entire/settings.local.json — and resets it to false otherwise. See
	// enforceExternalAgentsTrust. Readers that obtain settings by any route
	// other than Load() (LoadFromFile, LoadFromBytes) get the ungated value
	// and must not scan $PATH on it.
	ExternalAgents bool `json:"external_agents,omitempty"`

	// RecordGrokBot lets the Grok Bot app link its commits to the chat messages
	// behind them. Load() honors it only from an untracked
	// .entire/settings.local.json. See enforceRecordGrokBotTrust.
	RecordGrokBot bool `json:"record_grok_bot,omitempty"`

	// AllowSymlinkedAgentDirs lists worktree-relative agent config directories
	// (".claude", ".codex/…") whose symlinks Entire may follow instead of
	// refusing. Defaults to empty, which is the strict behaviour.
	//
	// A list rather than a boolean, on purpose: a flag would disable the whole
	// class, where naming a path is the user saying which arrangement is theirs.
	// Entries are checked against the directories actually derivable from the
	// agents' hook-config paths, so `.entire` and `.git/hooks` cannot be
	// spelled here at all.
	//
	// Following a link means writing where it points, so Load() honors this only
	// from an untracked .entire/settings.local.json, the same gate as
	// ExternalAgents. See enforceSymlinkedAgentDirsTrust and
	// agent.SetVouchedSymlinkedDirs.
	AllowSymlinkedAgentDirs []string `json:"allow_symlinked_agent_dirs,omitempty"`

	// SummaryGeneration stores provider preferences for explain --generate.
	// This is separate from strategy_options.summarize, which controls
	// checkpoint auto-summarize behavior.
	SummaryGeneration *SummaryGenerationSettings `json:"summary_generation,omitempty"`

	// Vercel indicates that the repository uses Vercel and the metadata branch
	// should include a vercel.json that disables deployments for Entire branches.
	Vercel bool `json:"vercel,omitempty"`

	// DisableSessionIntent stops agent sessions from being asked for a
	// one-line session intent: what the whole session is working toward, not
	// the latest prompt. While intent is on, each prompt's model-context
	// injection tells the agent to run
	// `echo "Entire-Session-Intent: <session goal>"` when the session has none
	// yet or its overall direction changes or widens; the transcript
	// converters turn that call into a session_intent block. Intent is on by
	// default, so the stored value is the opt-out, and the zero value is the
	// default. The injected text is fixed by the CLI, never taken from settings.
	// It holds only what the repository's settings files say; the user
	// settings file's opt-out is applied by IsSessionIntentEnabled.
	DisableSessionIntent bool `json:"disable_session_intent,omitempty"`

	// Deprecated: the opt-in key from nightlies before session intent was on
	// by default; its docs told teams to commit it. Not read anywhere. Kept so
	// the strict loader (DisallowUnknownFields) still accepts a
	// "session_intent" key in settings files, as LocalDev and Investigate are.
	SessionIntent json.RawMessage `json:"session_intent,omitempty"`

	// OverlapCheck holds only what this settings file says about
	// overlap_check, so that a file carrying the key still loads. A
	// repository's files may turn the check off, never on; the answer is
	// IsOverlapCheckEnabled. Saves write each file's own stored value, never
	// this field (see fileOwnedEntries).
	OverlapCheck *bool `json:"overlap_check,omitempty"`

	// OverlapCheckMaxSessions holds only what this settings file says about
	// overlap_check_max_sessions. A repository's files may lower the count,
	// never raise it; the answer is OverlapCheckMaxSessionsValue.
	OverlapCheckMaxSessions int `json:"overlap_check_max_sessions,omitempty"`

	// SummaryTimeoutSeconds is an optional hard deadline (in seconds) for
	// `entire explain --generate` summary generation. Zero or negative means
	// "unset" -- falls back to the per-run --summary-timeout-seconds flag
	// (if set) or the package default (5 minutes). Raise for very large
	// transcripts; lower (e.g. 30) for fast-fail in CI.
	SummaryTimeoutSeconds int `json:"summary_timeout_seconds,omitempty"`

	// SignCheckpointCommits controls whether checkpoint commits are signed.
	// nil/true = sign (default), false = skip signing.
	SignCheckpointCommits *bool `json:"sign_checkpoint_commits,omitempty"`

	// Checkpoints selects checkpoint storage backends (a primary plus optional
	// write-only mirrors). checkpoint.Open consumes it via the lenient
	// LoadCheckpointsConfig loader; the field also lives here so the strict
	// settings loader (DisallowUnknownFields) accepts a "checkpoints" key.
	Checkpoints *CheckpointsConfig `json:"checkpoints,omitempty"`

	// Deprecated: no longer used. Exists to tolerate old settings files
	// that still contain "strategy": "auto-commit" or similar.
	Strategy string `json:"strategy,omitempty"`
}

// ClonePreferences stores clone-local, uncommitted preferences that should be
// shared by linked worktrees in the same git clone.
//
// Stored in the git common dir (not the worktree) so multiple worktrees of the
// same clone see the same preferences. Not committed because the file lives
// inside .git/.
type ClonePreferences struct {
	ReviewProfiles       map[string]ReviewProfileConfig `json:"review_profiles,omitempty"`
	ReviewDefaultProfile string                         `json:"review_default_profile,omitempty"`

	// ReviewAgentConfigs holds reviewer agent configs by profile, then
	// reviewer. They overlay the effective profile at load, so the profile's
	// other fields keep coming from whichever layer defines them.
	ReviewAgentConfigs map[string]map[string]*ReviewAgentConfig `json:"review_agent_configs,omitempty"`

	// Deprecated: legacy pre-profile review settings. Kept so old preference
	// files parse. New review setup writes ReviewProfiles instead, while
	// `entire review` may read Review as a fallback when profiles are absent.
	Review         map[string]ReviewConfig `json:"review,omitempty"`
	ReviewFixAgent string                  `json:"review_fix_agent,omitempty"`

	// ReviewMigrationDismissed records that the user declined the one-shot
	// migration of review keys from project settings to clone-local prefs.
	// Once true, `entire review` stops prompting on every invocation; the
	// user can re-enable by editing this file or deleting the key.
	ReviewMigrationDismissed bool `json:"review_migration_dismissed,omitempty"`

	// CheckpointRemoteClaimDeclined records the `provider:repo` the user
	// declined when `entire enable` offered to claim a refused
	// checkpoint_remote, so the confirm prompt is asked once per store
	// instead of on every run. Only the prompt is one-shot: the line saying
	// the store is being ignored still prints every time, because that is
	// the condition the user has to be able to discover.
	//
	// The declined value rather than a bool, because a repo that later
	// configures a DIFFERENT store is a new question. Clone preferences
	// rather than settings.local.json, so declining once covers every
	// worktree of the clone and so a committed file can never suppress the
	// prompt.
	CheckpointRemoteClaimDeclined string `json:"checkpoint_remote_claim_declined,omitempty"`

	// TrailsEnabled caches whether trails are enabled for this repository on the
	// API. Pointer shape distinguishes "unknown/not refreshed yet" (nil) from a
	// definitive false. This is clone-local and not committed so hook-time agent
	// context injection can avoid network/auth work on the prompt path.
	TrailsEnabled *bool `json:"trails_enabled,omitempty"`

	// Freshness and scope for TrailsEnabled.
	TrailsEnabledCheckedAt *time.Time `json:"trails_enabled_checked_at,omitempty"`
	TrailsEnabledRepoKey   string     `json:"trails_enabled_repo_key,omitempty"`
	TrailsEnabledAPIBase   string     `json:"trails_enabled_api_base,omitempty"`
	TrailsEnabledAuthKey   string     `json:"trails_enabled_auth_key,omitempty"`

	// Agent-help refresh failures use a separate, short-lived backoff. Keeping
	// this out of TrailsEnabled ensures a transient help-command failure cannot
	// suppress SessionStart's authoritative enablement probe or context injection.
	TrailsAgentHelpRefreshFailedAt *time.Time `json:"trails_agent_help_refresh_failed_at,omitempty"`
	TrailsAgentHelpFailureRepoKey  string     `json:"trails_agent_help_failure_repo_key,omitempty"`
	TrailsAgentHelpFailureAPIBase  string     `json:"trails_agent_help_failure_api_base,omitempty"`
	TrailsAgentHelpFailureAuthKey  string     `json:"trails_agent_help_failure_auth_key,omitempty"`

	// CheckpointPushQuestionBackoffUntil postpones the first-push policy
	// question after it went unanswered, as an RFC 3339 time. A string rather
	// than a time so a malformed value only brings the question back: a decode
	// error would fail every clone-preferences read and turn Entire's git hooks
	// off.
	CheckpointPushQuestionBackoffUntil string `json:"checkpoint_push_question_backoff_until,omitempty"`

	// OPFDeprecationNoticeShown records that pre-push told this clone OPF is
	// deprecated, in place of the policy question.
	OPFDeprecationNoticeShown bool `json:"opf_deprecation_notice_shown,omitempty"`

	// unknown holds keys this binary does not model, written back unchanged so
	// a rewrite by one version does not delete another version's preferences.
	unknown map[string]json.RawMessage
}

// SummaryGenerationSettings configures provider selection for on-demand
// checkpoint summaries generated by explain --generate.
type SummaryGenerationSettings struct {
	// Provider is the selected summary provider agent name
	// (for example "claude-code", "codex", or "pi").
	Provider string `json:"provider,omitempty"`

	// Model is an optional model hint passed to the selected provider.
	Model string `json:"model,omitempty"`
}

// Validate returns an error if the settings combination is semantically invalid.
// A model without a provider is meaningless: the model hint needs a provider to
// route to. The load path calls Validate() after merging, catching hand-edited
// files that land in this state.
func (s *SummaryGenerationSettings) Validate() error {
	if s == nil {
		return nil
	}
	if s.Model != "" && s.Provider == "" {
		return fmt.Errorf("summary_generation.model %q set without summary_generation.provider", s.Model)
	}
	return nil
}

// SetProvider updates the provider and optionally the model, clearing any stale
// model from the previous provider when switching without a replacement.
// An empty newProvider preserves the current provider; an empty newModel
// preserves the current model unless the provider is changing, in which case
// the old model is cleared to avoid passing (say) a Claude model to Codex.
func (s *SummaryGenerationSettings) SetProvider(newProvider, newModel string) {
	if s == nil {
		return
	}
	if newProvider != "" && s.Provider != "" && s.Provider != newProvider && newModel == "" {
		s.Model = ""
	}
	if newProvider != "" {
		s.Provider = newProvider
	}
	if newModel != "" {
		s.Model = newModel
	}
}

// RedactionSettings configures redaction behavior beyond the default secret detection.
type RedactionSettings struct {
	PII *PIISettings `json:"pii,omitempty"`

	// CustomRedactions is a label → RE2 regex map for user-defined patterns
	// to scrub from transcripts. Use it for internal credential shapes the
	// bundled detectors don't know about, project codenames, or any other
	// string pattern you don't want stored. Each match is replaced with the
	// bare "REDACTED" token used by the built-in secret layers, not the
	// "[REDACTED_<LABEL>]" token used by PII. A pattern that fails to compile
	// or can match the empty string is logged via slog.Warn and skipped.
	CustomRedactions map[string]string `json:"custom_redactions,omitempty"`

	// OpenAIPrivacyFilter is the optional 8th redaction layer (opt-in).
	//
	// Deprecated: the OpenAI Privacy Filter will be removed in a future
	// release. Existing configurations keep working until then; do not build
	// new behavior on it.
	OpenAIPrivacyFilter *OPFSettings `json:"openai_privacy_filter,omitempty"`

	// Images selects how stored transcripts handle images: inline (the
	// default), externalize into the checkpoint's assets/ store, or drop
	// (replace each image with a 1x1 placeholder). ImageMode.UnmarshalJSON
	// rejects any value but those three, so an empty Images means the key was
	// absent. Use ImageMode for the effective value.
	Images ImageMode `json:"images,omitempty"`

	// ExternalizeImages is the older form of Images: "externalize". Still read,
	// since committed settings use it.
	ExternalizeImages bool `json:"externalize_images,omitempty"`

	// DropImages is the older form of Images: "drop". Still read, since
	// committed settings use it.
	DropImages bool `json:"drop_images,omitempty"`

	// Betterleaks toggles the betterleaks scanner engine (layer 2 of the
	// redaction stack). Omitted, or present with `enabled` omitted, means
	// enabled. Honored from the committed settings file only; ignored in
	// settings.local.json.
	Betterleaks *ScannerSettings `json:"betterleaks,omitempty"`

	// Goredact toggles the goredact scanner engine. Omitted, or present
	// with `enabled` omitted, means disabled. Same committed-file-only rule.
	Goredact *ScannerSettings `json:"goredact,omitempty"`
}

// ScannerSettings toggles one secret-scanner engine.
type ScannerSettings struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// PIISettings configures PII detection categories.
// When Enabled is true, email, phone and ip default to true; address defaults
// to false.
type PIISettings struct {
	Enabled        bool              `json:"enabled"`
	Email          *bool             `json:"email,omitempty"`
	Phone          *bool             `json:"phone,omitempty"`
	Address        *bool             `json:"address,omitempty"`
	IP             *bool             `json:"ip,omitempty"`
	CustomPatterns map[string]string `json:"custom_patterns,omitempty"`
}

// Categories returns the PII categories these settings turn on when PII is
// enabled: email, phone and ip unless set false, address only when set true.
func (p *PIISettings) Categories() (email, phone, address, ip bool) {
	return p.Email == nil || *p.Email,
		p.Phone == nil || *p.Phone,
		p.Address != nil && *p.Address,
		p.IP == nil || *p.IP
}

// OPFSettings configures the optional OpenAI Privacy Filter detection layer.
// Disabled by default. Runs only at condensation/export boundaries — see
// docs/security-and-privacy.md.
//
// There is intentionally no "on_failure" field: warn-only is the only mode
// the runtime currently supports, and DisallowUnknownFields will reject any
// future user who tries to set it. Adding the field again should land in
// lockstep with the runtime enforcement.
type OPFSettings struct {
	Enabled    bool            `json:"enabled,omitempty"`
	Categories map[string]bool `json:"categories,omitempty"`

	// Command is executed, so Load() honors it only when it is
	// developer-owned — set in an untracked .entire/settings.local.json — and
	// resets it to "" otherwise. See enforceOPFCommandTrust. Readers that
	// obtain settings by any route other than Load() (LoadFromFile,
	// LoadFromBytes) get the ungated value and must not pass it to exec.
	Command        string `json:"command,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`

	// rejectedCommand/rejectionReason record a Command dropped by the trust
	// gate, for the consumer to report on stderr. Unexported so they never
	// serialize — a rejected command must not be written back to disk as if
	// the user had unset it. See enforceOPFCommandTrust.
	rejectedCommand string
	rejectionReason string

	// PromptDefault controls whether the pre-push hook asks the user
	// before running OPF. "" (default) and "ask" both surface the
	// interactive prompt; "never" skips OPF and pushes regex-only content;
	// "always" runs without asking. ENTIRE_OPF=yes|no on the push
	// invocation overrides this setting per-push.
	PromptDefault string `json:"prompt_default,omitempty"`
}

// CommandRejection reports a Command that Load dropped as untrusted: the
// original value, why it was rejected, and whether a rejection happened.
// Callers that configure the OPF runtime should surface this — it is the only
// signal the user's configured binary is being ignored.
func (o *OPFSettings) CommandRejection() (command, reason string, rejected bool) {
	if o == nil || o.rejectionReason == "" {
		return "", "", false
	}
	return o.rejectedCommand, o.rejectionReason, true
}

// Valid PromptDefault values. Empty == OPFPromptAsk.
const (
	OPFPromptAsk    = "ask"
	OPFPromptNever  = "never"
	OPFPromptAlways = "always"
)

// GetCommitLinking returns the effective commit linking mode.
// Returns the explicit value if set, otherwise defaults to "prompt"
// to preserve existing user behavior.
func (s *EntireSettings) GetCommitLinking() string {
	if s.CommitLinking != "" {
		return s.CommitLinking
	}
	return CommitLinkingPrompt
}

// SummaryTimeoutValue returns the configured hard deadline for
// `entire explain --generate` summary generation. Zero means "unset" --
// the caller picks the default. Negative values are treated as unset.
func (s *EntireSettings) SummaryTimeoutValue() time.Duration {
	if s.SummaryTimeoutSeconds < 1 {
		return 0
	}
	return time.Duration(s.SummaryTimeoutSeconds) * time.Second
}

// ReviewProfileConfig is a named review setup. The profile-level Task is the
// canonical task every reviewer agent is asked to run; per-agent ReviewConfig
// entries adapt that task to agent-specific mechanics such as slash commands
// or additional instructions. Judge names the single agent that consolidates
// the reviewers' reports into the final verdict in a closing round.
//
// Example:
//
//	"review_profiles": {
//	  "security": {
//	    "task": "Review this change for auth, injection, secrets, and privilege-boundary bugs.",
//	    "agents": {
//	      "claude-sonnet": {"agent": "claude-code", "model": "sonnet", "skills": ["/security-review"]},
//	      "codex": {"model": "gpt-5-codex", "skills": ["/review"], "prompt": "Focus on security."}
//	    },
//	    "judge": {"agent": "claude-code", "model": "opus"}
//	  }
//	}
//
// ReviewProfileConfig is intentionally small: the review package owns built-in
// default task text for conventional profile names like "general".
type ReviewProfileConfig struct {
	// Task is the canonical instruction every reviewer agent receives, so it
	// gets the same provenance gate as ReviewConfig.Prompt: Load() honors it
	// only from a developer-owned layer and resets it to "" otherwise, at
	// which point review falls back to its built-in task text for
	// conventional profile names. See enforceAgentPromptTrust.
	Task   string                  `json:"task,omitempty"`
	Agents map[string]ReviewConfig `json:"agents,omitempty"`
	// Judge is the single agent (plus optional model) that consolidates the
	// reviewers' reports into the final verdict. It is optional: a
	// one-reviewer profile needs no judge (the lone report is the result),
	// and a multi-reviewer profile with no judge set falls back to an
	// auto-selected reviewer that can write a verdict.
	Judge *ReviewConfig `json:"judge,omitempty"`
	// Output selects where the final review verdict is delivered: "local"
	// (printed and saved to the local review manifest — the default) or
	// "trail" (additionally posted to the branch's trail as a finding via
	// the data API). Empty means local.
	Output string `json:"output,omitempty"`
}

// IsZero reports whether the profile is effectively unset.
func (c ReviewProfileConfig) IsZero() bool {
	return c.Task == "" && len(c.Agents) == 0 && (c.Judge == nil || c.Judge.IsZero())
}

// ReviewConfig holds one worker's configuration within a review profile.
// The profile's agents map is keyed by worker id. For simple configs the worker
// id is also the agent registry name (for example "claude-code"). To run the
// same agent more than once with different models, use stable worker ids and set
// Agent to the underlying registry name.
//
// Skills are agent-specific invocations passed before the task. Prompt is
// additional agent-specific instruction appended after the profile task; it is
// no longer a verbatim replacement for the whole review prompt.
type ReviewConfig struct {
	// Agent is the underlying agent registry key for this worker. Empty means
	// the profile map key is the agent name. Set this when the map key is an
	// alias such as "claude-sonnet" or "claude-opus".
	Agent string `json:"agent,omitempty"`

	// Model is an optional model hint passed to the agent CLI for this worker.
	// Empty means use the agent's own default.
	Model string `json:"model,omitempty"`

	// Skills is the list of slash-prefixed skill invocations configured
	// for this agent. May be empty for prompt/model-driven workers (e.g. Pi),
	// in which case the profile task plus Prompt drive the review.
	Skills []string `json:"skills,omitempty"`

	// Prompt, when non-empty, carries saved agent-specific instructions. It is
	// appended after the profile task (and after any Skills); it is not a
	// verbatim replacement for the whole review prompt.
	//
	// The instructions reach agents spawned with approval checks disabled, so
	// Load() honors this field only from a developer-owned layer (clone-local
	// preferences, or an untracked .entire/settings.local.json) and resets it
	// to "" otherwise. See enforceAgentPromptTrust. Readers that obtain
	// settings by any route other than Load() (LoadFromFile, LoadFromBytes)
	// get the ungated value and must not hand it to an agent.
	Prompt string `json:"prompt,omitempty"`

	// Config, when set, replaces the reviewed checkout's agent config for this
	// reviewer: the checkout's hooks, MCP servers and extensions are not
	// loaded, and these are used instead. Presence (even {}) means isolated.
	//
	// It names commands Entire runs, so Load() honors it only from a
	// developer-owned layer, like Prompt; see enforceAgentPromptTrust.
	Config *ReviewAgentConfig `json:"config,omitempty"`
}

// ReviewAgentConfig is a reviewer's own agent config, in each agent's native
// shape. Which fields an agent accepts is checked when the review runs.
type ReviewAgentConfig struct {
	// Settings is a Claude Code settings object (hooks, permissions, env, ...).
	Settings json.RawMessage `json:"settings,omitempty"`
	// MCPServers maps a server name to its definition ({command, args, env}
	// or {url}), for Claude Code and Codex.
	MCPServers map[string]json.RawMessage `json:"mcp_servers,omitempty"`
	// Extensions are absolute paths of Pi extension files.
	Extensions []string `json:"extensions,omitempty"`
}

// IsZero reports whether the config is effectively unset.
func (c ReviewConfig) IsZero() bool {
	return c.Agent == "" && c.Model == "" && len(c.Skills) == 0 && c.Prompt == "" && c.Config == nil
}

// LocalLayerRejection reports why .entire/settings.local.json was ignored, or
// "" when it was applied (or absent). A tracked local file is not local: it
// arrives by cloning, so honoring it would let one developer's overrides —
// including ones that pick binaries to execute — apply to everyone.
func (s *EntireSettings) LocalLayerRejection() string {
	if s == nil {
		return ""
	}
	return s.localLayerRejection
}

// ExternalAgentsRejection reports why Load dropped an external_agents grant as
// untrusted, and whether a rejection happened. Callers that would otherwise
// scan $PATH should surface it — it is the only signal that a setting the user
// can see in their settings file is not in effect.
func (s *EntireSettings) ExternalAgentsRejection() (reason string, rejected bool) {
	if s == nil || s.externalAgentsRejection == "" {
		return "", false
	}
	return s.externalAgentsRejection, true
}

// SymlinkedAgentDirsRejection reports why Load dropped some or all of
// allow_symlinked_agent_dirs, and whether a rejection happened.
//
// Surfaced for the same reason as ExternalAgentsRejection: without it, a grant
// that was refused and a setting the user never wrote look identical from the
// outside, since both end with Entire refusing the link.
func (s *EntireSettings) SymlinkedAgentDirsRejection() (reason string, rejected bool) {
	if s == nil || s.symlinkedAgentDirsRejection == "" {
		return "", false
	}
	return s.symlinkedAgentDirsRejection, true
}

// BetterleaksEnabled reports whether the betterleaks scanner runs.
// Default (nil settings, nil redaction, nil scanner, nil enabled): true.
func (s *EntireSettings) BetterleaksEnabled() bool {
	if s == nil || s.Redaction == nil || s.Redaction.Betterleaks == nil || s.Redaction.Betterleaks.Enabled == nil {
		return true
	}
	return *s.Redaction.Betterleaks.Enabled
}

// GoredactEnabled reports whether the goredact scanner runs.
// Default: false.
func (s *EntireSettings) GoredactEnabled() bool {
	if s == nil || s.Redaction == nil || s.Redaction.Goredact == nil || s.Redaction.Goredact.Enabled == nil {
		return false
	}
	return *s.Redaction.Goredact.Enabled
}

// ErrScannerConfig marks scanner-configuration failures. Consumers use
// errors.Is to distinguish these (fail-closed) from ordinary settings
// problems (warn-and-default).
var ErrScannerConfig = errors.New("invalid redaction scanner configuration")

// validateScannerSettings enforces the fail-closed rule: at least one secret
// scanner must be enabled. This runs only on merged settings (see
// loadMergedSettings) — never in the per-file loaders — because those loaders
// serve display/inspection consumers reading a single file in isolation
// (entire status via LoadFromFile, investigate via LoadFromBytes), and a
// local file may legally contain scanner keys that are inert even after merge.
func validateScannerSettings(s *EntireSettings) error {
	if !s.BetterleaksEnabled() && !s.GoredactEnabled() {
		return fmt.Errorf("%w: at least one secret scanner must be enabled; re-enable redaction.betterleaks or enable redaction.goredact", ErrScannerConfig)
	}
	return nil
}

// Load loads the Entire settings from .entire/settings.json, then applies
// clone-local preferences from the git common dir, the user settings tier,
// and finally any overrides from .entire/settings.local.json if it exists.
// Returns default settings if no settings or preferences file exists.
// Works correctly from any subdirectory within the repository.
func Load(ctx context.Context) (*EntireSettings, error) {
	if worktreeRoot, ok := worktreeRootFromContext(ctx); ok {
		return loadForWorktreeRoot(ctx, worktreeRoot)
	}

	settingsFileAbs, localSettingsFileAbs, err := settingsAbsPaths(ctx)
	if err != nil {
		return nil, err
	}
	preferencesFileAbs := ""
	if path, prefErr := ClonePreferencesPath(ctx); prefErr == nil {
		preferencesFileAbs = path
	} else {
		// Log at Debug rather than silently dropping the preferences layer.
		// "Not in a git repo" is a legitimate case (some commands run outside
		// a repo), but a git PATH issue or .git/ permission failure is worth
		// finding via `ENTIRE_LOG_LEVEL=debug` when users report "my picker
		// choices vanished".
		logging.Debug(ctx, "clone preferences path unresolved; skipping preferences layer",
			slog.String("error", prefErr.Error()))
	}

	return loadMergedSettings(ctx, settingsFileAbs, preferencesFileAbs, localSettingsFileAbs)
}

// settingsAbsPaths resolves the base and local settings file paths against the
// repository anchor. Resolution failures are returned rather than converted to
// cwd-relative paths: doing the latter can select a different .entire from a
// subdirectory precisely when Git could not establish which repository owns it.
func settingsAbsPaths(ctx context.Context) (base, local string, err error) {
	// entiredir.PathTo, not paths.AbsPath: both files live under .entire, and
	// entiredir owns the one anchor for that directory. AbsPath's failure mode
	// here was a relative path that then resolved against the process's own
	// directory, which is the thing the anchor exists to prevent.
	base, err = entiredir.PathTo(ctx, EntireSettingsFile)
	if err != nil {
		return "", "", fmt.Errorf("resolve project settings path: %w", err)
	}
	local, err = entiredir.PathTo(ctx, EntireSettingsLocalFile)
	if err != nil {
		return "", "", fmt.Errorf("resolve local settings path: %w", err)
	}
	return base, local, nil
}

// worktreeSettingsPaths resolves the base and local settings file paths under
// an explicit worktree root.
func worktreeSettingsPaths(worktreeRoot string) (base, local string) {
	return filepath.Join(worktreeRoot, EntireSettingsFile), filepath.Join(worktreeRoot, EntireSettingsLocalFile)
}

func loadForWorktreeRoot(ctx context.Context, worktreeRoot string) (*EntireSettings, error) {
	settingsFileAbs, localSettingsFileAbs := worktreeSettingsPaths(worktreeRoot)
	preferencesFileAbs := ""
	if path, prefErr := clonePreferencesPathForWorktreeRoot(ctx, worktreeRoot); prefErr == nil {
		preferencesFileAbs = path
	} else {
		logging.Debug(ctx, "clone preferences path unresolved; skipping preferences layer",
			slog.String("error", prefErr.Error()))
	}
	return loadMergedSettings(ctx, settingsFileAbs, preferencesFileAbs, localSettingsFileAbs)
}

func clonePreferencesPathForWorktreeRoot(ctx context.Context, worktreeRoot string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", worktreeRoot, "rev-parse", "--git-common-dir")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve git common dir: %w", err)
	}

	commonDir := strings.TrimSpace(string(output))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(worktreeRoot, commonDir)
	}
	return filepath.Join(filepath.Clean(commonDir), ClonePreferencesFile), nil
}

// worktreeRootOfSettingsFile recovers the worktree root a settings path was
// built from: settingsAbsPaths joins <root>/.entire/<file>, so the root is two
// levels up. Used only as the KEY the vouched-symlink policy is scoped by, never
// as a base for I/O, so the derived-path rule in CLAUDE.md does not apply -- an
// inconsistent key costs a refused symlink, which is the safe direction.
func worktreeRootOfSettingsFile(settingsFileAbs string) string {
	if settingsFileAbs == "" {
		return ""
	}
	return filepath.Dir(filepath.Dir(settingsFileAbs))
}

func loadMergedSettings(ctx context.Context, settingsFileAbs, preferencesFileAbs, localSettingsFileAbs string) (*EntireSettings, error) {
	// Load base settings
	settings, err := loadFromFile(settingsFileAbs)
	if err != nil {
		return nil, fmt.Errorf("reading settings file: %w", err)
	}
	projectDisablesSessionIntent := settings.DisableSessionIntent
	projectOverlapCheck := settings.OverlapCheck
	projectOverlapCheckMax := settings.OverlapCheckMaxSessions

	var preferences *ClonePreferences
	if preferencesFileAbs != "" {
		preferences, err = loadClonePreferencesFromFile(preferencesFileAbs)
		if err != nil {
			return nil, fmt.Errorf("reading clone preferences file: %w", err)
		}
		applyClonePreferences(settings, preferences)
	}

	// Local overrides apply last, and only from a file that is genuinely
	// local (see localLayerTrackedReason). It is read here, ahead of the user
	// tier, because whether global_enable alone turns this repository on
	// depends on it.
	localData, err := readConfined(localSettingsFileAbs)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Local file doesn't exist, continue without overrides
	case err != nil:
		return nil, fmt.Errorf("reading local settings file: %w", err)
	case classifyLocalSettings(ctx, localSettingsFileAbs) == localTracked:
		// Dropped only on PROOF that the file is tracked. Discarding every
		// local setting because a repository could not be read would be a
		// worse failure than the one being guarded against — the exec-bearing
		// OPF command applies the stricter policy for itself.
		settings.localLayerRejection = localLayerTrackedReason
		localData = nil
	}

	overlay := loadUserOverlay(ctx)
	repoRoot := worktreeRootOfSettingsFile(settingsFileAbs)
	repoMatches := overlay.repoMatches(ctx, repoRoot)
	repoPrefs := matchPreferences(repoMatches)
	rule := resolveRepoRule(repoMatches, localData, overlay.globalEnable)
	settings.repoRule = rule
	// unclaimed: the repository is on through a broad rule (global enable or
	// a folder rule) the developer never confirmed here. Decided without the
	// committed file's `enabled: true`, which anyone who can push may write.
	onBeforeOrg := settings.Enabled
	if rule.Source == RuleFolder {
		onBeforeOrg = *rule.Enabled
	}
	unclaimed := !rule.Claimed && (overlay.globalEnable || rule.folder != nil) && onBeforeOrg
	settings.unclaimedByDeveloper = unclaimed
	if unclaimed && rule.Source == RuleGlobal {
		if reason := overlay.orgRuleExcludes(ctx, repoRoot); reason != "" {
			// The org rule narrows global enable only: a repository the
			// developer turned on themselves, or by a folder rule, or that the
			// committed settings turn off, is decided before it.
			settings.Enabled = false
			settings.notRecordedReason = reason
			// Off, so not on through a broad rule: enable and disable treat
			// it as a repository that is off, not one to claim.
			settings.unclaimedByDeveloper = false
			off := false
			settings.repoRule.Source, settings.repoRule.Enabled = RuleOrg, &off
		} else {
			// A committed `enabled: true` is the repository asking to be
			// tracked, so the repository reads as normally enabled.
			settings.enabledOnlyByGlobal = !committedSetsEnabledTrue(settingsFileAbs)
		}
	}
	// The keys that act on the developer's behalf (telemetry among them,
	// which is sent even while recording is off) are withheld whenever a
	// broad rule (global enable or a folder rule) rather than the developer's
	// own claim covers the repository, org-excluded or not.
	if rule.UnclaimedBroadRule() {
		settings.committedKeysIgnoredForGlobalEnable = ignoreCommittedForGlobalOnly(settings)
		if ignored := settings.committedKeysIgnoredForGlobalEnable; len(ignored) > 0 {
			logging.Debug(ctx, "global enable: ignoring committed settings this developer has not opted into",
				slog.String("keys", strings.Join(ignored, ", ")))
		}
	}

	// The user tier (~/.config/entire/settings.json) applies above clone
	// preferences and below the per-worktree local file: machine-wide
	// preferences first, then this repository's entry.
	//
	// Unlike every layer around it, this one resolves without a git repository
	// at all, so it is also the only tier readable when repository resolution
	// itself fails.
	applyUserTier(settings, overlay, repoPrefs)

	if localData != nil {
		if err := mergeJSON(settings, localData); err != nil {
			return nil, fmt.Errorf("merging local settings: %w", err)
		}
	}
	if err := resolveSessionIntent(settings, projectDisablesSessionIntent, overlay, repoMatches, localData); err != nil {
		return nil, err
	}
	if err := resolveOverlapCheck(ctx, settings, projectOverlapCheck, overlay, repoMatches, localData, repoRoot); err != nil {
		return nil, err
	}
	if err := resolveOverlapCheckMaxSessions(settings, projectOverlapCheckMax, overlay, repoPrefs, localData); err != nil {
		return nil, err
	}
	if (rule.Source == RuleExact || rule.Source == RuleFolder) && !*rule.Enabled && !settings.Enabled {
		settings.notRecordedReason = fmt.Sprintf("turned off by %q in your user settings", DisplayKey(rule.Key))
	}

	// openai_privacy_filter.command is executed, so it is honored only from a
	// local file positively verified as this developer's own. external_agents
	// grants execution of every entire-agent-* binary on $PATH, so it gets the
	// same gate. Agent instruction fields (review prompts and profile tasks)
	// are appended verbatim to prompts of agents spawned with approval checks
	// disabled, so they get the same provenance requirement, with clone-local
	// preferences as an additional trusted layer. `investigate.always_prompt`
	// was gated here too until investigate moved to the entire-investigate
	// plugin; the plugin applies the equivalent check to its own config file,
	// and the deprecated `investigate` key left in settings is not read.
	enforceOPFCommandTrust(ctx, settings, localSettingsFileAbs, localData)
	enforceExternalAgentsTrust(ctx, settings, localSettingsFileAbs, localData)
	enforceRecordGrokBotTrust(ctx, settings, localSettingsFileAbs, localData)
	applyClonePreferenceAgentConfigs(settings, preferences, localData)
	enforceAgentPromptTrust(ctx, settings, localSettingsFileAbs, localData, preferences)
	// allow_symlinked_agent_dirs decides where Entire writes an agent's hook
	// config, so it gets the same gate, and then installs the surviving set as
	// the process-wide policy.
	enforceSymlinkedAgentDirsTrust(ctx, settings, localSettingsFileAbs, localData)
	applyVouchedAgentDirs(settings, worktreeRootOfSettingsFile(settingsFileAbs))

	// Re-validate after merge. Individual files are validated by loadFromFile,
	// but mergeJSON patches fields independently and can produce combinations
	// (e.g. model without provider when the local override sets only a model
	// on top of a base with no provider) that neither file alone contained.
	if err := settings.SummaryGeneration.Validate(); err != nil {
		return nil, fmt.Errorf("merged settings invalid: %w", err)
	}

	if err := validateScannerSettings(settings); err != nil {
		return nil, fmt.Errorf("merged settings invalid: %w", err)
	}

	return settings, nil
}

// LoadFromFile loads settings from a specific file path without merging local overrides.
// Returns default settings if the file doesn't exist.
// Use this when you need to display individual settings files separately.
func LoadFromFile(filePath string) (*EntireSettings, error) {
	return loadFromFile(filePath)
}

// LoadProjectRaw reads .entire/settings.json as a generic JSON object so
// callers can inspect or mutate individual keys without losing unrelated
// fields to round-trip decoding.
//
// Returns:
//   - path: absolute path of the project settings file.
//   - raw: parsed JSON object, or an empty map when the file is missing.
//   - exists: false when the file does not exist (raw is empty); true otherwise.
//   - err: parse error or read error other than ENOENT.
//
// Pair with SaveProjectRaw for read-modify-write flows that need to preserve
// unrelated keys. Owning the path resolution and raw IO here keeps callers
// from duplicating settings parsing in violation of the "Settings access must
// go through the settings package" rule in CLAUDE.md.
func LoadProjectRaw(ctx context.Context) (path string, raw map[string]json.RawMessage, exists bool, err error) {
	return loadRaw(ctx, EntireSettingsFile, "project")
}

// LoadLocalRaw reads the raw local file and is deliberately UNGATED: it is the
// read half of read-modify-write for every caller that saves the file back, so
// hiding a tracked file here would make those writers clobber its other keys.
// Readers that need the "is this the developer's own choice?" guarantee must
// apply the tracked check themselves — see CheckpointRemoteIsLocalOnly.
//
// LoadLocalRaw reads .entire/settings.local.json as a generic JSON object,
// mirroring LoadProjectRaw for the per-developer overrides file. Returns
// exists=false (and an empty raw map) when the file does not exist — the
// common case for users who haven't created the local override file.
//
// Pair with SaveProjectRaw for read-modify-write flows that need to preserve
// unrelated keys in the per-developer override file.
func LoadLocalRaw(ctx context.Context) (path string, raw map[string]json.RawMessage, exists bool, err error) {
	return loadRaw(ctx, EntireSettingsLocalFile, "local")
}

// loadRaw reads a settings file as a generic JSON object. label ("project" or
// "local") only differentiates error wording so failures name the file
// actually being read.
func loadRaw(ctx context.Context, file, label string) (path string, raw map[string]json.RawMessage, exists bool, err error) {
	path, err = entiredir.PathTo(ctx, file)
	if err != nil {
		return "", nil, false, fmt.Errorf("resolve %s settings path: %w", label, err)
	}
	data, readErr := readConfined(path)
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return path, map[string]json.RawMessage{}, false, nil
		}
		return path, nil, false, fmt.Errorf("reading %s settings: %w", label, readErr)
	}
	raw = map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return path, nil, true, fmt.Errorf("parsing %s settings: %w", label, err)
	}
	// Callers write this map back. Decoding keeps only the last of a repeated
	// overlap_check, so without this a write of any other key could turn a
	// false the reader honors into a lone true.
	if err := keepOverlapCheckOff(data, raw); err != nil {
		return path, nil, true, fmt.Errorf("parsing %s settings: %w", label, err)
	}
	return path, raw, true, nil
}

// SaveProjectRaw writes a generic JSON object back to .entire/settings.json
// atomically (temp file + rename). Callers should mutate the map returned by
// LoadProjectRaw and pass it back here so unrelated fields are preserved.
func SaveProjectRaw(ctx context.Context, path string, raw map[string]json.RawMessage) error {
	return saveRaw(ctx, path, "project", raw)
}

// SaveLocalRaw writes a generic JSON object back to .entire/settings.local.json
// atomically (temp file + rename). Mirrors SaveProjectRaw for the per-developer
// overrides file; the only difference is the error wording, which says "local
// settings" so failure messages match the file actually being written.
//
// Pair with LoadLocalRaw for read-modify-write flows that target the local
// override (e.g. persisting an interactive prompt's "always" choice without
// touching the project-wide settings file).
func SaveLocalRaw(ctx context.Context, path string, raw map[string]json.RawMessage) error {
	return saveRaw(ctx, path, "local", raw)
}

// saveRaw writes a generic JSON settings object atomically (temp file +
// rename). label matches loadRaw's error-wording convention. In a repository
// on only through global enable, the checkpoint backend decision is recorded
// before the first settings file is written (see
// ensureDecidedBeforeFirstSettingsFile).
func saveRaw(ctx context.Context, filePath, label string, raw map[string]json.RawMessage) error {
	// writeConfinedAtomic creates the parent directory, which matters in a repo
	// that has never created .entire/ — e.g. a bare `entire disable` in a fresh
	// repo, which resolves to a raw flip before any directory exists.
	return saveRawOrdered(ctx, filePath, label, raw, nil)
}

// ClonePreferencesPath returns the clone-local preferences path in the git common dir.
func ClonePreferencesPath(ctx context.Context) (string, error) {
	commonDir, err := session.GetGitCommonDir(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve git common dir: %w", err)
	}
	return filepath.Join(commonDir, ClonePreferencesFile), nil
}

// LoadClonePreferences loads clone-local preferences from the git common dir.
func LoadClonePreferences(ctx context.Context) (*ClonePreferences, error) {
	path, err := ClonePreferencesPath(ctx)
	if err != nil {
		return nil, err
	}
	return loadClonePreferencesFromFile(path)
}

// ModifyClonePreferences runs a read-modify-write under the preferences lock.
func ModifyClonePreferences(ctx context.Context, fn func(*ClonePreferences) error) error {
	path, err := ClonePreferencesPath(ctx)
	if err != nil {
		return err
	}
	return modifyClonePreferencesFile(path, fn)
}

// LoadFromBytes parses settings from raw JSON bytes without merging local overrides.
// Use this when you have settings content from a non-file source (e.g., git show).
func LoadFromBytes(data []byte) (*EntireSettings, error) {
	s := &EntireSettings{Enabled: true}
	if err := decodeSettingsStrict(data, s); err != nil {
		return nil, fmt.Errorf("parsing settings: %w", err)
	}
	if s.Redaction != nil {
		if err := validateOPFSettings(s.Redaction.OpenAIPrivacyFilter); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// decodeSettingsStrict decodes a settings file that must be exactly one JSON
// value with no unknown keys. Anything after the first value (a second object
// from concatenated writes, or stray characters) makes the file unreadable:
// decoding only the first value would silently honor part of the file.
func decodeSettingsStrict(data []byte, dst *EntireSettings) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err //nolint:wrapcheck // callers prefix the file being parsed
	}
	return jsonutil.RequireEOF(dec) //nolint:wrapcheck // callers prefix the file being parsed
}

// readConfined reads filePath through an os.Root, refusing outright to read it
// if it is a symbolic link.
//
// The root confines the open to its directory, so the read cannot be redirected
// outside it by a swapped or symlinked path between resolution and open
// (TOCTOU) — unlike a bare os.ReadFile of an absolute path. Callers must
// classify "missing" with errors.Is(err, fs.ErrNotExist) rather than
// os.IsNotExist, since the returned errors are wrapped.
//
// WHICH root is chosen by where the path is, not by whether an open succeeded:
// a path under .entire is read through the shared root every other .entire
// consumer uses, and a permission failure there must surface rather than
// silently retry through a second root. The other branch is not a weaker path
// but a different directory — this same function also reads clone preferences
// out of the git common dir, which .entire has no claim on.
//
// Confinement alone is NOT the invariant, which is why readConfinedIn also
// Lstats. Entire's config files are never read through a link, wherever it
// points, and os.Root leaves two gaps against that:
//
//   - A RELATIVE link whose target stays inside the directory is followed
//     without complaint. `.entire/settings.local.json -> planted.json` is the
//     case that matters: that file names the command Entire executes at
//     pre-push, so following it hands the far end a say in what runs.
//   - A DANGLING link surfaces as ENOENT, which every caller here reads as
//     "absent" and answers with default settings. A planted
//     `.entire/settings.json -> missing.json` therefore made Entire silently
//     ignore the project's settings rather than fail.
//
// An absolute target, and a relative one that escapes, were already refused —
// but as "path escapes from parent", which describes neither the cause nor the
// fix. All four now give the same verdict and the same remedy.
//
// This overlaps paths.ValidateEntireDirAt, which rejects a symlinked entry in
// `.entire` before a command runs at all. The duplication is deliberate: that
// guard hangs off the root pre-run and cli.LoadEntireSettings, while eighteen
// files call settings.Load directly — the strategy hook paths among them — and
// this is the read those callers have in common.
func readConfined(filePath string) ([]byte, error) {
	// Branch on WHERE the path is, not on whether the open succeeded: a
	// permission failure inside .entire must surface, not silently retry
	// through a second root.
	if _, _, underEntire := entiredir.Split(filePath); !underEntire {
		return readConfinedOutsideEntire(filePath)
	}

	// A relative path is resolved against the process's directory, which is what
	// "relative" means and what LoadFromFile's callers pass deliberately. The
	// anchor rule entiredir enforces is about code that DERIVES a .entire path
	// (see settingsAbsPaths, which now goes through entiredir.PathTo); it is not
	// a reason to refuse a path a caller handed us.
	filePath, err := filepath.Abs(filePath)
	if err != nil {
		return nil, fmt.Errorf("resolve settings path: %w", err)
	}

	root, name, err := entiredir.OpenPathForRead(filePath)
	if err != nil {
		return nil, fmt.Errorf("open settings dir: %w", err)
	}
	return readConfinedIn(root, name, filePath)
}

// readConfinedOutsideEntire reads the clone-preferences file, which lives in the
// git common dir rather than under .entire, through that directory's shared
// root.
//
// The fallback anchors on the file's own parent, and that is the one shape this
// codebase otherwise refuses — see the "an os.Root's base must be a trusted
// path" rule. It is allowed here for the same reason tokenstore's is: the paths
// that reach it are ones the CALLER named (the explicit-path settings tests, and
// LoadFromFile's callers), so their parent directory is the caller's choice too
// and there is no separate trusted base to prefer. It never applies to a path
// Entire derived — those are placed under a common dir by clonePreferencesRoot
// above, or under .entire by readConfined's other branch.
func readConfinedOutsideEntire(filePath string) ([]byte, error) {
	if root, name, err := clonePreferencesRoot(filePath); err == nil {
		return readConfinedIn(root, name, filePath)
	}

	root, err := os.OpenRoot(filepath.Dir(filePath))
	if err != nil {
		return nil, fmt.Errorf("open settings dir: %w", err)
	}
	defer root.Close()

	return readConfinedIn(root, filepath.Base(filePath), filePath)
}

// readConfinedIn is the one read every readConfined branch performs: refuse a
// symlink, open, re-validate against the race, then read.
//
// It exists so the refusal cannot be true of one branch and not another. It was
// briefly true of only one: the .entire branch read straight through
// osroot.ReadFile, which follows an in-root symlink silently — precisely the
// `.entire/settings.local.json -> planted.json` case the check exists for.
//
// filePath is carried alongside name only for the error text: name is relative
// to a root the caller cannot see, and the user needs the path they can act on.
func readConfinedIn(root *os.Root, name, filePath string) ([]byte, error) {
	data, err := osroot.ReadFileNoFollow(root, name)
	if err != nil {
		if errors.Is(err, osroot.ErrSymlinkedPath) {
			//nolint:wrapcheck // sentinel surfaces verbatim for the caller's errors.Is; callers add the reading-context prefix
			return nil, paths.SymlinkedEntryError(filePath)
		}
		return nil, fmt.Errorf("read settings file %s: %w", filePath, err)
	}
	return data, nil
}

// writeConfinedAtomic is readConfined's write half: an atomic write through the
// shared .entire root, or through the git common dir's root for the clone
// preferences file. It creates the parent directory, which for a .entire path
// means the root itself.
//
// The non-.entire branch used to be a plain os.MkdirAll plus an unrooted atomic
// write, which made the two halves asymmetric for no reason: readConfined
// already resolved that same file through clonePreferencesRoot. A write is the
// half that matters more, so it gets the same root.
func writeConfinedAtomic(filePath string, data []byte, perm fs.FileMode) error {
	// Same branch-on-location rule as readConfined.
	if _, _, underEntire := entiredir.Split(filePath); !underEntire {
		return writeClonePreferencesAtomic(filePath, data, perm)
	}

	// Same relative-path handling as readConfined.
	filePath, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("resolve settings path: %w", err)
	}

	root, name, err := entiredir.OpenPath(filePath)
	if err != nil {
		return fmt.Errorf("creating settings directory: %w", err)
	}
	if dir := path.Dir(name); dir != "." {
		if err := osroot.MkdirAllNoSymlink(root, dir, 0o750); err != nil {
			return fmt.Errorf("creating settings directory: %w", err)
		}
	}
	return jsonutil.WriteFileAtomicIn(root, name, data, perm) //nolint:wrapcheck // caller names the file being written
}

// writeClonePreferencesAtomic writes a file that lives in the git common dir
// rather than under .entire, through that directory's root.
//
// A path clonePreferencesRoot cannot place inside a common dir keeps the plain
// unrooted write: the callers that reach it name a file directly (explicit-path
// tests, and `entire disable` in a directory with no repository), and there is
// no boundary to enforce for a path the caller chose itself.
func writeClonePreferencesAtomic(filePath string, data []byte, perm fs.FileMode) error {
	root, name, err := clonePreferencesRoot(filePath)
	if err != nil {
		if mkErr := os.MkdirAll(filepath.Dir(filePath), 0o750); mkErr != nil {
			return fmt.Errorf("creating settings directory: %w", mkErr)
		}
		return jsonutil.WriteFileAtomic(filePath, data, perm) //nolint:wrapcheck // caller names the file being written
	}
	if dir := path.Dir(name); dir != "." {
		if err := osroot.MkdirAllNoSymlink(root, dir, 0o750); err != nil {
			return fmt.Errorf("creating settings directory: %w", err)
		}
	}
	return jsonutil.WriteFileAtomicIn(root, name, data, perm) //nolint:wrapcheck // caller names the file being written
}

// loadFromFile loads settings from a specific file path.
// Returns default settings if the file doesn't exist.
func loadFromFile(filePath string) (*EntireSettings, error) {
	settings := &EntireSettings{Enabled: true}

	data, err := readConfined(filePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return settings, nil
		}
		return nil, fmt.Errorf("%w", err)
	}

	if err := decodeSettingsStrict(data, settings); err != nil {
		return nil, fmt.Errorf("parsing settings file: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing settings file: %w", err)
	}
	if settings.DisableSessionIntent, _, err = sessionIntentOptOut(raw); err != nil {
		return nil, fmt.Errorf("parsing settings file: %w", err)
	}
	overlapOn, overlapSet, err := overlapCheckChoice(data)
	if err != nil {
		return nil, fmt.Errorf("parsing settings file: %w", err)
	}
	if overlapSet {
		settings.OverlapCheck = &overlapOn
	}

	// Validate commit_linking if set
	if settings.CommitLinking != "" && settings.CommitLinking != CommitLinkingAlways && settings.CommitLinking != CommitLinkingPrompt {
		return nil, fmt.Errorf("invalid commit_linking value %q: must be %q or %q", settings.CommitLinking, CommitLinkingAlways, CommitLinkingPrompt)
	}

	// SummaryGeneration is NOT validated here — individual files may
	// legitimately contain only a model (provider comes from another file).
	// Validation happens after merge in Load().

	if settings.Redaction != nil {
		if err := validateOPFSettings(settings.Redaction.OpenAIPrivacyFilter); err != nil {
			return nil, err
		}
	}

	return settings, nil
}

func loadClonePreferencesFromFile(filePath string) (*ClonePreferences, error) {
	prefs := &ClonePreferences{}

	data, err := readConfined(filePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return prefs, nil
		}
		return nil, fmt.Errorf("%w", err)
	}

	// Lenient decoding here (vs. strict via DisallowUnknownFields in
	// loadFromFile for EntireSettings). Two reasons clone preferences need
	// the looser contract:
	//   1. They are rewritten on every picker save — a newer binary can
	//      introduce a field the older binary then sees as unknown, which
	//      under strict decoding would brick settings.Load for that older
	//      binary across the whole clone.
	//   2. The file lives in .git/, so users rarely hand-edit it; the
	//      typo-silently-ignored downside is theoretical here.
	// EntireSettings stays strict because it's committed and team-edited,
	// where unknown keys usually mean typos worth surfacing immediately.
	//
	// Unknown keys are kept, not dropped, so saving them back is lossless.
	// Only exact known keys reach the struct: encoding/json matches field
	// names case-insensitively, so decoding the whole object would let a case
	// variant set a field and also be kept as unknown.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing preferences file: %w", err)
	}
	knownKeys := clonePreferencesJSONKeys()
	known := make(map[string]json.RawMessage, len(raw))
	for key, value := range raw {
		if _, ok := knownKeys[key]; ok {
			known[key] = value
			continue
		}
		if prefs.unknown == nil {
			prefs.unknown = make(map[string]json.RawMessage)
		}
		prefs.unknown[key] = value
	}
	knownData, err := json.Marshal(known)
	if err != nil {
		return nil, fmt.Errorf("parsing preferences file: %w", err)
	}
	if err := json.Unmarshal(knownData, prefs); err != nil {
		return nil, fmt.Errorf("parsing preferences file: %w", err)
	}
	return prefs, nil
}

// clonePreferencesJSONKeys holds the JSON key of every ClonePreferences
// field, so a new field is recognized without a second list to update.
var clonePreferencesJSONKeys = sync.OnceValue(func() map[string]struct{} {
	t := reflect.TypeFor[ClonePreferences]()
	keys := make(map[string]struct{}, t.NumField())
	for field := range t.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "" || name == "-" {
			continue
		}
		keys[name] = struct{}{}
	}
	return keys
})

func saveClonePreferencesToFile(prefs *ClonePreferences, filePath string) error {
	if prefs == nil {
		prefs = &ClonePreferences{}
	}
	data, err := marshalClonePreferences(prefs)
	if err != nil {
		return fmt.Errorf("marshaling preferences: %w", err)
	}

	if err := writeClonePreferencesAtomic(filePath, data, 0o644); err != nil {
		return fmt.Errorf("writing preferences file: %w", err)
	}
	return nil
}

// marshalClonePreferences writes the modeled fields and then the unknown keys
// loaded with them. Loading never keeps a modeled key as unknown, so the two
// sets cannot collide.
func marshalClonePreferences(prefs *ClonePreferences) ([]byte, error) {
	if len(prefs.unknown) == 0 {
		return jsonutil.MarshalIndentWithNewline(prefs, "", "  ") //nolint:wrapcheck // caller wraps
	}
	modeled, err := json.Marshal(prefs)
	if err != nil {
		return nil, err //nolint:wrapcheck // caller wraps
	}
	merged := make(map[string]json.RawMessage, len(prefs.unknown))
	if err := json.Unmarshal(modeled, &merged); err != nil {
		return nil, err //nolint:wrapcheck // caller wraps
	}
	for key, value := range prefs.unknown {
		merged[key] = value
	}
	return jsonutil.MarshalIndentWithNewline(merged, "", "  ") //nolint:wrapcheck // caller wraps
}

// mergeReviewProfiles overlays src review profiles onto base by name, returning
// a new map. A profile from a higher-precedence layer (src) overrides the
// same-named one from a lower layer (base), but profiles unique to each layer
// are all preserved. This lets a team keep shared profiles in
// .entire/settings.json while individuals add or override profiles in
// clone-local preferences or .entire/settings.local.json, without one layer
// hiding the others' profiles.
//
// Neither input map is mutated: callers (and the maps they own, e.g. a freshly
// loaded ClonePreferences) can rely on their maps being left untouched. The
// result is always a fresh, non-nil map (empty when both inputs are empty), so
// callers never receive nil from a non-nil input.
func mergeReviewProfiles(base, src map[string]ReviewProfileConfig) map[string]ReviewProfileConfig {
	out := make(map[string]ReviewProfileConfig, len(base))
	for name, cfg := range base {
		out[name] = cfg
	}
	for name, cfg := range src {
		out[name] = cfg
	}
	return out
}

func modifyClonePreferencesFile(filePath string, fn func(*ClonePreferences) error) error {
	// Clone preferences live in the git common dir, not under .entire, so the
	// directory and lock go through gitdir's root for that clone. Resolving from
	// the file's own path keeps the ClonePreferencesPath API unchanged.
	root, name, err := clonePreferencesRoot(filePath)
	if err != nil {
		return err
	}
	if dir := path.Dir(name); dir != "." {
		if err := osroot.MkdirAllNoSymlink(root, dir, 0o750); err != nil {
			return fmt.Errorf("creating preferences directory: %w", err)
		}
	}
	release, err := flock.AcquireIn(root, name+".lock")
	if err != nil {
		return fmt.Errorf("lock preferences file: %w", err)
	}
	defer release()

	prefs, err := loadClonePreferencesFromFile(filePath)
	if err != nil {
		return err
	}
	if err := fn(prefs); err != nil {
		return err
	}
	return saveClonePreferencesToFile(prefs, filePath)
}

// clonePreferencesRoot returns the git common dir's root and the preferences
// file's name inside it.
//
// The common dir is recovered by removing ClonePreferencesFile from the end of
// filePath, not by walking up a fixed number of parents. Both produce the same
// string today; the difference is what happens when they are wrong. The old
// filepath.Dir(filepath.Dir(abs)) form silently anchored one directory too high
// or too low the moment ClonePreferencesFile gained or lost a component, and it
// made gitdir.OpenPathIn's containment check vacuous — the base was derived from
// the very path being checked against it, so `rel` was "entire/preferences.json"
// by construction and the check could never fire. Trimming a compile-time
// constant is a shape assertion instead: a path that is not
// <git-common-dir>/entire/preferences.json is refused rather than opened
// somewhere else.
func clonePreferencesRoot(filePath string) (*os.Root, string, error) {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve preferences path: %w", err)
	}
	suffix := string(filepath.Separator) + filepath.FromSlash(ClonePreferencesFile)
	commonDir, ok := strings.CutSuffix(abs, suffix)
	if !ok || commonDir == "" {
		return nil, "", fmt.Errorf("%q is not a %s inside a git common dir", filePath, ClonePreferencesFile)
	}
	root, name, err := gitdir.OpenPathIn(commonDir, abs)
	if err != nil {
		return nil, "", fmt.Errorf("open git common dir: %w", err)
	}
	return root, name, nil
}

// applyClonePreferenceAgentConfigs overlays clone-local reviewer configs on
// the effective profiles. It runs after the local file is merged, since that
// file replaces a profile it defines; a config the local file sets itself
// wins, including a null, which clears the clone-local one.
func applyClonePreferenceAgentConfigs(settings *EntireSettings, prefs *ClonePreferences, localData []byte) {
	if prefs == nil {
		return
	}
	var localRaw map[string]json.RawMessage
	if len(localData) > 0 && json.Unmarshal(localData, &localRaw) != nil {
		localRaw = nil
	}
	for name, workers := range prefs.ReviewAgentConfigs {
		profile, ok := settings.ReviewProfiles[name]
		if !ok {
			continue
		}
		agents := make(map[string]ReviewConfig, len(profile.Agents))
		for worker, cfg := range profile.Agents {
			if agentCfg, ok := workers[worker]; ok && !rawHasKey(localRaw, "review_profiles", name, "agents", worker, "config") {
				cfg.Config = agentCfg
			}
			agents[worker] = cfg
		}
		profile.Agents = agents
		settings.ReviewProfiles[name] = profile
	}
}

func applyClonePreferences(settings *EntireSettings, prefs *ClonePreferences) {
	if prefs == nil {
		return
	}
	if prefs.ReviewProfiles != nil {
		settings.ReviewProfiles = mergeReviewProfiles(settings.ReviewProfiles, prefs.ReviewProfiles)
	}
	if prefs.ReviewDefaultProfile != "" {
		settings.ReviewDefaultProfile = prefs.ReviewDefaultProfile
	}
	if prefs.Review != nil {
		settings.Review = prefs.Review
	}
	if prefs.ReviewFixAgent != "" {
		settings.ReviewFixAgent = prefs.ReviewFixAgent
	}
}

// mergeJSON merges JSON data into existing settings.
// Most fields only apply non-zero values from JSON. The review map is replaced
// whenever the key is present, so override files can clear or fully replace
// project-level review configuration.
func mergeJSON(settings *EntireSettings, data []byte) error {
	// Validate that there are no unknown keys using strict decoding.
	var temp EntireSettings
	if err := decodeSettingsStrict(data, &temp); err != nil {
		return fmt.Errorf("parsing JSON: %w", err)
	}

	// Parse into a map to check which fields are present.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing JSON: %w", err)
	}

	if err := mergeScalarFields(settings, raw); err != nil {
		return err
	}
	if err := mergeStrategyOptions(settings, raw); err != nil {
		return err
	}
	if err := mergeSummaryGeneration(settings, raw); err != nil {
		return err
	}
	if err := mergeCommitLinking(settings, raw); err != nil {
		return err
	}
	if profilesRaw, ok := raw["review_profiles"]; ok {
		var profiles map[string]ReviewProfileConfig
		if err := json.Unmarshal(profilesRaw, &profiles); err != nil {
			return fmt.Errorf("parsing review_profiles field: %w", err)
		}
		// Merge per-profile so a local override file adds to / overrides shared
		// profiles by name rather than replacing the whole set.
		settings.ReviewProfiles = mergeReviewProfiles(settings.ReviewProfiles, profiles)
	}
	if reviewRaw, ok := raw["review"]; ok {
		var review map[string]ReviewConfig
		if err := json.Unmarshal(reviewRaw, &review); err != nil {
			return fmt.Errorf("parsing review field: %w", err)
		}
		settings.Review = review
	}

	// Merge redaction sub-fields if present (field-level, not wholesale replace).
	if redactionRaw, ok := raw["redaction"]; ok {
		if settings.Redaction == nil {
			settings.Redaction = &RedactionSettings{}
		}
		if err := mergeRedaction(settings.Redaction, redactionRaw); err != nil {
			return fmt.Errorf("parsing redaction field: %w", err)
		}
	}

	if err := mergeInvestigate(settings, raw); err != nil {
		return err
	}

	return nil
}

// mergeInvestigate carries a deprecated "investigate" key across the merge
// unparsed. Nothing reads the value; the merge exists so an override layer
// that still carries the key produces the same settings object as before,
// rather than the key silently reappearing from a lower layer.
func mergeInvestigate(settings *EntireSettings, raw map[string]json.RawMessage) error {
	investigateRaw, ok := raw["investigate"]
	if !ok {
		return nil
	}
	settings.Investigate = investigateRaw
	return nil
}

// mergeScalarFields merges simple bool, *bool, string, and int fields from raw JSON.
func mergeScalarFields(settings *EntireSettings, raw map[string]json.RawMessage) error {
	if err := mergeRawBool(raw, "enabled", &settings.Enabled); err != nil {
		return err
	}
	// "local_dev" is deliberately absent — a deprecated no-op, see
	// EntireSettings.LocalDev.
	if err := mergeRawBool(raw, "absolute_git_hook_path", &settings.AbsoluteGitHookPath); err != nil {
		return err
	}
	if err := mergeRawBool(raw, "external_agents", &settings.ExternalAgents); err != nil {
		return err
	}
	if err := mergeRawBool(raw, recordGrokBotKey, &settings.RecordGrokBot); err != nil {
		return err
	}
	if err := mergeRawBool(raw, "vercel", &settings.Vercel); err != nil {
		return err
	}
	if err := mergeRawBool(raw, "disable_session_intent", &settings.DisableSessionIntent); err != nil {
		return err
	}
	if err := mergeRawBoolPtr(raw, "telemetry", &settings.Telemetry); err != nil {
		return err
	}
	if err := mergeRawBoolPtr(raw, "sign_checkpoint_commits", &settings.SignCheckpointCommits); err != nil {
		return err
	}
	if err := mergeRawStringNonEmpty(raw, "log_level", &settings.LogLevel); err != nil {
		return err
	}
	if err := mergeRawStringNonEmpty(raw, "review_default_profile", &settings.ReviewDefaultProfile); err != nil {
		return err
	}
	if err := mergeRawStringNonEmpty(raw, "review_fix_agent", &settings.ReviewFixAgent); err != nil {
		return err
	}
	if err := mergeRawInt(raw, "summary_timeout_seconds", &settings.SummaryTimeoutSeconds); err != nil {
		return err
	}
	if err := mergeRawStringSlice(raw, "allow_symlinked_agent_dirs", &settings.AllowSymlinkedAgentDirs); err != nil {
		return err
	}
	return nil
}

// mergeRawStringSlice replaces dst when key is present, rather than appending.
//
// Replacement is the only sensible merge for allow_symlinked_agent_dirs: the
// list is the complete set of directories this developer vouches for, and
// appending would let the project layer contribute entries to a grant only the
// local layer is trusted to make. An explicit empty list therefore means
// "vouch for nothing", which is a thing a user can want to say.
func mergeRawStringSlice(raw map[string]json.RawMessage, key string, dst *[]string) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	var parsed []string
	if err := json.Unmarshal(v, &parsed); err != nil {
		return fmt.Errorf("parsing %s: %w", key, err)
	}
	*dst = parsed
	return nil
}

func mergeRawBool(raw map[string]json.RawMessage, key string, dst *bool) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	return unmarshalField(key, v, dst)
}

func mergeRawBoolPtr(raw map[string]json.RawMessage, key string, dst **bool) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	var b bool
	if err := unmarshalField(key, v, &b); err != nil {
		return err
	}
	*dst = &b
	return nil
}

func mergeRawStringNonEmpty(raw map[string]json.RawMessage, key string, dst *string) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	var s string
	if err := unmarshalField(key, v, &s); err != nil {
		return err
	}
	if s != "" {
		*dst = s
	}
	return nil
}

func mergeRawInt(raw map[string]json.RawMessage, key string, dst *int) error {
	v, ok := raw[key]
	if !ok {
		return nil
	}
	return unmarshalField(key, v, dst)
}

func unmarshalField(key string, data json.RawMessage, dst any) error {
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("parsing %s field: %w", key, err)
	}
	return nil
}

func mergeStrategyOptions(settings *EntireSettings, raw map[string]json.RawMessage) error {
	optionsRaw, ok := raw["strategy_options"]
	if !ok {
		return nil
	}
	var opts map[string]any
	if err := unmarshalField("strategy_options", optionsRaw, &opts); err != nil {
		return err
	}
	if settings.StrategyOptions == nil {
		settings.StrategyOptions = opts
	} else {
		for k, v := range opts {
			settings.StrategyOptions[k] = v
		}
	}
	return nil
}

func mergeSummaryGeneration(settings *EntireSettings, raw map[string]json.RawMessage) error {
	summaryRaw, ok := raw["summary_generation"]
	if !ok {
		return nil
	}
	if settings.SummaryGeneration == nil {
		settings.SummaryGeneration = &SummaryGenerationSettings{}
	}

	var summaryFields map[string]json.RawMessage
	if err := unmarshalField("summary_generation", summaryRaw, &summaryFields); err != nil {
		return err
	}

	_, modelInOverride := summaryFields["model"]

	if providerRaw, ok := summaryFields["provider"]; ok {
		var provider string
		if err := unmarshalField("summary_generation.provider", providerRaw, &provider); err != nil {
			return err
		}
		// If the override switches providers without also setting a model,
		// the base's model was tuned to the old provider and would likely
		// cause a runtime failure when handed to the new one (e.g. codex
		// rejecting "sonnet"). Clear it so the new provider falls back to
		// its own default.
		if provider != settings.SummaryGeneration.Provider && !modelInOverride {
			settings.SummaryGeneration.Model = ""
		}
		settings.SummaryGeneration.Provider = provider
	}

	if modelRaw, ok := summaryFields["model"]; ok {
		var model string
		if err := unmarshalField("summary_generation.model", modelRaw, &model); err != nil {
			return err
		}
		settings.SummaryGeneration.Model = model
	}
	return nil
}

func mergeCommitLinking(settings *EntireSettings, raw map[string]json.RawMessage) error {
	commitLinkingRaw, ok := raw["commit_linking"]
	if !ok {
		return nil
	}
	var cl string
	if err := unmarshalField("commit_linking", commitLinkingRaw, &cl); err != nil {
		return err
	}
	if cl == "" {
		return nil
	}
	switch cl {
	case CommitLinkingAlways, CommitLinkingPrompt:
		settings.CommitLinking = cl
	default:
		return fmt.Errorf("invalid commit_linking value %q: must be %q or %q", cl, CommitLinkingAlways, CommitLinkingPrompt)
	}
	return nil
}

// mergeRedaction merges redaction overrides into existing RedactionSettings.
// Only fields present in the override JSON are applied.
func mergeRedaction(dst *RedactionSettings, data json.RawMessage) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing redaction: %w", err)
	}
	if piiRaw, ok := raw["pii"]; ok {
		if dst.PII == nil {
			dst.PII = &PIISettings{}
		}
		if err := mergePIISettings(dst.PII, piiRaw); err != nil {
			return err
		}
	}
	if csRaw, ok := raw["custom_redactions"]; ok {
		if err := mergeStringMap(&dst.CustomRedactions, csRaw, "redaction.custom_redactions"); err != nil {
			return err
		}
	}
	if opfRaw, ok := raw["openai_privacy_filter"]; ok {
		if dst.OpenAIPrivacyFilter == nil {
			dst.OpenAIPrivacyFilter = &OPFSettings{}
		}
		if err := mergeOPFSettings(dst.OpenAIPrivacyFilter, opfRaw); err != nil {
			return err
		}
	}
	localImages, declared, err := imageModeFromRaw(raw)
	if err != nil {
		return err
	}
	if declared {
		// The merged mode goes into the old keys, not Images: callers save
		// merged settings back to a file, and older CLIs reject one that
		// contains "images".
		merged := mergeImageModes(dst.ImageMode(), localImages)
		dst.Images = ""
		dst.DropImages = merged == ImagesDrop
		dst.ExternalizeImages = merged == ImagesExternalize
	}

	// Scanner engine selection affects everyone who reads the repo's
	// checkpoints, so it is honored from the committed settings file only.
	for _, k := range []string{scannerBetterleaks, scannerGoredact} {
		if _, ok := raw[k]; ok {
			slog.Warn("redaction scanner settings are ignored in settings.local.json; set them in .entire/settings.json",
				slog.String("key", "redaction."+k))
		}
	}

	return nil
}

// validateOPFSettings rejects unknown category names so typos surface at
// parse time. Silent zero-detection of a privacy category is effectively
// a correctness bug — the user thinks they're protected but they're not.
func validateOPFSettings(opf *OPFSettings) error {
	if opf == nil {
		return nil
	}
	for name := range opf.Categories {
		if !redact.IsKnownOPFCategory(name) {
			return fmt.Errorf("openai_privacy_filter.categories has unknown key %q (see docs/security-and-privacy.md for the supported set)", name)
		}
	}
	if opf.TimeoutSeconds < 0 {
		return fmt.Errorf("openai_privacy_filter.timeout_seconds must be greater than or equal to 0 (got %d)", opf.TimeoutSeconds)
	}
	switch opf.PromptDefault {
	case "", OPFPromptAsk, OPFPromptNever, OPFPromptAlways:
		// ok
	default:
		return fmt.Errorf("openai_privacy_filter.prompt_default must be one of %q, %q, %q (got %q)",
			OPFPromptAsk, OPFPromptNever, OPFPromptAlways, opf.PromptDefault)
	}
	return nil
}

// mergeOPFSettings merges OPF overrides into existing OPFSettings. Only
// fields present in the override JSON are applied; missing fields preserve
// the base value.
func mergeOPFSettings(dst *OPFSettings, data json.RawMessage) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing openai_privacy_filter: %w", err)
	}
	if v, ok := raw["enabled"]; ok {
		if err := json.Unmarshal(v, &dst.Enabled); err != nil {
			return fmt.Errorf("parsing openai_privacy_filter.enabled: %w", err)
		}
	}
	if v, ok := raw["categories"]; ok {
		var cats map[string]bool
		if err := json.Unmarshal(v, &cats); err != nil {
			return fmt.Errorf("parsing openai_privacy_filter.categories: %w", err)
		}
		if dst.Categories == nil {
			dst.Categories = make(map[string]bool, len(cats))
		}
		for k, b := range cats {
			dst.Categories[k] = b
		}
	}
	if v, ok := raw["command"]; ok {
		if err := json.Unmarshal(v, &dst.Command); err != nil {
			return fmt.Errorf("parsing openai_privacy_filter.command: %w", err)
		}
	}
	if v, ok := raw["timeout_seconds"]; ok {
		if err := json.Unmarshal(v, &dst.TimeoutSeconds); err != nil {
			return fmt.Errorf("parsing openai_privacy_filter.timeout_seconds: %w", err)
		}
	}
	if v, ok := raw["prompt_default"]; ok {
		if err := json.Unmarshal(v, &dst.PromptDefault); err != nil {
			return fmt.Errorf("parsing openai_privacy_filter.prompt_default: %w", err)
		}
	}
	return validateOPFSettings(dst)
}

// mergePIISettings merges PII overrides into existing PIISettings.
// Only fields present in the override JSON are applied; missing fields
// are preserved from the base settings.
func mergePIISettings(dst *PIISettings, data json.RawMessage) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing pii: %w", err)
	}
	if v, ok := raw["enabled"]; ok {
		if err := json.Unmarshal(v, &dst.Enabled); err != nil {
			return fmt.Errorf("parsing pii.enabled: %w", err)
		}
	}
	if v, ok := raw["email"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return fmt.Errorf("parsing pii.email: %w", err)
		}
		dst.Email = &b
	}
	if v, ok := raw["phone"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return fmt.Errorf("parsing pii.phone: %w", err)
		}
		dst.Phone = &b
	}
	if v, ok := raw["address"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return fmt.Errorf("parsing pii.address: %w", err)
		}
		dst.Address = &b
	}
	if v, ok := raw["ip"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return fmt.Errorf("parsing pii.ip: %w", err)
		}
		dst.IP = &b
	}
	if v, ok := raw["custom_patterns"]; ok {
		if err := mergeStringMap(&dst.CustomPatterns, v, "pii.custom_patterns"); err != nil {
			return err
		}
	}
	return nil
}

// mergeStringMap unmarshals raw into a string map and merges it into dst,
// adopting the parsed map wholesale when dst is nil. field names the setting
// in parse errors.
func mergeStringMap(dst *map[string]string, raw json.RawMessage, field string) error {
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("parsing %s: %w", field, err)
	}
	if *dst == nil {
		*dst = m
		return nil
	}
	for k, v := range m {
		(*dst)[k] = v
	}
	return nil
}

// IsSetUp returns true if Entire has been set up in the current repository.
// This checks if .entire/settings.json exists.
// Use this to avoid creating files/directories in repos where Entire was never enabled.
func IsSetUp(ctx context.Context) bool {
	return entireFileExists(ctx, SettingsName)
}

// FilesPresent reports whether each settings file exists, keeping an access
// failure distinct from absence. IsSetUp and IsSetUpLocal collapse both into
// false, which is right for a gate but wrong for `entire status`, whose whole
// job is to say why it cannot see something.
func FilesPresent(ctx context.Context) (project, local bool, err error) {
	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("cannot access %s: %w", paths.EntireDir, err)
	}
	project, err = fileExists(root, SettingsName)
	if err != nil {
		return false, false, fmt.Errorf("cannot access project settings file: %w", err)
	}
	local, err = fileExists(root, SettingsLocalName)
	if err != nil {
		return false, false, fmt.Errorf("cannot access local settings file: %w", err)
	}
	return project, local, nil
}

func fileExists(root *os.Root, name string) (bool, error) {
	if _, err := root.Lstat(name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err //nolint:wrapcheck // caller names the file
	}
	return true, nil
}

// IsSetUpLocal returns true if .entire/settings.local.json exists. Callers that
// pick a write target need the two scopes separately, which IsSetUpAny folds
// together.
func IsSetUpLocal(ctx context.Context) bool {
	return entireFileExists(ctx, SettingsLocalName)
}

// IsSetUpAny returns true if Entire has been set up for the current
// repository, in any tier: .entire/settings.json, .entire/settings.local.json,
// or the user settings file.
//
// The third one is not optional. Both .entire files live in the WORKTREE, and
// a linked worktree of a repository configured only outside it has neither —
// `git worktree add` copies no untracked file, and there is no hook that fires
// when a worktree is created. Answering from those two alone therefore reports
// "never set up" in a tree whose hooks are installed and firing (they live in
// the git common dir, which every worktree shares), and every one of them
// becomes a silent no-op that drops all capture. That is the same failure
// IsSetUpAndEnabled's doc comment describes for `enable --local`, reached by
// adding a worktree instead of by checking the wrong file.
//
// The local file counts only when it claims the repository (see
// localClaimsSetUp): Entire writes keys such as commit_linking there on its
// own in a repository on only through global enable, and that file must not
// keep the repository "set up" once global enable is off.
func IsSetUpAny(ctx context.Context) bool {
	if IsSetUp(ctx) {
		return true
	}
	root, err := paths.WorktreeRoot(ctx)
	if err != nil {
		// No resolvable worktree means nothing to match a repos entry or a
		// local file against.
		return false
	}
	return localClaimsSetUp(ctx, root) || UserTierConfiguresRepo(ctx, root)
}

// LocalClaimsSetUp reports whether the developer claimed the repository at
// worktreeRoot through .entire/settings.local.json (see localClaimsSetUp).
// It reads only that file, so it works when the merged settings do not load.
func LocalClaimsSetUp(ctx context.Context, worktreeRoot string) bool {
	return localClaimsSetUp(ctx, worktreeRoot)
}

// localClaimsSetUp reports whether .entire/settings.local.json is present,
// honored (not rejected as tracked, the rule Load applies), and carries an
// `enabled` key, which `entire enable` and `entire disable` write.
func localClaimsSetUp(ctx context.Context, worktreeRoot string) bool {
	_, localPath := worktreeSettingsPaths(worktreeRoot)
	data, err := readConfined(localPath)
	if err != nil {
		return false
	}
	if classifyLocalSettings(ctx, localPath) == localTracked {
		return false
	}
	return localSetsEnabled(data)
}

// entireFileExists reports whether name exists directly under .entire. Lstat,
// not Stat: a settings file that is a dangling symlink still counts as "set up"
// here, exactly as it did before, and the root refuses to follow one out of
// .entire regardless.
func entireFileExists(ctx context.Context, name string) bool {
	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		return false
	}
	_, err = root.Lstat(name)
	return err == nil
}

// IsSetUpAndEnabled returns true if Entire is both set up and enabled.
// "Set up" spans either scope — .entire/settings.json OR
// .entire/settings.local.json — so it must check IsSetUpAny, not IsSetUp.
// `entire enable --local` writes only settings.local.json and never creates the
// base file; gating on the base file alone would treat such a local-only repo
// as inactive and make every hook a silent no-op, dropping all checkpoint
// capture for that documented workflow. The IsSetUpAny guard is still required
// so a never-enabled repo (no settings file in any scope) is not treated as
// enabled by Load's default Enabled: true. Any settings read error is treated
// as disabled (fail closed).
// Use this for hooks that should be no-ops when Entire is not active.
func IsSetUpAndEnabled(ctx context.Context) bool {
	if !IsSetUpAny(ctx) {
		return false
	}
	s, err := Load(ctx)
	if err != nil {
		return false
	}
	return s.Enabled
}

// IsFilteredFetchesEnabled checks if filtered fetches should be used.
// When enabled, filtered fetches always resolve remote names to URLs first so
// git does not persist promisor settings onto named remotes in local config.
// Returns false by default.
func IsFilteredFetchesEnabled(ctx context.Context) bool {
	s, err := Load(ctx)
	if err != nil {
		return false
	}
	return s.IsFilteredFetchesEnabled()
}

// IsTelemetryEnabled reports whether the user opted in to anonymous usage
// analytics. Telemetry is opt-in: an absent key means no, so every tracker
// call site must gate on this rather than on Telemetry being non-nil. Does not
// consider ENTIRE_TELEMETRY_OPTOUT — the trackers honor that env opt-out
// themselves (telemetry.IsEnvOptedOut).
func (s *EntireSettings) IsTelemetryEnabled() bool {
	return s != nil && s.Telemetry != nil && *s.Telemetry
}

// IsSummarizeEnabled checks if auto-summarize is enabled in settings.
// Returns false by default if settings cannot be loaded or the key is missing.
func IsSummarizeEnabled(ctx context.Context) bool {
	settings, err := Load(ctx)
	if err != nil {
		return false
	}
	return settings.IsSummarizeEnabled()
}

// ImageMode is how stored transcripts handle images (redaction.images).
type ImageMode string

const (
	// ImagesInline keeps images in the transcript. The default.
	ImagesInline ImageMode = "inline"
	// ImagesExternalize lifts inline base64 images into the checkpoint's
	// assets/ store. Restore re-injects them.
	ImagesExternalize ImageMode = "externalize"
	// ImagesDrop replaces every image with a 1x1 placeholder, so no image
	// reaches the repository.
	ImagesDrop ImageMode = "drop"
)

// imageModeStrictness orders modes so that a file setting both the new key and
// an old one resolves to the stricter.
var imageModeStrictness = map[ImageMode]int{ImagesInline: 0, ImagesExternalize: 1, ImagesDrop: 2}

func stricterImageMode(a, b ImageMode) ImageMode {
	if imageModeStrictness[b] > imageModeStrictness[a] {
		return b
	}
	return a
}

// UnmarshalJSON accepts only the three modes. encoding/json calls it only for
// a key that is present, including an explicit null, so rejecting null and ""
// here keeps them from reading as unset.
func (m *ImageMode) UnmarshalJSON(data []byte) error {
	var v string
	if err := json.Unmarshal(data, &v); err == nil {
		if _, ok := imageModeStrictness[ImageMode(v)]; ok {
			*m = ImageMode(v)
			return nil
		}
	}
	return fmt.Errorf("invalid redaction.images value %s: must be %q, %q or %q", data, ImagesInline, ImagesExternalize, ImagesDrop)
}

// ImageMode returns the effective image mode: the strictest of images,
// externalize_images and drop_images. On merged settings the merge has
// already folded the local file's choice into the old keys.
func (r *RedactionSettings) ImageMode() ImageMode {
	if r == nil {
		return ImagesInline
	}
	mode := ImagesInline
	if r.Images != "" {
		mode = r.Images
	}
	if r.ExternalizeImages {
		mode = stricterImageMode(mode, ImagesExternalize)
	}
	if r.DropImages {
		mode = ImagesDrop
	}
	return mode
}

// imageModeFromRaw resolves the image mode a local redaction block chooses.
// declared is false when it chooses none, so the project mode stands.
// "externalize_images": false chooses inline, as it always overrode the
// project value; "drop_images": false chooses nothing, since it never could.
func imageModeFromRaw(raw map[string]json.RawMessage) (mode ImageMode, declared bool, err error) {
	mode = ImagesInline
	if imagesRaw, ok := raw["images"]; ok {
		var v ImageMode
		if err := json.Unmarshal(imagesRaw, &v); err != nil {
			return "", false, fmt.Errorf("parsing local settings: %w", err)
		}
		mode, declared = v, true
	}
	if extRaw, ok := raw["externalize_images"]; ok {
		var v bool
		if err := json.Unmarshal(extRaw, &v); err != nil {
			return "", false, fmt.Errorf("parsing redaction.externalize_images: %w", err)
		}
		declared = true
		if v {
			mode = stricterImageMode(mode, ImagesExternalize)
		}
	}
	if dropRaw, ok := raw["drop_images"]; ok {
		var v bool
		if err := json.Unmarshal(dropRaw, &v); err != nil {
			return "", false, fmt.Errorf("parsing redaction.drop_images: %w", err)
		}
		if v {
			mode, declared = ImagesDrop, true
		}
	}
	return mode, declared, nil
}

// mergeImageModes combines the project and local modes. Drop in either file
// wins: a local file must not store images the committed settings keep out of
// the repository. Otherwise the local file overrides.
func mergeImageModes(project, local ImageMode) ImageMode {
	if project == ImagesDrop {
		return ImagesDrop
	}
	return local
}

// IsImageExternalizationEnabled reports whether inline base64 images should be
// lifted out of transcripts into the checkpoint asset store: redaction.images
// is "externalize", or the ENTIRE_EXTERNALIZE_IMAGES=1 env override (handy for
// testing/rollout). Off by default.
//
// Always off while image dropping is on: a dropped image must not be stored as
// an asset either.
func IsImageExternalizationEnabled(ctx context.Context) bool {
	envRequested := false
	if v := os.Getenv("ENTIRE_EXTERNALIZE_IMAGES"); v == "1" || v == "true" {
		envRequested = true
	}
	if IsImageDropEnabled(ctx) {
		if envRequested {
			warnExternalizeIgnoredOnce.Do(func() {
				logging.Warn(ctx, "ENTIRE_EXTERNALIZE_IMAGES is ignored while redaction.images is drop")
			})
		}
		return false
	}
	if envRequested {
		return true
	}
	s, err := Load(ctx)
	return err == nil && s.Redaction.ImageMode() == ImagesExternalize
}

var warnExternalizeIgnoredOnce sync.Once

// IsImageDropEnabled reports whether images are replaced with a placeholder in
// stored transcripts (redaction.images "drop", off by default). Settings that
// fail to load count as enabled when either file declares a redaction block,
// since that block could hold the setting.
func IsImageDropEnabled(ctx context.Context) bool {
	s, err := Load(ctx)
	if err != nil {
		return DeclaresRedaction(ctx)
	}
	return s.Redaction.ImageMode() == ImagesDrop
}

// DeclaresRedaction reports whether either settings file has a top-level
// "redaction" key, read raw for callers whose typed load just failed.
// Unreadable files count as declaring it: they could.
func DeclaresRedaction(ctx context.Context) bool {
	for _, load := range []func(context.Context) (string, map[string]json.RawMessage, bool, error){
		LoadProjectRaw, LoadLocalRaw,
	} {
		_, raw, _, err := load(ctx)
		if err != nil {
			return true
		}
		if _, ok := raw["redaction"]; ok {
			return true
		}
	}
	return false
}

// IsSummarizeEnabled checks if auto-summarize is enabled in this settings instance.
func (s *EntireSettings) IsSummarizeEnabled() bool {
	if s.StrategyOptions == nil {
		return false
	}
	summarizeOpts, ok := s.StrategyOptions["summarize"].(map[string]any)
	if !ok {
		return false
	}
	enabled, ok := summarizeOpts["enabled"].(bool)
	if !ok {
		return false
	}
	return enabled
}

// CheckpointRemoteConfig holds the structured checkpoint remote configuration.
// Stored in strategy_options.checkpoint_remote as {"provider": "github", "repo": "org/repo"}.
// The json tags are load bearing even though GetCheckpointRemote builds this
// by hand from strategy_options: the user settings file decodes INTO it
// directly, under DisallowUnknownFields. Without tags, Go's case-insensitive
// field matching would accept "Provider" and "provider" alike, so the schema a
// user is told to write would not be the only one that works.
type CheckpointRemoteConfig struct {
	Provider string `json:"provider"` // e.g., "github"
	Repo     string `json:"repo"`     // e.g., "org/checkpoints-repo"
}

// Owner returns the owner portion of the repo field (before the slash).
// Returns empty string if the repo field doesn't contain a slash.
func (c *CheckpointRemoteConfig) Owner() string {
	parts := strings.SplitN(c.Repo, "/", 2)
	if len(parts) < 2 {
		return ""
	}
	return parts[0]
}

// HasCheckpointRemoteKey reports whether a checkpoint_remote entry exists in
// strategy options at all — deliberately including malformed entries that
// GetCheckpointRemote rejects (it returns nil for absent AND malformed, so it
// cannot distinguish "no intent" from "botched intent"). Presence in any form
// means the user intends a checkpoint remote.
func (s *EntireSettings) HasCheckpointRemoteKey() bool {
	if s.StrategyOptions == nil {
		return false
	}
	_, ok := s.StrategyOptions["checkpoint_remote"]
	return ok
}

// CheckpointRemoteIsLocalOnly reports whether a checkpoint_remote entry is
// present in .entire/settings.local.json.
//
// That file is gitignored and per-clone, so a checkpoint_remote living there
// is this developer's own explicit choice. Callers use this to distinguish
// "I configured where my checkpoints go" from "I inherited a committed setting
// that points at the upstream project's checkpoint repo".
//
// The filename alone does not establish that — see localLayerTrackedReason.
// This reads the file directly rather than through Load, so it repeats the
// tracked check the loader applies to the local layer —
// without it, the ownership signal this gates could be inherited from the very
// upstream it is meant to distinguish.
//
// The DEEP (index AND HEAD) check, like the OPF command and unlike the layer
// as a whole: this predicate overrides the checkpoint-remote ownership check
// on both directions of checkpoint traffic, so being wrong means routing
// session transcripts to a repository we cannot confirm is ours, not losing a
// preference. The cost falls only on repos that actually have a local file
// with the key, and the probe is memoized per process.
//
// Best-effort: an unreadable, malformed, or unverifiable local file reports
// false, which is the conservative answer (callers then fall back to weaker
// ownership signals).
func CheckpointRemoteIsLocalOnly(ctx context.Context) bool {
	path, raw, exists, err := LoadLocalRaw(ctx)
	if err != nil || !exists {
		return false
	}
	if !rawHasKey(raw, "strategy_options", "checkpoint_remote") {
		return false
	}
	return classifyLocalSettingsDeep(ctx, path) == localOwn
}

// CheckpointRemoteLocalClaimRejection explains why writing a local declaration
// cannot establish ownership. Check both index and HEAD, even before the local
// file exists, so a staged removal cannot turn inherited settings into consent.
func CheckpointRemoteLocalClaimRejection(ctx context.Context) string {
	path, _, _, err := LoadLocalRaw(ctx)
	if err != nil {
		return "Cannot read .entire/settings.local.json; fix the local settings file before confirming this checkpoint store"
	}
	switch classifyLocalSettingsDeep(ctx, path) {
	case localTracked:
		return ".entire/settings.local.json is tracked in the index or HEAD, so it is not your own untracked settings file. Untrack it, commit its removal from Git, and keep your local copy ignored before confirming this checkpoint store"
	case localUnverifiable:
		return "Cannot verify that .entire/settings.local.json is your own untracked settings file; fix repository access before confirming this checkpoint store"
	case localOwn:
		return ""
	}
	return ""
}

// GetCheckpointRemote returns the configured checkpoint remote.
// Expects a structured object: {"provider": "github", "repo": "org/repo"}.
// Returns nil if not configured, wrong type, or missing required fields.
func (s *EntireSettings) GetCheckpointRemote() *CheckpointRemoteConfig {
	config, _ := s.parseCheckpointRemote()
	return config
}

// parseCheckpointRemote is the one reader of strategy_options.checkpoint_remote:
// the usable config, or why the entry present is unusable. Absent or null is
// (nil, "").
// GetCheckpointRemote and MalformedCheckpointRemote are both built on it, so
// the reason status gives can never disagree with what the reader rejected.
//
// The reason quotes the repo value as written; callers rendering it to a
// terminal must sanitize it, since it may be repository-controlled.
func (s *EntireSettings) parseCheckpointRemote() (*CheckpointRemoteConfig, string) {
	if s == nil || s.StrategyOptions == nil {
		return nil, ""
	}
	val, ok := s.StrategyOptions["checkpoint_remote"]
	// A JSON null names no store, so it is not a malformed one: in a
	// developer's own layer it is how they unset the project's store for their
	// clone (the merge copies the null over the committed value), and
	// withholding it would keep their checkpoints local. Pushes fall back for
	// it as on main. HasCheckpointRemoteKey still counts it as present.
	if !ok || val == nil {
		return nil, ""
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, "checkpoint_remote is not an object"
	}
	provider, _ := m["provider"].(string) //nolint:errcheck // a non-string reads as missing
	repo, _ := m["repo"].(string)         //nolint:errcheck // a non-string reads as missing
	switch {
	case provider == "":
		return nil, "checkpoint_remote has no provider"
	case repo == "":
		return nil, "checkpoint_remote has no repo"
	}
	// Surrounding whitespace is a typo, not a different repository: trimmed,
	// so it does not read as unconfigured and send checkpoints elsewhere.
	trimmed := strings.TrimSpace(repo)
	if !ValidCheckpointRepo(trimmed) {
		return nil, fmt.Sprintf("checkpoint_remote repo %q is not a valid owner/name path", repo)
	}
	return &CheckpointRemoteConfig{Provider: provider, Repo: trimmed}, ""
}

// ValidCheckpointRepo reports whether repo is a checkpoint_remote repo path the
// checkpoint URL can be built from: at least two slash-separated segments
// (owner/name, or GitLab's group/subgroup/project), each non-empty, neither "."
// nor "..", and made only of [A-Za-z0-9._-].
//
// The value usually comes from the committed .entire/settings.json, and the
// first segment is the owner the ownership check compares against the
// repository's remotes, while the whole value is pasted into a git URL. Both
// must name the same repository. An empty owner ("/attacker/loot") gives the
// check nothing to compare, and a dot segment ("myorg/../attacker/loot") passes
// it as myorg while git normalizes the HTTPS URL to attacker/loot. The
// character allowlist also keeps out query strings, fragments and
// percent-escapes ("a%2fb/c") that a URL would reinterpret.
func ValidCheckpointRepo(repo string) bool {
	segments := strings.Split(repo, "/")
	if len(segments) < 2 {
		return false
	}
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for i := range len(segment) {
			if !isCheckpointRepoByte(segment[i]) {
				return false
			}
		}
	}
	return true
}

func isCheckpointRepoByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	default:
		return c == '.' || c == '_' || c == '-'
	}
}

// MalformedCheckpointRemote describes a checkpoint_remote entry that is present
// but that GetCheckpointRemote rejects, or returns "" when the entry is absent
// or usable. HasCheckpointRemoteKey callers cannot tell such an entry from a
// deliberate choice, so `entire status`, `entire enable` and pre-push use this
// to say the setting is being ignored and why. The repo value is quoted as
// written: callers rendering it to a terminal must sanitize it.
func (s *EntireSettings) MalformedCheckpointRemote() string {
	_, reason := s.parseCheckpointRemote()
	return reason
}

// OwnCheckpointRemoteSource names the developer-owned file the checkpoint_remote
// in effect came from: ".entire/settings.local.json" when a local file not
// proven tracked sets it, "the user settings file" when this repository's
// user-tier entry supplied it, or "" when it came from the committed settings,
// a "local" file still in HEAD but not the index, or is absent. (A local file
// in the index never reaches here: the loader drops that layer.)
//
// It answers by provenance, not by parsing, so it covers a malformed entry
// too. That is what it is for: a destination the developer wrote and mistyped
// must not fall back to the push remote (possibly a public code repository)
// the way a malformed committed entry does. The committed case keeps falling
// back, since withholding there would let any repository switch off
// checkpoint sync for everyone who clones it.
//
// The user tier counts only while the value in effect is still the one it
// wrote; a higher layer that overrides it with another value is not vouched
// for by it.
func (s *EntireSettings) OwnCheckpointRemoteSource(ctx context.Context) string {
	if s == nil || !s.HasCheckpointRemoteKey() {
		return ""
	}
	if checkpointRemoteInLocalFileNotProvenTracked(ctx) {
		return ".entire/settings.local.json"
	}
	if s.userCheckpointRemote == nil {
		return ""
	}
	m, ok := s.StrategyOptions["checkpoint_remote"].(map[string]any)
	if !ok {
		return ""
	}
	provider, _ := m["provider"].(string) //nolint:errcheck // a non-string is not what the user tier wrote
	repo, _ := m["repo"].(string)         //nolint:errcheck // a non-string is not what the user tier wrote
	if provider != s.userCheckpointRemote.Provider || repo != s.userCheckpointRemote.Repo {
		return ""
	}
	return "the user settings file"
}

// checkpointRemoteInLocalFileNotProvenTracked reports whether the local file
// sets checkpoint_remote and is not proven tracked in the index or HEAD.
//
// Deliberately looser than CheckpointRemoteIsLocalOnly, which also refuses an
// unverifiable file: that predicate grants trust to a store, so doubt must
// deny it. This one decides whether a malformed entry is withheld, the safe
// direction, so doubt counts as the developer's, as the loader does when it
// keeps an unverifiable local layer.
func checkpointRemoteInLocalFileNotProvenTracked(ctx context.Context) bool {
	path, raw, exists, err := LoadLocalRaw(ctx)
	if err != nil || !exists || !rawHasKey(raw, "strategy_options", "checkpoint_remote") {
		return false
	}
	return classifyLocalSettingsDeep(ctx, path) != localTracked
}

// SetCheckpointPushRemoteLocal records an explicit clone-local checkpoint push
// remote, preserving unrelated local fields and leaving project settings alone.
// The caller must validate that name identifies an existing git remote.
// It returns false without writing when the same local override is effective.
func SetCheckpointPushRemoteLocal(ctx context.Context, name string) (bool, error) {
	if name == "" {
		return false, errors.New("checkpoint push remote name must not be empty")
	}
	effective, err := Load(ctx)
	if err != nil {
		return false, err
	}
	if reason := effective.LocalLayerRejection(); reason != "" {
		return false, fmt.Errorf("cannot set checkpoint push remote: local settings ignored: %s", reason)
	}
	path, raw, _, err := LoadLocalRaw(ctx)
	if err != nil {
		return false, err
	}
	if raw == nil {
		return false, errors.New("local settings must be a JSON object")
	}
	options := map[string]json.RawMessage{}
	if data, exists := raw["strategy_options"]; exists {
		if err := json.Unmarshal(data, &options); err != nil {
			return false, fmt.Errorf("parsing local strategy_options: %w", err)
		}
		if options == nil {
			return false, errors.New("local strategy_options must be a JSON object")
		}
	}
	if data, exists := options["checkpoint_push_remote"]; exists {
		var current string
		if err := json.Unmarshal(data, &current); err != nil {
			return false, fmt.Errorf("parsing local checkpoint_push_remote: %w", err)
		}
		if current == name && effective.GetCheckpointPushRemote() == name {
			return false, nil
		}
	}
	options["checkpoint_push_remote"], err = json.Marshal(name)
	if err != nil {
		return false, fmt.Errorf("encoding checkpoint push remote: %w", err)
	}
	raw["strategy_options"], err = json.Marshal(options)
	if err != nil {
		return false, fmt.Errorf("encoding local strategy_options: %w", err)
	}
	if err := SaveLocalRaw(ctx, path, raw); err != nil {
		return false, err
	}
	effective, err = Load(ctx)
	if err != nil {
		return true, fmt.Errorf("verifying checkpoint push remote: %w", err)
	}
	if effective.GetCheckpointPushRemote() != name || effective.LocalLayerRejection() != "" {
		return true, errors.New("saved local checkpoint push remote is not effective")
	}
	return true, nil
}

// GetCheckpointPushRemote returns the configured checkpoint push remote name.
// Stored in strategy_options.checkpoint_push_remote as a plain git remote
// name (e.g. "origin", "private"). This selects WHICH configured remote
// carries checkpoint data — distinct from checkpoint_remote, which derives a
// dedicated URL. Returns "" if unset, empty, or not a string.
func (s *EntireSettings) GetCheckpointPushRemote() string {
	if s.StrategyOptions == nil {
		return ""
	}
	val, ok := s.StrategyOptions["checkpoint_push_remote"].(string)
	if !ok {
		return ""
	}
	return val
}

// IsFilteredFetchesEnabled checks if fetches should use --filter=blob:none.
// When enabled, filtered fetches always use resolved URLs rather than remote
// names to avoid persisting promisor settings onto named remotes.
func (s *EntireSettings) IsFilteredFetchesEnabled() bool {
	if s.StrategyOptions == nil {
		return false
	}
	val, ok := s.StrategyOptions["filtered_fetches"].(bool)
	return ok && val
}

// maxCheckpointRefListTimeout caps
// strategy_options.checkpoint_ref_list_timeout_seconds. The setting usually
// comes from a committed settings.json, so a cloned repository must not be able
// to make a names-only listing wait longer than one full checkpoint read fetch
// (remote.ReadFetchTimeout).
const maxCheckpointRefListTimeout = 2 * time.Minute

// CheckpointRefListTimeoutValue returns how long remote checkpoint discovery
// waits for each remote to list checkpoint refs, from
// strategy_options.checkpoint_ref_list_timeout_seconds. Zero means unset (the
// option is absent, not a number, or not positive) and the caller uses its
// default. Values above maxCheckpointRefListTimeout are capped to it.
func (s *EntireSettings) CheckpointRefListTimeoutValue() time.Duration {
	if s.StrategyOptions == nil {
		return 0
	}
	// JSON numbers decode into map[string]any as float64.
	secs, ok := s.StrategyOptions["checkpoint_ref_list_timeout_seconds"].(float64)
	if !ok || secs <= 0 {
		return 0
	}
	// Cap in seconds before converting so a huge value cannot overflow Duration.
	return time.Duration(min(secs, maxCheckpointRefListTimeout.Seconds()) * float64(time.Second))
}

// IsPushSessionsDisabled checks if push_sessions is disabled in settings.
// Returns true if push_sessions is explicitly set to false.
func (s *EntireSettings) IsPushSessionsDisabled() bool {
	if s.StrategyOptions == nil {
		return false
	}
	val, exists := s.StrategyOptions["push_sessions"]
	if !exists {
		return false
	}
	if boolVal, ok := val.(bool); ok {
		return !boolVal // disabled = !push_sessions
	}
	return false
}

// IsSessionIntentEnabled reports whether agent sessions are asked to publish
// their session intent: on unless disable_session_intent is set in a layer
// that decides it (see resolveSessionIntent).
func (s *EntireSettings) IsSessionIntentEnabled() bool {
	return s != nil && !s.DisableSessionIntent && !s.sessionIntentOff
}

// IsSessionIntentEnabled reports whether agent sessions are asked to publish
// their session intent. Off when settings cannot be loaded, since a person's
// opt-out cannot be read then either.
func IsSessionIntentEnabled(ctx context.Context) bool {
	s, err := Load(ctx)
	if err != nil {
		return false
	}
	return s.IsSessionIntentEnabled()
}

// IsExternalAgentsEnabled checks if external agent discovery is enabled in settings.
// Returns false by default if settings cannot be loaded or the key is missing.
func IsExternalAgentsEnabled(ctx context.Context) bool {
	s, err := Load(ctx)
	if err != nil {
		return false
	}
	return s.ExternalAgents
}

// IsSignCheckpointCommitsEnabled returns true if checkpoint commits should be signed.
// Defaults to true when the setting is not explicitly set.
func (s *EntireSettings) IsSignCheckpointCommitsEnabled() bool {
	return s.SignCheckpointCommits == nil || *s.SignCheckpointCommits
}

// IsSignCheckpointCommitsEnabled checks if checkpoint commit signing is enabled in settings.
// Returns true by default if settings cannot be loaded or the key is missing.
func IsSignCheckpointCommitsEnabled(ctx context.Context) bool {
	s, err := Load(ctx)
	if err != nil {
		return true
	}
	return s.IsSignCheckpointCommitsEnabled()
}

// Save saves the settings to .entire/settings.json.
func Save(ctx context.Context, settings *EntireSettings) error {
	return saveToFile(ctx, settings, EntireSettingsFile)
}

// SaveLocal saves the settings to .entire/settings.local.json.
func SaveLocal(ctx context.Context, settings *EntireSettings) error {
	return saveToFile(ctx, settings, EntireSettingsLocalFile)
}

// saveToFile saves settings to the specified file path, recording the
// checkpoint backend decision first where saveRaw does.
func saveToFile(ctx context.Context, settings *EntireSettings, filePath string) error {
	// Get absolute path for the file
	filePathAbs, err := entiredir.PathTo(ctx, filePath)
	if err != nil {
		return fmt.Errorf("resolving settings path: %w", err)
	}

	data, err := jsonutil.MarshalIndentWithNewline(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling settings: %w", err)
	}
	stored, err := storedFileOwnedEntries(filePathAbs)
	if err != nil {
		return err
	}
	if len(stored) > 0 || settings.DisableSessionIntent || settings.OverlapCheck != nil {
		// Write the file's own values, never the struct's: after a merged
		// Load the struct holds the local file's disable_session_intent over
		// the project's, so a local false would delete the team's opt-out
		// and a local true would be copied into the committed file, and
		// OverlapCheck holds the project file's value. A stored false also
		// turns intent on over a user-wide opt-out, and omitempty would drop
		// it.
		raw := map[string]json.RawMessage{}
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("marshaling settings: %w", err)
		}
		deleteFileOwnedKeys(raw)
		maps.Copy(raw, stored)
		return saveRawOrdered(ctx, filePathAbs, "settings", raw, topLevelKeyOrder(data))
	}

	ensureDecidedBeforeFirstSettingsFile(ctx)
	if err := writeConfinedAtomic(filePathAbs, data, 0o644); err != nil {
		return fmt.Errorf("writing settings file: %w", err)
	}
	return nil
}

// fileOwnedKeys are the settings whose value in a repository file only that
// file decides: no typed writer changes them, and the struct's value may come
// from another layer.
var fileOwnedKeys = []string{UserPreferenceDisableSessionIntent, UserPreferenceOverlapCheck}

// storedFileOwnedEntries returns every file-owned key the settings file at
// path stores, in any case, with its value as written, except that every
// spelling of overlap_check is false when any occurrence of it is. An absent
// file stores none. A file that exists but cannot be read or parsed is an
// error: rewriting it would drop the keys it stores.
func storedFileOwnedEntries(path string) (map[string]json.RawMessage, error) {
	data, err := readConfined(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // an absent file stores no keys
	}
	if err != nil {
		return nil, fmt.Errorf("reading settings file %s before saving (fix or remove it, then try again): %w", path, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing settings file %s before saving (fix or remove it, then try again): %w", path, err)
	}
	found := fileOwnedEntries(raw)
	on, set, err := overlapCheckChoice(data)
	if err != nil {
		return nil, fmt.Errorf("parsing settings file %s before saving: %w", path, err)
	}
	if set && !on {
		for key := range found {
			if strings.EqualFold(key, UserPreferenceOverlapCheck) {
				found[key] = json.RawMessage("false")
			}
		}
	}
	return found, nil
}

// fileOwnedEntries returns raw's file-owned keys in any case: the settings
// decoder matches field names case-insensitively, so each of them is read as
// the setting.
func fileOwnedEntries(raw map[string]json.RawMessage) map[string]json.RawMessage {
	found := map[string]json.RawMessage{}
	for key, value := range raw {
		for _, owned := range fileOwnedKeys {
			if strings.EqualFold(key, owned) {
				found[key] = value
			}
		}
	}
	return found
}

func deleteFileOwnedKeys(raw map[string]json.RawMessage) {
	for _, key := range fileOwnedKeys {
		DeleteKeyInAnyCase(raw, key)
	}
}

// DeleteKeyInAnyCase removes key from raw in every case the settings decoder
// would read.
func DeleteKeyInAnyCase(raw map[string]json.RawMessage, key string) {
	for k := range raw {
		if strings.EqualFold(k, key) {
			delete(raw, k)
		}
	}
}

// SaveOptionsToFile writes settings loaded by LoadFromFile back to file
// (EntireSettingsFile or EntireSettingsLocalFile) for option-only writers such
// as `entire configure`. It never adds an "enabled" key the file did not
// already have: LoadFromFile defaults a missing file to Enabled=true, and
// persisting that would claim a repository that is on only through global
// enable. A stored null is dropped like a missing key; any other existing
// "enabled" is written back as stored (see storedEnabled).
func SaveOptionsToFile(ctx context.Context, s *EntireSettings, file string) error {
	var label string
	switch file {
	case EntireSettingsFile:
		label = "project"
	case EntireSettingsLocalFile:
		label = "local"
	default:
		return fmt.Errorf("unknown settings target %q", file)
	}
	path, existing, exists, err := loadRaw(ctx, file, label)
	if err != nil {
		return err
	}
	data, err := jsonutil.MarshalWithNoHTMLEscape(s)
	if err != nil {
		return fmt.Errorf("marshal %s settings: %w", label, err)
	}
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("marshal %s settings: %w", label, err)
	}
	delete(raw, "enabled")
	enabled, err := storedEnabled(path, file, existing)
	if err != nil {
		return err
	}
	maps.Copy(raw, enabled)
	// A stored false turns session intent on over a user-wide opt-out, or
	// the overlap check off, and omitempty would drop it. No typed writer
	// changes these keys, so the file keeps every spelling as written.
	stored, err := storedFileOwnedEntries(path)
	if err != nil {
		return err
	}
	deleteFileOwnedKeys(raw)
	maps.Copy(raw, stored)
	var order []string
	if exists {
		if prev, readErr := readConfined(path); readErr == nil {
			order = topLevelKeyOrder(prev)
		}
	}
	return saveRawOrdered(ctx, path, label, raw, order)
}

// storedEnabled returns the "enabled" entries to write back so that the file
// reads as it did before. existing is the file decoded as a map.
//
// The project file is decoded into a struct: any spelling sets the value, a
// null leaves it alone, and the last one that is not null decides. The local
// merge reads the lowercase key from a map, so there the last occurrence
// decides, null included, and other spellings are kept but have no effect.
func storedEnabled(path, file string, existing map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	const key = "enabled"
	found := map[string]json.RawMessage{}
	if file == EntireSettingsLocalFile {
		for k, v := range existing {
			if strings.EqualFold(k, key) && !usersettings.IsJSONNull(v) {
				found[k] = v
			}
		}
		return found, nil
	}
	data, err := readConfined(path)
	if errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading project settings: %w", err)
	}
	members, err := jsonutil.ObjectMembers(data)
	if err != nil {
		return nil, fmt.Errorf("parsing project settings: %w", err)
	}
	for _, m := range members {
		if strings.EqualFold(m.Key, key) && !usersettings.IsJSONNull(m.Value) {
			found = map[string]json.RawMessage{m.Key: m.Value}
		}
	}
	return found, nil
}

// topLevelKeyOrder returns the top-level keys of a JSON object in file order,
// or nil when data is not one.
func topLevelKeyOrder(data []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := tok.(string)
		if !ok {
			return nil
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil
		}
		keys = append(keys, key)
	}
	return keys
}

// saveRawOrdered is saveRaw keeping the keys in order first, in that order,
// then any others sorted, so rewriting a file does not reorder its keys.
func saveRawOrdered(ctx context.Context, filePath, label string, raw map[string]json.RawMessage, order []string) error {
	keys := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, k := range order {
		if _, ok := raw[k]; ok && !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range raw {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	slices.Sort(rest)
	keys = append(keys, rest...)

	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		name, err := jsonutil.MarshalWithNoHTMLEscape(k)
		if err != nil {
			return fmt.Errorf("marshal %s settings: %w", label, err)
		}
		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(raw[k])
	}
	buf.WriteByte('}')
	data, err := jsonutil.MarshalIndentWithNewline(json.RawMessage(buf.Bytes()), "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s settings: %w", label, err)
	}
	ensureDecidedBeforeFirstSettingsFile(ctx)
	if err := writeConfinedAtomic(filePath, data, 0o644); err != nil {
		return fmt.Errorf("writing %s settings: %w", label, err)
	}
	return nil
}
