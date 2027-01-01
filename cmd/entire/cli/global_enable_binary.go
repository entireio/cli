package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/agent"
	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/cli/cmd/entire/cli/gitrepo"
	"github.com/entireio/cli/cmd/entire/cli/versioninfo"
)

// User-level hooks run one pinned `entire` binary (see agent.UserHookBinary).
// `entire enable --global` picks it here; status and doctor check it here.

// entireBinaryName is the executable the hooks are named after.
const entireBinaryName = "entire"

// hookBinaryProbeTimeout bounds the `--version` probe of the pinned binary
// when it is not the running one.
const hookBinaryProbeTimeout = 3 * time.Second

// selectGlobalHookBinary picks the binary `entire enable --global` pins; tests
// replace it, since a test binary is a temporary build global enable refuses.
var selectGlobalHookBinary = globalHookBinary

// globalHookBinary picks the binary for this process: see selectHookBinary.
func globalHookBinary(ctx context.Context) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("cannot find the running entire binary: %w", err)
	}
	return selectHookBinary(ctx, self, entiresOnPath(), hookBinaryPlacesNow())
}

// selectHookBinary picks the binary user-level hooks pin for a process
// running self. An `entire` on PATH that resolves to the same file wins, so
// the hooks name the stable entry point the user installed
// (~/.local/bin/entire, Homebrew's /opt/homebrew/bin/entire rather than the
// versioned Caskroom or Cellar path behind it); otherwise self, as the OS
// reports it. Either is refused when places says it is a temporary build or
// inside a version manager's install directory (see hookBinaryRefusalError), or
// when a hook command cannot carry it.
//
// A path a git repository tracks, or one that reaches the binary through a
// symlink a repository tracks, is never pinned: a checkout or pull could
// retarget or replace it, and the hooks would then run whatever the branch
// holds on every agent event. So an `entire` a repository's environment puts
// first on PATH (`$REPO/bin/entire`, a committed symlink to the real binary)
// is passed over, and a running binary that is itself tracked is refused.
func selectHookBinary(ctx context.Context, self string, onPath []string, places hookBinaryPlaces) (string, error) {
	resolved, err := filepath.EvalSymlinks(self)
	if err != nil {
		return "", fmt.Errorf("cannot resolve the running entire binary %s: %w", self, err)
	}
	binary := unwrapClaudePluginLinks(filepath.Clean(self))
	// The plugin's link stands for what it links to, but only when no other
	// PATH entry does: that entry is the user's own stable entry point, while
	// the plugin may have linked a versioned path (an option or an older pin).
	// On Linux self is already the resolved file, never the link, so without
	// the link's target a link-only PATH would pin the versioned path behind
	// the entry point the plugin found.
	linked := ""
	for _, candidate := range onPath {
		if _, pluginLink := claudePluginLinkTarget(candidate); pluginLink {
			if target := unwrapClaudePluginLinks(candidate); linked == "" && pinnableEntry(ctx, target, resolved, places) {
				linked = target
			}
			continue
		}
		// A refused entry is passed over for a later one: a Nix store's bin
		// directory can come before the profile's on PATH.
		if pinnableEntry(ctx, candidate, resolved, places) {
			binary, linked = candidate, ""
			break
		}
	}
	if linked != "" {
		binary = linked
	}
	if err := places.refuse(binary); err != nil {
		return "", err
	}
	if gitTracksPath(ctx, binary) {
		return "", &hookBinaryRefusalError{binary: binary, tracked: true}
	}
	// On Windows, Codex writes the cmd.exe form when no sh runs, which
	// carries fewer paths; checked here so no agent is left half pinned.
	windowsCmd := runtime.GOOS == windowsGOOS && agent.UseWindowsProductionHooks(ctx)
	if err := agent.ValidateHookBinary(binary, windowsCmd); err != nil {
		return "", fmt.Errorf("`entire enable --global` cannot pin this entire binary (`entire enable` in a single repository works from any install): %w", err)
	}
	return binary, nil
}

// claudePluginLinkDir is the directory in its data folder where the Entire
// plugin for Claude Code links the binary it found (the pinned one, its
// entireBinary option, an entire off PATH) for Claude's Bash tool commands,
// first on their PATH (plugins/claude-code/scripts/session-start.sh,
// expose_found).
const claudePluginLinkDir = "pinned-bin"

