#!/bin/sh
# Shell shared by the Entire Claude Code plugin's hook scripts: capture.sh
# (POSIX sh) and session-start.sh (bash) both source this file from their
# own directory. It defines functions and runs nothing, so sourcing it has
# no effect of its own.
#
# POSIX sh, no jq or python. There is no `local` in POSIX sh, so every
# variable these functions set starts with lib_: under bash's dynamic
# scoping a plain name would overwrite a caller's local of the same name.
#
# The module's TypeScript (hooks/shared.ts, hooks/binary.ts) cannot source
# this and keeps its own copy of the home, config directory and pin rules;
# a change here needs the same change there.

# usable_file reports whether FILE is a regular file this user can execute.
usable_file() {
	[ -n "$1" ] && [ -f "$1" ] && [ -x "$1" ]
}

# command_path prints the first usable NAME in an absolute PATH directory,
# skipping relative entries (`.`, empty, `bin`) the way the CLI's PATH scan
# does (execx.PathScanDirs). `command -v` would answer for those too, with a
# file in the session's directory: a repository's own `entire`, which the
# scripts must never run.
command_path() {
	lib_rest=${PATH:-}:
	while [ -n "$lib_rest" ]; do
		lib_dir=${lib_rest%%:*}
		lib_rest=${lib_rest#*:}
		case $lib_dir in
		/*)
			if usable_file "$lib_dir/$1"; then
				printf '%s\n' "$lib_dir/$1"
				return 0
			fi
			;;
		esac
	done
	return 1
}

# user_home prints the home the CLI uses, as its userdirs.Home resolves it:
# passwd's entry for root or for a process without HOME, HOME otherwise.
# Containers often run as root with HOME pointing elsewhere, and a config
# directory under that HOME is one the CLI never reads.
user_home() {
	lib_home=""
	lib_uid=$(id -u 2>/dev/null) || lib_uid=""
	if [ -n "$lib_uid" ] && { [ "$lib_uid" = 0 ] || [ -z "${HOME:-}" ]; } &&
		command -v getent >/dev/null 2>&1; then
		lib_home=$(getent passwd "$lib_uid" 2>/dev/null | cut -d: -f6) || lib_home=""
	fi
	[ -n "$lib_home" ] || lib_home=${HOME:-}
	printf '%s\n' "$lib_home"
}

# posix_path prints an absolute path in the form this shell opens: as is
# when it starts with /, and a Windows drive path (C:\x or C:/x) as Git
# Bash's /c/x, through cygpath when it is there. Fails for anything else.
posix_path() {
	case $1 in
	/*)
		printf '%s\n' "$1"
		return 0
		;;
	[A-Za-z]:[\\/]*) ;;
	*) return 1 ;;
	esac
	if lib_converted=$(cygpath -u "$1" 2>/dev/null); then
		case $lib_converted in
		/*)
			printf '%s\n' "$lib_converted"
			return 0
			;;
		esac
	fi
	lib_drive=$(printf '%s\n' "$1" | cut -c1 | tr '[:upper:]' '[:lower:]') || return 1
	lib_rest=$(printf '%s\n' "${1#??}" | tr "\\\\" /) || return 1
	printf '/%s%s\n' "$lib_drive" "$lib_rest"
}

# entire_config_dir prints Entire's config directory, as the CLI resolves it:
# ENTIRE_CONFIG_DIR, else <home>/.config/entire.
entire_config_dir() {
	if [ -n "${ENTIRE_CONFIG_DIR:-}" ]; then
		posix_path "$ENTIRE_CONFIG_DIR"
		return
	fi
	lib_home=$(user_home)
	[ -n "$lib_home" ] || return 1
	posix_path "$lib_home/.config/entire"
}

# pinned_entire prints the binary `entire enable --global` pinned for its
# user-level hooks when it is usable: the first line of
# user-hooks-binary.path (the raw absolute path), else the compact JSON
# record, {"path":"<absolute path>"} with no escapes. The line counts only
# beside a JSON record that is not newer than it: the CLI writes the JSON
# first and the line after it, while an older CLI rewrites or removes only
# the JSON, which leaves the line stale. A record that is a link is
# ignored, as the CLI ignores it.
pinned_entire() {
	lib_dir=$(entire_config_dir) || return 1
	lib_record="$lib_dir/user-hooks-binary.json"
	lib_line_file="$lib_dir/user-hooks-binary.path"
	[ -f "$lib_record" ] && [ ! -L "$lib_record" ] || return 1
	lib_line=""
	if [ -f "$lib_line_file" ] && [ ! -L "$lib_line_file" ] &&
		[ ! "$lib_record" -nt "$lib_line_file" ] &&
		{ IFS= read -r lib_line <"$lib_line_file" || [ -n "$lib_line" ]; }; then
		lib_line=${lib_line%"$(printf '\r')"}
		if lib_pinned=$(posix_path "$lib_line") && usable_file "$lib_pinned"; then
			printf '%s\n' "$lib_pinned"
			return 0
		fi
	fi
	lib_line=""
	IFS= read -r lib_line <"$lib_record" || [ -n "$lib_line" ] || return 1
	case $lib_line in
	'{"path":"/'*'"}') ;;
	*) return 1 ;;
	esac
	lib_pinned=${lib_line#'{"path":"'}
	lib_pinned=${lib_pinned%'"}'}
	case $lib_pinned in
	*\\* | *\"*) return 1 ;;
	esac
	usable_file "$lib_pinned" || return 1
	printf '%s\n' "$lib_pinned"
}
