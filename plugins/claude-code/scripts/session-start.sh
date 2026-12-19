#!/usr/bin/env bash
# SessionStart hook for the Entire Claude Code plugin.
#
# Finds the Entire CLI, installs it in Claude Code cloud sessions when it is
# missing, selects the file token store there (the cloud VM has no OS
# keyring), and tells Claude how to use the CLI.
#
# Contract: always exits 0 and writes exactly one JSON object to stdout. Any
# other stdout text would become session context, so everything else goes to
# stderr. This hook never captures sessions; capture belongs to the hooks
# `entire enable` writes into the repository's settings.
#
# Must run on bash 3.2 (macOS) and bash 5, with no jq or python.
#
# Environment (beyond what Claude Code sets):
#   ENTIRE_PLUGIN_AUTO_INSTALL=1     install even outside the cloud
#   ENTIRE_PLUGIN_CLI_VERSION=X.Y.Z  pin a release instead of the latest
#   ENTIRE_PLUGIN_INSTALL_DIR=DIR    install here instead of the default
#   ENTIRE_PLUGIN_RELEASE_BASES      space-separated release origins; each
#                                    serves <base>/latest/<asset> and
#                                    <base>/v<version>/<asset>, except a
#                                    https://github.com/<o>/<r>/releases base,
#                                    which uses GitHub's own layout
#   ENTIRE_PLUGIN_NETCHECK_URL       URL probed for Entire reachability in the
#                                    cloud; empty skips the probe

# Everything but the final JSON goes to stderr; fd 3 keeps the real stdout.
exec 3>&1 1>&2

ENTIRE_PLUGIN_TMP=""
ENTIRE_PLUGIN_EMITTED=0

DEFAULT_RELEASE_BASES="https://install.entire.com https://github.com/entireio/cli/releases"
INSTALL_DOCS="https://docs.entire.io/cli/installation"
# Total seconds allowed for downloads, across every origin, counted from the
# start of this hook (an install-lock wait spends it too). SECONDS is reset
# because bash imports an exported SECONDS as its starting value.
INSTALL_BUDGET=120
SECONDS=0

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
	# An unexpected exit still owes Claude Code a valid hook result.
	emit "Entire plugin: the SessionStart hook stopped early. Run \`entire agent-help\` before using the Entire CLI."
	exit 0
}
trap on_exit EXIT

