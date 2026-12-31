#!/usr/bin/env bash
# Checks that the chart, the image tag and the texts name the same version, and
# prints it. With an argument, that has to be the version as well.
set -euo pipefail
cd "$(dirname "$0")/.."
field() { sed -n "s/^$1: *\"\{0,1\}\([^\"]*\)\"\{0,1\}\$/\1/p" chart/mz-preflight/Chart.yaml; }
version=$(field version)
die() { echo "$*" >&2; exit 1; }
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "bad chart version: $version"
[ "$(field appVersion)" = "$version" ] || die "version and appVersion in Chart.yaml differ"
[ $# -eq 0 ] || [ "$1" = "$version" ] || die "the tag says $1, but Chart.yaml says $version"
# The commands in the README have to install this version.
old=$(grep -oE '(--version |mz-preflight:|VERSION=)[0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.-]*' README.md | sed 's/.*[ :=]//' | grep -vxF "$version" || true)
[ -z "$old" ] || die "README.md also names version(s): $(echo "$old" | sort -u | xargs)"
echo "$version"
