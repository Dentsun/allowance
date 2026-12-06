#!/usr/bin/env bash
# Usage: install-golangci-lint.sh <version without v> <bin dir>
# Installs the official release binary after checking it against the checksums pinned below (ADR 0012).
set -euo pipefail

# sha256 of each release archive, copied from golangci-lint-2.15.0-checksums.txt on the v2.15.0 GitHub release.
# Pinned here because that file is served next to the archives, so it cannot catch a replaced release asset.
pinned_version=2.15.0
pinned_sums='
767b899a28285e88ded2823d5dcc4bc5ef681173eb2d80f029a7b17ee4ece3b8  golangci-lint-2.15.0-darwin-amd64.tar.gz
d1e409481a8ca846c4bc97e781eb5cb1bd5c23353a0b3977a1cbda1b1b6447d5  golangci-lint-2.15.0-darwin-arm64.tar.gz
9b7fe6a6bf6334b98decf8d86b11415ea7889afdabdd1959fdce23af2a9ebcea  golangci-lint-2.15.0-linux-amd64.tar.gz
b4d8f17068b35ee6060cc2f69a16fb48740d706fbba81661c318649c114a6998  golangci-lint-2.15.0-linux-arm64.tar.gz
cd7ea6063c95de245e17e5246e42bdc14bb221792c429dbd239ab3a6ade6ca6a  golangci-lint-2.15.0-windows-amd64.zip
4fb8988abf186158e30af1b8a0fb3671cf2cb02bc91d7e6ce6996f4c1e922e9a  golangci-lint-2.15.0-windows-arm64.zip
'

version=$1
bin=$2
if [ "$version" != "$pinned_version" ]; then
  echo "no pinned checksums for golangci-lint $version: update pinned_version and pinned_sums" >&2
  exit 1
fi
exe=""
case "$(uname -s)" in
  Linux*) os=linux ext=tar.gz ;;
  Darwin*) os=darwin ext=tar.gz ;;
  MINGW* | MSYS* | CYGWIN*) os=windows ext=zip exe=.exe ;;
  *) echo "unsupported OS $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "unsupported CPU $(uname -m)" >&2; exit 1 ;;
esac

if "$bin/golangci-lint$exe" --version 2>/dev/null | grep -q "version $version "; then
  exit 0
fi

name=golangci-lint-$version-$os-$arch
base=https://github.com/golangci/golangci-lint/releases/download/v$version
tmp=$(mktemp -d)
trap 'rm -r "$tmp"' EXIT

curl -fsSL -o "$tmp/$name.$ext" "$base/$name.$ext"
(cd "$tmp" && echo "$pinned_sums" | grep " $name.$ext\$" | sha256sum -c -)

mkdir -p "$bin"
if [ "$ext" = zip ]; then unzip -q -o "$tmp/$name.$ext" -d "$tmp"; else tar -xzf "$tmp/$name.$ext" -C "$tmp"; fi
cp "$tmp/$name/golangci-lint$exe" "$bin/golangci-lint$exe"
