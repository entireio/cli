// Package proclive captures a process's identity (PID plus a start-time
// fingerprint) and later reports whether that exact process is still alive.
//
// It exists to detect agent sessions left in an ACTIVE state when the owning
// process went away — a clean exit, a crash, a kill, a closed terminal, or a
// reboot — without firing a SessionStop hook. Recording the owner's identity at
// turn start lets `entire status` / `entire doctor` notice the process is gone
// immediately, instead of waiting out a coarse inactivity timeout.
//
// This package is a leaf: it imports only the standard library and
// golang.org/x/sys. It must NOT import session, strategy, agent, or cli,
// so those packages can depend on it without an import cycle.
package proclive

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
)

// Liveness is the result of checking a recorded process Identity.
type Liveness int

const (
	// LivenessUnknown means liveness could not be determined: the identity is
	// empty, was recorded on another host or by a binary for another OS, or the
	// platform cannot introspect processes. Callers should fall back to a time-based heuristic.
	LivenessUnknown Liveness = iota
	// LivenessAlive means the recorded process is still running.
	LivenessAlive
	// LivenessDead means the recorded process is gone (exited, killed, or the
	// machine rebooted) or its PID has been reused by a different process.
	LivenessDead
)

func (l Liveness) String() string {
	switch l {
	case LivenessAlive:
		return "alive"
	case LivenessDead:
		return "dead"
	case LivenessUnknown:
		return "unknown"
	default:
		return "unknown"
	}
}

// Identity fingerprints the process that owns a session turn. It is persisted
// in session state and later passed to Check. The zero value means "no owner
// recorded" and always yields LivenessUnknown.
type Identity struct {
	// PID is the operating-system process id of the owner.
	PID int `json:"pid"`
	// Start is an opaque, per-platform process start-time fingerprint. It need
	// only be stable for the process lifetime and distinct across PID reuse
	// within a single boot; the Boot guard invalidates it across reboots.
	Start string `json:"start"`
	// Boot identifies the current OS boot. A mismatch at check time means the
	// machine rebooted, so the recorded PID cannot still be the same process.
	Boot string `json:"boot,omitempty"`
	// Host is the hostname where the identity was recorded. PIDs are only
	// meaningful on their own machine, so a mismatch yields Unknown.
	Host string `json:"host,omitempty"`
	// OS is the GOOS of the binary that recorded the identity. Windows and WSL
	// can share a hostname and a checkout while their PIDs name different
	// process tables, so a mismatch yields Unknown. Identities recorded before
	// this field existed carry none, and are judged as before.
	OS string `json:"os,omitempty"`
	// Name is the owning process's executable name (comm). Diagnostic only.
	Name string `json:"name,omitempty"`
}

var (
	// errProcessGone is returned by procStat when no process with the given PID
	// exists. Check maps it to LivenessDead.
	errProcessGone = errors.New("proclive: process not found")
	// errUnsupported is returned by the per-platform seam when the OS cannot be
	// introspected (any platform but Linux, darwin and Windows). Check maps it
	// to LivenessUnknown.
	errUnsupported = errors.New("proclive: unsupported platform")
)

// Supported reports whether this platform can introspect processes. Where it
// cannot (e.g. Windows), Check always yields LivenessUnknown and ResolveOwner
// never records an owner.
func Supported() bool {
	_, err := bootID()
	return !errors.Is(err, errUnsupported)
}

// maxAncestorDepth bounds the ResolveOwner walk so a pathological or cyclic
// process tree can never loop or hang.
const maxAncestorDepth = 12

// maxAncestryDepth bounds the CurrentAncestry walk. It is deeper than
// maxAncestorDepth because Excludes trusts only a walk that reached init, and
// a commit hook's chain (hook managers, pre-commit, mise or direnv shims,
// nested agents) can run past 12 before reaching the agent and the terminal.
const maxAncestryDepth = 64

// statFunc is procStat's shape; walkAncestry takes it so tests can supply a
// process tree.
type statFunc func(pid int) (ppid int, name, start string, err error)

// transientNames are process names that are never the long-lived session owner:
// our own hook binary, the shells agents commonly use to exec hooks (cmd,
// powershell and pwsh on Windows, plus conhost, its console host), and the Go
// toolchain (a `go run`-launched hook has a short-lived `go` parent that would
// otherwise be recorded as the owner and exit immediately). The walk skips
// past these to reach the real agent process. Note that interpreter runtimes
// (node, bun, python) are deliberately absent — for several agents the runtime
// IS the long-lived agent, so treating it as transient would skip the real owner.
var transientNames = map[string]bool{
	"entire":     true,
	"sh":         true,
	"bash":       true,
	"zsh":        true,
	"dash":       true,
	"fish":       true,
	"ash":        true,
	"ksh":        true,
	"env":        true,
	"go":         true,
	"cmd":        true,
	"powershell": true,
	"pwsh":       true,
	"conhost":    true,
}

