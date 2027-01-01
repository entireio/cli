#!/usr/bin/env bash
# SessionStart hook for the Entire Claude Code plugin.
#
# Finds the Entire CLI, installs it in Claude Code cloud sessions when it is
# missing (and keeps a copy it installed current), selects the file token
# store there (the cloud VM has no OS keyring), and tells Claude how to use
# the CLI.
#
# It then hands the event to capture.sh, like every other plugin capture
# hook. The CLI captures it only when neither the repository's committed
# hooks nor the user-level hooks of `entire enable --global` will (see
# docs/architecture/claude-code-plugin.md). Two variables tell the CLI what
# it cannot see for itself:
#   ENTIRE_PLUGIN_FRESH_INSTALL=1         this run installed the CLI, so the
#                                         committed SessionStart hook almost
#                                         surely ran without one and captured
#                                         nothing (a race it rarely wins)
#   ENTIRE_PLUGIN_SESSION_CONTEXT_FILE    this script's own context, which the
#                                         CLI adds to the JSON it prints
#
# Contract: always exits 0 and writes exactly one JSON object to stdout. Any
# other stdout text would become session context, so everything else goes to
# stderr. That object is the CLI's when it printed one (it carries this
# script's context too), and this script's own otherwise. The script never
# reads stdin: the hook input stays on stdin for capture.sh, whose CLI reads
# the one JSON value it needs, so a caller that keeps stdin open cannot make
# the hook wait.
#
# Must run on bash 3.2 (macOS) and bash 5, with no jq or python.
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
#
# Environment (beyond what Claude Code sets):
#   ENTIRE_PLUGIN_AUTO_INSTALL=1     install even outside the cloud
#   ENTIRE_PLUGIN_CLI_VERSION=X.Y.Z  pin a release instead of the latest
#   ENTIRE_PLUGIN_INSTALL_DIR=DIR    install here instead of the default (an
#                                    absolute path; a relative one installs
#                                    into the plugin data folder)
#   ENTIRE_PLUGIN_RELEASE_BASES      space-separated release origins; each
#                                    serves <base>/latest/<asset> and
#                                    <base>/v<version>/<asset>, except a
#                                    https://github.com/<o>/<r>/releases base,
#                                    which uses GitHub's own layout. An
#                                    override for a trusted environment (the
#                                    user's shell or settings, a cloud
#                                    environment's configuration), never for a
#                                    repository to set. Only https:// origins
#                                    are used; others are ignored with a
#                                    warning on stderr
#   ENTIRE_PLUGIN_TEST_ORIGINS=1     the plugin's own tests only: also accept
#                                    non-https origins (they serve file://)
#   ENTIRE_PLUGIN_NETCHECK_URL       URL probed for Entire reachability in the
#                                    cloud; empty skips the probe
#
# A copy this script installs is marked (.entire-plugin-install beside it:
# the release asked for and resolved, the capability token, its sha256, and
# the sha256 of git-remote-entire when the plugin installed that too).
# When the binary found is such a copy (or the copy in $CLAUDE_PLUGIN_DATA/bin,
# which only the plugin writes), and installing is allowed, it is reinstalled
# when ENTIRE_PLUGIN_CLI_VERSION no longer matches the marker (a failed
# attempt for the same release is retried at most once a day), and for the
# latest release when it lacks the capability token (at most once a day) or
# at most once every 7 days. Both new binaries are staged before either is
# moved into place, so a failed update keeps the old pair. Binaries without
# the marker are never replaced, and neither is a git-remote-entire the
# marker does not record (one found beside a first install, or replaced
# since): entire is then installed or updated alone. A new helper a failed
# update could not take back out is recorded as the plugin's, so the next
# update replaces it. Without flock (macOS), two sessions installing or
# updating into one directory at once can take each other's fresh helper for
# a foreign one; it is then kept, never replaced wrongly. A copy goes first
# on the Bash tool's PATH only when its directory holds nothing but Entire's
# binaries; otherwise last.
#
# Any other binary found (the entireBinary option, the pin, an unmanaged
# entire in the install directory) that `entire` on PATH does not already
# run is linked into $CLAUDE_PLUGIN_DATA/pinned-bin, which goes first on the
# Bash tool's PATH (see expose_found). When it cannot be linked, the note
# names its path instead.

# Everything but the final JSON goes to stderr; fd 3 keeps the real stdout.
exec 3>&1 1>&2

ENTIRE_PLUGIN_TMP=""
ENTIRE_PLUGIN_WORK=""
ENTIRE_PLUGIN_EMITTED=0

# What resolve_cli found, for the note and the capture hand-off.
ENTIRE_PLUGIN_BIN=""
ENTIRE_PLUGIN_CAPABLE=0
# Set by export_found_cli when Claude's shell commands cannot find
# ENTIRE_PLUGIN_BIN as `entire`, so the note names its path.
ENTIRE_PLUGIN_OFF_PATH=0
ENTIRE_PLUGIN_STATUS=""
ENTIRE_PLUGIN_FRESH=0
ENTIRE_PLUGIN_INSTALLED=""
ENTIRE_PLUGIN_RESOLVED_REF=""
# Set by place_pair when a failed install left the new git-remote-entire
# beside the old entire.
ENTIRE_PLUGIN_HELPER_STRANDED=0

ENTIRE_PLUGIN_CAPABILITY_TOKEN="entire-claude-plugin-capture v1"
MANAGED_MARKER=".entire-plugin-install"
# The file expose_found keeps in $CLAUDE_PLUGIN_DATA/pinned-bin, holding
# one line, the token: `entire enable --global` passes over an `entire` link
# only beside it (claudePluginLinkTarget in
# cmd/entire/cli/global_enable_binary.go).
PINNED_BIN_MARKER=".entire-plugin-pinned-bin"
PINNED_BIN_MARKER_TOKEN="entire-claude-plugin-pinned-bin v1"
# Seconds between update checks of a managed copy of the latest release,
# before an update that failed is tried again for the same release, and
# between update attempts while that copy is too old for session capture.
REFRESH_LATEST_SECONDS=604800
REFRESH_RETRY_SECONDS=86400
REFRESH_TOO_OLD_SECONDS=86400

DEFAULT_RELEASE_BASES="https://install.entire.com https://github.com/entireio/cli/releases"
INSTALL_DOCS="https://docs.entire.io/cli/installation"
# Total seconds allowed for downloads, across every origin, counted from the
# start of this hook (an install-lock wait spends it too). SECONDS is reset
# because bash imports an exported SECONDS as its starting value.
INSTALL_BUDGET=120
SECONDS=0

# Downloads use https only, redirects included; the tests' file:// origins
# need the first restriction lifted.
if [ "${ENTIRE_PLUGIN_TEST_ORIGINS:-}" = 1 ]; then
	CURL_PROTO=(--proto-redir "=https")
else
	CURL_PROTO=(--proto "=https" --proto-redir "=https")
fi

log() {
	printf 'entire plugin: %s\n' "$*" >&2
}

