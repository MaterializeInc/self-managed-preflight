#!/usr/bin/env bash
# Adds a packaged chart to a checkout of Materialize's Helm repository, which is
# the gh-pages branch of MaterializeInc/materialize:
#   release/add-chart.sh mz-preflight-VERSION.tgz CHECKOUT
# It commits, and does not push. Entries of other charts stay as they are.
set -euo pipefail
url=https://materializeinc.github.io/materialize
chart=$1 repo=$2 name=$(basename "$1")
die() { echo "$*" >&2; exit 1; }
[[ $name == mz-preflight-*.tgz ]] || die "not a package of this chart: $name"
[ -f "$repo/index.yaml" ] || die "$repo has no index.yaml, so it is not the Helm repository"
[ ! -e "$repo/$name" ] || die "$name is already published. Raise the version instead"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp "$chart" "$work/"
helm repo index "$work" --url "$url" --merge "$repo/index.yaml"
cp "$work/$name" "$work/index.yaml" "$repo/"
git -C "$repo" add -- "$name" index.yaml
git -C "$repo" commit -q -m "helm-charts: Publish ${name%.tgz}"
git -C "$repo" --no-pager show -w --stat --format='%h %s'