// isTransient matches name case-insensitively, without a Windows ".exe"
// suffix, so "Bash.EXE" is "bash".
func isTransient(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return transientNames[strings.TrimSuffix(name, ".exe")]
}

// ResolveOwner walks up the process tree from the current process and returns
// the Identity of the first ancestor that is not our own hook binary or a
// shell — i.e. the long-lived agent that owns this session.
//
// It returns (zero, false) when no such ancestor can be determined: an
// unsupported platform, a truncated/looping tree, or only transient ancestors.
// In that case the caller should record no owner and let liveness degrade to
// the time-based fallback. Resolving to nothing is always safer than recording
// a guessed PID, which could later be (mis)read as a live or dead owner.
func ResolveOwner() (Identity, bool) {
	// The host guard is essential — a PID is only meaningful on the machine that
	// recorded it — so if the hostname can't be determined, record no owner
	// rather than an unguarded one that Check could later (mis)classify as
	// alive/dead across machines. Boot is a best-effort secondary guard; an
	// empty value just disables it (darwin records none — see bootID there).
	host, err := os.Hostname()
	if err != nil || host == "" {
		return Identity{}, false
	}
	boot, err := bootID()
	if err != nil {
		boot = ""
	}

	// Walk up from our own process, reading each ancestor exactly once: procStat
	// returns its parent (to continue the walk), its name (to skip shells and our
	// own binary), and its start fingerprint (to record).
	candidate, _, _, err := procStat(os.Getpid())
	if err != nil {
		return Identity{}, false
	}
	for range maxAncestorDepth {
		if candidate <= 1 {
			return Identity{}, false
		}
		parent, name, start, err := procStat(candidate)
		if err != nil {
			return Identity{}, false
		}
		if !isTransient(name) {
			return Identity{PID: candidate, Start: start, Boot: boot, Host: host, OS: runtime.GOOS, Name: name}, true
		}
		candidate = parent
	}
	return Identity{}, false
}

// Check reports whether the process recorded in id is still alive.
//
// Precedence: an empty identity, a host mismatch or an identity recorded for
// another OS is Unknown (cannot judge); a boot mismatch means a reboot, so the process is Dead; a missing PID or a
// start-fingerprint mismatch (PID reuse) is Dead; otherwise Alive. An
// unsupported platform is always Unknown so callers fall back to a timeout.
func Check(id Identity) Liveness {
	return NewChecker()(id)
}

// NewChecker returns Check for judging many identities: it reads the hostname
// and boot ID once, on first need, instead of once per identity.
func NewChecker() func(Identity) Liveness {
	var once sync.Once
	var host, boot string
	var hostErr, bootErr error
	read := func() {
		host, hostErr = os.Hostname()
		boot, bootErr = bootID()
	}
	return func(id Identity) Liveness {
		if id.PID <= 0 {
			return LivenessUnknown
		}
		once.Do(read)
		return check(id, host, hostErr, boot, bootErr)
	}
}

func check(id Identity, host string, hostErr error, boot string, bootErr error) Liveness {
	if id.Host != "" && (hostErr != nil || host != id.Host) {
		// Can't confirm we're on the recording host → can't trust its PIDs.
		return LivenessUnknown
	}
	if id.Boot != "" {
		switch {
		case bootErr != nil || boot == "":
			return LivenessUnknown // can't confirm the boot → can't trust the PID
		case boot != id.Boot:
			return LivenessDead // rebooted: the process cannot have survived
		}
	}

	if fromOtherOS(id) {
		// The record names another OS: its PID means nothing here.
		return LivenessUnknown
	}

	_, _, start, err := procStat(id.PID)
	switch {
	case errors.Is(err, errUnsupported):
		return LivenessUnknown
	case errors.Is(err, errProcessGone):
		return LivenessDead
	case err != nil:
		// Transient/unexpected error: don't claim the process is dead.
		return LivenessUnknown
	}
	if id.Start != "" && start != "" && id.Start != start {
		// Same PID, different start time: the PID was reused by another process.
		return LivenessDead
	}
	return LivenessAlive
}

// IdentityOf fingerprints an arbitrary live process on this machine, with the
// same Host/Boot guards ResolveOwner records. Returns (zero, false) when the
// process cannot be introspected or the host cannot be determined.
func IdentityOf(pid int) (Identity, bool) {
	if pid <= 0 {
		return Identity{}, false
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return Identity{}, false
	}
	boot, err := bootID()
	if err != nil {
		boot = ""
	}
	_, name, start, err := procStat(pid)
	if err != nil {
		return Identity{}, false
	}
	return Identity{PID: pid, Start: start, Boot: boot, Host: host, OS: runtime.GOOS, Name: name}, true
}

// fromOtherOS reports whether id was recorded by a binary built for another
// operating system. Native Windows and WSL can share a hostname and a
// checkout, but a Windows PID names nothing in WSL's process table and the
// other way round, so neither side can judge the other's identities. An
// identity recorded before Identity.OS existed carries no OS and is judged as
// before.
func fromOtherOS(id Identity) bool {
	return id.OS != "" && id.OS != runtime.GOOS
}