is_cloud() {
	[ "${CLAUDE_CODE_REMOTE:-}" = true ]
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

# export_path_dir makes DIR visible to Bash tool commands when it is not
# already on PATH.
export_path_dir() {
	local dir=$1
	on_path "$dir" && return 0
	# shellcheck disable=SC2016 # $PATH must expand when the env file is sourced
	env_export "$(printf 'export PATH=%q:"$PATH"' "$dir")"
}

# find_entire prints the path of a usable entire binary, if any.
find_entire() {
	local found
	found=$(command -v entire 2>/dev/null) || found=""
	if [ -n "$found" ] && [ -f "$found" ] && [ -x "$found" ]; then
		printf '%s\n' "$found"
		return 0
	fi
	if [ -n "${CLAUDE_PLUGIN_DATA:-}" ] && [ -f "$CLAUDE_PLUGIN_DATA/bin/entire" ] &&
		[ -x "$CLAUDE_PLUGIN_DATA/bin/entire" ]; then
		printf '%s\n' "$CLAUDE_PLUGIN_DATA/bin/entire"
		return 0
	fi
	return 1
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
	target=$(curl -sS -o /dev/null --connect-timeout 5 --max-time 10 -w '%{redirect_url}' \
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
		--proto-redir =https -o "$out" "$url" </dev/null
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1}'
	else
		return 1
	fi
}

# fetch_from_origin BASE REF ASSET DIR downloads ASSET and checksums.txt from
# one origin and verifies one against the other. Both always come from the
# same origin, so one origin never vouches for another's bytes.
#   0  verified archive at DIR/ASSET
#   1  this origin could not serve the release; try the next
#   2  the archive disagrees with its own checksums; stop (like install.sh,
#      a corrupt or hostile origin is not papered over by trying another)
fetch_from_origin() {
	local base=$1 ref=$2 asset=$3 dir=$4 expected actual
	rm -f "$dir/$asset" "$dir/checksums.txt"
	[ "$ref" = latest ] && ref=$(pin_latest "$base")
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

# install_binary SRC DIR NAME places SRC at DIR/NAME atomically.
install_binary() {
	local src=$1 dir=$2 name=$3 tmp
	tmp="$dir/.$name.entire-plugin.$$"
	if cp "$src" "$tmp" && chmod 755 "$tmp" && mv -f "$tmp" "$dir/$name"; then
		return 0
	fi
	rm -f "$tmp"
	return 1
}

pick_install_dir() {
	if [ -n "${ENTIRE_PLUGIN_INSTALL_DIR:-}" ]; then
		printf '%s\n' "$ENTIRE_PLUGIN_INSTALL_DIR"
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

# install_cli DIR installs entire and git-remote-entire into DIR.
#   0 installed, 1 failed, 2 refused after a checksum mismatch
install_cli() {
	local dir=$1 asset ref base rc=1 x lock_dir name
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
	if [ -x "$dir/entire" ] && [ -x "$dir/git-remote-entire" ]; then
		return 0 # another session finished first
	fi

	ENTIRE_PLUGIN_TMP=$(mktemp -d "${TMPDIR:-/tmp}/entire-plugin.XXXXXX") || return 1
	ref=$(release_ref)
	# Split the origin list on spaces only; a base is never a glob.
	set -f
	for base in ${ENTIRE_PLUGIN_RELEASE_BASES:-$DEFAULT_RELEASE_BASES}; do
		fetch_from_origin "$base" "$ref" "$asset" "$ENTIRE_PLUGIN_TMP"
		rc=$?
		[ "$rc" = 1 ] && continue
		break
	done
	set +f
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
	# git-remote-entire first: an installed entire then implies both.
	if ! install_binary "$x/git-remote-entire" "$dir" git-remote-entire ||
		! install_binary "$x/entire" "$dir" entire; then
		log "cannot install into $dir"
		return 1
	fi
	return 0
}

# user_home mirrors the CLI's userdirs.Home: root (or a process without HOME)
# uses the passwd entry, everyone else uses $HOME.
user_home() {
	local uid home=""
	uid=$(id -u 2>/dev/null) || uid=""
	if [ "$uid" = 0 ] || [ -z "${HOME:-}" ]; then
		if command -v getent >/dev/null 2>&1; then
			home=$(getent passwd "$uid" 2>/dev/null | cut -d: -f6)
		fi
	fi
	[ -n "$home" ] || home=${HOME:-}
	printf '%s\n' "$home"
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

main() {
	local bin status="" dir rc note=""

	# Drain the hook input without blocking a hand-run invocation.
	if [ ! -t 0 ]; then
		cat >/dev/null 2>&1
	fi

	bin=$(find_entire) || bin=""
	if [ -z "$bin" ]; then
		status=missing
		if is_cloud || [ "${ENTIRE_PLUGIN_AUTO_INSTALL:-}" = 1 ]; then
			status=install_failed
			if dir=$(pick_install_dir); then
				install_cli "$dir"
				rc=$?
				if [ "$rc" = 0 ]; then
					status=installed
					bin="$dir/entire"
					export_path_dir "$dir"
					# The plugin owns this copy and reinstalls it; the CLI must
					# not replace it behind the plugin's back.
					env_export "export ENTIRE_NO_AUTO_UPDATE=1"
				elif [ "$rc" = 2 ]; then
					status=checksum_mismatch
				fi
			else
				log "no writable install directory"
			fi
		fi
	elif [ -n "${CLAUDE_PLUGIN_DATA:-}" ] && [ "$bin" = "$CLAUDE_PLUGIN_DATA/bin/entire" ]; then
		export_path_dir "$CLAUDE_PLUGIN_DATA/bin"
		env_export "export ENTIRE_NO_AUTO_UPDATE=1"
	fi

	if is_cloud; then
		select_file_token_store
	fi

	local install_hint="Install it with \`curl -fsSL https://entire.com/install.sh | bash\` or \`brew install --cask entireio/tap/entire\` (docs: $INSTALL_DOCS)."
	local failed_hint=$install_hint retry_hint=$install_hint
	if is_cloud; then
		# entire.com is usually blocked here, so its install script is no help.
		failed_hint="This plugin downloads it from install.entire.com or github.com at session start: allow one of them in the environment's network settings, then start a new session (docs: $INSTALL_DOCS)."
		retry_hint="A new session tries the download again (docs: $INSTALL_DOCS)."
	fi
	case "$status" in
	installed) note="The Entire CLI (\`entire\`) was installed for this session at $bin." ;;
	missing) note="The Entire CLI (\`entire\`) is not installed. $install_hint" ;;
	checksum_mismatch) note="The Entire CLI is not installed: automatic install failed because the download did not match its published checksum, so nothing was installed. $retry_hint" ;;
	install_failed) note="The Entire CLI is not installed: automatic install failed. $failed_hint" ;;
	*) note="The Entire CLI (\`entire\`) is available." ;;
	esac

	note="$note
Before using it, run \`entire agent-help\`, then \`entire agent-help <command>\` for that command's exact current flags. Never guess commands or flags.
Entire also hosts git repositories: create one with \`entire repo create\`, clone one with \`entire repo clone\`. \`entire://\` remotes need \`git-remote-entire\` on PATH. Details are in the entire:using-entire skill.
The user logs in with \`/entire login\` (or \`/entire:login\`)."

	if is_cloud && [ -n "$bin" ] && ! entire_reachable; then
		note="$note
Network: this cloud environment cannot reach Entire. Login and every Entire API or \`entire://\` remote command will fail until the user adds entire.io, *.entire.io, entire.com and *.entire.com to the environment's allowed domains (or picks Full network access)."
		if [ "$status" = installed ]; then
			note="$note Downloading the CLI itself still worked."
		fi
	fi

	emit "$note"
}

main "$@"