// claudePluginLinkMarker is the file the plugin keeps in claudePluginLinkDir
// (session-start.sh, mark_pinned_bin), holding claudePluginLinkMarkerToken
// on one line. Only a link beside it is the plugin's.
const (
	claudePluginLinkMarker      = ".entire-plugin-pinned-bin"
	claudePluginLinkMarkerToken = "entire-claude-plugin-pinned-bin v1"
)

// pinnableEntry reports whether candidate, a PATH entry, resolves to the
// running binary (resolved) and may be pinned: not refused by places, not
// tracked by a repository.
func pinnableEntry(ctx context.Context, candidate, resolved string, places hookBinaryPlaces) bool {
	target, err := filepath.EvalSymlinks(candidate)
	return err == nil && target == resolved && places.refuse(candidate) == nil && !gitTracksPath(ctx, candidate)
}

// maxClaudePluginLinkHops bounds unwrapClaudePluginLinks: a plugin link can
// name another profile's plugin link (an option copied from `which entire`
// there), and a loop of them must still end.
const maxClaudePluginLinkHops = 8

// unwrapClaudePluginLinks follows path through plugin links (each profile's
// pinned-bin link) to the first path that is not one, which is what they
// stand for. A path that is no plugin link is returned as is; a chain longer
// than maxClaudePluginLinkHops ends where it stops.
func unwrapClaudePluginLinks(path string) string {
	for range maxClaudePluginLinkHops {
		target, ok := claudePluginLinkTarget(path)
		if !ok {
			return path
		}
		path = target
	}
	return path
}

// claudePluginLinkTarget reports whether path is that plugin link, and what
// it links to: the binary the plugin found when it made it. The link is never
// pinned itself, since `entire enable --global` run from Claude's Bash tool
// finds it first on PATH: it lives in the plugin's data folder, gone with
// the plugin, and the next session would link it to itself. selectHookBinary
// takes its target, through any further plugin links, when no other PATH
// entry is the running binary, whether the process started through the link
// (macOS reports that path) or as the resolved file (Linux does).
//
// A link counts as the plugin's only in a claudePluginLinkDir that holds the
// plugin's marker, so a directory of the user's own that happens to share
// the name is never mistaken for it. A pinned-bin without the marker (from
// a plugin build before the marker) is not recognized: its link may then be
// pinned, which still runs the right binary while the plugin is installed,
// and the plugin's next session writes the marker and leaves a link that
// already resolves to the pin alone.
func claudePluginLinkTarget(path string) (string, bool) {
	dir := filepath.Dir(path)
	if filepath.Base(dir) != claudePluginLinkDir || !hasClaudePluginLinkMarker(dir) {
		return "", false
	}
	target, err := os.Readlink(path)
	if err != nil || !filepath.IsAbs(target) {
		return "", false
	}
	return filepath.Clean(target), true
}

// hasClaudePluginLinkMarker reports whether dir holds the plugin's marker: a
// regular file, never followed through a symlink, whose content is the token
// on one line. The file opened must be the one Lstat saw, so a swap between
// the two cannot slip a link through.
func hasClaudePluginLinkMarker(dir string) bool {
	name := filepath.Join(dir, claudePluginLinkMarker)
	before, err := os.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > int64(len(claudePluginLinkMarkerToken))+2 {
		return false
	}
	f, err := os.Open(name) //nolint:gosec // a fixed name in a PATH directory; Lstat and SameFile refuse anything but that regular file
	if err != nil {
		return false
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(claudePluginLinkMarkerToken))+2))
	if err != nil {
		return false
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	return line == claudePluginLinkMarkerToken
}

// entiresOnPath lists every executable `entire` in the absolute PATH entries,
// in PATH order, as the shell would consider them.
func entiresOnPath() []string {
	name := entireBinaryName
	if runtime.GOOS == windowsGOOS {
		name += ".exe"
	}
	var found []string
	for _, dir := range execx.PathScanDirs() {
		// LookPath on a path with a separator checks just that file,
		// including the executable bit.
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			found = append(found, path)
		}
	}
	return found
}