json_escape() {
	local s=$1
	s=${s//\\/\\\\}
	s=${s//\"/\\\"}
	s=${s//$'\n'/\\n}
	s=${s//$'\r'/\\r}
	s=${s//$'\t'/\\t}
	# Drop any remaining control characters; JSON forbids them raw.
	printf '%s' "$s" | LC_ALL=C tr -d '\000-\037'
}

emit() {
	[ "$ENTIRE_PLUGIN_EMITTED" = 1 ] && return 0
	ENTIRE_PLUGIN_EMITTED=1
	printf '{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"%s"}}\n' \
		"$(json_escape "$1")" >&3
}

on_exit() {
	if [ -n "$ENTIRE_PLUGIN_TMP" ]; then
		rm -rf "$ENTIRE_PLUGIN_TMP"
	fi
	if [ -n "$ENTIRE_PLUGIN_WORK" ]; then
		rm -rf "$ENTIRE_PLUGIN_WORK"
	fi
	# An unexpected exit still owes Claude Code a valid hook result.
	emit "Entire plugin: the SessionStart hook stopped early. Run \`entire agent-help\` before using the Entire CLI."
	exit 0
}
trap on_exit EXIT

# usable_file, user_home, posix_path, entire_config_dir and pinned_entire
# come from lib.sh, which capture.sh sources too, in this script's own
# directory. Without it, or when it fails to load, on_exit prints the
# fallback result.
case "$0" in
*/*) ENTIRE_PLUGIN_SCRIPT_DIR=${0%/*} ;;
*) ENTIRE_PLUGIN_SCRIPT_DIR=. ;;
esac
# shellcheck source-path=SCRIPTDIR source=lib.sh
. "$ENTIRE_PLUGIN_SCRIPT_DIR/lib.sh" || {
	log "cannot load $ENTIRE_PLUGIN_SCRIPT_DIR/lib.sh"
	exit 0
}

is_cloud() {
	[ "${CLAUDE_CODE_REMOTE:-}" = true ]
}

install_allowed() {
	is_cloud || [ "${ENTIRE_PLUGIN_AUTO_INSTALL:-}" = 1 ]
}

# env_export appends one line to CLAUDE_ENV_FILE, which Claude Code sources
# before each Bash tool command, unless the line is already there.
env_export() {
	local line=$1
	[ -n "${CLAUDE_ENV_FILE:-}" ] || return 0
	if [ -f "$CLAUDE_ENV_FILE" ] && grep -qxF -- "$line" "$CLAUDE_ENV_FILE" 2>/dev/null; then
		return 0
	fi
	printf '%s\n' "$line" >>"$CLAUDE_ENV_FILE" || log "cannot write $CLAUDE_ENV_FILE"
}

on_path() {
	case ":${PATH:-}:" in
	*":$1:"*) return 0 ;;
	esac
	return 1
}

# export_path_dir makes DIR visible to Bash tool commands, ahead of
# everything else, when it is not already on PATH. Only for directories
# that hold nothing but Entire's binaries.
export_path_dir() {
	local dir=$1
	on_path "$dir" && return 0
	# shellcheck disable=SC2016 # $PATH must expand when the env file is sourced
	env_export "$(printf 'export PATH=%q:"$PATH"' "$dir")"
}

# only_entire_in reports whether DIR holds nothing but Entire's binaries and
# this plugin's marker (and its own staging files): a directory
# export_path_dir may put first.
only_entire_in() {
	local f
	for f in "$1"/* "$1"/.[!.]* "$1"/..?*; do
		[ -e "$f" ] || [ -L "$f" ] || continue
		case "${f##*/}" in
		entire | git-remote-entire | "$MANAGED_MARKER" | .entire.entire-plugin.* | .git-remote-entire.entire-plugin.* | ".$MANAGED_MARKER".*) ;;
		*) return 1 ;;
		esac
	done
	return 0
}

# path_dir_for_copy makes DIR, which holds a managed copy, visible to Bash
# tool commands: first when it holds nothing else, else last, so a shared
# directory (ENTIRE_PLUGIN_INSTALL_DIR=~/.local/bin, /usr/local/bin) puts
# none of its other tools ahead of the user's own.
path_dir_for_copy() {
	if only_entire_in "$1"; then
		export_path_dir "$1"
	else
		append_path_dir "$1"
	fi
}

# append_path_dir makes DIR visible to Bash tool commands after everything
# already on PATH, so the other tools it holds win nowhere.
append_path_dir() {
	local dir=$1
	on_path "$dir" && return 0
	# shellcheck disable=SC2016 # $PATH must expand when the env file is sourced
	env_export "$(printf 'export PATH="$PATH":%q' "$dir")"
}

# has_capability reports whether BIN's capability line lists any verb: the
# check capture.sh makes before it hands BIN an event. Runs in the current
# directory, with stdin closed.
has_capability() {
	local out line
	out=$("$1" hooks claude-code plugin-capabilities </dev/null 2>/dev/null) || return 1
	while IFS= read -r line; do
		case "$line" in
		"$ENTIRE_PLUGIN_CAPABILITY_TOKEN "?*) return 0 ;;
		esac
	done <<<"$out"
	return 1
}

# configured_entire prints the plugin's entireBinary option when it names a
# usable binary: an absolute path (a Windows drive path, C:\x or C:/x, in
# Git Bash's /c/x form, as hooks/binary.ts takes it), or a command name found
# on PATH at an absolute path. A relative path, with / or \, is ignored, since
# it would depend on the session directory.
configured_entire() {
	local v=${CLAUDE_PLUGIN_OPTION_ENTIREBINARY:-} found
	v=${v#"${v%%[![:space:]]*}"}
	v=${v%"${v##*[![:space:]]}"}
	case "$v" in
	"") return 1 ;;
	/*) found=$v ;;
	[A-Za-z]:[\\/]*) found=$(posix_path "$v") || return 1 ;;
	*/* | *\\*) return 1 ;;
	*) found=$(command_path "$v") || return 1 ;;
	esac
	usable_file "$found" || return 1
	printf '%s\n' "$found"
}

# entire_candidates prints the binaries to consider, in the shared order
# (see "Binary resolution" above), one per line. A copy installed during
# this run is not among them yet.
entire_candidates() {
	configured_entire
	pinned_entire
	command_path entire
	install_dir_entire
	if [ -n "${CLAUDE_PLUGIN_DATA:-}" ]; then
		printf '%s\n' "$CLAUDE_PLUGIN_DATA/bin/entire"
	fi
	return 0
}

# install_dir_entire prints the entire in the directory a copy is installed
# into when that is not the plugin data folder: ENTIRE_PLUGIN_INSTALL_DIR,
# else /usr/local/bin. Hooks often run without it on PATH (the desktop app's
# PATH has no /usr/local/bin), and a copy there must still be found, and kept
# current, in every later session. A relative ENTIRE_PLUGIN_INSTALL_DIR names
# no directory (see pick_install_dir), so nothing is printed for it.
# capture.sh lists the same file.
install_dir_entire() {
	local dir
	if [ -n "${ENTIRE_PLUGIN_INSTALL_DIR:-}" ]; then
		dir=$(posix_path "$ENTIRE_PLUGIN_INSTALL_DIR") || return 0
		printf '%s\n' "$dir/entire"
	else
		printf '%s\n' /usr/local/bin/entire
	fi
}

