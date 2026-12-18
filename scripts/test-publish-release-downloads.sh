#!/bin/bash
#
# Checks the events publish-release-downloads.sh builds from a fixed releases
# document. No network.
#
# Usage: scripts/test-publish-release-downloads.sh

# The jq filters are single-quoted on purpose.
# shellcheck disable=SC2016

set -uo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCRIPT="${REPO_ROOT}/scripts/publish-release-downloads.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0
check() {
    local desc="$1" filter="$2"
    if jq -e "$filter" "$WORK/events.json" >/dev/null; then
        printf '  PASS %s\n' "$desc"
        pass=$((pass + 1))
    else
        printf '  FAIL %s\n' "$desc"
        fail=$((fail + 1))
    fi
}

cat >"$WORK/releases.json" <<'EOF'
[
  {"tag_name": "v0.14.1", "draft": false, "prerelease": false, "published_at": "2026-12-15T10:00:00Z",
   "assets": [
     {"name": "entire_darwin_arm64.tar.gz", "download_count": 838},
     {"name": "entire_windows_amd64.zip", "download_count": 101},
     {"name": "git-remote-entire-linux-amd64.tar.gz", "download_count": 3},
     {"name": "checksums.txt", "download_count": 216},
     {"name": "entire.sbom.json", "download_count": 1},
     {"name": "cli_linux_arm64.tar.gz", "download_count": 7}
   ]},
  {"tag_name": "v0.14.2-nightly.202612170600.abc1234", "draft": false, "prerelease": true, "published_at": "2026-12-17T06:00:00Z",
   "assets": [{"name": "entire_linux_amd64.tar.gz", "download_count": 9}]},
  {"tag_name": "v0.15.0", "draft": true, "prerelease": false, "published_at": null,
   "assets": [{"name": "entire_linux_amd64.tar.gz", "download_count": 0}]}
]
EOF

if ! RELEASES_JSON="$WORK/releases.json" SNAPSHOT_TIME=2026-12-18T00:41:00Z \
    "$SCRIPT" --dry-run >"$WORK/events.json"; then
    echo "  FAIL --dry-run exited non-zero"
    exit 1
fi

check "one event per stable asset; nightly and draft releases skipped" \
    'length == 6 and all(.[]; .properties.tag == "v0.14.1")'
check "event name, fixed distinct_id and snapshot timestamp" \
    'all(.[]; .event == "github_release_asset_snapshot" and .distinct_id == "github-release-stats" and .timestamp == "2026-12-18T00:41:00Z")'
check "no person profiles and no GeoIP" \
    'all(.[]; .properties["$process_person_profile"] == false and .properties["$geoip_disable"] == true)'
check "version drops the leading v" \
    'all(.[]; .properties.version == "0.14.1")'
check "CLI archive parsed into os and arch" \
    'any(.[]; .properties | .asset == "entire_darwin_arm64.tar.gz" and .artifact == "cli" and .os == "darwin" and .arch == "arm64" and .download_count == 838)'
check "Windows zip parsed" \
    'any(.[]; .properties | .asset == "entire_windows_amd64.zip" and .os == "windows" and .arch == "amd64")'
check "git-remote-entire archive classified" \
    'any(.[]; .properties | .artifact == "git-remote-entire" and .os == "linux" and .arch == "amd64")'
check "checksums.txt classified" \
    'any(.[]; .properties | .asset == "checksums.txt" and .artifact == "checksums" and .os == null)'
check "pre-rename cli_<os>_<arch> archive counted as CLI" \
    'any(.[]; .properties | .asset == "cli_linux_arm64.tar.gz" and .artifact == "cli" and .os == "linux" and .arch == "arm64")'
check "unknown asset kept as other" \
    'any(.[]; .properties | .asset == "entire.sbom.json" and .artifact == "other")'

if POSTHOG_API_KEY="" RELEASES_JSON="$WORK/releases.json" "$SCRIPT" >/dev/null 2>&1; then
    printf '  FAIL sending without POSTHOG_API_KEY must fail\n'
    fail=$((fail + 1))
else
    printf '  PASS sending without POSTHOG_API_KEY fails\n'
    pass=$((pass + 1))
fi

# A local listener stands in for PostHog and records the one request it gets.
cat >"$WORK/listener.py" <<'EOF'
import http.server, json, pathlib, sys

out = pathlib.Path(sys.argv[1])

class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        (out / "request.json").write_text(json.dumps({
            "path": self.path,
            "content_type": self.headers["Content-Type"],
            "body": json.loads(body),
        }))
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"status": 1}')

    def log_message(self, *args):
        pass

server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
server.timeout = 15
(out / "port").write_text(str(server.server_address[1]))
server.handle_request()
EOF
python3 -I "$WORK/listener.py" "$WORK" &
listener=$!
for _ in $(seq 50); do [[ -s "$WORK/port" ]] && break; sleep 0.1; done

if POSTHOG_API_KEY=phc_test POSTHOG_ENDPOINT="http://127.0.0.1:$(cat "$WORK/port")/" \
    RELEASES_JSON="$WORK/releases.json" SNAPSHOT_TIME=2026-12-18T00:41:00Z \
    "$SCRIPT" >/dev/null; then
    printf '  PASS sending to a listener succeeds\n'
    pass=$((pass + 1))
else
    printf '  FAIL sending to a listener exited non-zero\n'
    fail=$((fail + 1))
    kill "$listener" 2>/dev/null
fi
wait "$listener" 2>/dev/null

if [[ -s "$WORK/request.json" ]]; then
    mv "$WORK/request.json" "$WORK/events.json"
    check "request goes to /batch/ as JSON" \
        '.path == "/batch/" and .content_type == "application/json"'
    check "body carries the key and the same events as --dry-run" \
        '.body.api_key == "phc_test" and (.body.batch | length == 6 and all(.[]; .event == "github_release_asset_snapshot"))'
else
    printf '  FAIL the listener received no request\n'
    fail=$((fail + 1))
fi

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[[ "$fail" -eq 0 ]]