// hookBinaryPlaces are the directories whose binaries user-level hooks must
// not pin.
type hookBinaryPlaces struct {
	// temp holds temporary builds: the temp directory and Go's build cache.
	temp []string
	// managers are version managers' install directories. Their only stable
	// entry point is a shim, which picks the binary per directory (a
	// repository's own config can choose it), and the real path is versioned,
	// so a pin would keep running the old version after an upgrade and break
	// once it is pruned.
	managers []versionManagerDir
	// stores are like managers, but only the path pinned counts, not what it
	// resolves to: a Nix profile's bin directory is a stable entry point into
	// the store.
	stores []versionManagerDir
}

// versionManagerDir is one version manager's install directory.
type versionManagerDir struct {
	// what names an install there, as the refusal says it.
	what string
	dir  string
}

// hookBinaryPlacesNow is currentHookBinaryPlaces; tests replace it, since
// their binaries live in the temp directory.
var hookBinaryPlacesNow = currentHookBinaryPlaces

// currentHookBinaryPlaces fills hookBinaryPlaces from this environment.
func currentHookBinaryPlaces() hookBinaryPlaces {
	var places hookBinaryPlaces
	places.temp = append(places.temp, os.TempDir())
	for _, env := range []string{"GOTMPDIR", "GOCACHE"} {
		if dir := os.Getenv(env); filepath.IsAbs(dir) {
			places.temp = append(places.temp, dir)
		}
	}
	if cache, err := os.UserCacheDir(); err == nil {
		places.temp = append(places.temp, filepath.Join(cache, "go-build"))
	}
	if dir := miseInstallsDir(); dir != "" {
		places.managers = append(places.managers, versionManagerDir{what: "a mise-managed install", dir: dir})
	}
	if dir := userDataDir("ASDF_DATA_DIR", ".asdf"); dir != "" {
		places.managers = append(places.managers, versionManagerDir{what: "an asdf-managed install", dir: filepath.Join(dir, "installs")})
	}
	if runtime.GOOS != windowsGOOS {
		places.stores = append(places.stores, versionManagerDir{what: "a Nix store path", dir: "/nix/store"})
	}
	return places
}

// miseInstallsDir is where mise installs tools: $MISE_INSTALLS_DIR, else
// installs under its data directory (as versioncheck.miseRoots reads them).
func miseInstallsDir() string {
	if dir := os.Getenv("MISE_INSTALLS_DIR"); filepath.IsAbs(dir) {
		return dir
	}
	if dir := miseDataDir(); dir != "" {
		return filepath.Join(dir, "installs")
	}
	return ""
}

// miseDataDir is mise's data directory: $MISE_DATA_DIR, else
// %LOCALAPPDATA%\mise on Windows, else $XDG_DATA_HOME/mise, else
// ~/.local/share/mise.
func miseDataDir() string {
	if dir := os.Getenv("MISE_DATA_DIR"); filepath.IsAbs(dir) {
		return dir
	}
	if runtime.GOOS == windowsGOOS {
		if local := os.Getenv("LOCALAPPDATA"); filepath.IsAbs(local) {
			return filepath.Join(local, "mise")
		}
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "mise")
	}
	return userDataDir("", filepath.Join(".local", "share", "mise"))
}

