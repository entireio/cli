#!/bin/sh
# Run the given Go packages with race detection, splitting the packages in
# $sharded over several processes each.
#
# Most tests in those packages change the working directory or environment, so
# they cannot run in parallel within one process, and one process can run close
# to Go's 10-minute package timeout on a busy machine. Each shard is an ordinary
# `go test -run`, so test result caching still works.
#
# usage: scripts/test-race.sh <package>...
#   GO_TEST_SHARDS    processes per split package (default 4)
#   GO_TEST_PART      run only part of the work, to spread it over CI jobs: `k/n`
#                     for every n-th shard of the split packages, `transcript` for
#                     that package, or `rest` for all others
#   GO_TEST_PARALLEL  -parallel for every process (default: Go's)
set -eu

# Base names must differ: they name the jobs.
sharded="
github.com/entireio/cli/cmd/entire/cli
github.com/entireio/cli/cmd/entire/cli/strategy
"
# CPU-bound, so in CI it gets a part to itself.
transcript="github.com/entireio/cli/transcript"
shards="${GO_TEST_SHARDS:-4}"

case "$shards" in
  '' | *[!0-9]* | 0*)
    echo "error: GO_TEST_SHARDS must be a positive integer" >&2
    exit 1
    ;;
esac
part="${GO_TEST_PART:-}"
part_index=0
part_count=1
case "$part" in
  '' | rest | transcript) ;;
  [1-9]/[1-9])
    part_index=$((${part%/*} - 1))
    part_count="${part#*/}"
    if [ "$part_index" -ge "$part_count" ] || [ "$part_count" -gt "$shards" ]; then
      echo "error: GO_TEST_PART=$part needs k <= n <= $shards shards" >&2
      exit 1
    fi
    ;;
  *)
    echo "error: GO_TEST_PART must be k/n, \`transcript\` or \`rest\`, not $part" >&2
    exit 1
    ;;
esac
if [ "$#" -eq 0 ]; then
  echo "usage: $0 <package>..." >&2
  exit 1
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

go list -tags=integration "$@" >"$tmp/packages"
case "$part" in
  transcript) grep -xF "$transcript" "$tmp/packages" >"$tmp/rest" || true ;;
  rest) grep -vxF "$transcript" "$tmp/packages" >"$tmp/rest" || true ;;
  *) cp "$tmp/packages" "$tmp/rest" ;;
esac
: >"$tmp/jobs"

for pkg in $sharded; do
  grep -qxF "$pkg" "$tmp/rest" || continue
  grep -vxF "$pkg" "$tmp/rest" >"$tmp/rest.next" || true
  mv "$tmp/rest.next" "$tmp/rest"
  [ "$part" != rest ] || continue

  name="${pkg##*/}"
  # Listing with the shards' build flags also compiles the package once, before
  # the shards all need it. -run selects fuzz seeds and examples too.
  go test -tags=integration -race -list '^(Test|Fuzz|Example)' "$pkg" >"$tmp/list"
  grep -E '^(Test|Fuzz|Example)' "$tmp/list" >"$tmp/$name.all" || true
  if [ ! -s "$tmp/$name.all" ]; then
    echo "error: found no tests in $pkg" >&2
    exit 1
  fi

  # Round-robin, so every test lands in exactly one shard.
  shard=1
  while [ "$shard" -le "$shards" ]; do
    awk -v s="$shard" -v n="$shards" '(NR - 1) % n == s - 1' "$tmp/$name.all" >"$tmp/$name.$shard.tests"
    if [ -s "$tmp/$name.$shard.tests" ] && [ $(((shard - 1) % part_count)) -eq "$part_index" ]; then
      echo "$name.$shard" >>"$tmp/jobs"
      echo "$pkg" >"$tmp/$name.$shard.pkg"
    fi
    shard=$((shard + 1))
  done
  cat "$tmp/$name".*.tests | sort >"$tmp/assigned"
  if ! sort "$tmp/$name.all" | cmp -s - "$tmp/assigned"; then
    echo "error: the shards do not cover every test in $pkg exactly once" >&2
    exit 1
  fi
done

case "$part" in
  '' | rest | transcript)
    if [ -s "$tmp/rest" ]; then
      echo rest >>"$tmp/jobs"
    fi
    ;;
esac
if [ ! -s "$tmp/jobs" ]; then
  echo "error: nothing to run" >&2
  exit 1
fi

cat >"$tmp/run" <<'EOF'
set -eu
tmp="$1" job="$2" shards="$3"
set -- -tags=integration -race -timeout=20m
if [ -n "${GO_TEST_PARALLEL:-}" ]; then
  set -- "$@" "-parallel=$GO_TEST_PARALLEL"
fi
if [ "$job" = rest ]; then
  # Newline-separated package output from go list is safe to expand here.
  # shellcheck disable=SC2046
  exec go test "$@" $(cat "$tmp/rest")
fi
pkg="$(cat "$tmp/$job.pkg")"
if [ "$shards" -gt 1 ]; then
  run="^($(paste -sd'|' - <"$tmp/$job.tests"))\$"
  # Linux rejects a single argument over 128 KiB.
  if [ "${#run}" -ge 131072 ]; then
    echo "error: shard $job has too many test names for one -run argument; raise GO_TEST_SHARDS (now $shards)" >&2
    exit 1
  fi
  set -- "$@" -run "$run"
fi
# Print each shard's output in one piece once it is done.
status=0
echo "== shard $job: $(wc -l <"$tmp/$job.tests" | tr -d ' ') tests" >"$tmp/$job.log"
go test "$@" "$pkg" >>"$tmp/$job.log" 2>&1 || status=$?
cat "$tmp/$job.log"
exit "$status"
EOF

# xargs rather than `&`: a background job in sh ignores SIGINT, its children
# inherit that, and the tests that interrupt themselves then fail.
xargs -P "$(wc -l <"$tmp/jobs" | tr -d ' ')" -I '{}' sh "$tmp/run" "$tmp" '{}' "$shards" <"$tmp/jobs"
