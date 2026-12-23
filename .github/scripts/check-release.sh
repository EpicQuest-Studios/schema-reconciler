#!/usr/bin/env bash
# Checks what a release commit changes on gh-pages, and lists the SHA-256 of
# every file it adds or changes: the packages, their checksums and the indexes.
#
#   check-release.sh <base> <release> <version> <checksum file> [--rehearsal]
#
# A release may add files of its own version and update the indexes. It may
# not touch a published package. --rehearsal reports that without failing.
set -euo pipefail
base=$1 release=$2 version=$3 sums=$4 rehearsal=${5:-}

maven=maven/studio/epicquest/schema
gomod='go/github.com/!epic!quest-!studios/schema-reconciler/go/@v'
packages=(
    "$maven/schema-reconciler-parent/$version/schema-reconciler-parent-$version.pom"
    "$gomod/v$version.mod" "$gomod/v$version.zip"
)
for a in core postgresql tck; do
    for suffix in .pom .jar -sources.jar -javadoc.jar; do
        packages+=("$maven/schema-reconciler-$a/$version/schema-reconciler-$a-$version$suffix")
    done
done
for p in core postgresql sqlite tck; do
    packages+=("npm/tarballs/schema-reconciler-$p-$version.tgz")
done

problems=0
changed=()
problem() { echo "$1" >&2; problems=$((problems + 1)); }

is_package() {
    local p
    for p in "${packages[@]}"; do
        [ "$1" = "$p" ] || [ "$1" = "$p.md5" ] || [ "$1" = "$p.sha1" ] && return 0
    done
    [ "$1" = "$gomod/v$version.info" ]
}
is_index() {
    local re="^$maven/schema-reconciler-(parent|core|postgresql|tck)/maven-metadata\\.xml(\\.md5|\\.sha1)?\$"
    re+='|^npm/@epicquest-studios(/|%2f)schema-reconciler-(core|postgresql|sqlite|tck)$'
    [[ $1 =~ $re ]] || [ "$1" = "$gomod/list" ] || [ "$1" = "$gomod/@latest" ]
}

while IFS=$'\t' read -r status path; do
    [ "$status" = D ] || changed+=("$path")
    case "$status" in
        A) is_package "$path" || is_index "$path" || problem "unexpected new file: $path" ;;
        M) is_index "$path" || problem "changes a published file: $path" ;;
        *) problem "unexpected change ($status): $path" ;;
    esac
done < <(git -c core.quotePath=false diff --no-renames --name-status "$base" "$release")

# npm's index holds the checksum of every version, in two copies of one file:
# the old ones must stay, and the new one must be the tarball's.
for p in core postgresql sqlite tck; do
    f="npm/@epicquest-studios/schema-reconciler-$p"
    tarball="npm/tarballs/schema-reconciler-$p-$version.tgz"
    old=$(git show "$base:$f" | jq -S --arg v "$version" '.versions | del(.[$v])')
    new=$(git show "$release:$f" | jq -S --arg v "$version" '.versions | del(.[$v])')
    [ "$old" = "$new" ] || problem "changes older versions in $f"
    [ "$(git rev-parse "$release:$f")" = "$(git rev-parse "$release:${f/studios\//studios%2f}")" ] \
        || problem "the two copies of $f differ"
    stated=$(git show "$release:$f" | jq -r --arg v "$version" '.versions[$v].dist.integrity')
    actual=sha512-$(git show "$release:$tarball" | openssl dgst -sha512 -binary | openssl base64 -A)
    [ "$stated" = "$actual" ] || problem "$f does not state the checksum of $tarball"
done

if command -v sha256sum >/dev/null; then sha=(sha256sum); else sha=(shasum -a 256); fi
: > "$sums"
for p in "${packages[@]}"; do
    git cat-file -e "$release:$p" 2>/dev/null || { echo "missing: $p" >&2; exit 1; }
done
# A rehearsal of a published version may leave packages as they are.
while read -r p; do
    echo "$(git show "$release:$p" | "${sha[@]}" | cut -d' ' -f1)  $p" >> "$sums"
done < <(printf '%s\n' "${packages[@]}" ${changed[@]+"${changed[@]}"} | LC_ALL=C sort -u)
echo "$(wc -l < "$sums" | tr -d ' ') files, ${#packages[@]} of them packages, $problems problems"
[ "$problems" = 0 ] || [ "$rehearsal" = --rehearsal ]
