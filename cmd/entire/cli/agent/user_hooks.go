package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/entireio/cli/cmd/entire/cli/internal/flock"
	"github.com/entireio/cli/cmd/entire/cli/jsonutil"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/internal/entireclient/userdirs"
)

// ErrUserHooksNotInUse is an agent's user-level install finding no config
// directory for the agent: it is not in use on this machine, so nothing was
// installed, and nothing needed to be. The directory is never created for it.
var ErrUserHooksNotInUse = errors.New("agent config directory not found")

// userHooksNotInUseError is ErrUserHooksNotInUse naming the directory that
// was looked for.
type userHooksNotInUseError struct{ dir string }

func (e userHooksNotInUseError) Error() string        { return e.dir + " not found" }
func (e userHooksNotInUseError) Is(target error) bool { return target == ErrUserHooksNotInUse }

// ErrUserHooksViaPlugin is an agent's user-level install declining because
// the developer moved the agent's capture to the agent's own Entire plugin
// (`entire enable --global --claude-capture=plugin`): the plugin records the
// sessions, so the user-level hooks are neither added nor re-added.
var ErrUserHooksViaPlugin = errors.New("capture runs through the agent's Entire plugin")

// ErrUserHooksLeftBesidePlugin is an agent's user-level install declining as
// for ErrUserHooksViaPlugin while Entire's user-level hooks are still in the
// file: the removal `entire enable --global --claude-capture=plugin` runs
// failed, or another entire put them back. They keep recording the sessions
// (the plugin steps aside for them), at whatever version they are, since
// nothing rewrites them; running that command again removes them.
var ErrUserHooksLeftBesidePlugin = errors.New("user-level hooks still installed beside the agent's Entire plugin")

// UserHooksMissingDir returns the agent config directory an
// ErrUserHooksNotInUse error looked for, or "".
func UserHooksMissingDir(err error) string {
	var notInUse userHooksNotInUseError
	if errors.As(err, &notInUse) {
		return notInUse.dir
	}
	return ""
}

// UserHookState is what InspectUserHooks found in an agent's user-level
// config. Report-only: nothing acts on it but doctor and status.
type UserHookState uint8

const (
	// UserHooksNotInUse: the agent's config directory does not exist.
	UserHooksNotInUse UserHookState = iota
	// UserHooksAbsent: the agent is in use, without Entire's user-level hooks.
	UserHooksAbsent
	// UserHooksCurrent: Entire's user-level hooks match this CLI.
	UserHooksCurrent
	// UserHooksOutdated: Entire's user-level hooks are from another CLI; the
	// next foreground command with global enable on rewrites them.
	UserHooksOutdated
	// UserHooksUnavailable: the config could not be read or parsed.
	UserHooksUnavailable
	// UserHooksViaPlugin: the agent is in use without Entire's user-level
	// hooks because its capture moved to the agent's Entire plugin; nothing
	// adds them back.
	UserHooksViaPlugin
)

// UserHookReport is one agent's user-level hook health.
type UserHookReport struct {
	Path  string
	State UserHookState
	// Version is the Entire hook version stamped on the installed entry point
	// (0 when absent or unstamped).
	Version int
	// Notes are agent-specific findings, such as Codex hooks awaiting
	// approval in /hooks.
	Notes []string
	Err   error
}