# find_entire sets ENTIRE_PLUGIN_BIN to the binary capture.sh will run (the
# first candidate whose capability line lists any verb) and
# ENTIRE_PLUGIN_CAPABLE to 1. When no candidate is capable it sets
# ENTIRE_PLUGIN_BIN to the first usable one and ENTIRE_PLUGIN_CAPABLE to 0.
# Fails when there is no usable binary at all.
find_entire() {
	local candidate first=""
	ENTIRE_PLUGIN_BIN=""
	ENTIRE_PLUGIN_CAPABLE=0
	while IFS= read -r candidate; do
		usable_file "$candidate" || continue
		[ -n "$first" ] || first=$candidate
		if has_capability "$candidate"; then
			ENTIRE_PLUGIN_BIN=$candidate
			ENTIRE_PLUGIN_CAPABLE=1
			return 0
		fi
	done <<EOF
$(entire_candidates)
EOF
	ENTIRE_PLUGIN_BIN=$first
	[ -n "$first" ]
}

detect_asset() {
	local os arch
	case "$(uname -s 2>/dev/null)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) return 1 ;;
	esac
	case "$(uname -m 2>/dev/null)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) return 1 ;;
	esac
	printf 'entire_%s_%s.tar.gz\n' "$os" "$arch"
}

# release_ref prints "latest" or "v<version>" for ENTIRE_PLUGIN_CLI_VERSION.
release_ref() {
	local v=${ENTIRE_PLUGIN_CLI_VERSION:-}
	v=${v#v}
	if [ -z "$v" ]; then
		printf 'latest\n'
		return 0
	fi
	case "$v" in
	*[!0-9A-Za-z.+-]*)
		log "ignoring invalid ENTIRE_PLUGIN_CLI_VERSION"
		printf 'latest\n'
		return 0
		;;
	esac
	printf 'v%s\n' "$v"
}

# release_bases prints the release origins to try, one per line. Only
# https:// origins are used: ENTIRE_PLUGIN_RELEASE_BASES is an override for a
# trusted environment, and even there a plaintext or local origin would let
# the checksum check vouch for nothing, since the checksums come from the
# same origin. ENTIRE_PLUGIN_TEST_ORIGINS=1 lifts that for the plugin's own
# tests. Ignored origins are not replaced by the defaults: the hook then
# installs nothing rather than download from somewhere not asked for.
release_bases() {
	local base ignored=""
	set -f
	# Split the origin list on spaces only; a base is never a glob.
	for base in ${ENTIRE_PLUGIN_RELEASE_BASES:-$DEFAULT_RELEASE_BASES}; do
		case "$base" in
		https://*) printf '%s\n' "$base" ;;
		*)
			if [ "${ENTIRE_PLUGIN_TEST_ORIGINS:-}" = 1 ]; then
				printf '%s\n' "$base"
			else
				ignored="$ignored $base"
			fi
			;;
		esac
	done
	set +f
	[ -z "$ignored" ] || log "ignoring release origins in ENTIRE_PLUGIN_RELEASE_BASES that are not https://:$ignored"
	return 0
}

# release_url BASE REF FILE prints the download URL of FILE in release REF.
release_url() {
	local base=${1%/} ref=$2 file=$3
	case "$base" in
	https://github.com/*/releases)
		if [ "$ref" = latest ]; then
			printf '%s/latest/download/%s\n' "$base" "$file"
		else
			printf '%s/download/%s/%s\n' "$base" "$ref" "$file"
		fi
		;;
	*) printf '%s/%s/%s\n' "$base" "$ref" "$file" ;;
	esac
}

# pin_latest BASE prints the v<version> that BASE's "latest" redirect names,
# or "latest" when it names none. Following "latest" separately for the
# checksums and the archive would mismatch them across a release published
# between the two downloads.
pin_latest() {
	local target ver
	target=$(curl -sS -o /dev/null --connect-timeout 5 --max-time 10 "${CURL_PROTO[@]}" -w '%{redirect_url}' \
		"$(release_url "$1" latest checksums.txt)" </dev/null 2>/dev/null) || target=""
	ver=$(printf '%s\n' "$target" | sed -n 's#.*/\(v[0-9][0-9A-Za-z.+-]*\)/checksums\.txt$#\1#p')
	if [ -n "$ver" ]; then
		printf '%s\n' "$ver"
	else
		printf 'latest\n'
	fi
}

# fetch URL OUT CAP downloads URL into OUT within CAP seconds and what is left
# of the install budget. --max-time bounds each attempt, not the retry, so
# --retry-max-time stops a retry after an attempt that used up the cap.
fetch() {
	local url=$1 out=$2 cap=$3 left
	left=$((INSTALL_BUDGET - SECONDS))
	[ "$left" -gt 0 ] || return 1
	[ "$left" -lt "$cap" ] && cap=$left
	curl -fsSL --connect-timeout 5 --max-time "$cap" --retry 1 --retry-max-time "$cap" \
		"${CURL_PROTO[@]}" -o "$out" "$url" </dev/null
}

# sha256_of prints FILE's sha256. The file goes in on stdin: GNU sha256sum
# prefixes the hash with a backslash when the file name holds one.
sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum <"$1" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 <"$1" | awk '{print $1}'
	else
		return 1
	fi
}

# fetch_from_origin BASE REF ASSET DIR downloads ASSET and checksums.txt from
# one origin and verifies one against the other. Both always come from the
# same origin, so one origin never vouches for another's bytes. Sets
# ENTIRE_PLUGIN_RESOLVED_REF to the release it downloaded.
#   0  verified archive at DIR/ASSET
#   1  this origin could not serve the release; try the next
#   2  the archive disagrees with its own checksums; stop (like install.sh,
#      a corrupt or hostile origin is not papered over by trying another)
fetch_from_origin() {
	local base=$1 ref=$2 asset=$3 dir=$4 expected actual
	rm -f "$dir/$asset" "$dir/checksums.txt"
	[ "$ref" = latest ] && ref=$(pin_latest "$base")
	ENTIRE_PLUGIN_RESOLVED_REF=$ref
	if ! fetch "$(release_url "$base" "$ref" checksums.txt)" "$dir/checksums.txt" 20; then
		log "cannot download checksums.txt from $base"
		return 1
	fi
	expected=$(awk -v n="$asset" '$2 == n || $2 == "*" n { print $1; exit }' "$dir/checksums.txt")
	case "$expected" in
	"" | *[!0-9a-fA-F]*)
		log "checksums.txt from $base does not list $asset"
		return 1
		;;
	esac
	if [ "${#expected}" -ne 64 ]; then
		log "checksums.txt from $base has a malformed entry for $asset"
		return 1
	fi
	if ! fetch "$(release_url "$base" "$ref" "$asset")" "$dir/$asset" 90; then
		log "cannot download $asset from $base"
		return 1
	fi
	actual=$(sha256_of "$dir/$asset") || return 2
	expected=$(printf '%s' "$expected" | tr 'A-F' 'a-f')
	if [ "$actual" != "$expected" ]; then
		log "checksum mismatch for $asset from $base"
		return 2
	fi
	return 0
}

