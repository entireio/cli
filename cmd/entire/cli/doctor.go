package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/agent/antigravity"
	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/agent/types"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/entiredir"
	"github.com/entireio/cli/cmd/entire/cli/interactive"
	"github.com/entireio/cli/cmd/entire/cli/logging"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/paths"
	"github.com/entireio/cli/cmd/entire/cli/session"
	"github.com/entireio/cli/cmd/entire/cli/settings"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/cmd/entire/cli/worktreedir"
	"github.com/entireio/cli/internal/entireclient/userconfig"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/spf13/cobra"
)

func newDoctorCmd() *cobra.Command {
	var forceFlag bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose and fix session issues",
		Long: `Scan for session issues and offer to fix them.

Checks performed:
  1. Per-user config: report an invalid config.json, which makes most
     commands refuse to run. Doctor exits non-zero until it is fixed or
     removed.

  2. Disconnected metadata branches: detects when local and remote
     entire/checkpoints/v1 branches share no common ancestor (caused by a
     previous bug). Fixes by cherry-picking local checkpoints onto remote tip.

  3. Operational logs: warn when .entire/logs cannot be written. Every other
     diagnostic is delivered by writing there, and that write is silent about
     its own failure, so an unwritable log directory looks exactly like a repo
     where nothing ran.

  When Codex hooks are installed:
  4. Codex hook trust: warn when hooks declared in .codex/hooks.json
     lack a trusted_hash entry in the user's Codex config (i.e. /hooks
     review hasn't run yet on this machine, or a newer entire release
     added a hook the user hasn't approved yet). When the hooks there are
     out of date, doctor offers to update them, unless Codex reads them from
     another checkout.

  For each installed agent whose config needs a repair to Entire's own entries:
  5. Agent settings: when hooks this CLI needs are missing, Entire hooks lack
     their timeouts, or a retired Entire permission rule is still present,
     doctor says so and offers to fix them (--force fixes them without
     asking). Only Entire's own entries change: the missing hooks are
     added without touching any other hook, so hooks a newer Entire wrote are
     kept.

  For each installed agent that reports hook-config drift:
  6. Hook config: warn when the installed hooks no longer match what this
     CLI writes (e.g. an older release wrote Claude Code tool matchers that
     no longer fire, a committed Pi/OpenCode extension has gone stale, or a
     Windows hook was written before hooks resolved programs from PATH only).
     Doctor offers to update them, which is the hook install
     'entire agent add <agent>' runs. Hooks written for another OS are only
     reported.

  7. Retired Gemini CLI hooks: remove Entire hook entries left in
     .gemini/settings.json. Gemini CLI support was removed; the entries now do
     nothing but run a no-op on every Gemini event.

  8. Summary provider: warn when summary_generation.provider names a registered
     agent that cannot generate text (e.g. factoryai-droid), which makes
     'entire checkpoint explain --generate' and 'entire dispatch' fail. Reports the file to change; does not rewrite it.

  9. Legacy shadow branches: report entire/<commit>-<worktree> branches older
     versions wrote at every turn. They hold full snapshots of the working
     tree and nothing reads them anymore. Fix with 'entire doctor --force',
     which deletes only the branches; a later 'git gc' frees the space once
     the unreachable objects are two weeks old ('git gc --prune=now' frees it
     at once but drops every unreachable object, so run it only when no other
     git process is active); a branch
     checked out in a worktree is left alone. Bare entire/<commit> branches
     are only pointed at ('entire clean --all --dry-run'), never deleted.

  10. Stuck sessions: sessions stuck in ACTIVE or ENDED phase that need cleanup.

A session is considered stuck if:
  - It is in ACTIVE phase with no interaction for over 1 hour
  - It is in ENDED phase with uncondensed checkpoint data

For each stuck session, you can choose to:
  - Condense: Save session data to permanent storage
  - Discard: Remove the session state
  - Skip: Leave the session as-is

Doctor prints the whole report first and then asks once which of the fixes it
found to apply: a list when there are several, where every fix that deletes
nothing starts selected. Stuck sessions are asked about one by one after that,
because each has its own choice.

Use --force to apply every fix and condense all fixable sessions without
prompting.  Sessions that can't be condensed will be discarded.

Without a terminal to prompt on (agents, CI), doctor reports each issue and
names the command that fixes it instead of prompting.`,
		// Doctor runs its own checks, so without NoArgs a mistyped subcommand
		// (`entire doctor lgos`) would run a full doctor pass instead of failing.
		Args: cobra.NoArgs,
		// On the group, not on doctor's own PreRunE, so it also covers
		// `doctor logs` and `doctor bundle`, which read .entire/logs. Runs
		// before the PreRunE below, which loads redaction settings from
		// .entire/settings.json — itself a read through the path in question.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return reportBrokenEntireDir(cmd)
		},
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			// Cobra runs the persistent pre-runs before a command's own PreRunE,
			// so the root hook has already put an initialized logger in this
			// context: redaction diagnostics and the load-time summary land in
			// .entire/logs/, which is where `entire doctor bundle` collects them
			// and where a user debugging custom rules greps for
			// component=redaction. Answering "did my rules load?" is doctor's
			// job, so it must not be the one command whose diagnostics go to
			// bare stderr.
			return strategy.EnsureRedactionConfigured(cmd.Context())
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSessionsFix(cmd, forceFlag)
		},
	}

	cmd.Flags().BoolVarP(&forceFlag, "force", "f", false, "Auto-fix all issues without prompting")

	// Diagnostic subcommands.
	cmd.AddCommand(newTraceCmd())
	cmd.AddCommand(newDoctorLogsCmd())
	cmd.AddCommand(newDoctorBundleCmd())
	cmd.AddCommand(newDoctorMigrateCheckpointsCmd())

	return cmd
}

// stuckSession holds a session state along with diagnostic info.
type stuckSession struct {
	State             *strategy.SessionState
	Reason            string
	CheckpointCount   int
	FilesTouchedCount int
}

// checkUserConfig reports an unusable config.json.
// Doctor skips the root guard, so it reports here, whatever ENTIRE_TOKEN says.
// The returned error is silent: the lines above are the user-facing message.
func checkUserConfig(cmd *cobra.Command) error {
	err := userconfig.Check()
	if err == nil {
		return nil
	}
	w := cmd.OutOrStdout()
	fmt.Fprintln(w, "Per-user config: INVALID")
	tuiutil.FprintfTerminalText(w, "  %v\n", err)
	fmt.Fprintln(w, "  Most entire commands refuse to run until it is fixed.")
	fmt.Fprintln(w)
	return NewSilentError(err)
}

// runRepoChecks runs every repository check in order, then asks once which of
// the repairs they offered to make. finalErr is the error so far; the result
// is it or the first check or repair that failed.
func runRepoChecks(cmd *cobra.Command, fixes *doctorFixes, finalErr error) error {
	ctx := cmd.Context()

	// Check 2: Disconnected metadata branches
	finalErr = reportCheckError(cmd, finalErr, "metadata check", checkDisconnectedMetadata(cmd, fixes))

	fmt.Fprintln(cmd.OutOrStdout())

	// Ahead of checkGitHooks, which is the check a symlinked hooks directory
	// makes fail: the cause should be on screen before the failure it explains.
	checkGitHookSymlinks(cmd)

	// The git hook surface. Checked before the agent hook checks because it is
	// the more fundamental one: if git hooks are broken, commits are not captured
	// at all and agent-config drift is noise by comparison.
	finalErr = reportCheckError(cmd, finalErr, "git hook check", checkGitHooks(cmd, fixes))

	// Before checkLogSink, because a symlinked .entire/logs is one of the reasons
	// that check fires and this one names the cause.
	checkEntireDirSymlinks(cmd)
	checkAgentDirSymlinks(cmd)

	// Before the remaining checks, because it is the channel they and every
	// other command write their diagnostics to: if this is broken, an empty
	// entire.log is not evidence of a healthy repo.
	checkLogSink(cmd)

	// Agent-specific: Codex hook trust state.
	finalErr = reportCheckError(cmd, finalErr, "Codex hook check", checkCodexHookTrust(cmd, fixes))

	// Global enable: every agent's user-level hooks.
	checkUserLevelHooks(cmd)

	// Agent-specific: Antigravity title-tee (token-usage surface).
	checkAntigravityTitleTee(cmd)

	// Agent-specific: does agy actually load the workspace hooks?
	checkAntigravityHooksLoaded(cmd)

	// Repairs to Entire's own entries in each agent's config: missing hooks,
	// missing hook timeouts and the retired permission rule, one fix per
	// agent. Runs before the drift check, which counts a missing timeout as
	// drift, so that under --force the drift check reports on the repaired
	// config, and otherwise knows which agents have a repair still on offer
	// and leaves their drift to it.
	settingsOutcomes, settingsErr := checkAgentSettings(cmd, fixes)
	finalErr = reportCheckError(cmd, finalErr, "agent settings check", settingsErr)

	// Hook config drift, for every agent that reports it.
	finalErr = reportCheckError(cmd, finalErr, "hook config check", checkHookDrift(cmd, settingsOutcomes, fixes))

	// Hooks left by removed Gemini CLI support. Fixes without asking, unlike
	// the settings repairs above: Entire no longer ships Gemini support, so
	// the entries it removes are Entire's own and run a command that no
	// longer exists, and there is no `entire agent add gemini` to point at.
	checkRetiredGeminiHooks(cmd)

	// A configured summary provider that cannot generate text. After the hook
	// checks: it breaks three commands, not capture, so it is the milder fault.
	checkSummaryProvider(cmd)

	// The developer's own redaction rules, with where each came from and any
	// entry that could not be applied.
	checkUserRedaction(cmd)

	// The personal store (sessions started outside a repository): how many
	// sessions, the disk they use and where it is.
	reportPersonalStore(cmd)

	// Checkpoint refs whose shard directory case-collided. Before the
	// destination note because it is about checkpoints already written here,
	// not about where the next ones go.
	finalErr = reportCheckError(cmd, finalErr, "checkpoint ref check", checkCheckpointRefShardCase(cmd, fixes))

	// Where checkpoints land, when the repo's remotes make that ambiguous.
	printCheckpointDestinationNote(ctx, cmd.OutOrStdout(), "Checkpoint destination: REVIEW")

	// Shadow branches older versions left behind: storage only, never read.
	finalErr = reportCheckError(cmd, finalErr, "legacy shadow branch check", checkLegacyShadowBranches(cmd, fixes))

	// Ahead of stuck sessions: a session refused on one of these can show as
	// stuck below, and this names the cause and the fix.
	checkDivergedLegacyCheckpoints(cmd)

	// Every check has reported: ask once which of the offered repairs to make.
	// Before the stuck sessions, which are asked about one by one because each
	// has its own choice (condense, discard or leave), and which a repaired
	// hook or metadata branch can change the answer for.
	return fixes.resolve(cmd, finalErr)
}