// Key returns id as this binary judges it: an identity recorded before
// Identity.OS existed carries no OS and is judged as this OS's (see
// fromOtherOS), so Key fills that in. Compare and group recorded owners by
// Key, not ==: a record written before an upgrade and one written after it
// for the same process are one owner.
func (id Identity) Key() Identity {
	if id.OS == "" {
		id.OS = runtime.GOOS
	}
	return id
}

// Ancestry is a one-shot snapshot of the current process's ancestor chain.
// It exists for callers that match many identities against the same chain
// (commit attribution across every session state): capturing once means one
// hostname read, one boot-id read, and one proc walk, instead of repeating
// all three per candidate. Snapshot then match with Depth.
type Ancestry struct {
	host     string
	boot     string
	chain    []Identity // nearest-first, excluding the current process
	complete bool       // the walk reached init, so the chain is every ancestor
}

// CurrentAncestry fingerprints the current process's ancestors (nearest
// first, up to maxAncestryDepth, stopping at init or on any introspection
// failure). Returns ok=false when the platform cannot introspect processes
// or the host is unknown — callers then skip identity matching entirely,
// the same fallback a false HasAncestor provides.
func CurrentAncestry() (Ancestry, bool) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return Ancestry{}, false
	}
	boot, err := bootID()
	if err != nil {
		boot = ""
	}
	parent, _, _, err := procStat(os.Getpid())
	if err != nil {
		return Ancestry{}, false
	}
	chain, complete := walkAncestry(procStat, parent, boot, host, maxAncestryDepth)
	return Ancestry{host: host, boot: boot, chain: chain, complete: complete}, true
}

// walkAncestry fingerprints first and its ancestors, nearest first, for at
// most limit processes. complete reports that the walk reached init (PID 1)
// rather than stopping on the limit or a failed lookup. A parent PID of 0 is
// not init: on Linux it means the parent lies outside this PID namespace, so
// the chain is cut off there.
func walkAncestry(stat statFunc, first int, boot, host string, limit int) (chain []Identity, complete bool) {
	candidate := first
	for range limit {
		if candidate <= 1 {
			break
		}
		parent, name, start, err := stat(candidate)
		if err != nil {
			return chain, false
		}
		chain = append(chain, Identity{PID: candidate, Start: start, Boot: boot, Host: host, OS: runtime.GOOS, Name: name})
		candidate = parent
	}
	return chain, candidate == 1
}

// Complete reports whether the snapshot holds every ancestor up to init.
func (a Ancestry) Complete() bool {
	return a.complete
}

// Excludes reports whether id is provably not an ancestor of the current
// process. Depth(id) < 0 also covers "cannot tell"; Excludes is true only
// when the walk reached init and id is an identity Depth can judge (same
// host and OS, a start fingerprint, and the same boot when both sides know
// it) that appears nowhere in the chain.
func (a Ancestry) Excludes(id Identity) bool {
	if !a.complete || id.PID <= 0 || id.Start == "" || id.Host == "" || id.Host != a.host || fromOtherOS(id) {
		return false
	}
	if id.Boot != "" && a.boot != "" && a.boot != id.Boot {
		return false
	}
	return a.Depth(id) < 0
}

// Depth returns id's position in the snapshot chain — 0 is the nearest
// ancestor (the current process's parent) — or -1 when id is not an
// ancestor. Matching requires the full identity to hold: same host and OS,
// same boot (when both sides could read one), and the start fingerprint equal
// to the recorded one — so a recycled PID or an identity from another machine
// can never match.
func (a Ancestry) Depth(id Identity) int {
	if id.PID <= 0 || id.Start == "" || id.Host == "" || id.Host != a.host || fromOtherOS(id) {
		return -1
	}
	if id.Boot != "" && a.boot != "" && a.boot != id.Boot {
		return -1
	}
	for depth, ancestor := range a.chain {
		if ancestor.PID == id.PID {
			if ancestor.Start != "" && ancestor.Start == id.Start {
				return depth
			}
			return -1 // same PID, different start: recycled, and a parent chain never repeats a PID
		}
	}
	return -1
}

// Chain returns a copy of the snapshot's ancestor identities, nearest first.
// Diagnostic surface (and the way tests obtain real identities at known
// depths); matching goes through Depth.
func (a Ancestry) Chain() []Identity {
	out := make([]Identity, len(a.chain))
	copy(out, a.chain)
	return out
}

// HasAncestor reports whether id names a live ancestor of the current
// process — the single-identity convenience over CurrentAncestry. Where
// Check asks "is the recorded owner still alive", HasAncestor asks "was the
// current process spawned (however indirectly) by the recorded owner".
// Best-effort like ResolveOwner: any introspection failure reports false,
// and the caller falls back to whatever non-identity matching it has.
func HasAncestor(id Identity) bool {
	ancestry, ok := CurrentAncestry()
	return ok && ancestry.Depth(id) >= 0
}