# replace_file TMP DEST moves TMP onto DEST in one step. mv -f would move
# TMP into a directory standing at DEST (or one a link there leads to) and
# succeed, so a directory there fails instead, leaving TMP to the caller.
replace_file() {
	[ -d "$2" ] && return 1
	mv -f "$1" "$2"
}

# stage_binary SRC TMP copies SRC to TMP, a staging name beside its target,
# and makes it executable. Leaves nothing behind on failure.
stage_binary() {
	rm -f "$2"
	if cp "$1" "$2" && chmod 755 "$2"; then
		return 0
	fi
	rm -f "$2"
	return 1
}

# entire_is_directory DIR logs and succeeds when DIR/entire is a directory
# (or a link to one): nothing is installed there, since a move onto it
# would put the new binary inside it.
entire_is_directory() {
	[ -d "$1/entire" ] || return 1
	log "cannot install entire into $1: $1/entire is a directory"
}

# place_pair SRC DIR HELPER puts SRC/entire into DIR, and SRC/git-remote-entire
# too when HELPER is 1. Both are staged beside their targets before either
# moves, so a failed copy (a full disk) changes nothing. The helper moves
# first, so an installed entire implies both; when entire then fails to move,
# the previous helper is put back (or the new one removed when there was
# none), so DIR keeps the pair it had. Sets ENTIRE_PLUGIN_HELPER_STRANDED
# when even that fails.
place_pair() {
	local src=$1 dir=$2 helper=$3 tmp_entire tmp_helper="" backup=""
	# Refused before anything moves: DIR keeps the pair it had.
	entire_is_directory "$dir" && return 1
	tmp_entire="$dir/.entire.entire-plugin.$$"
	if ! stage_binary "$src/entire" "$tmp_entire"; then
		log "cannot stage entire in $dir"
		return 1
	fi
	if [ "$helper" = 1 ]; then
		tmp_helper="$dir/.git-remote-entire.entire-plugin.$$"
		if ! stage_binary "$src/git-remote-entire" "$tmp_helper"; then
			rm -f "$tmp_entire"
			log "cannot stage git-remote-entire in $dir"
			return 1
		fi
		# helper_is_ours only lets a regular file (or none) through, so a
		# hard link (or a copy) of it is a faithful backup.
		if [ -e "$dir/git-remote-entire" ]; then
			backup="$dir/.git-remote-entire.entire-plugin.old.$$"
			rm -f "$backup"
			if ! ln "$dir/git-remote-entire" "$backup" 2>/dev/null &&
				! cp -p "$dir/git-remote-entire" "$backup" 2>/dev/null; then
				rm -f "$tmp_entire" "$tmp_helper" "$backup"
				log "cannot back up $dir/git-remote-entire"
				return 1
			fi
		fi
		if ! replace_file "$tmp_helper" "$dir/git-remote-entire"; then
			rm -f "$tmp_entire" "$tmp_helper" "$backup"
			log "cannot move git-remote-entire into $dir"
			return 1
		fi
	fi
	if replace_file "$tmp_entire" "$dir/entire"; then
		[ -z "$backup" ] || rm -f "$backup"
		return 0
	fi
	rm -f "$tmp_entire"
	log "cannot move entire into $dir"
	[ "$helper" = 1 ] || return 1
	if [ -n "$backup" ]; then
		mv -f "$backup" "$dir/git-remote-entire" && return 1
		rm -f "$backup"
		log "cannot restore the previous git-remote-entire in $dir; it is now the new release's"
	else
		rm -f "$dir/git-remote-entire" && return 1
		log "cannot remove the new git-remote-entire from $dir"
	fi
	ENTIRE_PLUGIN_HELPER_STRANDED=1
	return 1
}

# own_stranded_helper DIR records in DIR's marker the sha256 of the
# git-remote-entire a failed place_pair left there (the new release's), so
# helper_is_ours still counts it as the plugin's and a later install
# replaces it. The marker's other lines, about the entire still there, stay.
own_stranded_helper() {
	local dir=$1 sha key value tmp="$1/.$MANAGED_MARKER.$$"
	sha=$(sha256_of "$dir/git-remote-entire") || return 1
	if {
		if [ -f "$dir/$MANAGED_MARKER" ]; then
			while IFS='=' read -r key value; do
				[ "$key" = helper_sha256 ] || printf '%s=%s\n' "$key" "$value"
			done <"$dir/$MANAGED_MARKER"
		fi
		printf 'helper_sha256=%s\n' "$sha"
	} >"$tmp" && replace_file "$tmp" "$dir/$MANAGED_MARKER"; then
		return 0
	fi
	rm -f "$tmp"
	return 1
}

# helper_is_ours DIR reports whether this plugin may replace
# DIR/git-remote-entire: there is none, or it is a regular file (not a link)
# in $CLAUDE_PLUGIN_DATA/bin, which only the plugin writes, or whose sha256
# the marker recorded when the plugin installed it. A helper something else
# put there (a standalone install the plugin found, or a replacement since)
# is never replaced.
helper_is_ours() {
	local dir=$1 helper="$1/git-remote-entire" recorded actual
	[ -e "$helper" ] || [ -L "$helper" ] || return 0
	[ -f "$helper" ] && [ ! -L "$helper" ] || return 1
	if [ -n "${CLAUDE_PLUGIN_DATA:-}" ] && [ "$dir" = "$CLAUDE_PLUGIN_DATA/bin" ]; then
		return 0
	fi
	recorded=$(marker_field "$dir" helper_sha256) || return 1
	actual=$(sha256_of "$helper") || return 1
	[ -n "$recorded" ] && [ "$recorded" = "$actual" ]
}

