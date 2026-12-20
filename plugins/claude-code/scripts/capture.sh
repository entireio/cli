#!/bin/sh
# Capture hook for the Entire Claude Code plugin: `capture.sh <verb>` runs
# `entire hooks claude-code --scope=user/plugin-v1 <verb>` with the hook's
# stdin.
#
# The CLI decides whether this copy captures. Committed project hooks win,
# then the user-level hooks `entire enable --global` writes; the plugin copy
# captures only where neither will act (see
# docs/architecture/claude-code-plugin.md). This script only makes sure the
# CLI it hands the event to understands the plugin scope:
#
#   - It runs `entire hooks claude-code plugin-capabilities` once per binary
#     and caches the answer in $CLAUDE_PLUGIN_DATA/gate, keyed by the
#     binary's path and its stat identity (device, inode, size, and mtime and
#     ctime to the nanosecond where stat reports them), so replacing the
#     binary, even with one of the same size within the same second, asks
#     again. Without a stat that reports these, nothing is cached. A CLI that
#     prints the capability token lists the verbs it accepts. One that exits
#     0 without it predates the plugin scope (it prints help), so the plugin
#     stays out of its way. A failing probe is not cached, so one bad run
#     cannot switch capture off.
#   - A version manager's shim (mise, asdf, aqua and the like) runs whatever
#     version the directory selects, and a new version leaves the shim as it
#     was, so a shim is probed on every event, from the hook's directory, and
#     never cached.
#   - A verb the CLI does not list does nothing.
#
# Contract: exits 0 without output whenever it does not hand the event to the
# CLI, and prints nothing itself: SessionStart and UserPromptSubmit stdout
# becomes model context. It never reads stdin itself; the CLI reads the one
# JSON value it needs. POSIX sh, no jq or python.
#
# Binary resolution (capture.sh and session-start.sh share this order and
# this text):
#   1. the plugin's entireBinary option (CLAUDE_PLUGIN_OPTION_ENTIREBINARY):
#      an absolute path (a Windows drive path in Git Bash's /c/x form) or a
#      bare command name looked up on PATH; a relative path containing "/" or
#      "\" is ignored, since it would depend on the session's directory;
#   2. the binary `entire enable --global` pinned for its user-level hooks,
#      read from Entire's config directory (ENTIRE_CONFIG_DIR, else
#      <home>/.config/entire): user-hooks-binary.path (one line, the raw
#      absolute path) while user-hooks-binary.json is there and not newer
#      than it (an older CLI rewrites or removes only the JSON), else the
#      compact user-hooks-binary.json. A Windows drive path (C:\... or
#      C:/...) is converted to Git Bash's /c/... form. The pin comes before
#      PATH so the plugin runs the binary global enable chose, not whatever
#      `entire` a session's PATH happens to put first;
#   3. `entire` on PATH;
#   4. the copy session-start.sh installed during this SessionStart
#      (ENTIRE_PLUGIN_INSTALLED_BINARY, which it sets for that call only);
#   5. `entire` in the directory session-start.sh installs into when that is
#      not the plugin data folder (ENTIRE_PLUGIN_INSTALL_DIR, else
#      /usr/local/bin), which a hook's PATH often lacks;
#   6. the copy session-start.sh installed in $CLAUDE_PLUGIN_DATA/bin.
# The first candidate whose capability line lists any verb wins, so a stale
# pin or an old CLI falls through to the next one. Whichever runs, the CLI
# makes the same decision about who captures.

ENTIRE_PLUGIN_CAPABILITY_TOKEN="entire-claude-plugin-capture v1"
ENTIRE_PLUGIN_SCOPE="user/plugin-v1"
# Gate entries carry the capability version, so a later plugin that needs a
# newer token never reads this one's answers.
ENTIRE_PLUGIN_GATE_VERSION="v1"

