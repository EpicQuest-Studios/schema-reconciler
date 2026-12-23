#!/usr/bin/env bash
# Builds the Java, TypeScript and Go packages of this commit into a new
# commit on top of origin/gh-pages, and tries them out. Publishes nothing.
#
#   build-release.sh <new directory for the gh-pages worktree>
#
# Leaves the result on the local branch `release-pages`. Needs a clean, full
# clone: the Go package contains every file under go/.
set -euo pipefail
pages=$1
cd "$(dirname "$0")/../.."
root=$PWD
version=$(.github/scripts/release-version.sh)
module=github.com/EpicQuest-Studios/schema-reconciler/go

[ -z "$(git status --porcelain --ignored)" ] || { echo "the checkout is not clean" >&2; git status --short --ignored >&2; exit 1; }
git worktree add --quiet -B release-pages "$pages" origin/gh-pages
pages=$(cd "$pages" && pwd)

# A rehearsal usually runs on a version that is already out.
override=()
if [ -e "$pages/npm/tarballs/schema-reconciler-core-$version.tgz" ]; then
    echo "$version is already published: this build can only be a rehearsal"
    override=(--override)
fi

echo "== Go"   # first, while go/ holds nothing but committed files
go/scripts/publish-pages.sh --pages "$pages" --version "v$version"
echo "== Java"
# The same build into a directory that is thrown away, only for its downloads.
unused=$(mktemp -d)
.github/scripts/fetch-maven.sh -f java/pom.xml -DskipTests -Dmaven.install.skip=true deploy \
    "-DaltDeploymentRepository=pages::default::file://$unused"
rm -rf "$unused"
mvn -B -ntp -f java/pom.xml -DskipTests -Dmaven.install.skip=true deploy \
    "-DaltDeploymentRepository=pages::default::file://$pages/maven"
echo "== TypeScript"
(cd typescript && npm ci --no-audit --no-fund && npm run build \
    && node scripts/publish-pages.ts --pages "$pages" ${override[@]+"${override[@]}"})

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "== Go must build the same package from the tag"
# Go refuses a module whose published zip differs from the one it builds from
# the tag go/v<version>. That tag does not exist yet, so a local copy of the
# repository stands in for GitHub.
git init --quiet --bare "$work/repo.git"
git push --quiet "$work/repo.git" HEAD:refs/heads/main "HEAD:refs/tags/go/v$version"
go_sum() { # <GOPROXY> <module cache>
    (cd "$work" && GOPROXY=$1 GOMODCACHE=$2 GOPRIVATE='' GONOPROXY=none \
        GONOSUMDB='github.com/EpicQuest-Studios/*' GOFLAGS=-modcacherw GOTOOLCHAIN=local \
        go mod download -json "$module@v$version" | jq -r '.Sum // empty')
}
from_tag=$(GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="url.file://$work/repo.git.insteadOf" \
    GIT_CONFIG_VALUE_0=https://github.com/EpicQuest-Studios/schema-reconciler \
    go_sum direct "$work/tag")
from_pages=$(go_sum "file://$pages/go" "$work/pages")
echo "tag   $from_tag"
echo "pages $from_pages"
[ -n "$from_tag" ] && [ "$from_tag" = "$from_pages" ]

echo "== npm packages install and load"
mkdir "$work/npm"
(cd "$work/npm" && npm init -y >/dev/null \
    && npm install --no-audit --no-fund \
        "$pages/npm/tarballs/schema-reconciler-"{core,postgresql,sqlite}"-$version.tgz" \
    && node --input-type=module -e '
        for (const p of ["core", "postgresql", "sqlite"]) {
            const m = await import("@epicquest-studios/schema-reconciler-" + p);
            if (Object.keys(m).length === 0) throw new Error(p + " exports nothing");
            console.log(p, Object.keys(m).length, "exports");
        }')

echo "== jars are complete"
for a in core postgresql tck; do
    jar tf "$pages/maven/studio/epicquest/schema/schema-reconciler-$a/$version/schema-reconciler-$a-$version.jar" \
        > "$work/$a.txt"
    grep -q '\.class$' "$work/$a.txt"
done
grep -q '\.sql$' "$work/postgresql.txt"

git -C "$pages" add -A
git -C "$pages" commit --quiet --allow-empty -m "release: $version (maven, npm, go)" \
    -m "Built from $(git -C "$root" rev-parse HEAD)."
echo "built $version: $(git -C "$pages" rev-parse HEAD)"