func runSessionsFix(cmd *cobra.Command, force bool) error {
	// The config check does not need a repository, and doctor is where an
	// invalid config.json is reported. Most checks below read the repo.
	// Outside one, each fails on its own and the report is a stack of wrapped
	// git errors. Stop and name the absence once, the same way `doctor bundle`
	// and `doctor logs` do. A failure to find out which repository this is
	// (git missing, dubious ownership) never reaches here: reportBrokenEntireDir
	// already stopped the command.
	finalErr := checkUserConfig(cmd)

	// Checks report and offer their repairs to fixes; the run asks about all
	// of them once, after the report (see doctorFixes).
	fixes := newDoctorFixes(force)

	ctx := cmd.Context()
	if _, err := paths.WorktreeRoot(ctx); err != nil {
		// The per-user checks among those below read only per-user state, so
		// they still report here: with global enable, doctor run from outside
		// any repository is how a developer checks their user-level hooks, and
		// it is the only place an unreadable user settings file is named. The
		// personal store keeps the sessions started outside any repository.
		checkUserLevelHooks(cmd)
		checkUserRedaction(cmd)
		reportPersonalStore(cmd)
		cmd.SilenceUsage = true
		return errors.New("not a git repository")
	}

	finalErr = runRepoChecks(cmd, fixes, finalErr)

	// Stuck sessions
	// Load all session states
	states, err := strategy.ListSessionStates(ctx)
	if err != nil {
		return fmt.Errorf("failed to list session states: %w", err)
	}

	if len(states) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No stuck sessions found.")
		if finalErr != nil {
			return finalErr
		}
		return nil
	}

	// Finalize any non-ended session whose agent process has exited (no SessionStop
	// hook fired). A gone process is unambiguous, so these are condensed on the
	// spot rather than left for the interactive prompt below; the sweep marks
	// them ended in place so classifySession won't re-flag them.
	if n := finalizeExitedSessions(ctx, states, time.Now().Add(interactiveSweepCondenseBudget)); n > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Finalized %d exited session(s) (agent process gone).\n\n", n)
	}

	// Identify stuck sessions
	now := time.Now()
	var stuck []stuckSession

	for _, state := range states {
		ss := classifySession(state, now)
		if ss != nil {
			stuck = append(stuck, *ss)
		}
	}

	if len(stuck) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No stuck sessions found.")
		if finalErr != nil {
			return finalErr
		}
		return nil
	}

	// Get the current strategy for condense operations
	strat := GetStrategy(ctx)

	fmt.Fprintf(cmd.OutOrStdout(), "Found %d stuck session(s):\n\n", len(stuck))

	canPrompt := interactive.CanPromptInteractively()

	for _, ss := range stuck {
		displayStuckSession(cmd, ss)

		if force {
			if canCondenseStuckSession(ss) {
				if err := strat.CondenseSessionByID(ctx, ss.State.SessionID); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to condense session %s: %v\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID), err)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "  ✓ Condensed session %s\n\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID))
				}
			} else {
				// Discard if we can't condense
				if err := discardSession(ctx, ss, cmd.ErrOrStderr()); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to discard session %s: %v\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID), err)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "  ✓ Discarded session %s\n\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID))
				}
			}
			continue
		}

		// Degrade to warn-only when there is nobody to ask, same as
		// checkGitHooks: an agent or CI run must not crash on a TTY prompt.
		// Disclose what --force would do to this session, using the same
		// predicate the force branch above applies.
		if !canPrompt {
			if canCondenseStuckSession(ss) {
				fmt.Fprintln(cmd.OutOrStdout(), "  Fix: condense to permanent storage.")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "  Fix: discard (no condensable checkpoint data).")
			}
			fmt.Fprintln(cmd.OutOrStdout(), "  Run `entire doctor --force` to apply it.")
			fmt.Fprintln(cmd.OutOrStdout())
			continue
		}

		// Interactive: prompt for action
		action, err := promptSessionAction(ss)
		if err != nil {
			if errors.Is(err, huh.ErrUserAborted) {
				return nil
			}
			return fmt.Errorf("failed to get action: %w", err)
		}

		switch action {
		case "condense":
			if err := strat.CondenseSessionByID(ctx, ss.State.SessionID); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to condense session %s: %v\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID), err)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "  ✓ Condensed session %s\n\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID))
			}
		case "discard":
			if err := discardSession(ctx, ss, cmd.ErrOrStderr()); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to discard session %s: %v\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID), err)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "  ✓ Discarded session %s\n\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID))
			}
		case "skip":
			fmt.Fprintf(cmd.OutOrStdout(), "  -> Skipped\n\n")
		}
	}

	if finalErr != nil {
		return finalErr
	}

	return nil
}

// classifySession determines if a session is stuck and returns diagnostic info.
// Returns nil if the session is healthy.
func classifySession(state *strategy.SessionState, now time.Time) *stuckSession {
	stuck := func(reason string) *stuckSession {
		return &stuckSession{
			State:             state,
			Reason:            reason,
			CheckpointCount:   state.StepCount + len(state.TaskRecords),
			FilesTouchedCount: state.PendingFileCount(),
		}
	}

	// A dead owner is unambiguous and phase-independent, so it is checked ahead
	// of the phase switch: an agent that quit without firing a session-end hook
	// leaves the session IDLE just as often as ACTIVE (see State.OwnerExited).
	// Detected immediately, with no timeout wait. These are normally finalized
	// up front in runSessionsFix; this covers sessions that couldn't be.
	if state.OwnerExited() {
		pid := 0
		if state.Owner != nil {
			pid = state.Owner.PID
		}
		return stuck(fmt.Sprintf("agent process %d exited (no longer running)", pid))
	}

	switch {
	case state.Phase.IsActive():
		switch {
		case !state.IsStuckActive():
			return nil
		case state.LastInteractionTime != nil:
			return stuck(fmt.Sprintf("active, last interaction %s ago", now.Sub(*state.LastInteractionTime).Truncate(time.Minute)))
		default:
			return stuck(fmt.Sprintf("active, started %s ago with no recorded interaction", now.Sub(state.StartedAt).Truncate(time.Minute)))
		}

	case state.Phase == session.PhaseEnded:
		// FullyCondensed = everything worth keeping is materialized; a leftover
		// live record can never complete (owner gone) and must not re-flag
		// forever.
		if state.FullyCondensed || !state.HasPendingWork() {
			return nil
		}
		return stuck("ended with uncondensed checkpoint data")

	default:
		return nil
	}
}

// displayStuckSession prints diagnostic info for a stuck session.
func displayStuckSession(cmd *cobra.Command, ss stuckSession) {
	w := cmd.OutOrStdout()

	fmt.Fprintf(w, "  Session: %s\n", tuiutil.SanitizeDisplayLine(ss.State.SessionID))
	fmt.Fprintf(w, "  Phase:   %s\n", tuiutil.SanitizeDisplayLine(string(ss.State.Phase)))
	fmt.Fprintf(w, "  Reason:  %s\n", ss.Reason)

	if ss.State.AgentType != "" {
		fmt.Fprintf(w, "  Agent:   %s\n", tuiutil.SanitizeDisplayLine(string(ss.State.AgentType)))
	}

	if ss.State.LastInteractionTime != nil {
		fmt.Fprintf(w, "  Last interaction: %s\n", ss.State.LastInteractionTime.Format(time.RFC3339))
	}

	fmt.Fprintf(w, "  Pending turns: %d, Task records: %d, Files touched: %d\n",
		ss.State.StepCount, len(ss.State.TaskRecords), ss.FilesTouchedCount)
}

// canCondenseStuckSession reports whether a stuck session has content the
// condense path can save (State.HasPendingWork). A record-bearing dead-owner
// session must be condensed (materialized), never discarded.
func canCondenseStuckSession(ss stuckSession) bool {
	return ss.State.HasPendingWork()
}

// promptSessionAction asks the user what to do with a stuck session.
func promptSessionAction(ss stuckSession) (string, error) {
	var action string

	options := make([]huh.Option[string], 0, 3)
	if canCondenseStuckSession(ss) {
		options = append(options, huh.NewOption("Condense (save to permanent storage)", "condense"))
	}
	options = append(options,
		huh.NewOption("Discard (remove session data)", "discard"),
		huh.NewOption("Skip (leave as-is)", "skip"),
	)

	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title(stuckSessionPromptTitle(ss)).
				Options(options...).
				Value(&action),
		),
	)

	if err := form.Run(); err != nil {
		return "", fmt.Errorf("session fix prompt failed: %w", err)
	}

	return action, nil
}

// stuckSessionPromptTitle names the session in the fix prompt. The ID comes
// from the state file's body, which load does not check against the file
// name, so it is sanitized like the rest of the doctor report.
func stuckSessionPromptTitle(ss stuckSession) string {
	return fmt.Sprintf("Fix session %s?", tuiutil.SanitizeDisplayLine(ss.State.SessionID))
}

// discardSession removes session state.
func discardSession(ctx context.Context, ss stuckSession, errW io.Writer) error {
	if err := strategy.ClearSessionStateWithProgress(ctx, ss.State.SessionID, errW, strategy.SessionLockNoticeDelay); err != nil {
		return fmt.Errorf("failed to clear session state: %w", err)
	}
	return nil
}

// reportMetadataDivergence prints the metadata-branch verdict for a comparison
// that is not disconnected: either plain OK, or DIVERGED when both sides advanced
// since their merge base.
//
// Divergence needs saying because it is the one state whose resolution rewrites
// the local ref: the next fetch from the elected sync remote replays the local
// commits onto the fetched tip (SafelyAdvanceLocalRef), which loses no
// checkpoints but does move the ref and re-hash those commits. Nothing else
// surfaces that — the replay itself only logs.
//
// Takes the already-computed comparison rather than re-deriving it: the verdict
// costs a merge-base subprocess, and the caller has one in hand.
func reportMetadataDivergence(ctx context.Context, w io.Writer, comparison strategy.MetadataComparison, remoteName string, primary plumbing.ReferenceName) {
	if comparison.Relation != strategy.MetadataRelationDiverged {
		fmt.Fprintln(w, "✓ Metadata branches: OK")
		return
	}

	fmt.Fprintln(w, "Metadata branches: DIVERGED")
	fmt.Fprintf(w, "  Local and remote %s have both advanced since they last agreed.\n", primary.Short())
	// Labels are fixed-width and the remote name trails the hash: padding it
	// into the label misaligns the pair for every remote name that is not
	// exactly as long as "origin".
	fmt.Fprintf(w, "    local:  %s\n", comparison.Local.String()[:12])
	fmt.Fprintf(w, "    remote: %s  (%s)\n", comparison.Remote.String()[:12], remoteName)

	// Whether the divergence resolves itself depends on the confinement rule:
	// only the elected sync remote may advance the local ref, so a diverged
	// legacy-tier ref sits there indefinitely and says nothing about local state.
	elected, electErr := strategy.ResolveCheckpointSyncRemote(ctx)
	if electErr == nil && elected.Name == remoteName {
		fmt.Fprintln(w, "  No action needed: the next fetch from this remote replays your local")
		fmt.Fprintln(w, "  checkpoints onto its tip. No checkpoints are lost, but the local ref moves")
		fmt.Fprintln(w, "  and the replayed commits get new hashes.")
		return
	}
	fmt.Fprintf(w, "  %q is the legacy read tier, not the elected checkpoint sync remote, so it\n", remoteName)
	fmt.Fprintln(w, "  never advances the local ref. Nothing will reconcile this on its own.")
}

// checkDisconnectedMetadata detects and optionally repairs disconnected
// local/remote metadata branches (the "empty-orphan bug").
func checkDisconnectedMetadata(cmd *cobra.Command, fixes *doctorFixes) error {
	repo, err := openRepository(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to open repository: %w", err)
	}
	defer repo.Close()

	ctx := cmd.Context()
	refs := checkpoint.ResolveRefs(ctx)
	w := cmd.OutOrStdout()
	if !refs.PrimaryFetchableFromRemote() {
		fmt.Fprintf(w, "✓ Metadata branches: OK (primary ref %s is not pushed to a remote)\n", refs.Primary)
		return nil
	}
	// Check against the first checkpoint read candidate whose remote-tracking
	// ref exists — a pure read across both tiers (elected sync remote, then
	// the legacy origin tier).
	remoteName, remoteRefName, ok := strategy.FirstReadCandidateTrackingRef(ctx, repo, refs.Primary)
	if !ok {
		fmt.Fprintln(w, "✓ Metadata branches: OK (no remote-tracking metadata ref found)")
		return nil
	}
	// One classification for both verdicts: disconnected and diverged are two
	// answers from the same merge base, and computing them separately meant two
	// merge-base subprocesses that could disagree.
	comparison, err := strategy.CompareMetadataWithRemote(ctx, repo, remoteRefName)
	if err != nil {
		return fmt.Errorf("could not check metadata branch state: %w", err)
	}

	if comparison.Relation != strategy.MetadataRelationDisconnected {
		reportMetadataDivergence(ctx, w, comparison, remoteName, refs.Primary)
		return nil
	}

	fmt.Fprintln(w, "Metadata branches: DISCONNECTED")
	fmt.Fprintf(w, "  Local and remote %s branches share no common ancestor.\n", refs.Primary.Short())
	fmt.Fprintln(w, "  Some remote checkpoints may not be visible locally.")

	// The repair advances the local ref from the remote tip, so it is
	// confined to the elected checkpoint sync remote: a stale legacy-tier
	// origin must never drive a local-ref rewrite. Report-only otherwise.
	elected, electErr := strategy.ResolveCheckpointSyncRemote(ctx)
	if electErr != nil || elected.Name != remoteName {
		fmt.Fprintf(w, "  The disconnected tracking ref belongs to remote %q, which is not the elected checkpoint sync remote.\n", remoteName)
		fmt.Fprintln(w, "  Automatic repair only reconciles against the elected sync remote; fetch its metadata branch and re-run 'entire doctor'.")
		return nil
	}

	fmt.Fprintln(w, "  Fix: cherry-pick local checkpoints onto remote tip (preserves all data).")

	return fixes.offer(w, doctorFix{
		title: "Fix disconnected metadata branches",
		apply: func() error {
			// When shallow history hides the merge base, deepen only the metadata
			// branch from the elected remote and reconcile once more. Each attempt
			// opens the repository afresh so objects from that fetch are visible.
			fixErr := strategy.RetryAfterDeepFetch(
				func() error { return reconcileMetadataFromFreshRepo(cmd, refs.Primary, remoteRefName) },
				func() error { return fetchMetadataFromRemote(ctx, remoteName, true, false) },
			)
			if fixErr != nil {
				return fmt.Errorf("failed to reconcile metadata branches: %w", fixErr)
			}
			fmt.Fprintln(w, "  ✓ Fixed: metadata branches reconciled")
			return nil
		},
	})
}