// UserHookInstaller is implemented by agents whose Entire hooks can also live
// in the agent's user-level config, where the agent loads them in every
// project. It is how `global_enable` reaches repositories that were never
// enabled: without a hook the agent never calls Entire there.
//
// A repository's own Entire install for the agent overrides the user-level
// one. Agents that load both copies (Codex, Pi, OpenCode) make the user-level
// entry point step aside where a project install exists; Claude Code runs an
// identical hook command once itself.
//
// Built-in only: external agents own their hook config.
type UserHookInstaller interface {
	Agent

	// EnsureUserHooks installs or upgrades Entire's user-level hooks, keeping
	// everything else in the file. It installs only while wanted still holds
	// once the lock is taken (nil: always), so `entire disable --global`,
	// which turns the flag off before removing, cannot be undone by a command
	// that read the flag just before. The result always names the file; the
	// error is ErrUserHooksNotInUse when the agent's config directory is
	// absent, ErrUserHooksViaPlugin when the agent's capture moved to its
	// plugin, and ErrUserHooksLeftBesidePlugin when it moved but Entire's
	// user-level hooks are still in the file.
	EnsureUserHooks(ctx context.Context, wanted func(context.Context) bool) (UserHookInstall, error)

	// RemoveUserHooks takes Entire's user-level hooks out, keeping everything
	// else, and reports whether there were any.
	RemoveUserHooks(ctx context.Context) (bool, string, error)

	// InspectUserHooks reports the user-level hooks' health without writing.
	InspectUserHooks(ctx context.Context) UserHookReport

	// HookSessionID returns the session a raw hook payload names, by the rule
	// the agent's ParseHookEvent uses, without handling the event: it reads
	// nothing but the payload, so it is safe from a directory with no work
	// tree, where a hook must find its session before it can run. "" when
	// the payload does not parse or names none.
	HookSessionID(raw []byte) string

	// ProjectHooksSupersede reports whether the current checkout has its own
	// Entire install for this agent that the agent will run, so the
	// user-level entry point must do nothing. Checked fresh on every event by
	// `entire hooks <agent> --scope=user`.
	ProjectHooksSupersede(ctx context.Context) bool
}

// AsUserHookInstaller returns the agent as UserHookInstaller if it implements
// it. Built-in only, like HookFreshness.
func AsUserHookInstaller(ag Agent) (UserHookInstaller, bool) {
	return builtinCapability[UserHookInstaller](ag)
}

// EventHookSuperseder is implemented by a UserHookInstaller whose project
// install can take over one event at a time, so the user-level hook for verb
// steps aside only when the project config has Entire's hook for that event.
// When implemented, `entire hooks <agent> --scope=user` asks it instead of
// ProjectHooksSupersede.
type EventHookSuperseder interface {
	ProjectHookSupersedesVerb(ctx context.Context, verb string) bool
}

// AsEventHookSuperseder returns the agent as EventHookSuperseder if it
// implements it. Built-in only.
func AsEventHookSuperseder(ag Agent) (EventHookSuperseder, bool) {
	return builtinCapability[EventHookSuperseder](ag)
}

// PluginCopySuperseder is implemented by agents whose Entire hooks can also
// come from a plugin of the agent's own (Claude Code's `entire` plugin, whose
// commands carry --scope=user/plugin-v<N>). The plugin copy is the last of
// three: the project install acts first, the user-level install next, and the
// plugin only where neither will. When implemented, `entire hooks <agent>`
// with a plugin scope asks it instead of the user-scope step-aside; agents
// without it treat the plugin scope as user scope.
type PluginCopySuperseder interface {
	// PluginCopySuperseded reports whether the plugin copy of verb must do
	// nothing because another copy will handle this event (or the agent is
	// not opted in to capture here). payload is the raw hook payload, which
	// carries the tool or agent type a matcher filters on.
	PluginCopySuperseded(ctx context.Context, verb string, payload []byte) bool
}

// AsPluginCopySuperseder returns the agent as PluginCopySuperseder if it
// implements it. Built-in only.
func AsPluginCopySuperseder(ag Agent) (PluginCopySuperseder, bool) {
	return builtinCapability[PluginCopySuperseder](ag)
}

// PluginCaptureState is whether an agent's own Entire plugin records the
// sessions of a profile set to record through it (UserHooksViaPlugin). The
// setting alone is no proof: the plugin may never have been installed, be
// uninstalled, or be turned off for the user or in a project. The values are
// `entire status --json`'s plugin_capture_state.
type PluginCaptureState string

