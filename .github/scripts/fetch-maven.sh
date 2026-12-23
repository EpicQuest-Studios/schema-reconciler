#!/usr/bin/env bash
# Runs a Maven command that only fetches libraries, and waits and tries again
# while Maven Central refuses a download: a version bump empties the cache of
# every Java job at once, and it then answers "429 Too Many Requests". Any other
# failure ends it at once.
#
#   fetch-maven.sh <Maven arguments, which must not run a test>
set -uo pipefail
log=$(mktemp)
trap 'rm -f "$log"' EXIT

for wait in ${FETCH_WAITS:-20 40 80 160 0}; do
    # -U: also ask again for what a previous try could not get.
    mvn -B -ntp -U "$@" >"$log" 2>&1 && exit 0
    grep -qE 'Could not transfer|status code: (429|5[0-9][0-9])' "$log" || break
    [ "$wait" = 0 ] && break
    echo "Maven Central refused a download, trying again in ${wait}s"
    sleep "$wait"
done
cat "$log"
exit 1