func reconcileMetadataFromFreshRepo(cmd *cobra.Command, primary, remoteRefName plumbing.ReferenceName) error {
	repo, err := openRepository(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to open repository: %w", err)
	}
	defer repo.Close()
	if err := strategy.ReconcileDisconnectedMetadataRef(cmd.Context(), repo, primary, remoteRefName, cmd.ErrOrStderr()); err != nil {
		return fmt.Errorf("reconcile %s with %s: %w", primary, remoteRefName, err)
	}
	return nil
}

// reportCheckError prints a failed check's error and returns it as doctor's
// error, so the other checks still run; a check that passed leaves prev.
func reportCheckError(cmd *cobra.Command, prev error, check string, err error) error {
	if err == nil {
		return prev
	}
	return printSilentErrorf(cmd.ErrOrStderr(), fmt.Errorf("%s failed: %w", check, err), "Error: %s failed: %v\n", check, err)
}

// confirmDoctorFix prompts to apply a doctor fix. Declining (which prints
// "-> Skipped"), aborting (Ctrl+C), context cancellation, and a
// non-interactive environment all return false with no error. Callers that
// want to hint at `--force` for the non-interactive case should check
// interactive.CanPromptInteractively themselves before calling; the guard
// here is the safety net so no future call site can crash on a TTY prompt.
func confirmDoctorFix(ctx context.Context, w io.Writer, title string) (bool, error) {
	// huh opens the TTY during form startup regardless of context state, so
	// guard explicitly to honor an already-cancelled command context.
	if ctx.Err() != nil {
		return false, nil //nolint:nilerr // cancelled context is a clean skip, not an error
	}
	// Never open the TTY prompt when there is nobody to ask (agents, CI):
	// decline silently instead of crashing with "could not open TTY".
	if !interactive.CanPromptInteractively() {
		return false, nil
	}
	var confirmed bool
	form := NewAccessibleForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title(title).
				Value(&confirmed),
		),
	)
	if err := form.RunWithContext(ctx); err != nil {
		if errors.Is(err, huh.ErrUserAborted) || errors.Is(err, context.Canceled) {
			return false, nil
		}
		return false, fmt.Errorf("prompt failed: %w", err)
	}
	if !confirmed {
		fmt.Fprintln(w, "  -> Skipped")
	}
	return confirmed, nil
}

// leftoverGitHooksHint explains Entire's git hooks in a repository that is
// not set up, typically installed by global enable that is now off.
const leftoverGitHooksHint = "Entire's git hooks are still installed here (left by global enable or an earlier setup); they do nothing. Remove them with `entire disable --uninstall`."

// checkGitHooks reports whether Entire's git hooks are installed and current,
// and offers to reinstall them when they are not.
//
// This is the one hook surface a user cannot see going wrong. Agent hook configs
// are committed files that turn up in a diff; .git/hooks is per-clone and
// untracked, so pulling a release that changes hook generation never touches it.
// A hook left by the removed local-dev mode still carries Entire's marker, so it
// looks installed while naming a launcher inside the working tree that no longer
// exists — and because that shape got no availability guard while pre-push
// deliberately propagates exit codes, the symptom a user actually sees is `git
// push` being rejected. Entire's own pre-push hook from before it passed git's
// ref list is out of date too: it still runs, but does not pass that list.
//
// It offers the repair rather than only warning: the
// reinstall is content-idempotent, backs up any foreign hook it displaces, and
// writes exactly what the next turn-start would write anyway. Someone reaching
// for doctor after a rejected push wants to be unblocked, not handed a second
// command to run.
func checkGitHooks(cmd *cobra.Command, fixes *doctorFixes) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()

	switch strategy.CheckGitHookState(ctx) {
	case strategy.GitHooksCurrent:
		if !settings.IsSetUpAny(ctx) {
			// Left by global enable, now off: status says "not set up", so
			// "OK" would read as Entire running here.
			fmt.Fprintln(w, "Git hooks: INSTALLED, but Entire is not set up here")
			fmt.Fprintln(w, "  "+leftoverGitHooksHint)
			return nil
		}
		fmt.Fprintln(w, "✓ Git hooks: OK")
		return nil

	case strategy.GitHooksAbsent:
		// Missing hooks are only a problem where Entire was actually set up.
		// doctor runs in any git repo, so treating this as actionable would let
		// `entire doctor --force` install hooks into — and back up the existing
		// hooks of — a repo that never opted in. That is the loudest possible
		// surprise from a diagnostic command. The sibling checks already hold this
		// line: checkHookDrift stays silent on HooksAbsent, and
		// checkCodexHookTrust returns early when there is no codex hooks file.
		//
		// IsSetUpAny rather than IsSetUpAndEnabled: a repo that ran `entire
		// disable` still wants working hooks, because the hooks themselves are
		// what no-op while disabled.
		if !settings.IsSetUpAny(ctx) {
			return nil
		}
		if !settings.IsSetUp(ctx) && !settings.IsSetUpLocal(ctx) {
			// Set up only through the user settings file (global enable or
			// a repos entry): the first agent turn here installs them.
			fmt.Fprintln(w, "Git hooks: not installed yet; they install on the first agent session in this repository")
			return nil
		}
		fmt.Fprintln(w, "Git hooks: NOT INSTALLED")
		fmt.Fprintln(w, "  Commits in this repository are not captured as checkpoints.")

	case strategy.GitHooksOutdated:
		// Actionable whatever the settings say: a hook carrying Entire's marker
		// means this repo opted in at some point. A working-tree launcher can
		// reject `git push`; an old pre-push hook still works but does not pass
		// git's ref list.
		fmt.Fprintln(w, "Git hooks: OUT OF DATE")
		fmt.Fprintln(w, "  A hook is in a shape this version replaces. Either it runs Entire from the")
		fmt.Fprintln(w, "  working tree, which can reject `git push` once that path is gone, or it is a")
		fmt.Fprintln(w, "  pre-push hook from before Entire read the refs `git push` sends.")
	}
	fmt.Fprintln(w, "  Fix: reinstall the missing or out-of-date git hooks (any non-Entire hook is backed up).")

	return fixes.offer(w, doctorFix{
		title: "Reinstall Entire git hooks",
		apply: func() error {
			if _, err := strategy.ReinstallGitHooks(ctx); err != nil {
				return fmt.Errorf("failed to reinstall git hooks: %w", err)
			}
			fmt.Fprintln(w, "  ✓ Fixed: git hooks reinstalled")
			return nil
		},
	})
}

// checkLegacyShadowBranches reports the strict-shape entire/<7+hex>-<6hex>
// shadow branches older versions wrote at every agent turn. Nothing reads them
// anymore, they hold full snapshots of the working tree, and they are never
// removed automatically. The remedy is `entire doctor --force`, not plain
// `entire clean`: clean also clears the session state of every session based on
// HEAD, and session state is now the only record of pending agent work. Under
// --force (or a confirmed prompt) doctor deletes the branches through
// `git branch -D`, which
// refuses a branch checked out in any worktree; such a branch is reported and
// kept. The bare entire/<hex> form is counted and pointed at
// `entire clean --all --dry-run` but never deleted here, because a human
// short-SHA branch looks the same.
func checkLegacyShadowBranches(cmd *cobra.Command, fixes *doctorFixes) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()

	branches, err := strategy.ListRemovableLegacyShadowBranches(ctx)
	if err != nil {
		return fmt.Errorf("list legacy shadow branches: %w", err)
	}
	// The bare entire/<hex> form is never deleted here (a human short-SHA
	// branch looks the same), but it is always surfaced, alongside the strict
	// form or on its own: saying "none" while `entire clean --all` lists some
	// would mislead.
	bareCount := 0
	if all, allErr := strategy.ListLegacyShadowBranches(ctx); allErr == nil {
		bareCount = max(len(all)-len(branches), 0)
	}
	if len(branches) == 0 {
		if bareCount > 0 {
			fmt.Fprintf(w, "Legacy shadow branches: %d in the oldest entire/<commit> form\n", bareCount)
			printBareLegacyBranchNote(w)
			return nil
		}
		fmt.Fprintln(w, "✓ Legacy shadow branches: none")
		return nil
	}

	fmt.Fprintf(w, "Legacy shadow branches: %d FOUND\n", len(branches))
	fmt.Fprintln(w, "  Older versions wrote these at every turn; nothing reads them now, and they")
	fmt.Fprintln(w, "  hold full snapshots of your working tree.")
	printCappedList(w, branches, func(name string) string { return name })
	if bareCount > 0 {
		fmt.Fprintf(w, "  Also %s in the oldest entire/<commit> form.\n", pluralCount(bareCount, "branch", "branches"))
		printBareLegacyBranchNote(w)
	}

	return fixes.offer(w, doctorFix{
		title: fmt.Sprintf("Delete %s (only the branches; pending agent work in session state is kept)",
			pluralCount(len(branches), "legacy shadow branch", "legacy shadow branches")),
		// The one repair that deletes something, so it is never preselected.
		optIn: true,
		headless: []string{
			"  Fix: run `entire doctor --force` to delete them (only the branches; pending",
			"  agent work in session state is kept).",
			legacyBranchSpaceNote,
		},
		apply: func() error {
			deleted, failed := strategy.DeleteLegacyShadowBranches(ctx, branches)
			if len(deleted) > 0 {
				fmt.Fprintf(w, "  ✓ Fixed: deleted %s\n", pluralCount(len(deleted), "legacy shadow branch", "legacy shadow branches"))
				printLegacyBranchSpaceNote(w)
			}
			if len(failed) > 0 {
				fmt.Fprintf(w, "  Kept %d branch(es) git refused to delete (checked out in a worktree?):\n", len(failed))
				printCappedList(w, failed, func(name string) string { return name })
			}
			return nil
		},
	})
}

// printLegacyBranchSpaceNote explains when deleting legacy shadow branches
// actually frees their space. Plain `git gc` is the advice: it prunes the
// unreachable objects once they are older than gc.pruneExpire (two weeks by
// default). `--prune=now` is only mentioned with its caveat, because it drops
// every unreachable object at once (recently dropped stashes included) and
// can corrupt the repository if another git process is writing.
func printLegacyBranchSpaceNote(w io.Writer) {
	fmt.Fprintln(w, legacyBranchSpaceNote)
}

const legacyBranchSpaceNote = "  Deleting the branches frees no space by itself: `git gc` reclaims it once their\n" +
	"  objects are two weeks old. `git gc --prune=now` frees it at once but drops every\n" +
	"  unreachable object (recent stashes too); run it only when no other git process is active."

// printBareLegacyBranchNote explains why doctor leaves the bare entire/<hex>
// legacy shadow branches alone and where to review them.
func printBareLegacyBranchNote(w io.Writer) {
	fmt.Fprintln(w, "  These may be yours (a branch named after a short SHA looks the same), so doctor")
	fmt.Fprintln(w, "  does not delete them. Review them with `entire clean --all --dry-run`.")
}

// symlinkReportLimit bounds the list checkEntireDirSymlinks prints. A repo with
// more than a handful has one systematic cause, and the fix is the same for all
// of them; the count tells the user there are more.
const symlinkReportLimit = 10

// checkEntireDirSymlinks reports symlinks inside .entire.
//
// Entire refuses to create or write through a symlinked directory there
// (osroot.MkdirAllNoSymlink), so unlike most misconfigurations this one does not
// degrade quietly in one place — it stops that whole subtree being written. A
// symlinked .entire/metadata means no session metadata is captured, and a
// symlinked .entire/logs means the very diagnostics that would explain it are
// dropped, which is why this runs before checkLogSink.
//
// Read-only. The fix is to replace the link with a real directory, which means
// deciding what to do with whatever the link pointed at — not something doctor
// can take on the user's behalf.
//
// .entire itself used to be reported but not refused, on the grounds that
// os.OpenRoot follows a symlinked root so an existing setup kept working. It no
// longer does: entiredir opens .entire as a checked child of the worktree root
// (osroot.SharedChild), which refuses a link. Doctor is exempt from the pre-run
// guard precisely so it still runs and can say so, and it must not tell the user
// their setup is fine when every other command will now stop.
func checkEntireDirSymlinks(cmd *cobra.Command) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()

	if dir, err := entiredir.Path(ctx); err == nil {
		if info, lerr := os.Lstat(dir); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			fmt.Fprintf(w, "%s: SYMLINK\n", paths.EntireDir)
			fmt.Fprintf(w, "  %s -> %s\n", dir, readlinkOrUnknown(dir))
			fmt.Fprintln(w, "  Entire refuses to read or write through this link, so every command")
			fmt.Fprintln(w, "  other than doctor will stop until it is replaced with a real directory.")
			fmt.Fprintln(w, "  Move the target's contents into place:")
			fmt.Fprintf(w, "    rm %s && mv %s %s\n", dir, readlinkOrUnknown(dir), dir)
		}
	}

	root, err := entiredir.OpenForRead(ctx)
	if err != nil {
		return // no .entire, or no repository: nothing to check
	}

	links, err := osroot.SymlinkPaths(root, ".")
	if err != nil {
		fmt.Fprintf(w, "%s contents: NOT READABLE\n", paths.EntireDir)
		fmt.Fprintf(w, "  %v\n", err)
		return
	}
	if len(links) == 0 {
		return
	}

	fmt.Fprintf(w, "%s contents: SYMLINKS PRESENT\n", paths.EntireDir)
	printCappedList(w, links, func(name string) string {
		return path.Join(paths.EntireDir, name) + " -> " + readlinkOrUnknownIn(root, name)
	})
	fmt.Fprintln(w, "  Entire will not create or write through a symlinked directory here, so")
	fmt.Fprintln(w, "  anything that belongs under one of these paths is not being captured.")
	fmt.Fprintln(w, "  Fix: replace each path above with a real directory. If it is tracked in git,")
	fmt.Fprintln(w, "  `git rm --cached` it first, and add it to .gitignore so it does not come back.")
}