const (
	// PluginCaptureRecording: a plugin hook ran lately, and the plugin is on
	// (for the user, or in the project being judged).
	PluginCaptureRecording PluginCaptureState = "recording"
	// PluginCaptureNotSeen: no plugin hook ran for this profile lately (or
	// ever).
	PluginCaptureNotSeen PluginCaptureState = "not_seen"
	// PluginCaptureOffForUser: the agent's user settings do not turn the
	// plugin on, so it records only in projects that turn it on themselves.
	PluginCaptureOffForUser PluginCaptureState = "off_for_user"
	// PluginCaptureOffInProject: the project's agent settings turn the plugin
	// off, so it records nothing there; whatever records the agent's sessions
	// there is the project's own Entire hooks, if it has any (reported
	// separately, by ProjectHooksSupersede and the project hook report).
	PluginCaptureOffInProject PluginCaptureState = "off_in_project"
)

// Recording reports whether the state is PluginCaptureRecording.
func (s PluginCaptureState) Recording() bool { return s == PluginCaptureRecording }

// PluginCaptureReporter is implemented by UserHookInstallers whose capture
// under global enable can move from user-level hooks to a plugin of the
// agent's own (Claude Code's Entire plugin, after `entire enable --global
// --claude-capture=plugin`). Status, the plugin-scope hook path and the
// per-agent report of `entire enable --global` ask it, not the agent's name,
// whether an agent's capture runs through its plugin and whether that plugin
// records; an agent without it has no plugin capture, so none of them
// reports one for it. What only Claude Code has (the --claude-capture flag,
// doctor's offer to switch, the enabledPlugins setting, the plugin's install
// hint and recorded profile) is read from the claudecode package directly,
// in global_enable_claude_capture.go and global enable's off message.
type PluginCaptureReporter interface {
	// CapturesThroughPlugin reports whether the current profile is set to
	// record through the plugin. A setting that cannot be read reads as no.
	CapturesThroughPlugin() bool

	// PluginCaptureStatus judges whether the plugin records the current
	// profile's sessions, for a profile set to record through it. With
	// inRepo it judges for a session launched in the working directory's
	// repository, whose project settings can turn the plugin on or off;
	// without, it judges for every project.
	PluginCaptureStatus(ctx context.Context, inRepo bool) PluginCaptureState

	// RecordPluginRun notes that a plugin-scope hook ran for the current
	// profile, which PluginCaptureStatus needs to tell an installed plugin
	// from one that is not. Called by every plugin-scope hook, enabled or
	// not, so it must be cheap and must never fail the hook.
	RecordPluginRun(ctx context.Context) error

	// ProjectHooksComplete reports whether the project settings a session
	// launched in the working directory loads carry every hook the agent's
	// project install writes, each running its verb for everything its
	// matcher covers: then a project that turns the plugin off still records
	// what the plugin would. For reporting only. Which copy of a hook runs
	// is UserHookInstaller.ProjectHooksSupersede's question, which asks only
	// whether each event has some Entire hook.
	ProjectHooksComplete(ctx context.Context) bool
}

// AsPluginCaptureReporter returns the agent as PluginCaptureReporter if it
// implements it. Built-in only.
func AsPluginCaptureReporter(ag Agent) (PluginCaptureReporter, bool) {
	return builtinCapability[PluginCaptureReporter](ag)
}

// SessionStartContextWriter is implemented by HookResponseWriters whose
// SessionStart response can also add model context (Claude Code), so a
// plugin-scope SessionStart hook still emits the one response the agent
// reads, carrying the plugin's own context beside the CLI's banner.
type SessionStartContextWriter interface {
	// PluginSessionContext returns the model context the agent's plugin
	// handed to its plugin-scope SessionStart hook; "" when there is none.
	PluginSessionContext() string
	// WriteSessionStartResponse writes a SessionStart response that shows
	// message to the user and adds additionalContext to the model context.
	WriteSessionStartResponse(message, additionalContext string) error
}

// AsSessionStartContextWriter returns the agent as SessionStartContextWriter
// if it implements it. Built-in only.
func AsSessionStartContextWriter(ag Agent) (SessionStartContextWriter, bool) {
	return builtinCapability[SessionStartContextWriter](ag)
}