# Settings hooks have no plugin data folder: never act outside the plugin.
[ -n "${CLAUDE_PLUGIN_DATA:-}" ] || exit 0
# An `entire review` session carries its own hooks.
[ -z "${ENTIRE_REVIEW_HOOKS_OWN_SESSION:-}" ] || exit 0

verb=${1:-}
case $verb in
"" | *[!a-z-]*) exit 0 ;;
esac

# usable_file, user_home, posix_path, entire_config_dir and pinned_entire
# come from lib.sh, which session-start.sh sources too, in this script's own
# directory. Without it, or when it fails to load, do nothing. `command`
# keeps a failing `.` from exiting the shell itself: dash would exit 2,
# which Claude Code treats as a blocking hook error; bash in POSIX mode
# still exits on a file it cannot open, hence the checks before it.
case $0 in
*/*) lib=${0%/*}/lib.sh ;;
*) lib=./lib.sh ;;
esac
[ -f "$lib" ] && [ -r "$lib" ] || exit 0
# shellcheck source-path=SCRIPTDIR source=lib.sh
command . "$lib" || exit 0

gate_dir="$CLAUDE_PLUGIN_DATA/gate"

# trim drops leading and trailing spaces and tabs.
trim() {
	s=$1
	while :; do
		case $s in
		[" 	"]*) s=${s#?} ;;
		*[" 	"]) s=${s%?} ;;
		*) break ;;
		esac
	done
	printf '%s\n' "$s"
}

# is_shim reports whether the binary is a version manager's shim: a file in
# a shims directory, or a link to a program not named entire.
is_shim() {
	case $1 in
	*/shims/*) return 0 ;;
	esac
	[ -L "$1" ] || return 1
	link=$(ls -l "$1" 2>/dev/null) || return 0
	case $link in
	*" -> "*) ;;
	*) return 0 ;;
	esac
	target=${link##* -> }
	case ${target##*/} in
	entire | entire.* | entire-*) return 1 ;;
	esac
	return 0
}

# file_identity prints the binary's stat identity: device, inode, size, mtime
# and ctime. GNU stat first (nanoseconds, then whole seconds for busybox),
# then BSD stat; GNU's -f means file-system status and BSD rejects -c, so the
# order matters. Fails when no form gives a well-formed answer.
file_identity() {
	for form in "-c %d:%i:%s:%.9Y:%.9Z" "-c %d:%i:%s:%Y:%Z" "-f %d:%i:%z:%Fm:%Fc"; do
		ident=$(stat -L "${form%% *}" "${form#* }" "$1" 2>/dev/null) || continue
		case $ident in
		"" | *[!0-9:.]*) continue ;;
		*:*:*:*:*) ;;
		*) continue ;;
		esac
		printf '%s\n' "$ident"
		return 0
	done
	return 1
}

# gate_entry prints the binary's cache file: per capability version, a hash
# of the binary's path and stat identity. Fails without a stat identity,
# since a key from the path alone would outlive an upgrade. "-stat-" marks
# the key format: entries an earlier version keyed by `ls -l` output are
# named v1-<crc>-<size> and can never be read as one of these.
gate_entry() {
	ident=$(file_identity "$1") || return 1
	sum=$(printf '%s\n%s\n' "$1" "$ident" | cksum 2>/dev/null) || return 1
	# cksum prints "<crc> <size>": both digits only, so the split is safe.
	# shellcheck disable=SC2086 # split on purpose
	set -- $sum
	[ "$#" = 2 ] || return 1
	printf '%s\n' "$gate_dir/$ENTIRE_PLUGIN_GATE_VERSION-stat-$1-$2"
}

# capabilities prints the verbs the binary's capability line lists, or
# nothing for a binary that predates the plugin scope. Fails when the probe
# itself fails. Runs in the current directory.
capabilities() {
	out=$("$1" hooks claude-code plugin-capabilities </dev/null 2>/dev/null) || return 1
	while IFS= read -r line; do
		case $line in
		"$ENTIRE_PLUGIN_CAPABILITY_TOKEN "*)
			printf '%s\n' "${line#"$ENTIRE_PLUGIN_CAPABILITY_TOKEN "}"
			return 0
			;;
		esac
	done <<EOF