// printCappedList prints one indented line per name via render, replacing the
// tail past symlinkReportLimit with a count. Four call sites had this loop
// inline, differing only in the item line, so the off-by-one truncation
// contract was written out four times.
func printCappedList(w io.Writer, names []string, render func(string) string) {
	for i, name := range names {
		if i == symlinkReportLimit {
			fmt.Fprintf(w, "  ... and %d more\n", len(names)-symlinkReportLimit)
			return
		}
		fmt.Fprintf(w, "  %s\n", render(name))
	}
}

// checkAgentDirSymlinks reports a symlink at any directory component Entire
// creates or writes through for an agent: the agents' own config directories
// (.claude, .codex, .cursor, .factory, .opencode, .pi, .github/hooks)
// and the managed skill scaffolds' parents (.claude/skills, .codex/agents, ...).
//
// The condition is otherwise invisible after the fact. `entire enable` fails
// loudly on it (agent.HookConfigFile and writeManagedScaffold both create
// through osroot.MkdirAllNoSymlink), but once the repo is enabled
// HookConfigFile.Exists() deliberately reports a symlinked parent as absent —
// so `entire status` shows the hooks missing without saying why, and
// `entire clean` skips the directory on the stated grounds that doctor is what
// reports a symlinked agent directory. Until this check, nothing did.
//
// Unlike .entire, these trees are the agent's and largely the user's, so this
// examines only the components Entire itself creates and writes through, rather
// than listing every symlink beneath them the way checkEntireDirSymlinks does.
// A `.claude/skills/my-own -> ../../shared/skills/my-own` is a real setup and
// none of Entire's business; reporting it would train the user to ignore this
// section.
//
// Read-only. The fix means deciding what to do with whatever the link pointed
// at, which is not doctor's call.
func checkAgentDirSymlinks(cmd *cobra.Command) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()

	worktreeRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return // no repository: nothing to check
	}
	root, err := worktreedir.OpenAt(worktreeRoot)
	if err != nil {
		// Reported, not swallowed, for the same reason a single unreadable
		// component is: a worktree root that will not open is a state where
		// every hook install also fails, so printing nothing here would hand
		// back a clean bill of health on a repo where nothing can be installed.
		fmt.Fprintln(w, "Agent config directories: NOT CHECKED")
		fmt.Fprintf(w, "  %v\n", err)
		fmt.Fprintln(w, "  Entire could not open the worktree root, so it cannot say whether the")
		fmt.Fprintln(w, "  paths it installs hooks and skills under are real directories.")
		fmt.Fprintln(w, "  Fix: check the ownership and permissions of the repository root.")
		return
	}

	var links, unreadable, wrongType, vouched []string
	reported := make(map[string]struct{})
	for _, candidate := range agentSymlinkCheckPaths() {
		name, outcome := scanForSymlinkedComponent(root, candidate)
		if outcome == componentScanClean {
			continue
		}
		// Several candidates share a prefix (.claude, .claude/settings.json), so
		// a symlinked .claude would otherwise be named once per candidate. The
		// vouched branch below does its own recording, because it has two names
		// to track: the followed link and whatever it finds beneath it.
		if outcome != componentScanLinked || !slices.Contains(agent.VouchedSymlinkedDirs(worktreeRoot), name) {
			if _, dup := reported[name]; dup {
				continue
			}
			reported[name] = struct{}{}
		}
		// A link the user vouched for in settings.local.json is followed, not
		// refused, so reporting it as a fault would be wrong twice: it names a
		// problem that is not one, and it hides the fact that Entire is writing
		// somewhere other than where the path appears to lead. Reported below in
		// its own section instead.
		//
		// And then the scan CONTINUES beneath it. Stopping here reported the one
		// link that is fine and stayed silent about the one that is not: with
		// `.claude` vouched and `.claude/skills` a link inside the target,
		// scaffold installation follows the first and refuses the second, so the
		// user saw a failed install and a doctor that named only the allowed
		// link.
		if outcome == componentScanLinked && slices.Contains(agent.VouchedSymlinkedDirs(worktreeRoot), name) {
			if _, dup := reported[name]; !dup {
				reported[name] = struct{}{}
				vouched = append(vouched, name)
			}
			name, outcome = scanBeneathVouchedDir(worktreeRoot, candidate)
			if outcome == componentScanClean {
				continue
			}
			if _, dup := reported[name]; dup {
				continue
			}
			reported[name] = struct{}{}
		}
		switch outcome {
		case componentScanUnreadable:
			unreadable = append(unreadable, name)
		case componentScanWrongType:
			wrongType = append(wrongType, name)
		case componentScanLinked:
			links = append(links, name)
		case componentScanClean:
			// Filtered out above; listed so a new outcome fails the build here.
		}
	}

	if len(vouched) > 0 {
		fmt.Fprintln(w, "Agent config directories: FOLLOWING SYMLINKS")
		printCappedList(w, vouched, func(name string) string {
			return name + " -> " + readlinkOrUnknownIn(root, name)
		})
		fmt.Fprintf(w, "  Allowed by allow_symlinked_agent_dirs in %s. Entire installs hooks and\n",
			settings.EntireSettingsLocalFile)
		fmt.Fprintln(w, "  skills at the far end of these links rather than inside the repository.")
		fmt.Fprintln(w, "  Remove the entry to go back to refusing them.")
	}

	if len(links) > 0 {
		fmt.Fprintln(w, "Agent config directories: SYMLINKS PRESENT")
		printCappedList(w, links, func(name string) string {
			return name + " -> " + readlinkOrUnknownIn(root, name)
		})
		fmt.Fprintln(w, "  Entire will not create or write through a symlinked path here, so the")
		fmt.Fprintln(w, "  hooks and skills that belong under these paths are not installed, and")
		fmt.Fprintln(w, "  `entire status` reports them as absent rather than as blocked.")
		fmt.Fprintln(w, "  Fix: replace each path above with a real directory or file. If it is")
		fmt.Fprintln(w, "  tracked in git, `git rm --cached` it first, and add it to .gitignore so it")
		fmt.Fprintln(w, "  does not come back.")
	}

	// A regular file where a directory belongs gets its own heading, because the
	// fix is to replace the path and no amount of chmod reaches it. Same split
	// the .entire scan makes between ErrEntireDirNotDirectory and
	// ErrEntireDirUnreadable, for the same reason.
	if len(wrongType) > 0 {
		fmt.Fprintln(w, "Agent config directories: BROKEN")
		printCappedList(w, wrongType, func(name string) string {
			what := "of an unknown type"
			if info, err := osroot.LstatNoSymlinks(root, name); err == nil {
				what = paths.DescribeMode(info.Mode())
			}
			return fmt.Sprintf("%s is %s", name, what)
		})
		fmt.Fprintln(w, "  Entire cannot create the hooks and skills that belong under these paths,")
		fmt.Fprintln(w, "  so `entire status` reports them as absent rather than as blocked.")
		fmt.Fprintln(w, "  Fix: replace each path above with a real directory. If it is tracked in")
		fmt.Fprintln(w, "  git, `git rm --cached` it first.")
	}

	// Separate from the links, and reported rather than swallowed: "we could not
	// find out" is not "there is nothing here". Entire's own write will fail on
	// the same path, so a silent scan would leave the user with hooks that never
	// install and a doctor that says nothing.
	if len(unreadable) > 0 {
		fmt.Fprintln(w, "Agent config directories: NOT READABLE")
		printCappedList(w, unreadable, func(name string) string { return name })
		fmt.Fprintln(w, "  Entire could not tell whether these paths are real directories, so it")
		fmt.Fprintln(w, "  cannot say whether hooks and skills can be installed under them.")
		fmt.Fprintln(w, "  Fix: check the ownership and permissions of each path above.")
	}
}

// checkGitHookSymlinks reports a symlink at the active git hooks directory, or
// at one of the hooks Entire manages inside it.
//
// This needs its own function rather than an agentSymlinkCheckPaths entry, and
// the reason is the path itself: that list is worktree-relative and scanned
// through the worktree root, while core.hooksPath can name any directory at all
// — a shared hooks directory in $HOME is a common setup — and a linked
// worktree's hooks live in the common dir. Git resolves where the hooks are;
// this only reports what is sitting there.
//
// The two findings differ in severity and so in remedy. A symlinked DIRECTORY
// stops installation outright: Entire refuses to write hooks through a link, so
// `entire status` reports them absent with nothing to say why — the same
// invisible-after-the-fact condition checkAgentDirSymlinks exists for. A
// symlinked HOOK FILE is not an error at all; it is simply not Entire's, so the
// next install backs it up and chains to it, and the note is there so the user
// is not surprised that the path they set up is no longer what git runs first.
//
// Read-only in both cases. Replacing a link means deciding what to do with its
// target, which is not doctor's call.
func checkGitHookSymlinks(cmd *cobra.Command) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()

	hooksDir, err := strategy.GetHooksDir(ctx)
	if err != nil {
		return // no repository: nothing to check
	}
	info, err := os.Lstat(hooksDir)
	if err != nil {
		return // absent or unreadable: checkGitHooks reports what that costs
	}
	if info.Mode()&os.ModeSymlink != 0 {
		fmt.Fprintln(w, "Git hooks directory: SYMLINK")
		// The resolved target, not os.Readlink's raw contents: a relative link
		// reads relative to the link's own parent, so pasting it into the
		// command below sets a path git resolves from somewhere else. When it
		// cannot be resolved, no command is printed at all -- a remedy the user
		// pastes must not contain a placeholder.
		target, resolved := strategy.HooksDirLinkTarget(hooksDir)
		if resolved {
			fmt.Fprintf(w, "  %s -> %s\n", hooksDir, target)
		} else {
			fmt.Fprintf(w, "  %s -> %s (unresolvable)\n", hooksDir, readlinkOrUnknown(hooksDir))
		}
		fmt.Fprintln(w, "  Entire will not install hooks through a link, so its git hooks are not")
		fmt.Fprintln(w, "  installed. Uninstalling still works: `entire disable` follows the link.")
		if resolved {
			fmt.Fprintln(w, "  Fix: point git at the target directly, which says the same thing without")
			fmt.Fprintln(w, "  the indirection:")
			fmt.Fprintf(w, "    %s\n", strategy.HooksPathCommand(target))
			fmt.Fprintln(w, "  or replace the link with a real directory.")
		} else {
			fmt.Fprintln(w, "  Fix: find where the path is set, then point git at a real directory:")
			fmt.Fprintln(w, "    git config --show-origin --get-all core.hooksPath")
		}
		return
	}
	if !info.IsDir() {
		return // InstallGitHook's own error covers core.hooksPath=/dev/null
	}

	var links []string
	for _, name := range strategy.ManagedGitHookNames() {
		hookInfo, lerr := os.Lstat(filepath.Join(hooksDir, name))
		if lerr == nil && hookInfo.Mode()&os.ModeSymlink != 0 {
			links = append(links, name)
		}
	}
	if len(links) == 0 {
		return
	}

	// No symlinkReportLimit here: the candidates are the five managed hook
	// names, so the list cannot run away the way a walk of .entire can.
	fmt.Fprintln(w, "Git hooks: SYMLINKS PRESENT")
	for _, name := range links {
		full := filepath.Join(hooksDir, name)
		fmt.Fprintf(w, "  %s -> %s\n", full, readlinkOrUnknown(full))
	}
	fmt.Fprintf(w, "  Entire never installs a hook as a symlink, so these belong to you or to\n"+
		"  another tool. It does not read or write through them: the next install\n"+
		"  moves each one to <hook>%s and chains to it, so it still runs, but\n"+
		"  after Entire's rather than instead of it.\n", strategy.GitHookBackupSuffix)
}

// componentScanOutcome is what scanForSymlinkedComponent found.
type componentScanOutcome int