// PromptRepeatReporter is implemented by agents that can tell for themselves
// whether Entire's prompt hook may fire twice for one prompt. Its answer
// replaces the generic turn-start repeat check.
type PromptRepeatReporter interface {
	PromptHookMayFireTwice(ctx context.Context) bool
}

// AsPromptRepeatReporter returns the agent as PromptRepeatReporter if it
// implements it. Built-in only.
func AsPromptRepeatReporter(ag Agent) (PromptRepeatReporter, bool) {
	return builtinCapability[PromptRepeatReporter](ag)
}

// RequiredHooksReporter is implemented by agents that can report, without
// misfiring across teammates' CLI versions, that the repository's Entire
// hooks lack ones this CLI needs; the session-start banner then says so, and
// `entire doctor` offers to add them. MissingSessionIntentHook narrows that to
// the hook that catches the session intent echo, so the banner and status can
// say the intent is not sent live; inSession is true when called from the
// agent's own hook, false from a command run by hand.
type RequiredHooksReporter interface {
	MissingRequiredHooks(ctx context.Context) bool
	MissingSessionIntentHook(ctx context.Context, inSession bool) bool
}

// AsRequiredHooksReporter returns the agent as RequiredHooksReporter if it
// implements it. Built-in only.
func AsRequiredHooksReporter(ag Agent) (RequiredHooksReporter, bool) {
	return builtinCapability[RequiredHooksReporter](ag)
}

// UserHookInstall is one EnsureUserHooks outcome.
type UserHookInstall struct {
	Path string
	// Changed is how many entries the install changed; 0 when already current.
	Changed int
	// Updated: the install replaced Entire hooks already there (an older
	// render, or one the user edited) rather than adding them.
	Updated bool
}

// userHookState is Entire's own record, in its user config directory, of what
// it wrote into agents' user-level config: the file and directories it
// created (removal deletes only those) and the hook version of a file that
// cannot carry one. Its lock serializes every user-level write across Entire
// processes. Nothing Entire keeps for itself goes in an agent's directory,
// and once no record is left the state and lock files go too.
type userHookState struct {
	// open replaces the Entire user config directory (tests).
	open func() (*os.Root, error)
}

const (
	userHookStateFile = "user-hooks.json"
	userHookLockFile  = "user-hooks.lock"
)

// userHookRecord is what Entire recorded about one user-level file, keyed by
// the file's path.
type userHookRecord struct {
	CreatedFile bool     `json:"created_file,omitempty"`
	CreatedDirs []string `json:"created_dirs,omitempty"`
	Version     int      `json:"version,omitempty"`
}

func (s userHookState) root(create bool) (*os.Root, error) {
	switch {
	case s.open != nil:
		return s.open()
	case create:
		return userdirs.ConfigRoot() //nolint:wrapcheck // names the directory
	default:
		return userdirs.ConfigRootForRead() //nolint:wrapcheck // names the directory
	}
}

func loadUserHookRecords(root *os.Root) map[string]userHookRecord {
	records := map[string]userHookRecord{}
	data, err := osroot.ReadFileNoFollow(root, userHookStateFile)
	if err == nil && json.Unmarshal(data, &records) != nil {
		records = map[string]userHookRecord{}
	}
	return records
}

// record returns path's record without locking, for reports.
func (s userHookState) record(path string) userHookRecord {
	root, err := s.root(false)
	if err != nil {
		return userHookRecord{}
	}
	return loadUserHookRecords(root)[path]
}