# pick_install_dir prints the directory to install a copy into. A relative
# ENTIRE_PLUGIN_INSTALL_DIR would depend on the session's directory (the copy,
# and the PATH entry for it, would be lost on the first cd), and
# hooks/binary.ts ignores it: the copy goes to the plugin data folder instead,
# never to the system directory the override was set to avoid.
pick_install_dir() {
	local dir
	if [ -n "${ENTIRE_PLUGIN_INSTALL_DIR:-}" ]; then
		if dir=$(posix_path "$ENTIRE_PLUGIN_INSTALL_DIR"); then
			printf '%s\n' "$dir"
		elif [ -n "${CLAUDE_PLUGIN_DATA:-}" ]; then
			printf '%s\n' "$CLAUDE_PLUGIN_DATA/bin"
		else
			return 1
		fi
	elif [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then
		# On every PATH, including later hook processes, so the repository's
		# own `entire enable` capture hooks find it too.
		printf '%s\n' /usr/local/bin
	elif [ -n "${CLAUDE_PLUGIN_DATA:-}" ]; then
		printf '%s\n' "$CLAUDE_PLUGIN_DATA/bin"
	else
		return 1
	fi
}

# marker_field DIR KEY prints KEY's value from the marker in DIR.
marker_field() {
	local file="$1/$MANAGED_MARKER" key value
	[ -f "$file" ] || return 1
	while IFS='=' read -r key value; do
		if [ "$key" = "$2" ]; then
			printf '%s\n' "$value"
			return 0
		fi
	done <"$file"
	return 1
}

marker_content() {
	[ -f "$1/$MANAGED_MARKER" ] && cat "$1/$MANAGED_MARKER" 2>/dev/null
	return 0
}

# write_marker DIR REF HELPER records that this plugin installed DIR/entire,
# for REF (as asked for) and ENTIRE_PLUGIN_RESOLVED_REF (as downloaded), and
# DIR/git-remote-entire when HELPER is 1: helper_sha256 is left empty for a
# helper the plugin kept, so it is never replaced later.
write_marker() {
	local dir=$1 ref=$2 sha helper_sha="" tmp="$1/.$MANAGED_MARKER.$$"
	if [ "$3" = 1 ]; then
		helper_sha=$(sha256_of "$dir/git-remote-entire") || helper_sha=""
	fi
	if sha=$(sha256_of "$dir/entire") &&
		printf 'requested=%s\nresolved=%s\ncapability=%s\nsha256=%s\nhelper_sha256=%s\n' \
			"$ref" "${ENTIRE_PLUGIN_RESOLVED_REF:-$ref}" "$ENTIRE_PLUGIN_CAPABILITY_TOKEN" "$sha" "$helper_sha" >"$tmp" &&
		replace_file "$tmp" "$dir/$MANAGED_MARKER"; then
		return 0
	fi
	rm -f "$tmp"
	log "cannot mark $dir/entire as installed by the plugin; it will not be updated"
	return 1
}

# is_managed reports whether BIN is a copy this plugin installed: the copy in
# $CLAUDE_PLUGIN_DATA/bin, which only the plugin writes, or one whose
# directory holds the plugin's marker with BIN's own sha256 (a binary
# something else put there since does not match). Anything else (Homebrew,
# the installer, a pinned or hand-built binary) is never replaced.
is_managed() {
	local bin=$1 recorded actual
	usable_file "$bin" || return 1
	if [ -n "${CLAUDE_PLUGIN_DATA:-}" ] && [ "$bin" = "$CLAUDE_PLUGIN_DATA/bin/entire" ]; then
		return 0
	fi
	recorded=$(marker_field "${bin%/*}" sha256) || return 1
	actual=$(sha256_of "$bin") || return 1
	[ -n "$recorded" ] && [ "$recorded" = "$actual" ]
}

# install_cli DIR [SEEN] installs entire and git-remote-entire into DIR and
# marks the copy. Without SEEN it does nothing when DIR already holds both
# (another session finished first). With SEEN, the marker content the
# caller based its update on, it replaces them unless the marker changed
# meanwhile (another session updated them first). Either way it replaces
# git-remote-entire only when helper_is_ours says so, and keeps it otherwise.
#   0 installed, 1 failed, 2 refused after a checksum mismatch
install_cli() {
	local dir=$1 asset ref base rc=1 x lock_dir name helper=1
	asset=$(detect_asset) || {
		log "no Entire release for $(uname -s 2>/dev/null)/$(uname -m 2>/dev/null)"
		return 1
	}
	if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
		log "neither sha256sum nor shasum is available; not installing unverified binaries"
		return 1
	fi
	mkdir -p "$dir" 2>/dev/null || {
		log "cannot create $dir"
		return 1
	}

	# Serialize concurrent sessions installing into the same place.
	if command -v flock >/dev/null 2>&1; then
		lock_dir=${CLAUDE_PLUGIN_DATA:-${TMPDIR:-/tmp}}
		if mkdir -p "$lock_dir" 2>/dev/null && exec 9>>"$lock_dir/entire-install.lock"; then
			flock -w 90 9 || log "install lock busy; continuing without it"
		fi
	fi
	if [ "$#" -lt 2 ]; then
		# usable_file, not -x: a directory passes -x.
		if usable_file "$dir/entire" && usable_file "$dir/git-remote-entire"; then
			return 0 # another session finished first
		fi
	elif [ "$(marker_content "$dir")" != "$2" ]; then
		return 0 # another session updated it first
	fi
	# Before any download: place_pair would refuse it anyway.
	entire_is_directory "$dir" && return 1

	ENTIRE_PLUGIN_TMP=$(mktemp -d "${TMPDIR:-/tmp}/entire-plugin.XXXXXX") || return 1
	ref=$(release_ref)
	while IFS= read -r base; do
		[ -n "$base" ] || continue
		fetch_from_origin "$base" "$ref" "$asset" "$ENTIRE_PLUGIN_TMP"
		rc=$?
		[ "$rc" = 1 ] && continue
		break
	done <<EOF
$(release_bases)
EOF
	[ "$rc" = 0 ] || return "$rc"

	x="$ENTIRE_PLUGIN_TMP/x"
	if ! mkdir "$x" || ! tar -xzf "$ENTIRE_PLUGIN_TMP/$asset" -C "$x" entire git-remote-entire; then
		log "cannot extract $asset"
		return 1
	fi
	for name in entire git-remote-entire; do
		if [ ! -f "$x/$name" ] || [ -L "$x/$name" ]; then
			log "$asset has no regular $name"
			return 1
		fi
	done
	if ! helper_is_ours "$dir"; then
		helper=0
		log "keeping $dir/git-remote-entire, which the plugin did not install; installing entire alone"
	fi
	if ! place_pair "$x" "$dir" "$helper"; then
		[ "$ENTIRE_PLUGIN_HELPER_STRANDED" = 1 ] && own_stranded_helper "$dir"
		return 1
	fi
	write_marker "$dir" "$ref" "$helper"
	return 0
}

# record_install_attempt notes when this plugin last tried to install or
# update its copy, which spaces out update checks.
record_install_attempt() {
	local now
	[ -n "${CLAUDE_PLUGIN_DATA:-}" ] || return 0
	now=$(date +%s 2>/dev/null) || return 0
	mkdir -p "$CLAUDE_PLUGIN_DATA" 2>/dev/null &&
		printf '%s\n' "$now" >"$CLAUDE_PLUGIN_DATA/cli-refresh-at" 2>/dev/null
	return 0
}

# install_age prints the seconds since the last install attempt: a large
# number when none is recorded. Fails without a plugin data folder or a
# clock, so nothing is updated on a schedule then.
install_age() {
	local now last=""
	[ -n "${CLAUDE_PLUGIN_DATA:-}" ] || return 1
	now=$(date +%s 2>/dev/null) || return 1
	case "$now" in "" | *[!0-9]*) return 1 ;; esac
	if [ -f "$CLAUDE_PLUGIN_DATA/cli-refresh-at" ]; then
		IFS= read -r last <"$CLAUDE_PLUGIN_DATA/cli-refresh-at" || :
	fi
	case "$last" in
	"" | *[!0-9]*) printf '%s\n' "$REFRESH_LATEST_SECONDS" ;;
	*) printf '%s\n' "$((now - last))" ;;
	esac
}