const (
	// componentScanClean: every component that exists is a real file or
	// directory. A component that is simply absent lands here too — an agent
	// Entire was never enabled for has no directory, and that is not a fault.
	componentScanClean componentScanOutcome = iota
	// componentScanLinked: the named component is a symlink.
	componentScanLinked
	// componentScanUnreadable: the named component could not be statted, so
	// nothing is known about it.
	componentScanUnreadable
	// componentScanWrongType: the named component exists as a regular file where
	// a directory has to be. Separate from componentScanUnreadable because the
	// remedies are different things — replace the path versus fix its ownership
	// — and separate from componentScanLinked because the path to name and the
	// thing to put back are both different.
	componentScanWrongType
)

// agentSymlinkCheckPaths returns the worktree-relative paths Entire creates or
// writes through on behalf of an agent, sorted and deduplicated. Each is a full
// path rather than a directory, because scanForSymlinkedComponent examines every
// component of what it is given and the leaf is refused too — for a symlink and
// for a wrong file type alike: HookConfigFile
// reads and writes through ReadFileNoFollow / a pinned-parent rename, and
// writeManagedScaffold does the same, so a symlinked .claude/settings.json is
// as broken as a symlinked .claude.
//
// Two sources, both read from the registry rather than from a list kept here,
// so a newly integrated agent is covered without anyone remembering this
// function: the hook-config paths (agent.HookConfigLocator) and the scaffold
// templates.
//
// Deliberately NOT agent.ProtectedDirs(). That names what the AGENT owns, which
// is a different set in both directions. It is too narrow — `.pi` is there but
// the `.pi/extensions` and `.pi/extensions/entire` that Entire creates below it
// are not, and a symlink at either produced no output at all until the config
// paths were added here. And it is too broad — `.vogon` and an external
// plugin's directories are in it while Entire writes nothing into them. Every
// top-level agent directory Entire does write to is already covered, as a
// component of the config or scaffold path underneath it.
//
// Not gated on the agent being configured, which is a deliberate call rather
// than an oversight. Two of these trees are shared and user-owned — `.github`
// (Copilot CLI's hook config) and `.agents` (Codex's documented skills path) —
// so a monorepo that symlinks either is told about it even though it may never
// enable those agents. That is noise, and it is the lesser fault: gating on
// installation would have to ask whether hooks are installed, and that question
// is answered by reading through the very config a symlink hides, so the check
// would fall silent in exactly the case it exists for.
func agentSymlinkCheckPaths() []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		p = filepath.ToSlash(p)
		if p == "" || p == "." || p == "/" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}

	for _, relPath := range agent.AllHookConfigRelPaths() {
		add(relPath)
	}
	for _, name := range agent.List() {
		add(searchSkillTemplatePath(name))
		add(agentHelpSkillTemplatePath(name))
		// The pre-skill subagent Entire scaffolded and now deletes. Uninstall
		// goes through osroot.LstatNoSymlinks, which refuses a symlinked parent,
		// so .claude/agents/ has to be here or a link there is refused with
		// nothing said about it. .codex/agents was already
		// covered, but only as a side effect of the agent-help template living
		// under them.
		add(legacySearchSubagentPath(name))
	}

	slices.Sort(out)
	return out
}

// scanBeneathVouchedDir continues the component scan inside a vouched symlinked
// agent directory, returning what it finds as a worktree-relative name.
//
// The outer scan stops at the first symlink, which is the right answer when that
// link is a fault. When it is one the user vouched for, the components below it
// are still Entire's to check and still refused by MkdirAllNoSymlink, so the
// scan has to resume from the link's target. agent.OpenAnchoredRoot is the same
// resolution the writers use, so doctor reports on exactly the tree they act on.
//
// A vouched link that will not resolve is reported unreadable rather than
// silently dropped: every write through it fails, which is precisely the state
// worth naming.
func scanBeneathVouchedDir(worktreeRoot, candidate string) (string, componentScanOutcome) {
	innerRoot, innerName, err := agent.OpenAnchoredRoot(worktreeRoot, candidate)
	if err != nil {
		return candidate, componentScanUnreadable
	}
	if innerName == candidate {
		// Nothing was followed after all, so the outer scan already had it.
		return "", componentScanClean
	}
	found, outcome := scanForSymlinkedComponent(innerRoot, innerName)
	if outcome == componentScanClean {
		return "", componentScanClean
	}
	prefix := strings.TrimSuffix(candidate, "/"+innerName)
	return prefix + "/" + found, outcome
}

// scanForSymlinkedComponent walks name one component at a time and reports the
// shortest prefix that is a symlink, or that could not be statted at all.
//
// Prefixes are examined shortest first so the walk stops at a link before it
// would resolve anything through it, which is both the correct answer to report
// (the outermost link is the one to replace) and the reason a plain root.Lstat
// of the full name is not enough: that call follows an in-root parent link and
// reports the far end's mode.
//
// A component that does not exist ends the walk clean — an absent .claude is
// not a misconfiguration — but every OTHER stat error is reported, matching
// checkEntireDirSymlinks' NOT READABLE arm. Treating them alike would answer
// "we could not find out" with "everything is fine", on exactly the paths
// Entire is about to try to write to.
func scanForSymlinkedComponent(root *os.Root, name string) (string, componentScanOutcome) {
	components := strings.Split(name, "/")
	for i := range components {
		prefix := strings.Join(components[:i+1], "/")
		info, err := root.Lstat(prefix)
		if os.IsNotExist(err) {
			return "", componentScanClean
		}
		if err != nil {
			return prefix, componentScanUnreadable
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return prefix, componentScanLinked
		}
		// Every component's shape is checked, with the expectation depending on
		// where it sits: a component with more path still to go has to be a
		// directory, and the leaf has to be a regular file. Both are allowlists
		// rather than tests for one rejected type — the .entire scan's doc spends
		// a paragraph on why an allowlist a rejected type can enter by setting an
		// extra bit is not an allowlist — and an earlier revision that only
		// looked for a regular file at a non-leaf missed a FIFO, socket or device
		// node entirely.
		//
		// The leaf matters as much as its parents, and for a worse reason: a FIFO
		// at `.claude/settings.json` does not fail the read, it BLOCKS it. Every
		// agent's config read goes through osroot.OpenNoFollow, whose open(2) has
		// no O_NONBLOCK, so `entire doctor` hangs in openat until interrupted.
		// Reporting it is all this scan can do; refusing to open one is
		// OpenNoFollow's job.
		//
		// Identified from the mode rather than from the ENOTDIR the next Lstat
		// would return, which would mean being right about which errno each
		// platform picks. fs.ModeIrregular is tolerated the way the .entire scan
		// tolerates it: Windows maps directory junctions and cloud placeholders
		// onto that bit, a junction arriving as bare ModeIrregular (a
		// name-surrogate reparse tag withholds ModeDir) and a placeholder
		// directory as ModeDir|ModeIrregular.
		if !componentHasExpectedShape(info.Mode(), prefix == name) {
			return prefix, componentScanWrongType
		}
	}
	return "", componentScanClean
}

// componentHasExpectedShape reports whether mode is what has to be at this
// position: a regular file at the leaf, something a path can descend through
// above it. fs.ModeIrregular is masked out of both tests rather than matched
// against — see scanForSymlinkedComponent for why Windows makes that necessary,
// and note it is why a bare ModeIrregular satisfies the leaf test as well as
// the directory one.
func componentHasExpectedShape(mode fs.FileMode, isLeaf bool) bool {
	t := mode.Type() &^ fs.ModeIrregular
	if isLeaf {
		return t == 0
	}
	return t == fs.ModeDir
}

// readlinkOrUnknown renders a symlink's target for a diagnostic, never failing:
// an unreadable link is still worth naming.
func readlinkOrUnknown(name string) string {
	target, err := os.Readlink(name)
	if err != nil {
		return "(unreadable)"
	}
	return target
}

// readlinkOrUnknownIn is readlinkOrUnknown for a name inside root.
func readlinkOrUnknownIn(root *os.Root, name string) string {
	target, err := root.Readlink(name)
	if err != nil {
		return "(unreadable)"
	}
	return target
}

// checkLogSink reports a .entire/logs Entire cannot write to.
//
// Every other diagnostic in the CLI is delivered by writing there, and that
// write is deliberately silent about its own failure — a dropped log line must
// never surface as an error in the caller. So an unwritable log directory
// presents exactly like a repo where nothing ever ran: no message, exit 0, and
// an absent or empty entire.log. That is the shape of the support report this
// logging work exists to fix, so doctor is the wrong command to reproduce it.
//
// Read-only. The fixes are ownership and permissions, which doctor cannot take
// on the user's behalf.
//
// A nil logger means the entry point declined to build one, i.e. Entire was
// never set up here — nothing to nag about, and reading it back from the
// context is what keeps this check on the same directory the logger actually
// uses instead of re-deriving the path.
func checkLogSink(cmd *cobra.Command) {
	err := logging.LoggerFromContext(cmd.Context()).EnsureOpen()
	if err == nil {
		return
	}

	w := cmd.OutOrStdout()
	fmt.Fprintln(w, "Operational logs: NOT WRITABLE")
	fmt.Fprintf(w, "  %v\n", err)
	fmt.Fprintf(w, "  Entire's diagnostics are being dropped, including the redaction warnings\n")
	fmt.Fprintf(w, "  that explain why a custom rule isn't matching. `entire doctor logs` and\n")
	fmt.Fprintf(w, "  `entire doctor bundle` have nothing to report until this is fixed.\n")
	fmt.Fprintf(w, "  Fix: resolve the error above so %s is a writable directory — commonly\n", logging.LogsDir)
	fmt.Fprintln(w, "  ownership or permissions, a regular file occupying the path, or a full disk.")
}