$out
EOF
	return 0
}

# load_verbs sets verbs to what the binary's capability line lists ("" for a
# CLI that predates the plugin scope), from the cache when it can. Fails when
# the probe fails.
load_verbs() {
	verbs=""
	if is_shim "$1"; then
		verbs=$(capabilities "$1") || return 1
		return 0
	fi
	entry=$(gate_entry "$1") || entry=""
	if [ -n "$entry" ] && [ -f "$entry" ]; then
		IFS= read -r verbs <"$entry" || :
		return 0
	fi
	# From /, so the cached answer does not depend on where it was asked.
	verbs=$(cd / && capabilities "$1") || return 1
	[ -n "$entry" ] || return 0
	mkdir -p "$gate_dir" 2>/dev/null || return 0
	tmp="$entry.$$.tmp"
	if printf '%s\n' "$verbs" >"$tmp" 2>/dev/null && mv -f "$tmp" "$entry" 2>/dev/null; then
		:
	else
		rm -f "$tmp" 2>/dev/null
	fi
	return 0
}

# try picks the binary when it is there and its capability line lists any
# verb, leaving those verbs in verbs.
try() {
	usable_file "$1" || return 1
	load_verbs "$1" || return 1
	[ -n "$verbs" ] || return 1
	bin=$1
}

try_command() {
	found=$(command -v "$1" 2>/dev/null) || return 1
	try "$found"
}

# try_option tries the entireBinary option: an absolute path (a Windows
# drive path, C:\x or C:/x, in Git Bash's /c/x form, as session-start.sh and
# hooks/binary.ts take it) or a command name on PATH. A relative path, with /
# or \, is ignored: it would depend on the session's directory.
try_option() {
	configured=$(trim "${CLAUDE_PLUGIN_OPTION_ENTIREBINARY:-}")
	case $configured in
	/*) try "$configured" ;;
	[A-Za-z]:[\\/]*)
		configured=$(posix_path "$configured") || return 1
		try "$configured"
		;;
	"" | */* | *\\*) return 1 ;;
	*) try_command "$configured" ;;
	esac
}

try_pinned() {
	pinned=$(pinned_entire) || return 1
	try "$pinned"
}

try_installed() {
	case ${ENTIRE_PLUGIN_INSTALLED_BINARY:-} in
	/*) try "$ENTIRE_PLUGIN_INSTALLED_BINARY" ;;
	*) return 1 ;;
	esac
}

# try_install_dir tries the entire in the directory session-start.sh installs
# a copy into when that is not the plugin data folder:
# ENTIRE_PLUGIN_INSTALL_DIR, else /usr/local/bin, which hooks often run
# without on PATH (the desktop app's PATH has no /usr/local/bin). A relative
# ENTIRE_PLUGIN_INSTALL_DIR names no directory: session-start.sh installs into
# the plugin data folder instead, and nothing is looked up relative to the
# session's directory.
try_install_dir() {
	if [ -n "${ENTIRE_PLUGIN_INSTALL_DIR:-}" ]; then
		install_dir=$(posix_path "$ENTIRE_PLUGIN_INSTALL_DIR") || return 1
		try "$install_dir/entire"
	else
		try /usr/local/bin/entire
	fi
}

bin=""
verbs=""
try_option || try_pinned || try_command entire || try_installed || try_install_dir ||
	try "$CLAUDE_PLUGIN_DATA/bin/entire" || exit 0

case " $verbs " in
*" $verb "*) ;;
*) exit 0 ;;
esac

exec "$bin" hooks claude-code --scope="$ENTIRE_PLUGIN_SCOPE" "$verb"