# refresh_reason MANAGED prints why the managed copy MANAGED is due for a
# reinstall, and fails when it is not. A copy of a pinned release that
# matches ENTIRE_PLUGIN_CLI_VERSION is never due: reinstalling it would
# fetch the same binary, so one too old for session capture stays (and the
# note says so).
refresh_reason() {
	local managed=$1 want requested age
	want=$(release_ref)
	requested=$(marker_field "${managed%/*}" requested) || requested=""
	if [ "$requested" != "$want" ]; then
		update_failed_recently "$want" && return 1
		printf 'it was installed for %s, and %s is wanted\n' "${requested:-an unrecorded release}" "$want"
		return 0
	fi
	[ "$want" = latest ] || return 1
	age=$(install_age) || return 1
	if [ "$age" -ge "$REFRESH_TOO_OLD_SECONDS" ] && ! has_capability "$managed"; then
		printf 'it is too old for session capture\n'
		return 0
	fi
	if [ "$age" -ge "$REFRESH_LATEST_SECONDS" ]; then
		printf 'the last check for a newer release is over 7 days old\n'
		return 0
	fi
	return 1
}

# update_failed_recently REF reports whether an update to REF failed less
# than REFRESH_RETRY_SECONDS ago (cli-refresh-failed, written by
# refresh_managed_copy): an origin that cannot serve REF is then not asked
# again on every session start.
update_failed_recently() {
	local now at="" ref=""
	[ -n "${CLAUDE_PLUGIN_DATA:-}" ] && [ -f "$CLAUDE_PLUGIN_DATA/cli-refresh-failed" ] || return 1
	now=$(date +%s 2>/dev/null) || return 1
	IFS=' ' read -r at ref <"$CLAUDE_PLUGIN_DATA/cli-refresh-failed" || [ -n "$at" ] || return 1
	case "$now$at" in "" | *[!0-9]*) return 1 ;; esac
	[ "$ref" = "$1" ] && [ "$((now - at))" -lt "$REFRESH_RETRY_SECONDS" ]
}

# managed_copy prints the managed copy to keep current: the binary found
# when it is one, else, when no candidate is capable, the copy in the
# install directory when it is one.
managed_copy() {
	local dir
	if is_managed "$ENTIRE_PLUGIN_BIN"; then
		printf '%s\n' "$ENTIRE_PLUGIN_BIN"
		return 0
	fi
	[ "$ENTIRE_PLUGIN_CAPABLE" = 1 ] && return 1
	dir=$(pick_install_dir) || return 1
	is_managed "$dir/entire" || return 1
	printf '%s\n' "$dir/entire"
}

# use_managed_copy BIN makes BIN, a copy this run installed or updated, the
# binary for this session and Claude's shell commands. The plugin keeps it
# current itself (see refresh_managed_copy), so the CLI's own updater is
# told to leave it alone.
use_managed_copy() {
	ENTIRE_PLUGIN_BIN=$1
	ENTIRE_PLUGIN_INSTALLED=$1
	ENTIRE_PLUGIN_CAPABLE=0
	has_capability "$1" && ENTIRE_PLUGIN_CAPABLE=1
	expose_managed_copy "$1"
}