// userDataDir is $env when it is absolute, else homeRel under the home
// directory, else "".
func userDataDir(env, homeRel string) string {
	if env != "" {
		if dir := os.Getenv(env); filepath.IsAbs(dir) {
			return dir
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, homeRel)
}

// hookBinaryRefusalError is why `entire enable --global` will not pin binary.
type hookBinaryRefusalError struct {
	binary string
	// what names the version manager's install, or is "" for a temporary
	// build.
	what string
	// tracked: binary is a file a git repository tracks.
	tracked bool
}

func (e *hookBinaryRefusalError) Error() string {
	if e.tracked {
		return fmt.Sprintf("To use `entire enable --global`, run it from an entire installed outside any git repository: %s is tracked by one, so a checkout or pull can replace it. "+
			"Global enable pins the entire binary its hooks run. "+
			"`entire enable` in a single repository works from any install.", e.binary)
	}
	if e.what == "" {
		return fmt.Sprintf("To use `entire enable --global`, run it from an installed entire, not a temporary build (%s). "+
			"Global enable pins the entire binary its hooks run, and a temporary build is deleted. "+
			"`entire enable` in a single repository works from any build.", e.binary)
	}
	return fmt.Sprintf("To use `entire enable --global`, install Entire with %s and run that binary's `entire enable --global`. "+
		"Global enable pins the entire binary its hooks run, and %s (%s) changes path with every version. "+
		"`entire enable` in a single repository works from any install.", installAdvice(), e.what, e.binary)
}

// installAdvice names the installs whose binary keeps its path across
// upgrades.
func installAdvice() string {
	if runtime.GOOS == windowsGOOS {
		return "the installer or Scoop"
	}
	return "the installer or Homebrew"
}

// refuse returns a *hookBinaryRefusalError when binary, or (for temporary builds and
// version managers) the file it resolves to, lies in one of places.
func (p hookBinaryPlaces) refuse(binary string) error {
	forms := []string{binary}
	if resolved, err := filepath.EvalSymlinks(binary); err == nil && resolved != binary {
		forms = append(forms, resolved)
	}
	for _, form := range forms {
		if isGoBuildPath(form) || withinAny(form, p.temp) {
			return &hookBinaryRefusalError{binary: binary}
		}
		for _, m := range p.managers {
			if within(form, m.dir) {
				return &hookBinaryRefusalError{binary: binary, what: m.what}
			}
		}
	}
	for _, s := range p.stores {
		if within(binary, s.dir) {
			return &hookBinaryRefusalError{binary: binary, what: s.what}
		}
	}
	return nil
}

// gitTracksPath reports whether path, or any symlink met while resolving it,
// is content a git repository tracks. It resolves the path one component at
// a time, as the OS does, so a symlinked directory anywhere on the way (one
// of the user's own pointing into a repository's tracked symlink, say) is
// checked too, as is the file it ends at. Real directories are not checked:
// they may hold tracked files of their own (Homebrew's prefix is a git work
// tree whose bin directory holds the tracked `brew`). A path that does not
// resolve, or a symlink loop, counts as tracked: nothing about it can be
// vouched for.
func gitTracksPath(ctx context.Context, path string) bool {
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	resolved := volume + string(filepath.Separator)
	pending := splitPath(path[len(volume):])
	for hops := 0; len(pending) > 0; {
		next := pending[0]
		pending = pending[1:]
		switch next {
		case ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		p := filepath.Join(resolved, next)
		info, err := os.Lstat(p)
		if err != nil {
			return true
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = p
			continue
		}
		if hops++; hops > 40 || gitTracksEntry(ctx, p) {
			return true
		}
		target, err := os.Readlink(p)
		if err != nil {
			return true
		}
		if filepath.IsAbs(target) {
			volume = filepath.VolumeName(target)
			resolved = volume + string(filepath.Separator)
			target = target[len(volume):]
		}
		pending = append(splitPath(target), pending...)
	}
	return gitTracksEntry(ctx, resolved)
}

// splitPath splits a path into its non-empty components.
func splitPath(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator })
}

// gitTracksEntry reports whether the work tree around entry's directory
// tracks entry itself (not followed).
func gitTracksEntry(ctx context.Context, entry string) bool {
	// The work tree is not the current repository: no inherited GIT_DIR or
	// GIT_WORK_TREE may redirect the query.
	cmd := execx.NonInteractive(ctx, "git", "--literal-pathspecs", "ls-files", "--error-unmatch", "--", filepath.Base(entry))
	cmd.Dir = filepath.Dir(entry)
	cmd.Env = gitrepo.EnvWithoutRepoOverrides()
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run() == nil
}

// isGoBuildPath reports a path inside a `go run` or `go test` work directory
// (go-build<N>), wherever GOTMPDIR put it.
func isGoBuildPath(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if strings.HasPrefix(part, "go-build") {
			return true
		}
	}
	return false
}

func withinAny(path string, dirs []string) bool {
	for _, dir := range dirs {
		if within(path, dir) {
			return true
		}
	}
	return false
}

