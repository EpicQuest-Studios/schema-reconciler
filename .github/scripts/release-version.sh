#!/usr/bin/env bash
# Prints the version of this checkout. Fails unless Java, TypeScript and Go
# all state the same one: they are always released together.
set -euo pipefail
cd "$(dirname "$0")/../.."

version=$(grep -m1 -oE '<version>[^<]+' java/pom.xml | cut -d'>' -f2)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "not a release version: $version" >&2; exit 1; }

bad=0
expect() { # <file> <version found there>
    [ "$2" = "$version" ] || { echo "$1 says '$2', java/pom.xml says '$version'" >&2; bad=1; }
}
for f in java/*/pom.xml; do
    expect "$f" "$(grep -m1 -oE '<version>[^<]+' "$f" | cut -d'>' -f2)"
done
for f in typescript/package.json typescript/packages/*/package.json; do
    expect "$f" "$(jq -r .version "$f")"
    while read -r v; do
        [ -z "$v" ] || expect "$f (dependency)" "$v"
    done < <(jq -r '(.dependencies // {}) + (.devDependencies // {}) | to_entries[]
                    | select(.key | startswith("@epicquest-studios/")) | .value' "$f")
done
for f in java/BINDING.md typescript/BINDING.md go/BINDING.md; do
    expect "$f" "$(sed -nE 's/^\| Implementation version \| v?([0-9.]+) \|.*/\1/p' "$f")"
done
[ "$bad" = 0 ]
echo "$version"
