#!/bin/bash
#
# Sends one PostHog event per asset of every stable GitHub release, carrying
# the asset's cumulative download_count. GitHub keeps only running totals, so
# a daily snapshot is what turns them into downloads per day: in PostHog,
# subtract the previous snapshot of the same tag and asset.
#
# These are the Homebrew, Scoop-bucket and other GitHub-served downloads. The
# install.entire.com downloads reach PostHog separately, through the
# cloudflarecustom_release_origin_daily warehouse table.
#
# Usage:
#   scripts/publish-release-downloads.sh             fetch with gh, send to PostHog
#   scripts/publish-release-downloads.sh --dry-run   print the events instead
#
# Environment:
#   GITHUB_REPOSITORY   owner/repo to read (default entireio/cli)
#   GH_TOKEN            token for gh
#   POSTHOG_API_KEY     project key; required unless --dry-run
#   POSTHOG_ENDPOINT    ingestion host (default https://eu.i.posthog.com)
#   RELEASES_JSON       read releases from this file instead of the API (tests)
#   SNAPSHOT_TIME       event timestamp, ISO 8601 (default now; tests)

set -euo pipefail

dry_run=false
case "${1:-}" in
    --dry-run) dry_run=true ;;
    "") ;;
    *) echo "usage: $0 [--dry-run]" >&2; exit 2 ;;
esac

repo="${GITHUB_REPOSITORY:-entireio/cli}"
endpoint="${POSTHOG_ENDPOINT:-https://eu.i.posthog.com}"
now="${SNAPSHOT_TIME:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"

if [[ "$dry_run" == false && -z "${POSTHOG_API_KEY:-}" ]]; then
    echo "POSTHOG_API_KEY is not set" >&2
    exit 1
fi

if [[ -n "${RELEASES_JSON:-}" ]]; then
    releases="$(cat "$RELEASES_JSON")"
else
    releases="$(gh api --paginate "repos/${repo}/releases?per_page=100" --jq '.[]' | jq -s .)"
fi

events="$(jq --arg now "$now" '
  def classify:
    if test("^(entire|cli)_[a-z0-9]+_[a-z0-9]+\\.(tar\\.gz|zip)$") then
      capture("^(entire|cli)_(?<os>[a-z0-9]+)_(?<arch>[a-z0-9]+)\\.") + {artifact: "cli"}
    elif test("^git-remote-entire-[a-z0-9]+-[a-z0-9]+\\.(tar\\.gz|zip)$") then
      capture("^git-remote-entire-(?<os>[a-z0-9]+)-(?<arch>[a-z0-9]+)\\.") + {artifact: "git-remote-entire"}
    elif . == "checksums.txt" then {artifact: "checksums", os: null, arch: null}
    else {artifact: "other", os: null, arch: null}
    end;

  [ .[]
    | select((.draft | not) and (.prerelease | not))
    | . as $release
    | .assets[]
    | {
        event: "github_release_asset_snapshot",
        distinct_id: "github-release-stats",
        timestamp: $now,
        properties: ({
          tag: $release.tag_name,
          version: ($release.tag_name | ltrimstr("v")),
          release_published_at: $release.published_at,
          asset: .name,
          download_count: .download_count,
          "$process_person_profile": false,
          "$geoip_disable": true
        } + (.name | classify))
      }
  ]' <<<"$releases")"

count="$(jq length <<<"$events")"
if [[ "$count" -eq 0 ]]; then
    echo "no stable release assets found in ${repo}" >&2
    exit 1
fi

if [[ "$dry_run" == true ]]; then
    printf '%s\n' "$events"
    exit 0
fi

jq '{api_key: env.POSTHOG_API_KEY, batch: .}' <<<"$events" |
    curl -fsS --max-time 60 -X POST "${endpoint%/}/batch/" \
        -H 'content-type: application/json' --data @- >/dev/null

echo "sent ${count} release asset snapshots for ${repo}"