// within reports whether path is dir or below it, comparing dir both as given
// and resolved (macOS's temp directory is under a symlinked /var).
func within(path, dir string) bool {
	if dir == "" {
		return false
	}
	dirs := []string{filepath.Clean(dir)}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dirs = append(dirs, resolved)
	}
	for _, d := range dirs {
		rel, err := filepath.Rel(d, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

// isRunningBinary reports whether path is the running binary. Unlike a guess,
// an unresolvable side answers false.
func isRunningBinary(path string) bool {
	self, err := os.Executable()
	if err != nil {
		return false
	}
	selfResolved, err := filepath.EvalSymlinks(self)
	if err != nil {
		return false
	}
	other, err := filepath.EvalSymlinks(path)
	return err == nil && other == selfResolved
}

// hookBinaryReport is what status and doctor say about the binary user-level
// hooks run.
type hookBinaryReport struct {
	// binary is the pinned binary, "" when none is recorded.
	binary string
	// problem says what is wrong, "" when nothing is; fix says what to do,
	// and summary is the problem in a few words, for status.
	problem, fix, summary string
}

// inspectHookBinary checks the binary user-level hooks run, given that some
// are installed. Read-only. Only with deep (doctor) does it run a pinned
// binary that is not this one with --version, and ask git whether a
// repository tracks it: status runs on every prompt of some setups and stays
// cheap.
func inspectHookBinary(ctx context.Context, deep bool) hookBinaryReport {
	binary, err := agent.UserHookBinary()
	report := hookBinaryReport{binary: binary}
	switch {
	case err != nil:
		report.problem = fmt.Sprintf("Entire cannot tell which entire binary they run: %v", err)
		report.fix = "Run `entire enable --global` again to record it."
		report.summary = "binary unknown"
	case binary == "":
		report.problem = "they run the first entire on PATH, as an earlier `entire enable --global` wrote them, so an older entire there, or one a repository's environment puts first, runs instead."
		report.fix = "Run `entire enable --global` again to pin the binary they run."
		report.summary = "run the first entire on PATH"
	default:
		report.problem, report.fix, report.summary = pinnedHookBinaryProblem(ctx, binary, hookBinaryPlacesNow(), deep)
	}
	return report
}

// pinnedHookBinaryProblem checks a pinned binary: it must still be there,
// outside a temporary or version-manager directory, and, with deep, untracked
// by any git repository and, when it is not this binary, the same version.
func pinnedHookBinaryProblem(ctx context.Context, binary string, places hookBinaryPlaces, deep bool) (problem, fix, summary string) {
	const rerun = "Run `entire enable --global` from the entire you want agents to use."
	if info, err := os.Stat(binary); err != nil || info.IsDir() {
		return fmt.Sprintf("they run %s, which is missing, so agents record nothing outside repositories with their own hooks.", binary),
			rerun, "binary missing"
	}
	var refusal *hookBinaryRefusalError
	if err := places.refuse(binary); errors.As(err, &refusal) {
		if refusal.what == "" {
			return fmt.Sprintf("they run %s, a temporary build that will be deleted.", binary), rerun, "temporary build"
		}
		return fmt.Sprintf("they run %s, %s, which changes path with every version.", binary, refusal.what),
			fmt.Sprintf("Install Entire with %s and run that binary's `entire enable --global`.", installAdvice()),
			"binary is " + refusal.what
	}
	if !deep {
		return "", "", ""
	}
	if gitTracksPath(ctx, binary) {
		return fmt.Sprintf("they run %s, which a git repository tracks, so a checkout or pull can replace it.", binary), rerun, "binary tracked by git"
	}
	if isRunningBinary(binary) {
		return "", "", ""
	}
	version, err := probeHookBinaryVersion(ctx, binary)
	switch {
	case err != nil:
		return fmt.Sprintf("they run %s, which failed to report its version: %v", binary, err), rerun, "binary fails to run"
	case version != versioninfo.Version:
		return fmt.Sprintf("they run %s, version %s; this entire is version %s, and only the binary they run rewrites them.", binary, version, versioninfo.Version),
			rerun, "binary is version " + version
	}
	return "", "", ""
}

// probeHookBinaryVersion is probeEntireVersion; tests replace it.
var probeHookBinaryVersion = probeEntireVersion

// probeEntireVersion runs `<bin> --version` and returns the version on its
// first line ("Entire CLI <version>"). The flag, not the `version` command:
// cobra answers it before any pre-run, so the probed binary never runs its
// own user-level hook maintenance (an older one would rewrite the hooks).
func probeEntireVersion(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, hookBinaryProbeTimeout)
	defer cancel()
	cmd := execx.NonInteractive(ctx, bin, "--version")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", err //nolint:wrapcheck // the caller names the binary
	}
	line, _, _ := strings.Cut(stdout.String(), "\n")
	version, ok := strings.CutPrefix(strings.TrimSpace(line), "Entire CLI ")
	if !ok || version == "" {
		return "", errors.New("unexpected --version output")
	}
	return version, nil
}
