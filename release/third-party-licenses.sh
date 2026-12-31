#!/usr/bin/env bash
# Prints the licenses of all third-party code in the released binary. Run it
# after changing a dependency:
#   release/third-party-licenses.sh > THIRD_PARTY_LICENSES
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}{{if .Module}}{{if not .Module.Main}} {{.Dir}}{{end}}{{end}}' ./cmd/preflight
done | sort -u | sed '/^$/d' > "$work/packages"

# Every license or notice between a package in use and the root of its module.
while read -r path version root dir; do
  while :; do
    find "$dir" -maxdepth 1 -type f \( -iname 'LICEN[SC]E*' -o -iname 'NOTICE*' -o -iname 'COPYING*' -o -iname 'PATENTS*' \) \
      ! -name '*.go' | while read -r f; do
      printf '%s\t%s %s%s\n' "$f" "$path" "$version" "${f#"$root"}"
    done
    [ "$dir" = "$root" ] && break
    dir=$(dirname "$dir")
  done
done < "$work/packages" | sort -u > "$work/files"
version=$(go list -m -f '{{.GoVersion}}')
printf '%s\t%s\n' "$(go env GOROOT)/LICENSE" "Go standard library $version/LICENSE" >> "$work/files"

# A dependency without a license file must not slip through.
cut -d' ' -f1,2 "$work/packages" | sort -u | while read -r path v; do
  grep -qF "	$path $v/" "$work/files" || { echo "no license found for $path $v" >&2; exit 1; }
done

echo "Third-party software in the mz-preflight binary, with its licenses."
echo "Made by release/third-party-licenses.sh. Do not edit."
# Identical texts are printed once, below the names of all files that hold them.
while IFS=$'\t' read -r f name; do
  printf '%s\t%s\t%s\n' "$(sha256sum < "$f" | cut -d' ' -f1)" "$name" "$f"
done < "$work/files" | sort -t$'\t' -k1,1 -k2,2 > "$work/hashed"
sort -t$'\t' -k2,2 "$work/hashed" | awk -F'\t' '!seen[$1]++ {print $1}' | while read -r sum; do
  printf '\n%s\n' "================================================================================"
  awk -F'\t' -v s="$sum" '$1 == s {print $2}' "$work/hashed"
  printf '%s\n\n' "--------------------------------------------------------------------------------"
  cat "$(awk -F'\t' -v s="$sum" '$1 == s {print $3; exit}' "$work/hashed")"
done
