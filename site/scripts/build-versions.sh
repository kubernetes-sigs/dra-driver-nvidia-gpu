#!/usr/bin/env bash

# Copyright The Kubernetes Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

if (( $# != 2 )); then
    echo "Usage: bash site/scripts/build-versions.sh OUTPUT BASE_URL" >&2
    exit 2
fi

output=$1
base_url=$2
if [[ ! "$base_url" =~ ^https?://[a-zA-Z0-9.-]+(:[0-9]+)?/$ || -e "$output" ]]; then
    echo "Use a new output directory and a base URL ending in / with no subpath." >&2
    exit 2
fi

mkdir -p "$(dirname "$output")"
output="$(cd "$(dirname "$output")" && pwd)/$(basename "$output")"
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
repo=$PWD
seed=v0.5.1
declare -a versions=()
stable_tags=$(git tag --list --sort=version:refname)
while IFS= read -r tag; do
    [[ "$tag" == "$seed" || ${#versions[@]} -gt 0 ]] || continue
    [[ "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || continue
    # Exclude historic tags that predate the Hugo site.
    git cat-file -e "refs/tags/$tag:site/hugo.toml" 2>/dev/null || continue
    versions+=("$tag")
done <<< "$stable_tags"
if (( ${#versions[@]} == 0 )); then
    echo "Fetch the release tags before building. Required starting tag: $seed" >&2
    exit 1
fi
stable=${versions[${#versions[@]}-1]}

workspace=$(mktemp -d)
cleanup() {
    for tag in "${versions[@]}"; do
        if [[ -d "$workspace/$tag" ]]; then
            git worktree remove --force "$workspace/$tag"
        fi
    done
    rm -rf "$workspace"
}
trap cleanup EXIT

menu="$workspace/versions.toml"
{
    printf '[[params.versions]]\nversion = "%s"\nname = "%s (stable)"\nurl = "/%s/docs/"\n' "$stable" "$stable" "${stable#v}"
    for (( i=${#versions[@]} - 1; i >= 0; i-- )); do
        tag=${versions[i]}
        [[ "$tag" != "$stable" ]] || continue
        printf '[[params.versions]]\nversion = "%s"\nurl = "/%s/docs/"\n' "$tag" "${tag#v}"
    done
    printf '[[params.versions]]\nversion = "Dev"\nurl = "/dev/docs/"\n'
} > "$menu"

build() (
    cd "$1/site"
    destination=$2
    prefix=$3
    label=$4
    release=$5
    source_ref=$6
    # Existing release branches may still have the site from before versioned publishing.
    if ! grep -q '^  driver_source_ref ' hugo.toml; then
        sed -i 's|/docs/|{{< relref "/docs" >}}|g' content/_index.md
        sed -i \
            -e 's|](/contribute/development/)|]({{< relref "/contribute/development" >}})|' \
            -e 's|](/contribute/site/)|]({{< relref "/contribute/docs" >}})|' \
            -e 's|](/contribute/proposals/)|]({{< relref "/contribute/proposals" >}})|' \
            content/contribute/_index.md
        sed -i \
            -e 's|url = "/docs/"|pageRef = "/docs"|' \
            -e 's|url = "/contribute/"|pageRef = "/contribute"|' hugo.toml
        mkdir -p layouts/_partials/hooks
        cp "$repo/site/layouts/_partials/search-input.html" layouts/_partials/
        cp "$repo/site/layouts/_partials/hooks/"{head-end,body-end}.html layouts/_partials/hooks/
        cp "$repo/site/pagefind.yml" .
    fi
    config="$workspace/build.toml"
    {
        printf '[params]\n'
        printf 'driver_release_tag = "%s"\n' "$release"
        printf 'driver_version = "%s"\n' "${release#v}"
        printf 'driver_source_ref = "%s"\n' "$source_ref"
        printf 'github_branch = "%s"\n' "$source_ref"
        printf 'version_menu = "%s"\n' "$label"
        printf 'version = "%s"\n' "$label"
        if [[ "$prefix" == "dev/" ]]; then
            printf 'docs_development = true\n'
        fi
        cat "$menu"
        printf '[params.ui]\nsidebar_search_disable = false\n'
    } > "$config"
    PATH="$PWD/node_modules/.bin:$PATH" hugo --gc --minify --panicOnWarning \
        --config "hugo.toml,$config" --baseURL "$base_url$prefix" --destination "$destination"
    "$repo/site/node_modules/.bin/pagefind" --site "$destination"
    grep -Fq "url=/${prefix}docs/" "$destination/index.html"
    grep -Fq "/${prefix}pagefind/pagefind-component-ui.js" "$destination/docs/index.html"
    test -s "$destination/pagefind/pagefind-entry.json"
)

# Each tagged checkout supplies its own content, examples, and locked npm dependencies.
npm --prefix site ci
for tag in "${versions[@]}"; do
    release_path=${tag#v}
    source_ref=$tag
    corrections=$(git tag --list --sort=-version:refname "docs-$release_path-*")
    while IFS= read -r correction; do
        [[ "${correction#docs-$release_path-}" =~ ^[1-9][0-9]*$ ]] || continue
        source_ref=$correction
        break
    done <<< "$corrections"

    checkout="$workspace/$tag"
    git worktree add --quiet --detach "$checkout" "refs/tags/$source_ref"
    npm --prefix "$checkout/site" ci
    build "$checkout" "$workspace/public/$release_path" "$release_path/" "$tag" "$tag" "$source_ref"
    if [[ "$tag" == "$stable" ]]; then
        build "$checkout" "$workspace/stable" "" "$stable" "$stable" "$source_ref"
    fi
done

build "$repo" "$workspace/public/dev" "dev/" Development "$stable" "$(git rev-parse HEAD)"
cp -a "$workspace/stable/." "$workspace/public/"
cat site/legacy-redirects >> "$workspace/public/_redirects"
printf '/dev/*\n  X-Robots-Tag: noindex\n' >> "$workspace/public/_headers"
mv "$workspace/public" "$output"