# expose_managed_copy BIN gives Claude's shell commands BIN, a managed copy,
# through its own directory (path_dir_for_copy). That reaches them only when
# the directory goes first: a shared one goes last, and one already on PATH
# stays where it is, so another entire earlier on PATH would still win.
# Then BIN is linked first as well (expose_found), as any other binary the
# plugin finds is.
expose_managed_copy() {
	local bin=$1 dir=${1%/*} first=0
	if only_entire_in "$dir" && ! on_path "$dir"; then
		first=1
	fi
	path_dir_for_copy "$dir"
	env_export "export ENTIRE_NO_AUTO_UPDATE=1"
	[ "$first" = 0 ] || return 0
	command -v entire >/dev/null 2>&1 || return 0
	path_runs "$bin" && return 0
	expose_found "$bin" && return 0
	log "cannot put $bin on PATH for Claude's shell commands"
	ENTIRE_PLUGIN_OFF_PATH=1
}

# refresh_managed_copy reinstalls the managed copy when refresh_reason says
# it is due. A failed update keeps the old copy.
refresh_managed_copy() {
	local managed reason seen rc now
	install_allowed || return 0
	managed=$(managed_copy) || return 0
	reason=$(refresh_reason "$managed") || return 0
	log "updating the Entire CLI at $managed: $reason"
	seen=$(marker_content "${managed%/*}")
	install_cli "${managed%/*}" "$seen"
	rc=$?
	record_install_attempt
	if [ "$rc" = 0 ]; then
		[ -z "${CLAUDE_PLUGIN_DATA:-}" ] || rm -f "$CLAUDE_PLUGIN_DATA/cli-refresh-failed"
		ENTIRE_PLUGIN_STATUS=updated
		use_managed_copy "$managed"
	else
		if [ "$ENTIRE_PLUGIN_HELPER_STRANDED" = 1 ]; then
			log "update failed; keeping the existing copy at $managed, though git-remote-entire beside it is now the new release's"
		elif [ -e "${managed%/*}/git-remote-entire" ]; then
			log "update failed; keeping the existing copy at $managed and git-remote-entire beside it"
		else
			log "update failed; keeping the existing copy at $managed"
		fi
		if [ -n "${CLAUDE_PLUGIN_DATA:-}" ] && now=$(date +%s 2>/dev/null); then
			printf '%s %s\n' "$now" "$(release_ref)" >"$CLAUDE_PLUGIN_DATA/cli-refresh-failed" 2>/dev/null
		fi
	fi
}

# link_into SRC DIR NAME places a symlink to SRC at DIR/NAME, replacing
# what is there atomically. Fails where a directory stands at DIR/NAME, and
# where symlinks cannot be made, never
# falling back to a copy: a copy would go stale, and `entire enable
# --global` recognizes only a link (MSYS's ln -s copies by default, hence
# the -L check).
link_into() {
	local src=$1 dir=$2 name=$3 tmp
	# Already the same file (the link is there, or SRC is the link itself:
	# a pin recorded through this very directory): relinking it would make
	# it point to itself.
	[ "$src" -ef "$dir/$name" ] && return 0
	mkdir -p "$dir" 2>/dev/null || return 1
	# An earlier link whose target has since become a directory is removed
	# (DIR holds only the plugin's own links); a real directory is refused.
	if [ -L "$dir/$name" ] && [ -d "$dir/$name" ]; then
		rm -f "$dir/$name" 2>/dev/null || return 1
	fi
	tmp="$dir/.$name.entire-plugin.$$"
	rm -f "$tmp"
	if ln -s "$src" "$tmp" 2>/dev/null && [ -L "$tmp" ] && replace_file "$tmp" "$dir/$name"; then
		return 0
	fi
	rm -f "$tmp"
	return 1
}

# pinned_bin_marked DIR reports whether DIR holds the plugin's marker: a
# regular file, not a link, holding the token on one line and nothing after
# it. That is the rule cmd/entire/cli's hasClaudePluginLinkMarker applies;
# accepting more here would leave a marker the CLI refuses, so the CLI would
# pin the link while this script never repairs it.
pinned_bin_marked() {
	local marker="$1/$PINNED_BIN_MARKER" line="" rest=""
	[ -f "$marker" ] && [ ! -L "$marker" ] || return 1
	{
		IFS= read -r line || [ -n "$line" ] || return 1
		! IFS= read -r rest && [ -z "$rest" ] || return 1
	} <"$marker"
	[ "$line" = "$PINNED_BIN_MARKER_TOKEN" ]
}

# mark_pinned_bin DIR creates DIR when needed and writes the marker that
# tells `entire enable --global` the entire there is the plugin's link, so
# it pins what the link points to rather than the link. Anything else at
# the marker's name (a link, a stale file) is replaced; fails when the
# marker still is not right afterwards.
mark_pinned_bin() {
	local dir=$1 tmp
	pinned_bin_marked "$dir" && return 0
	mkdir -p "$dir" 2>/dev/null || return 1
	# rm -f cannot remove a directory at the marker's name, and mv would
	# move the new marker into it, leaving a stray file there every session.
	[ -d "$dir/$PINNED_BIN_MARKER" ] && [ ! -L "$dir/$PINNED_BIN_MARKER" ] && return 1
	tmp="$dir/$PINNED_BIN_MARKER.entire-plugin.$$"
	rm -f "$tmp"
	# mv onto a link to a directory would move the file into that directory.
	rm -f "$dir/$PINNED_BIN_MARKER" 2>/dev/null
	if printf '%s\n' "$PINNED_BIN_MARKER_TOKEN" >"$tmp" 2>/dev/null && mv -f "$tmp" "$dir/$PINNED_BIN_MARKER" 2>/dev/null; then
		pinned_bin_marked "$dir" && return 0
	fi
	rm -f "$tmp"
	return 1
}

# expose_found BIN puts BIN, the binary find_entire found, first on PATH
# for Claude's Bash tool commands, as `entire` whatever its own name. It
# links BIN (and git-remote-entire beside it, which `entire://` remotes
# need) into $CLAUDE_PLUGIN_DATA/pinned-bin, which holds nothing else but
# the marker (see mark_pinned_bin), and prepends that. Prepending BIN's own
# directory (often /opt/homebrew/bin or ~/.local/bin) would put every other
# tool there ahead of the user's version managers. A link rather than a
# copy, so an upgrade of BIN reaches it; the links are renewed every
# session. The marker comes first: without it, global enable run from a
# Bash tool command would pin the link itself. Fails, exporting nothing,
# without a plugin data folder or env file, for a relative BIN, when the
# marker cannot be written, or when no symlink can be made.
expose_found() {
	local bin=$1 dir
	[ -n "${CLAUDE_PLUGIN_DATA:-}" ] && [ -n "${CLAUDE_ENV_FILE:-}" ] || return 1
	case "$bin" in
	/*) ;;
	*) return 1 ;;
	esac
	dir="$CLAUDE_PLUGIN_DATA/pinned-bin"
	mark_pinned_bin "$dir" && link_into "$bin" "$dir" entire || return 1
	# A helper linked for an earlier session's binary must not stay beside
	# this one.
	if ! usable_file "${bin%/*}/git-remote-entire" ||
		! link_into "${bin%/*}/git-remote-entire" "$dir" git-remote-entire; then
		rm -f "$dir/git-remote-entire" 2>/dev/null
	fi
	export_path_dir "$dir"
}

# path_runs BIN reports whether `entire` on PATH is BIN itself (the same
# file, through any link), so Claude's shell commands already run it.
path_runs() {
	local found
	found=$(command -v entire 2>/dev/null) || return 1
	[ "$found" -ef "$1" ]
}

# export_found_cli gives Claude's shell commands the binary find_entire
# found: a managed copy through expose_managed_copy, anything else that
# `entire` on PATH does not already run through expose_found. When that
# fails, the note names the binary's path.
export_found_cli() {
	local bin=$ENTIRE_PLUGIN_BIN
	[ -n "$bin" ] || return 0
	if is_managed "$bin"; then
		expose_managed_copy "$bin"
	elif ! path_runs "$bin" && ! expose_found "$bin"; then
		log "cannot put $bin on PATH for Claude's shell commands"
		ENTIRE_PLUGIN_OFF_PATH=1
	fi
}

# resolve_cli finds the CLI, installs it when it is missing and installing
# is allowed, and keeps a managed copy current.
resolve_cli() {
	local dir rc
	ENTIRE_PLUGIN_STATUS=found
	if find_entire; then
		refresh_managed_copy
		[ "$ENTIRE_PLUGIN_STATUS" = updated ] || export_found_cli
		return 0
	fi
	ENTIRE_PLUGIN_STATUS=missing
	install_allowed || return 0
	ENTIRE_PLUGIN_STATUS=install_failed
	if ! dir=$(pick_install_dir); then
		log "no writable install directory"
		return 0
	fi
	install_cli "$dir"
	rc=$?
	record_install_attempt
	case "$rc" in
	0)
		ENTIRE_PLUGIN_STATUS=installed
		ENTIRE_PLUGIN_FRESH=1
		use_managed_copy "$dir/entire"
		;;
	2) ENTIRE_PLUGIN_STATUS=checksum_mismatch ;;
	esac
}

# select_file_token_store makes the CLI store logins in a file. The cloud VM
# has no keyring, and the CLI only fails its keyring write after the user has
# approved the device code, which wastes the login. Never rewrites an
# existing config.json.
select_file_token_store() {
	local dir home cfg
	if [ -n "${ENTIRE_CONFIG_DIR:-}" ]; then
		case "$ENTIRE_CONFIG_DIR" in
		/*) dir=$ENTIRE_CONFIG_DIR ;;
		*)
			env_export "export ENTIRE_TOKEN_STORE=file"
			return 0
			;;
		esac
	else
		home=$(user_home)
		if [ -z "$home" ]; then
			env_export "export ENTIRE_TOKEN_STORE=file"
			return 0
		fi
		dir="$home/.config/entire"
	fi
	cfg="$dir/config.json"
	if [ -e "$cfg" ] || [ -L "$cfg" ]; then
		grep -q token_store "$cfg" 2>/dev/null || env_export "export ENTIRE_TOKEN_STORE=file"
		return 0
	fi
	if (umask 077 && mkdir -p "$dir" && set -C && printf '{"token_store":"file"}\n' >"$cfg") 2>/dev/null; then
		return 0
	fi
	env_export "export ENTIRE_TOKEN_STORE=file"
}

# entire_reachable probes Entire once. Any HTTP answer counts as reachable;
# a proxy refusal (CONNECT 403) or connection failure does not.
entire_reachable() {
	local url=${ENTIRE_PLUGIN_NETCHECK_URL-https://auth.entire.io/}
	[ -n "$url" ] || return 0
	curl -sS -o /dev/null --connect-timeout 4 --max-time 4 "$url" </dev/null 2>/dev/null
}

# capture_session_start NOTE hands this SessionStart to capture.sh, with
# NOTE as this script's context, and prints the CLI's hook result when the
# CLI printed one. Fails, printing nothing, when the CLI printed nothing (it
# did not capture, or this is a repeat SessionStart of the session) or
# something unusable: this script then prints its own.
capture_session_start() {
	local note=$1 work=$ENTIRE_PLUGIN_WORK script_dir=$ENTIRE_PLUGIN_SCRIPT_DIR out nl='
'
	[ -n "$ENTIRE_PLUGIN_BIN" ] && [ -n "$work" ] && [ -n "${CLAUDE_PLUGIN_DATA:-}" ] || return 1
	[ -f "$script_dir/capture.sh" ] || return 1
	printf '%s\n' "$note" >"$work/context" || return 1
	# capture.sh finds the binary itself, in find_entire's order, and is told
	# about a copy this run installed or updated, which may be off PATH
	# (ENTIRE_PLUGIN_INSTALL_DIR). The hook input is still unread on stdin,
	# which capture.sh passes to the CLI. fd 3 is closed so nothing below it
	# can reach the real stdout.
	out=$(ENTIRE_PLUGIN_FRESH_INSTALL=$ENTIRE_PLUGIN_FRESH ENTIRE_PLUGIN_SESSION_CONTEXT_FILE="$work/context" \
		ENTIRE_PLUGIN_INSTALLED_BINARY="$ENTIRE_PLUGIN_INSTALLED" \
		sh "$script_dir/capture.sh" session-start 3>&-) || true
	case "$out" in
	"" | "{}") return 1 ;;
	*"$nl"*)
		log "ignoring capture output that is not one line"
		return 1
		;;
	"{"*"}") ;;
	*)
		log "ignoring capture output that is not a JSON object"
		return 1
		;;
	esac
	case "$out" in
	*'"hookSpecificOutput"'*) ;;
	*)
		# A result without model context (only a systemMessage): add this
		# script's, so Claude still learns how to use the CLI.
		out="${out%\}},\"hookSpecificOutput\":{\"hookEventName\":\"SessionStart\",\"additionalContext\":\"$(json_escape "$note")\"}}"
		;;
	esac
	ENTIRE_PLUGIN_EMITTED=1
	printf '%s\n' "$out" >&3
}

# session_note prints this script's context for Claude.
session_note() {
	local bin=$ENTIRE_PLUGIN_BIN note
	local remote_hint="\`entire://\` remotes need \`git-remote-entire\` on PATH."
	local install_hint="Install it with \`curl -fsSL https://entire.com/install.sh | bash\` or \`brew install --cask entireio/tap/entire\` (docs: $INSTALL_DOCS)."
	local upgrade_hint="Upgrade it with \`brew upgrade --cask entireio/tap/entire\` if Homebrew installed it, otherwise with \`curl -fsSL https://entire.com/install.sh | bash\` (docs: $INSTALL_DOCS)."
	local too_old="it does not answer \`entire hooks claude-code plugin-capabilities\`, so this plugin cannot capture sessions with it"
	local failed_hint=$install_hint retry_hint=$install_hint
	if is_cloud; then
		# entire.com is usually blocked here, so its install script is no help.
		failed_hint="This plugin downloads it from install.entire.com or github.com at session start: allow one of them in the environment's network settings, then start a new session (docs: $INSTALL_DOCS)."
		retry_hint="A new session tries the download again (docs: $INSTALL_DOCS)."
	fi
	case "$ENTIRE_PLUGIN_STATUS" in
	installed) note="The Entire CLI (\`entire\`) was installed for this session at $bin." ;;
	updated) note="The Entire CLI (\`entire\`) was updated for this session at $bin." ;;
	missing) note="The Entire CLI (\`entire\`) is not installed. $install_hint" ;;
	checksum_mismatch) note="The Entire CLI is not installed: automatic install failed because the download did not match its published checksum, so nothing was installed. $retry_hint" ;;
	install_failed) note="The Entire CLI is not installed: automatic install failed. $failed_hint" ;;
	*)
		if [ "$ENTIRE_PLUGIN_CAPABLE" = 1 ]; then
			note="The Entire CLI (\`entire\`) is available."
		else
			note="The Entire CLI (\`entire\`) at $bin is too old for this plugin's session capture: $too_old. $upgrade_hint"
		fi
		;;
	esac
	case "$ENTIRE_PLUGIN_STATUS" in
	installed | updated)
		if [ "$ENTIRE_PLUGIN_CAPABLE" != 1 ]; then
			note="$note That release is too old for this plugin's session capture: $too_old. Set ENTIRE_PLUGIN_CLI_VERSION to a newer release, or leave it unset for the latest."
		fi
		;;
	esac
	if [ "$ENTIRE_PLUGIN_OFF_PATH" = 1 ]; then
		note="$note It is \`$bin\`, which your shell commands do not find as \`entire\`: run that path wherever this note says \`entire\`."
		# Its git-remote-entire is not on PATH either, and its directory is
		# never put there (see expose_found): name it for the commands that
		# need it.
		if usable_file "${bin%/*}/git-remote-entire"; then
			remote_hint="\`entire://\` remotes need \`git-remote-entire\` on PATH. The one beside that binary is in \`${bin%/*}\`: start commands that use such remotes (\`entire repo clone\` included) with \`PATH=\"${bin%/*}:\$PATH\"\`."
		fi
	fi

	note="$note
Before using it, run \`entire agent-help\`, then \`entire agent-help <command>\` for that command's exact current flags. Never guess commands or flags.
Entire also hosts git repositories: create one with \`entire repo create\`, clone one with \`entire repo clone\`. $remote_hint Details are in the entire:entire-cli skill.
The user logs in with \`/entire login\` (or \`/entire:login\`)."

	if is_cloud && [ -n "$bin" ] && ! entire_reachable; then
		note="$note
Network: this cloud environment cannot reach Entire. Login and every Entire API or \`entire://\` remote command will fail until the user adds entire.io, *.entire.io, entire.com and *.entire.com to the environment's allowed domains (or picks Full network access)."
		case "$ENTIRE_PLUGIN_STATUS" in
		installed | updated) note="$note Downloading the CLI itself still worked." ;;
		esac
	fi
	printf '%s\n' "$note"
}

main() {
	local note

	# Only for the context file the CLI reads; the hook input stays on stdin.
	ENTIRE_PLUGIN_WORK=$(mktemp -d "${TMPDIR:-/tmp}/entire-plugin-start.XXXXXX") || ENTIRE_PLUGIN_WORK=""

	resolve_cli

	if is_cloud; then
		select_file_token_store
	fi

	note=$(session_note)
	capture_session_start "$note" || emit "$note"
}

main "$@"