// ensure runs the shared shape of every user-level install. apply computes
// the change; with rec nil it must not write and returns how many entries it
// would change. Every Entire command runs this while global enable is on, so
// the usual case, hooks already current, is settled by that read alone: no
// lock, no write. Otherwise the write runs under the lock, only while wanted
// still holds.
func (s userHookState) ensure(ctx context.Context, path string, wanted func(context.Context) bool,
	apply func(rec *userHookRecord) (UserHookInstall, error),
) (UserHookInstall, error) {
	result, err := apply(nil)
	if err != nil || result.Changed == 0 {
		result.Changed = 0
		return result, err
	}
	err = s.locked(ctx, path, func(rec *userHookRecord) error {
		if wanted != nil && !wanted(ctx) {
			result.Changed = 0
			return nil
		}
		var applyErr error
		result, applyErr = apply(rec)
		return applyErr
	})
	return result, err
}

// locked runs fn on path's record under the lock and saves what fn left: an
// empty record is dropped, and with no record left the state and lock files
// are deleted (a process waiting on the lock retries on a new file).
func (s userHookState) locked(ctx context.Context, path string, fn func(rec *userHookRecord) error) error {
	root, err := s.root(true)
	if err != nil {
		return fmt.Errorf("open user config directory: %w", err)
	}
	release, err := flock.AcquireContextIn(ctx, root, userHookLockFile)
	if err != nil {
		return fmt.Errorf("lock %s: %w", userHookLockFile, err)
	}
	defer release()
	records := loadUserHookRecords(root)
	rec := records[path]
	fnErr := fn(&rec)
	delete(records, path)
	if rec.CreatedFile || len(rec.CreatedDirs) > 0 || rec.Version != 0 {
		records[path] = rec
	}
	if len(records) == 0 {
		_ = root.Remove(userHookStateFile) //nolint:errcheck // absent is fine
		_ = root.Remove(userHookLockFile)  //nolint:errcheck // still held; Windows keeps it
		return fnErr
	}
	data, err := json.Marshal(records)
	if err == nil {
		err = jsonutil.WriteFileAtomicIn(root, userHookStateFile, data, 0o600)
	}
	if err != nil && fnErr == nil {
		return fmt.Errorf("record user-level hooks: %w", err)
	}
	return fnErr
}

// userHookBinaryFile is Entire's record, beside user-hooks.json, of the
// `entire` executable its user-level hooks run: the absolute path `entire
// enable --global` pinned. No file means hooks an earlier global enable wrote,
// which run the first `entire` on PATH. Kept out of user-hooks.json, which
// releases that predate it rewrite without fields they do not know.
//
// The JSON is the record the CLI reads. Shell readers use
// userHookBinaryPathFile beside it instead.
const userHookBinaryFile = "user-hooks-binary.json"

// userHookBinaryPathFile is the same pin for readers without a JSON parser:
// the Entire plugin for Claude Code reads it from sh
// (plugins/claude-code/scripts/capture.sh and session-start.sh) to find the
// pinned binary where `entire` is not on PATH. Its contract, which the
// scripts rely on: the file user-hooks-binary.path in the Entire user config
// directory (userdirs.ConfigRoot), holding exactly one line, the raw absolute
// path as recorded (no JSON, no quoting or escaping, a Windows path keeps its
// drive letter and backslashes) followed by one LF. It is written after the
// JSON, under the same lock and by the same atomic writer, and removed
// before the JSON is rewritten or removed. CLIs before it write and remove
// only the JSON, so the scripts trust it only beside a JSON record that is
// not newer, and every command with global enable on repairs it
// (SyncUserHookBinaryPathFile).
const userHookBinaryPathFile = "user-hooks-binary.path"

type userHookBinaryRecord struct {
	Path string `json:"path"`
}

// binary returns the pinned binary, or "" when none is recorded.
func (s userHookState) binary() (string, error) {
	root, err := s.root(false)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open user config directory: %w", err)
	}
	data, err := osroot.ReadFileNoFollow(root, userHookBinaryFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", userHookBinaryFile, err)
	}
	var rec userHookBinaryRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return "", fmt.Errorf("parse %s: %w", userHookBinaryFile, err)
	}
	if !filepath.IsAbs(rec.Path) {
		return "", fmt.Errorf("%s %w", userHookBinaryFile, errNoHookBinary)
	}
	return rec.Path, nil
}

