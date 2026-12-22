#!/usr/bin/env bash
# Decides what a run of release.yml does, as lines for $GITHUB_OUTPUT.
#
#   plan-release.sh <version, or empty for the one in this checkout> <publish>
#
# change=true: the files do not have that version yet.
set -euo pipefail
cd "$(dirname "$0")/../.."
wanted=${1#v} publish=$2
fail() { echo "::error::$1"; exit 1; } >&2

current=$(.github/scripts/release-version.sh)
wanted=${wanted:-$current}
[[ $wanted =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] \
    || fail "'$wanted' is not a version like 0.12.3"

change=false
if [ "$wanted" != "$current" ]; then
    change=true
    [ "$(printf '%s\n' "$current" "$wanted" | sort -V | tail -1)" = "$wanted" ] \
        || fail "$wanted is older than $current, the version on this branch"
fi
if [ "$publish" = true ]; then
    [ "${GITHUB_REF:-}" = refs/heads/main ] || fail "Releases are built from main, not ${GITHUB_REF:-?}"
fi
for tag in "v$wanted" "go/v$wanted"; do
    if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
        [ "$publish" != true ] || fail "$wanted is already released (tag $tag): enter a new version"
        [ "$change" = false ] || fail "$wanted is already released (tag $tag)"
    fi
done
echo "version=$wanted"
echo "change=$change"