// checkHookDrift reports when an installed agent's Entire hook config is out
// of date, as `entire status` does, and offers to update it. Typical causes: a
// config written by an older release lacks a hook this CLI installs or still
// uses tool matchers that no longer fire ("Task"/"TodoWrite"), or a repo
// committed a Pi/OpenCode extension that the template has since moved past.
// The fix is the hook install `entire agent add <agent>` runs, without --force
// so the timeouts and fields the user set on Entire's hooks survive.
//
// outcomes is what checkAgentSettings did per agent, and decides whether the
// drift is offered as a fix. A pending agent's config is out of date at least
// for the repair still on offer, and other drift may sit behind it, so the
// report points at that repair. After the add-only hook install, remaining
// drift may be hooks doctor kept because it does not know them, which this CLI
// cannot tell from a newer CLI's; the report says so and names the rewrite
// that would drop them instead of offering it. Hooks written for another OS
// are only reported: rewriting a committed file for this OS breaks it for
// teammates on the other. Stays silent for agents that aren't installed here
// or don't implement a drift check.
func checkHookDrift(cmd *cobra.Command, outcomes map[types.AgentName]settingsOutcome, fixes *doctorFixes) error {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	var errs []error
	for _, name := range GetAgentsWithHooksInstalled(ctx) {
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		if _, ownsDiagnostics := agent.AsEffectiveHookDiagnostics(ag); ownsDiagnostics {
			continue
		}
		if err := reportAgentHookDrift(ctx, w, ag, outcomes[name], fixes); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reportAgentHookDrift is checkHookDrift for one agent. outcome is what
// checkAgentSettings did for it. Drift with nothing else pending is a repair
// doctor offers through fixes: the install `entire agent add` runs, without
// --force. A nil fixes means the report follows a repair doctor just made, so
// what is left is only named, never offered again in the same run. The
// returned error is that repair's, under --force.
func reportAgentHookDrift(ctx context.Context, w io.Writer, ag agent.Agent, outcome settingsOutcome, fixes *doctorFixes) error {
	hf, ok := agent.AsHookFreshness(ag)
	if !ok {
		return nil
	}
	displayName := string(ag.Type())
	addCommand := fmt.Sprintf("  Run `entire agent add %s` to update it.", ag.Name())
	const forceLine1 = "  If that does not fix it, add --force, which rebuilds Entire's hooks and"
	const forceLine2 = "  drops any changes you made to them."
	switch hf.CheckHookConfig(ctx) {
	case agent.HooksAbsent:
		// Not installed in this repo — nothing to report.
	case agent.HooksCurrent:
		fmt.Fprintf(w, "✓ %s hook config: OK\n", displayName)
	case agent.HooksOutdated:
		fmt.Fprintf(w, "%s hooks: OUT OF DATE\n", displayName)
		fmt.Fprintln(w, "  The installed hook config no longer matches what this CLI writes, so")
		fmt.Fprintln(w, "  some hooks may not fire, or may block the agent if `entire` stalls on launch.")
		switch outcome {
		case settingsPending:
			fmt.Fprintf(w, "  Fix the settings reported above first. If this stays, run `entire agent add %s` to update it.\n", ag.Name())
		case settingsHooksAdded:
			fmt.Fprintln(w, "  Doctor adds only what is missing and keeps every Entire hook it does not know, so")
			fmt.Fprintln(w, "  what is left may be hooks a newer CLI wrote. If no teammate runs a newer CLI,")
			fmt.Fprintf(w, "  run `entire agent add %s` to rewrite Entire's hooks to this version's.\n", ag.Name())
		case settingsRepaired, settingsNone:
			// Timeouts or the deny rule keep no unknown hook, so what is
			// left is plain drift, as when nothing needed repair.
			if fixes == nil {
				fmt.Fprintln(w, addCommand)
				break
			}
			if !hookUpdateKeepsUserChanges(ag) {
				fmt.Fprintf(w, "  Run `entire agent add %s` to update it. That replaces Entire's whole entry,\n", ag.Name())
				fmt.Fprintln(w, "  including handlers and timeouts you added to it.")
				return nil
			}
			fmt.Fprintln(w, "  Fix: update Entire's hooks to the ones this CLI writes. Your own hooks are untouched.")
			return fixes.offer(w, doctorFix{
				title:    fmt.Sprintf("Update Entire's %s hooks", displayName),
				headless: []string{addCommand, forceLine1, forceLine2},
				apply:    func() error { return updateAgentHooks(ctx, w, ag) },
			})
		}
		fmt.Fprintln(w, forceLine1)
		fmt.Fprintln(w, forceLine2)
	case agent.HooksForOtherHost:
		fmt.Fprintf(w, "%s hooks: WRITTEN FOR ANOTHER OS\n", displayName)
		fmt.Fprintln(w, "  The installed hook commands are the ones Entire writes on another OS, and")
		fmt.Fprintln(w, "  this OS cannot run them, so no hooks fire here. This usually means the")
		fmt.Fprintln(w, "  hook config was committed from a teammate's checkout on that OS.")
		fmt.Fprintf(w, "  Run `entire agent add %s` to rewrite it for this OS. If the file is\n", ag.Name())
		fmt.Fprintln(w, "  committed, that breaks it for teammates on the other OS.")
	}
	return nil
}

// hookUpdateKeepsUserChanges reports whether ag's hook install, without
// --force, keeps what the user added to Entire's hooks. Only then does doctor
// offer the update as a fix that leaves the user's own hooks untouched.
// Antigravity's does not: its install replaces Entire's whole entry, extra
// handlers and timeouts included, and the same rewrite is what an entry
// committed from another OS would get, which breaks it for that OS.
func hookUpdateKeepsUserChanges(ag agent.Agent) bool {
	return ag.Name() != agent.AgentNameAntigravity
}

// updateAgentHooks brings ag's Entire hooks up to what this CLI writes: the
// hook install `entire agent add` runs, without --force and without that
// command's settings changes, so a repository doctor is run in is never
// enabled by it. It then says whether the config is current, because an
// install without --force keeps what it cannot place.
func updateAgentHooks(ctx context.Context, w io.Writer, ag agent.Agent) error {
	if _, _, err := installAgentHooks(ctx, ag, false); err != nil {
		return fmt.Errorf("failed to update %s hooks: %w", ag.Type(), err)
	}
	if hf, ok := agent.AsHookFreshness(ag); ok && hf.CheckHookConfig(ctx) != agent.HooksCurrent {
		fmt.Fprintln(w, "  Updated, but the hook config still does not match what this CLI writes.")
		fmt.Fprintf(w, "  Run `entire agent add %s --force`, which rebuilds Entire's hooks and\n", ag.Name())
		fmt.Fprintln(w, "  drops any changes you made to them.")
		return nil
	}
	fmt.Fprintln(w, "  ✓ Fixed: hooks updated")
	fmt.Fprintln(w, "  The hook config changed. Commit or revert it as you prefer.")
	return nil
}

// agentSettingsFindings is what checkAgentSettings found in one agent's
// config: the repairs Entire's own entries there need. Each is detected
// read-only and fixed only with the user's yes or --force.
type agentSettingsFindings struct {
	// missingHooks: hooks this CLI needs are absent (agent.RequiredHooksReporter),
	// and the agent can add them without touching the rest
	// (agent.MissingHookInstaller).
	missingHooks bool
	// missingTimeouts: Entire hooks lack the timeout this CLI writes
	// (agent.HookTimeoutRepairer).
	missingTimeouts bool
	// retiredRule: the retired metadata deny rule is still present
	// (agent.PermissionConfigOwner; see agent.MetadataDenyRule).
	retiredRule bool
}

func (f agentSettingsFindings) any() bool {
	return f.missingHooks || f.missingTimeouts || f.retiredRule
}

// detectAgentSettings reads ag's config and reports which repairs it needs.
// Read-only; a config that cannot be read reports nothing.
func detectAgentSettings(ctx context.Context, ag agent.Agent) agentSettingsFindings {
	var f agentSettingsFindings
	if reporter, ok := agent.AsRequiredHooksReporter(ag); ok {
		if _, canAdd := agent.AsMissingHookInstaller(ag); canAdd {
			f.missingHooks = reporter.MissingRequiredHooks(ctx)
		}
	}
	if repairer, ok := agent.AsHookTimeoutRepairer(ag); ok {
		f.missingTimeouts = repairer.HasMissingHookTimeouts(ctx)
	}
	f.retiredRule = agent.HasRetiredMetadataDenyRule(ctx, ag)
	return f
}

// settingsOutcome is what checkAgentSettings did for one agent that needed a
// repair, for checkHookDrift.
type settingsOutcome int

const (
	// settingsNone: no repair was needed, the map's zero value.
	settingsNone settingsOutcome = iota
	// settingsPending: reported but not fixed (no terminal, a no, a failed
	// prompt or a failed repair).
	settingsPending
	// settingsRepaired: doctor's repairs were applied and no hook was added.
	settingsRepaired
	// settingsHooksAdded: the repairs included the add-only hook install,
	// which keeps every Entire hook it does not know.
	settingsHooksAdded
)

// checkAgentSettings reports, for every installed agent, the repairs its
// config needs to Entire's own entries, and asks once per agent before making
// them: hooks this CLI needs that are missing, timeouts a config from an older
// CLI lacks, and the retired metadata deny rule. Every repair changes only
// what Entire wrote; the hooks are added without touching any other hook, so
// a config a teammate's newer CLI wrote keeps that CLI's hooks. The config is
// usually tracked in git, so the change shows up in `git status`: the user is
// told the file changed so they can commit or revert it.
//
// With --force the repairs are made without asking. Without --force and
// nobody to ask, nothing changes and doctor says how to be asked, warning that
// --force applies every other doctor fix too: it can discard stuck sessions,
// which nobody asked for by wanting their hooks fixed. Runs before
// checkHookDrift, so that check reports on the repaired config; it returns
// what it did per agent that needed a repair, for that check.
func checkAgentSettings(cmd *cobra.Command, fixes *doctorFixes) (map[types.AgentName]settingsOutcome, error) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	outcomes := make(map[types.AgentName]settingsOutcome)
	var errs []error
	for _, name := range GetAgentsWithHooksInstalled(ctx) {
		ag, err := agent.Get(name)
		if err != nil {
			continue
		}
		findings := detectAgentSettings(ctx, ag)
		if !findings.any() {
			continue
		}
		reportAgentSettings(ctx, w, ag, findings)
		if fixes.force {
			outcome, err := repairAgentSettings(ctx, w, ag, findings)
			if err != nil {
				errs = append(errs, err)
				outcome = settingsPending
			}
			outcomes[name] = outcome
			continue
		}
		// Offered, not made: pending until the run asks, so the drift check
		// points at this repair instead of offering a second one over it.
		outcomes[name] = settingsPending
		if err := fixes.offer(w, doctorFix{
			title: fmt.Sprintf("Fix Entire's %s settings", ag.Type()),
			headless: []string{
				"  Run `entire doctor` from a terminal to be asked first.",
				"  `entire doctor --force` fixes these too, but applies every other doctor fix without asking.",
			},
			apply: func() error {
				outcome, err := repairAgentSettings(ctx, w, ag, findings)
				if err != nil {
					return err
				}
				// The drift check ran before this repair and could only point
				// at it; say now what the repair left.
				return reportAgentHookDrift(ctx, w, ag, outcome, nil)
			},
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return outcomes, errors.Join(errs...)
}

// reportAgentSettings says what each finding means and what the fix changes.
func reportAgentSettings(ctx context.Context, w io.Writer, ag agent.Agent, f agentSettingsFindings) {
	if f.missingHooks {
		fmt.Fprintf(w, "%s hooks: MISSING HOOKS\n", ag.Type())
		fmt.Fprintln(w, "  This repo's Entire hooks lack hooks this CLI needs, so some activity isn't recorded.")
		if reporter, ok := agent.AsRequiredHooksReporter(ag); ok && settings.IsSessionIntentEnabled(ctx) && reporter.MissingSessionIntentHook(ctx, false) {
			fmt.Fprintln(w, "  Session intents aren't sent live until they are added.")
		}
		fmt.Fprintln(w, "  Fix: add the missing hooks. No other hook changes.")
	}
	if f.missingTimeouts {
		fmt.Fprintf(w, "%s hooks: MISSING TIMEOUTS\n", ag.Type())
		fmt.Fprintln(w, "  Some Entire hooks have no timeout, so the agent applies its own default,")
		fmt.Fprintln(w, "  which can block the agent too long or stop a hook before it finishes.")
		fmt.Fprintln(w, "  Fix: add the timeouts. Your own hooks and timeouts are untouched.")
	}
	if f.retiredRule {
		fmt.Fprintf(w, "%s permissions: STALE RULE\n", ag.Type())
		fmt.Fprintf(w, "  A retired Entire deny rule (%s) is still present.\n", agent.MetadataDenyRule)
		fmt.Fprintln(w, "  It makes ordinary commands (a recursive grep from the repo root, or any")
		fmt.Fprintln(w, "  command naming that path) need manual approval, and it no longer protects")
		fmt.Fprintln(w, "  anything: the file it guarded is removed once a session is condensed.")
		fmt.Fprintln(w, "  Fix: remove the rule. Your other deny rules are untouched.")
	}
}

// repairAgentSettings makes the repairs f names and reports each one made.
// The missing hooks are checked again first: the file may have changed while
// the question waited. A repair that fails is doctor's error; the others
// still run, since each touches its own entries.
func repairAgentSettings(ctx context.Context, w io.Writer, ag agent.Agent, f agentSettingsFindings) (settingsOutcome, error) {
	var errs []error
	changed := false
	outcome := settingsRepaired
	if f.missingHooks {
		reporter, _ := agent.AsRequiredHooksReporter(ag)
		installer, _ := agent.AsMissingHookInstaller(ag)
		added := 0
		if reporter.MissingRequiredHooks(ctx) {
			var err error
			if added, err = installer.InstallMissingHooks(ctx); err != nil {
				errs = append(errs, fmt.Errorf("add missing %s hooks: %w", ag.Type(), err))
			}
		}
		if added > 0 {
			fmt.Fprintln(w, "  ✓ Fixed: missing hooks added")
			changed = true
			outcome = settingsHooksAdded
		} else if len(errs) == 0 {
			fmt.Fprintln(w, "  Nothing added: the hooks are no longer missing. Run `entire doctor` again.")
		}
	}
	if f.missingTimeouts {
		repairer, _ := agent.AsHookTimeoutRepairer(ag)
		if ok, err := repairer.RepairHookTimeouts(ctx); err != nil {
			errs = append(errs, fmt.Errorf("add missing %s hook timeouts: %w", ag.Type(), err))
		} else if ok {
			fmt.Fprintln(w, "  ✓ Fixed: timeouts added (your own hooks and timeouts are untouched).")
			changed = true
		}
	}
	if f.retiredRule {
		if ok, err := agent.RepairRetiredMetadataDenyRule(ctx, ag); err != nil {
			errs = append(errs, fmt.Errorf("remove retired %s deny rule: %w", ag.Type(), err))
		} else if ok {
			fmt.Fprintln(w, "  ✓ Fixed: rule removed (your other deny rules are untouched).")
			changed = true
		}
	}
	if changed {
		fmt.Fprintln(w, "  The settings file changed. Commit or revert it as you prefer.")
	}
	return outcome, errors.Join(errs...)
}

// checkRetiredGeminiHooks removes the Entire hook entries Gemini CLI support
// installed in .gemini/settings.json. Nothing else will: that agent is no
// longer registered, so `entire enable`, `entire agent remove` and the uninstall
// sweep over installed agents never visit its config. The user's own hooks and
// settings in the file are kept.
func checkRetiredGeminiHooks(cmd *cobra.Command) {
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	worktreeRoot, err := paths.WorktreeRoot(ctx)
	if err != nil {
		return // no repository: nothing to check
	}
	changed, err := removeRetiredGeminiHooks(worktreeRoot)
	if err != nil {
		fmt.Fprintln(w, "Gemini CLI hooks: CHECK FAILED")
		fmt.Fprintf(w, "  Could not remove Entire hooks left by removed Gemini CLI support: %v\n", err)
		fmt.Fprintf(w, "  Delete the entries running 'entire hooks gemini ...' from %s by hand.\n", retiredGeminiHookConfigRelPath)
		return
	}
	if changed {
		fmt.Fprintln(w, "Gemini CLI hooks: RETIRED")
		fmt.Fprintf(w, "  Entire no longer supports Gemini CLI, but %s still ran Entire hooks.\n", retiredGeminiHookConfigRelPath)
		fmt.Fprintln(w, "  ✓ Fixed: Entire's entries removed (your other hooks and settings are untouched).")
		fmt.Fprintln(w, "  The settings file changed — commit or revert it as you prefer.")
	}
}

// checkSummaryProvider reports a configured summary_generation.provider naming
// a registered agent that cannot generate text. See
// unsupportedSummaryProviderError for how such a value gets written.
//
// Worth a check of its own because nothing else says a word about it: the
// settings loader validates only model-without-provider, `entire status` never
// mentions summary generation, and the resolver's error surfaces at
// `checkpoint explain --generate` / `dispatch` — commands a
// user may not run for weeks after the edit, by which time the cause is not in
// view. Read-only; the remedy is the user's choice of provider, and the value
// may live in a committed settings.json where a rewrite changes everyone's.
//
// Two conditions are deliberately out of scope. An UNREGISTERED name is the
// external-plugin shape, where telling "not installed" from "installed but the
// external_agents grant is missing" means running discovery — and doctor must
// not exec a plugin to write a diagnostic (`entire status` already reports the
// grant rejection). An off-$PATH binary is machine-local and expected, so the
// resolver reports it at the point of use instead.
func checkSummaryProvider(cmd *cobra.Command) {
	ctx := cmd.Context()
	s, err := loadSummarySettings(ctx)
	if err != nil {
		// Not reported: a settings file that will not load is a louder problem
		// than this check, and doctor's own PreRunE already reads it.
		logging.Warn(ctx, "could not load settings for summary provider check",
			slog.String("error", err.Error()))
		return
	}
	if s.SummaryGeneration == nil || s.SummaryGeneration.Provider == "" {
		return
	}

	name := types.AgentName(s.SummaryGeneration.Provider)
	_, registered, capable := summaryCapableAgent(name)
	// The retired name is unregistered, but unlike a plugin's it is known not
	// to be coming back, so it is reported rather than left to the resolver.
	retired := !registered && name == retiredGeminiAgentName && !retiredGeminiNameClaimed()
	if (!registered && !retired) || capable {
		return
	}

	w := cmd.OutOrStdout()
	sourceFile, isLocal := summaryProviderSourceLayer(ctx, s)
	fmt.Fprintln(w, "Summary provider: UNUSABLE")
	if retired {
		fmt.Fprintf(w, "  summary_generation.provider is %q in %s, but Gemini CLI is no longer supported.\n", name, sourceFile)
	} else {
		fmt.Fprintf(w, "  summary_generation.provider is %q in %s, which cannot generate text.\n", name, sourceFile)
	}
	fmt.Fprintln(w, "  `entire checkpoint explain --generate` and `entire dispatch`")
	fmt.Fprintln(w, "  both fail while it is set.")
	// The command names an INSTALLED provider, not merely a capable one.
	// summaryCapableProviderNames is deliberately unfiltered by $PATH — it
	// answers "what does this field accept" — but a command built from its
	// first entry is alphabetical, so it says claude-code on a machine with no
	// claude, and `configure` then rejects it for exactly that. The user this
	// check fires for is the likeliest to have only one agent installed.
	installed := listEnabledSummaryProviders(ctx)
	if len(installed) > 0 {
		fix := "entire configure --summarize-provider " + string(installed[0].Name)
		if isLocal {
			fix += " --local"
		}
		fmt.Fprintf(w, "  Fix: %s\n", fix)
	}
	if capable := summaryCapableProviderNames(); len(capable) > 0 {
		// The accepted values, listed as data rather than as something to
		// paste — a <a|b|c> placeholder is not copy-pasteable, since the shell
		// reads < as a redirect and | as a pipe.
		line := "  Supported: " + strings.Join(capable, ", ")
		if len(installed) == 0 {
			// No Fix line was printed above, so say why rather than leaving the
			// reader to wonder where the command went.
			line += " (none installed; install one first)"
		}
		fmt.Fprintln(w, line)
	}
	fmt.Fprintln(w, "  No `entire` command writes this value, so it was hand-edited or written by an agent.")
}

// summaryProviderSourceLayer reports which settings file supplies the effective
// provider, and whether that file is the local layer.
//
// The remedy needs it. `entire configure` with no layer flag writes the PROJECT
// file whenever one exists (settingsTargetFile), so a provider coming from
// settings.local.json would be "fixed" in the wrong file: the command reports
// success, the local layer still overrides it, and doctor still reports the
// fault. Naming the file also answers the question the diagnosis otherwise
// leaves open — which of two settings files to open.
//
// Local wins when it carries the key at all, which is the merge rule the loader
// applies, so matching on the effective value is enough to identify the source.
// A read failure or a missing file falls back to the project layer, matching
// where `configure` would write.
//
// LocalLayerRejection is consulted first, and it is not an optimisation: a
// TRACKED settings.local.json is dropped wholesale by the loader, so its
// contents are not the effective value however well they match. Reading the
// file directly cannot see that — it would attribute a provider both files
// happen to share to the local layer and send the user to edit a file the
// loader ignores, leaving the project-level fault in place behind a success
// message. That is the same class of wrong-file advice as the missing --local.
func summaryProviderSourceLayer(ctx context.Context, merged *settings.EntireSettings) (relPath string, isLocal bool) {
	if merged == nil || merged.SummaryGeneration == nil {
		return settings.EntireSettingsFile, false
	}
	if merged.LocalLayerRejection() != "" {
		return settings.EntireSettingsFile, false
	}
	localAbs, err := paths.AbsPath(ctx, settings.EntireSettingsLocalFile)
	if err != nil {
		return settings.EntireSettingsFile, false
	}
	// loadFromFile returns empty settings for a missing file, so absence is
	// simply "the local layer does not supply it".
	local, err := loadSummarySettingsFromFile(localAbs)
	if err != nil {
		return settings.EntireSettingsFile, false
	}
	if local.SummaryGeneration != nil && local.SummaryGeneration.Provider == merged.SummaryGeneration.Provider {
		return settings.EntireSettingsLocalFile, true
	}
	return settings.EntireSettingsFile, false
}

// checkCodexHookTrust reports whether Codex can discover its effective
// hooks file, whether its Entire-managed event set is current, and whether the
// local Codex config has approval records for every declared hook. All checks
// are structural; Entire never computes or copies Codex trust hashes.
func checkCodexHookTrust(cmd *cobra.Command, fixes *doctorFixes) error {
	diagnostics := codex.InspectHookDiagnostics(cmd.Context())
	w := cmd.OutOrStdout()
	issue := codexHookIssueFromDiagnostics(diagnostics)
	if issue == nil {
		if diagnostics.Discovered.State == codex.HookFileEntire && diagnostics.Discovery.ProjectLayerExists() {
			writeCodexInstalledAndTrust(w, diagnostics)
		}
		return nil
	}

	worktreePath := diagnostics.WorktreeHooks.Path()
	discoveredPath := diagnostics.Discovery.DiscoveredHooks.Path()
	switch issue.State {
	case codexHookStateDiscoveryUnresolved:
		fmt.Fprintln(w, "Codex hooks: UNRESOLVED")
		if worktreePath != "" {
			fmt.Fprintf(w, "  Current-worktree hooks: %s\n", worktreePath)
		}
		fmt.Fprintf(w, "  Entire could not resolve the hooks file Codex discovers: %v\n", diagnostics.Discovery.Diagnostic)
		fmt.Fprintln(w, "  Inspect the Git layout manually; Entire will not guess or write to another checkout.")
	case codexHookStateMalformedDiscovered, codexHookStateUnavailableDiscovered:
		writeCodexDiscoveredInspectionWarning(w, discoveredPath, diagnostics.Discovered.State, diagnostics.Discovered.Err)
	case codexHookStateProjectLayerMissing:
		writeCodexMissingProjectLayerWarning(w, filepath.Dir(worktreePath), discoveredPath)
	case codexHookStateInactiveWorktreePath:
		writeCodexInactiveWorktreeWarning(w, worktreePath, discoveredPath)
	case codexHookStateWorktreePathNotDiscovered:
		writeCodexActiveViaRoot(w, diagnostics)
	case codexHookStateMalformedWorktree, codexHookStateUnavailableWorktree:
		writeCodexWorktreeInspectionWarning(w, worktreePath, diagnostics.Worktree.State, diagnostics.Worktree.Err)
	case codexHookStateOutdated:
		writeCodexInstalledAndTrust(w, diagnostics)
		fmt.Fprintln(w, "Codex hooks: OUT OF DATE")
		fmt.Fprintf(w, "  Codex-discovered hooks: %s\n", discoveredPath)
		if len(diagnostics.Discovered.Missing) > 0 {
			fmt.Fprintf(w, "  %d hook(s) the CLI installs today aren't declared there:\n", len(diagnostics.Discovered.Missing))
			for _, ev := range diagnostics.Discovered.Missing {
				fmt.Fprintf(w, "    - %s\n", ev)
			}
		} else {
			fmt.Fprintln(w, "  Entire-managed commands or timeouts there do not match this CLI.")
		}
		if diagnostics.PathsDiffer() {
			// The file Codex reads belongs to another checkout, and Entire
			// writes hooks only into the one it runs in.
			writeCodexPrimaryCheckoutRemedy(w)
			break
		}
		if diagnostics.Discovered.OtherHostForm {
			// Written for another OS, usually by a teammate's checkout:
			// rewriting a committed file for this one breaks theirs.
			fmt.Fprintln(w, "  Some of these hook commands are the ones Entire writes on another OS, which")
			fmt.Fprintln(w, "  usually means the file was committed from a teammate's checkout on that OS.")
			fmt.Fprintln(w, "  Run `entire agent add codex` to rewrite it for this OS. If the file is")
			fmt.Fprintln(w, "  committed, that breaks it for teammates on the other OS.")
			break
		}
		fmt.Fprintln(w, "  Fix: update Entire's hooks there to the ones this CLI writes. Your own hooks are untouched.")
		return fixes.offer(w, doctorFix{
			title: "Update Entire's Codex hooks",
			headless: []string{
				"  Run `entire agent add codex` from this worktree to refresh it.",
				"  If that does not fix it, add --force.",
			},
			apply: func() error { return updateCodexHooks(cmd.Context(), w) },
		})
	case codexHookStateTrustReview:
		writeCodexInstalledAndTrust(w, diagnostics)
	}
	return nil
}

// updateCodexHooks is updateAgentHooks for Codex, which reports through its
// own diagnostics: the file Codex discovers, and the approval every changed
// hook needs again before Codex runs it.
func updateCodexHooks(ctx context.Context, w io.Writer) error {
	ag, err := agent.Get(agent.AgentNameCodex)
	if err != nil {
		return fmt.Errorf("failed to update Codex hooks: %w", err)
	}
	if _, _, err := installAgentHooks(ctx, ag, false); err != nil {
		return fmt.Errorf("failed to update Codex hooks: %w", err)
	}
	diagnostics := codex.InspectHookDiagnostics(ctx)
	if issue := codexHookIssueFromDiagnostics(diagnostics); issue != nil && issue.State == codexHookStateOutdated {
		fmt.Fprintln(w, "  Updated, but the hooks still do not match what this CLI writes.")
		fmt.Fprintln(w, "  Run `entire agent add codex --force`, which rebuilds Entire's hooks and")
		fmt.Fprintln(w, "  drops any changes you made to them.")
		return nil
	}
	fmt.Fprintln(w, "  ✓ Fixed: hooks updated")
	fmt.Fprintln(w, "  The hook config changed. Commit or revert it as you prefer.")
	writeCodexInstalledAndTrust(w, diagnostics)
	return nil
}

func writeCodexInstalledAndTrust(w io.Writer, diagnostics codex.HookDiagnostics) {
	writeCodexHookStatus(w, diagnostics, false)
}

func writeCodexActiveViaRoot(w io.Writer, diagnostics codex.HookDiagnostics) {
	writeCodexHookStatus(w, diagnostics, true)
}

func writeCodexHookStatus(w io.Writer, diagnostics codex.HookDiagnostics, activeViaRoot bool) {
	if diagnostics.Discovered.CoreInstalled {
		if activeViaRoot {
			fmt.Fprintln(w, "✓ Codex hooks: ACTIVE (via root checkout)")
		} else {
			fmt.Fprintln(w, "✓ Codex hooks: INSTALLED")
		}
		fmt.Fprintf(w, "  Codex-discovered hooks: %s\n", diagnostics.Discovery.DiscoveredHooks.Path())
	}
	switch {
	case len(diagnostics.Trust.Declared) > 0 && !diagnostics.Trust.Known:
		fmt.Fprintln(w, "Codex hook trust: UNKNOWN")
		fmt.Fprintln(w, "  The hooks are installed, but Codex's local approval records could not be read.")
		fmt.Fprintln(w, "  Open /hooks inside Codex to review their active state.")
	case len(diagnostics.Trust.Gaps) > 0:
		fmt.Fprintln(w, "Codex hook trust: REVIEW NEEDED")
		fmt.Fprintf(w, "  %d installed hook(s) have no approval record at the Codex-discovered path:\n", len(diagnostics.Trust.Gaps))
		for _, ev := range diagnostics.Trust.Gaps {
			fmt.Fprintf(w, "    - %s\n", ev)
		}
		fmt.Fprintln(w, "  Open /hooks inside Codex to approve them.")
	case len(diagnostics.Trust.Declared) > 0:
		fmt.Fprintln(w, "✓ Codex hook approval records: PRESENT")
	}
}

// antigravityDoctorSubject gates both Antigravity checks the same way: they
// only apply where Entire's Antigravity hooks are installed and switched on
// AND agy is on PATH. A teammate's checkout can carry the hooks on a machine
// that never uses agy; reporting there would be a false positive. One gate,
// evaluated once.
//
// The "enabled": false check is here rather than in AreHooksInstalled because
// that predicate also drives agent auto-detection and `entire agent list`,
// where an entry the user switched off is still genuinely present. Only
// doctor's advice is unwanted for a configuration nobody asked to run.
func antigravityDoctorSubject(cmd *cobra.Command) (*antigravity.AntigravityAgent, bool) {
	ag := &antigravity.AntigravityAgent{}
	installed, err := ag.AreHooksInstalled(cmd.Context())
	if err != nil || !installed {
		return nil, false
	}
	if disabled, err := ag.HooksDisabled(cmd.Context()); err != nil || disabled {
		return nil, false
	}
	if _, err := exec.LookPath("agy"); err != nil {
		return nil, false
	}
	return ag, true
}

// checkAntigravityTitleTee warns, from any repository, when agy's global title
// slot is routed through a Windows tee an earlier version wrote, which still
// looks for `entire` in the folder agy was opened in. Where Antigravity hooks
// are installed in this repo, it also warns when the slot — agy's only
// token-usage surface — is not routed through Entire, which leaves token
// counts missing from checkpoints. Both need agy on PATH, as the install that
// rewrites the slot does. Warn-only.
func checkAntigravityTitleTee(cmd *cobra.Command) {
	w := cmd.OutOrStdout()
	// The title command is global and runs in every folder agy opens, so an
	// outdated one is reported from any repository, not only where
	// Antigravity's hooks are enabled. The remedy installs Antigravity's hooks
	// in the repository it runs in, so it names one that uses Antigravity.
	if _, err := exec.LookPath("agy"); err == nil && antigravity.TitleTeeOutdated() {
		fmt.Fprintln(w, "Antigravity title-tee: OUT OF DATE")
		fmt.Fprintln(w, "  agy's title command was written by an earlier version and runs in every")
		fmt.Fprintln(w, "  folder agy opens, looking for `entire` in that folder before PATH.")
		fmt.Fprintln(w, "  In a repository that uses Antigravity, run `entire agent add antigravity`")
		fmt.Fprintln(w, "  to update it.")
		return
	}
	if _, ok := antigravityDoctorSubject(cmd); !ok {
		return
	}
	if antigravity.TitleTeeInstalled() {
		fmt.Fprintln(w, "✓ Antigravity title-tee: OK")
		return
	}

	fmt.Fprintln(w, "Antigravity title-tee: NOT CONFIGURED")
	fmt.Fprintln(w, "  agy's title command isn't routed through Entire, so token counts")
	fmt.Fprintln(w, "  will be missing for Antigravity checkpoints.")
	fmt.Fprintln(w, "  Re-run agent setup (`entire agent add antigravity`) to configure it.")
}

// checkAntigravityHooksLoaded reports two things about the installed hooks.
//
// Always, at zero cost: whether the "entire" entry in .agents/hooks.json is
// the one this host needs. The command's shape is host-specific — agy runs it
// through cmd.exe on Windows and sh elsewhere — and a file committed from a
// macOS checkout carries a sh wrapper that cmd.exe tears apart: the hook exits
// 1, the failure shows only in agy's log, the turn reports SUCCESS and nothing
// is tracked. The file being present said nothing about that, and a green
// doctor over zero tracked sessions is worse than no check.
//
// Only when ENTIRE_ANTIGRAVITY_DOCTOR_PROBE=1: ask agy itself whether it loads
// this workspace's hooks (`agy -p /hooks --add-dir <root>`), which catches the
// untrusted-workspace trap. Opt-in because agy 1.2.7 on Windows was observed
// to answer that with a full model turn, and the probe must never spend the
// user's quota by default. Warn-only throughout.
func checkAntigravityHooksLoaded(cmd *cobra.Command) {
	ag, ok := antigravityDoctorSubject(cmd)
	if !ok {
		return
	}
	w := cmd.OutOrStdout()

	if wrongHost, err := ag.HooksEntryWrongHost(cmd.Context()); err == nil && wrongHost {
		fmt.Fprintln(w, "Antigravity hooks: STALE FOR THIS HOST")
		fmt.Fprintln(w, "  The \"entire\" entry in .agents/hooks.json is not the command this host")
		fmt.Fprintln(w, "  needs (agy runs hooks through cmd.exe on Windows and sh elsewhere), so")
		fmt.Fprintln(w, "  the hooks fail silently and nothing is tracked.")
		fmt.Fprintln(w, "  Re-run `entire agent add antigravity` to reinstall them for this host.")
	}

	if os.Getenv(antigravity.DoctorProbeEnv) == "" {
		return
	}
	repoRoot, err := paths.WorktreeRoot(cmd.Context())
	if err != nil {
		return
	}
	probe, err := antigravity.ProbeLoadedHooks(cmd.Context(), repoRoot)
	switch {
	case errors.Is(err, antigravity.ErrHooksProbeVersionUnknown):
		fmt.Fprintf(w, "Antigravity hooks: NOT VERIFIED (could not determine the agy version from %q; skipping the `/hooks` probe)\n",
			probe.Version)
	case errors.Is(err, antigravity.ErrHooksProbeUnsupported):
		fmt.Fprintf(w, "Antigravity hooks: NOT VERIFIED (agy %s is too old to answer `/hooks` headlessly; %s+ needed — run `agy update`)\n",
			probe.Version, antigravity.MinHooksProbeVersion)
	case err != nil:
		fmt.Fprintf(w, "Antigravity hooks: NOT VERIFIED (%v)\n", err)
	case probe.Loaded:
		fmt.Fprintln(w, "✓ Antigravity hooks: LOADED by agy")
	default:
		fmt.Fprintln(w, "Antigravity hooks: NOT LOADED by agy")
		fmt.Fprintln(w, "  .agents/hooks.json exists but agy does not load it for this workspace,")
		fmt.Fprintln(w, "  so Entire's hooks never fire. Trust the folder in an interactive `agy`")
		fmt.Fprintln(w, "  session, and pass `--add-dir <repo>` to `agy -p` runs.")
	}
}

func writeCodexInactiveWorktreeWarning(w io.Writer, worktreePath, discoveredPath string) {
	fmt.Fprintln(w, "Codex hooks: NOT ACTIVE IN THIS WORKTREE")
	fmt.Fprintln(w, "  Entire hooks are configured at the current-worktree path:")
	fmt.Fprintf(w, "    %s\n", worktreePath)
	fmt.Fprintln(w, "  Codex currently discovers:")
	fmt.Fprintf(w, "    %s\n", discoveredPath)
	writeCodexPrimaryCheckoutRemedy(w)
}

func writeCodexWorktreeInspectionWarning(w io.Writer, worktreePath string, state codex.HookFileState, err error) {
	if state == codex.HookFileMalformed {
		fmt.Fprintln(w, "Codex hooks: MALFORMED CURRENT-WORKTREE CONFIGURATION")
	} else {
		fmt.Fprintln(w, "Codex hooks: CURRENT-WORKTREE CONFIGURATION UNAVAILABLE")
	}
	if worktreePath != "" {
		fmt.Fprintf(w, "  Current-worktree hooks: %s\n", worktreePath)
	}
	fmt.Fprintf(w, "  Error: %v\n", err)
	fmt.Fprintln(w, "  Fix the current-worktree .codex path or hooks.json file, then run `entire agent add codex`.")
	fmt.Fprintln(w, "  This may not be the file Codex reads. If Codex discovers another project root, apply/merge the generated .codex/hooks.json change there too.")
	fmt.Fprintln(w, "  .codex/hooks.json is tracked — commit it and make sure the discovered project root has it too.")
}

func writeCodexDiscoveredInspectionWarning(w io.Writer, discoveredPath string, state codex.HookFileState, err error) {
	if state == codex.HookFileMalformed {
		fmt.Fprintln(w, "Codex hooks: MALFORMED DISCOVERED CONFIGURATION")
	} else {
		fmt.Fprintln(w, "Codex hooks: DISCOVERED CONFIGURATION UNAVAILABLE")
	}
	fmt.Fprintf(w, "  Codex-discovered hooks: %s\n", discoveredPath)
	fmt.Fprintf(w, "  Error: %v\n", err)
	fmt.Fprintln(w, "  Fix this discovered .codex/hooks.json file in its project root.")
	writeCodexTrackedHooksRemedy(w)
}

func writeCodexMissingProjectLayerWarning(w io.Writer, projectLayerPath, discoveredPath string) {
	fmt.Fprintln(w, "Codex hooks: PROJECT LAYER MISSING")
	fmt.Fprintf(w, "  Current-worktree project layer: %s (missing)\n", projectLayerPath)
	fmt.Fprintf(w, "  Codex-discovered hooks: %s\n", discoveredPath)
	fmt.Fprintln(w, "  Current Codex needs the local .codex project layer before it loads the discovered file.")
	fmt.Fprintln(w, "  Run `entire agent add codex` from this worktree to create the local layer.")
	writeCodexTrackedHooksRemedy(w)
}

func writeCodexPrimaryCheckoutRemedy(w io.Writer) {
	fmt.Fprintln(w, "  Codex will read the discovered file above, not the current-worktree file above.")
	writeCodexTrackedHooksRemedy(w)
}

func writeCodexTrackedHooksRemedy(w io.Writer) {
	fmt.Fprintln(w, "  .codex/hooks.json is tracked — commit it and make sure the root worktree has it")
	fmt.Fprintln(w, "  (merge to the default branch, or check that branch out there).")
}

// reportPersonalStore reports the personal store, which holds the sessions
// started outside a repository, when it has any: how many, the disk they use
// and where it is, so users can find it. No repository-scoped command deletes
// it; `entire personal-repo reset` does.
func reportPersonalStore(cmd *cobra.Command) {
	w := cmd.OutOrStdout()
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := strategy.PersonalStoreRefusal(ctx); errors.Is(err, strategy.ErrPersonalStoreInRepo) {
		fmt.Fprintf(w, "Sessions started outside a repository are not stored: %v\n", err)
		fmt.Fprintln(w, "  Move the Entire data directory (ENTIRE_DATA_DIR) out of that repository to store them.")
		fmt.Fprintln(w)
	}
	path, sessions, size, err := strategy.PersonalStoreUsage(ctx)
	if err != nil {
		fmt.Fprintf(w, "Personal store: could not measure (%v)\n\n", err)
		return
	}
	if sessions == 0 {
		return
	}
	fmt.Fprintf(w, "Personal store: %d %s started outside a repository, %s on disk\n", sessions, pluralize("session", sessions), humanizeBytes(int(size)))
	fmt.Fprintf(w, "  Location: %s\n", path)
	fmt.Fprintln(w, "  Kept until you remove it with `entire personal-repo reset`.")
	reportPersonalStoreUpload(ctx, w)
	fmt.Fprintln(w)
}

// reportPersonalStoreUpload says where the personal store uploads, how many
// sessions wait and why the last upload was held back. It reads only local
// state: doctor does not reach the network.
func reportPersonalStoreUpload(ctx context.Context, w io.Writer) {
	ps, err := settings.LoadPersonalStore(ctx)
	switch {
	case err != nil:
		fmt.Fprintf(w, "  Not uploaded: %v\n", err)
		return
	case ps == nil:
		fmt.Fprintln(w, "  Not uploaded; to upload them to a private Entire repository only you can read: entire personal-repo set et/<project>/<repo>")
		return
	}
	unpushed, err := strategy.PersonalStoreUnpushed(ctx)
	if err != nil {
		fmt.Fprintf(w, "  Uploading to et/%s; could not read the upload queue (%v)\n", ps.Repo, err)
		return
	}
	fmt.Fprintf(w, "  Uploading to et/%s; %d waiting\n", ps.Repo, unpushed)
	if held, err := strategy.PersonalStoreUploadBlocked(); err == nil && held != "" {
		fmt.Fprintf(w, "  Last upload held back: %s\n", held)
	}
	if unpushed > 0 {
		fmt.Fprintf(w, "  Upload them now: %s\n", personalRepoPushRemedy)
	}
}