// setBinary records binary as the pinned one under the user-level lock, or
// with "" removes the record, only while wanted (nil: always) still holds
// once the lock is taken.
func (s userHookState) setBinary(ctx context.Context, binary string, wanted func(context.Context) bool) error {
	root, err := s.root(true)
	if err != nil {
		return fmt.Errorf("open user config directory: %w", err)
	}
	release, err := flock.AcquireContextIn(ctx, root, userHookLockFile)
	if err != nil {
		return fmt.Errorf("lock %s: %w", userHookLockFile, err)
	}
	defer release()
	if wanted != nil && !wanted(ctx) {
		return nil
	}
	if binary == "" {
		return removeUserHookBinaryRecord(root)
	}
	if strings.ContainsAny(binary, "\r\n") {
		return fmt.Errorf("record %s: %q contains a line break", userHookBinaryFile, binary)
	}
	data, err := json.Marshal(userHookBinaryRecord{Path: binary})
	if err != nil {
		return fmt.Errorf("record %s: %w", userHookBinaryFile, err)
	}
	// The shell form goes first and comes back last, so a write that fails
	// part way never leaves it naming another binary than the JSON.
	if err := root.Remove(userHookBinaryPathFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", userHookBinaryPathFile, err)
	}
	if err := jsonutil.WriteFileAtomicIn(root, userHookBinaryFile, data, 0o600); err != nil {
		return fmt.Errorf("record %s: %w", userHookBinaryFile, err)
	}
	return writeUserHookBinaryPathFile(root, binary)
}

// writeUserHookBinaryPathFile writes the shell form of the pin for binary.
func writeUserHookBinaryPathFile(root *os.Root, binary string) error {
	if err := jsonutil.WriteFileAtomicIn(root, userHookBinaryPathFile, []byte(binary+"\n"), 0o600); err != nil {
		return fmt.Errorf("record %s: %w", userHookBinaryPathFile, err)
	}
	return nil
}

// syncBinaryPathFile brings the shell form of the pin in line with the JSON
// record: written when it is missing, names another binary or is older than
// the record, removed when there is no JSON record. CLIs before the shell form, and a failed write,
// leave it behind or out of date; the scripts read it only beside a JSON
// record that is not newer, and this restores it for them (on Windows the
// scripts cannot read the JSON at all).
func (s userHookState) syncBinaryPathFile(ctx context.Context) error {
	if s.binaryPathFileInSync() {
		return nil
	}
	root, err := s.root(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open user config directory: %w", err)
	}
	release, err := flock.AcquireContextIn(ctx, root, userHookLockFile)
	if err != nil {
		return fmt.Errorf("lock %s: %w", userHookLockFile, err)
	}
	defer release()
	binary, err := s.binary()
	if err != nil {
		return err // an unreadable record is reported where it is used
	}
	if binary == "" {
		if err := root.Remove(userHookBinaryPathFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", userHookBinaryPathFile, err)
		}
		return nil
	}
	return writeUserHookBinaryPathFile(root, binary)
}

// binaryPathFileInSync reports, without the lock, whether the shell form of
// the pin already matches the JSON record (both absent counts). Matching
// means the same binary and a shell form no older than the record: the
// scripts ignore one beside a newer record, which is what an older CLI
// re-pinning the same binary leaves. Any error reads as not in sync, so
// syncBinaryPathFile looks again under the lock.
func (s userHookState) binaryPathFileInSync() bool {
	root, err := s.root(false)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	binary, err := s.binary()
	if err != nil {
		return true // nothing to sync from
	}
	data, err := osroot.ReadFileNoFollow(root, userHookBinaryPathFile)
	if binary == "" {
		return errors.Is(err, fs.ErrNotExist)
	}
	if err != nil || string(data) != binary+"\n" {
		return false
	}
	record, err := root.Lstat(userHookBinaryFile)
	if err != nil {
		return false
	}
	line, err := root.Lstat(userHookBinaryPathFile)
	return err == nil && !record.ModTime().After(line.ModTime())
}

