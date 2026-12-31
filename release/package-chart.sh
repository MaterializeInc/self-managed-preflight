#!/usr/bin/env bash
# Packages the chart, with its license, into a directory:
#   release/package-chart.sh OUTPUT-DIR
set -euo pipefail
out=$(mkdir -p "$1" && cd "$1" && pwd)
cd "$(dirname "$0")/.."
release/check-version.sh > /dev/null
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp -r chart/mz-preflight "$work/"
cp LICENSE NOTICE "$work/mz-preflight/"
helm lint "$work/mz-preflight" >&2
helm package "$work/mz-preflight" --destination "$out"