// removeUserHookBinaryRecord removes both forms of the pin: the shell form
// first, so a script never finds a pin the CLI has already forgotten.
func removeUserHookBinaryRecord(root *os.Root) error {
	for _, name := range []string{userHookBinaryPathFile, userHookBinaryFile} {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", name, err)
		}
	}
	return nil
}

// UserHookBinary returns the `entire` executable Entire's user-level hooks
// run: the absolute path `entire enable --global` pinned, or "" when none is
// recorded (hooks from an earlier global enable, which run the first `entire`
// on PATH, or no global enable at all).
func UserHookBinary() (string, error) {
	return userHookState{}.binary()
}

// SetUserHookBinary records the binary user-level hooks run, which every
// later user-level install writes into the hooks; "" removes the record.
func SetUserHookBinary(ctx context.Context, binary string) error {
	return userHookState{}.setBinary(ctx, binary, nil)
}

// SyncUserHookBinaryPathFile repairs the shell form of the pin record from
// the JSON record when they disagree (see userHookBinaryPathFile).
func SyncUserHookBinaryPathFile(ctx context.Context) error {
	return userHookState{}.syncBinaryPathFile(ctx)
}

// ClearUserHookBinary removes the record while wanted still holds under the
// user-level lock: `entire disable --global` passes "global enable is still
// off", so an `entire enable --global` that turned it back on in the meantime
// keeps its pin.
func ClearUserHookBinary(ctx context.Context, wanted func(context.Context) bool) error {
	return userHookState{}.setBinary(ctx, "", wanted)
}

// removeDirsIfEmpty removes dirs, deepest first, each only while empty and
// never a symlink: a linked directory is the user's arrangement (dotfiles),
// and removing the link would drop it whatever it holds.
func removeDirsIfEmpty(dirs []string) {
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			continue
		}
		_ = os.Remove(dir) // fails, as intended, while anything is in it
	}
}

// UserConfigFile is a file in an agent's user-level config. Unlike a
// worktree file, a symlink here is the user's own arrangement (a dotfiles
// checkout), so a write goes through it rather than replacing it; a link that
// does not resolve is refused rather than replaced by a regular file. See
// "User-level agent config" in docs/development/filesystem-safety.md.
type UserConfigFile struct{ Path string }

// Read returns the file's content. Callers classify fs.ErrNotExist.
func (u UserConfigFile) Read() ([]byte, error) {
	return os.ReadFile(u.Path) //nolint:wrapcheck // callers classify not-exist
}

// Write replaces the file's content atomically, through a symlink, keeping
// the mode the user gave an existing file. The parent directory must exist.
func (u UserConfigFile) Write(data []byte, perm os.FileMode) error {
	target, err := u.resolve()
	if err != nil {
		return err
	}
	if info, err := os.Stat(target); err == nil {
		perm = info.Mode().Perm()
	}
	if err := jsonutil.WriteFileAtomic(target, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", u.Path, err)
	}
	return nil
}

// Remove deletes the file. A symlink there is removed itself, never its
// target: the target lives in the user's dotfiles, and deleting it would
// leave the link dangling. A missing file is not an error.
func (u UserConfigFile) Remove() error {
	if err := os.Remove(u.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", u.Path, err)
	}
	return nil
}

// resolve returns the path to write: the file itself, or the target of a
// symlink there, refusing a link that does not resolve.
func (u UserConfigFile) resolve() (string, error) {
	info, err := os.Lstat(u.Path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && info.Mode()&os.ModeSymlink == 0) {
		return u.Path, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", u.Path, err)
	}
	resolved, err := filepath.EvalSymlinks(u.Path)
	if err != nil {
		return "", fmt.Errorf("resolve symlink %s: %w", u.Path, err)
	}
	return resolved, nil
}

// PayloadSessionIDField is HookSessionID for an agent whose every hook
// payload names its session in a top-level session_id.
func PayloadSessionIDField(raw []byte) string {
	var payload struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return payload.SessionID
}
