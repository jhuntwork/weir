#!/usr/bin/env bash
set -euo pipefail

# Canonical Go module tags exclude build metadata.
num='(0|[1-9][0-9]*)'
id="($num|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"
pattern="^v$num[.]$num[.]$num(-$id([.]$id)*)?$"
if [[ ! ${1:-} =~ $pattern ]]; then
  echo "Expected vMAJOR.MINOR.PATCH with an optional prerelease suffix" >&2
  exit 1
fi

version=${1#v}
mkdir dist
go test ./...
flags="-X main.version=$version"
go build -trimpath -ldflags "$flags" -o dist/weir .
test "$(dist/weir --version)" = "$version"

for os in linux darwin; do
  for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$flags" -o dist/weir .
    tar -C dist -czf "dist/weir_${version}_${os}_${arch}.tar.gz" weir
  done
done
cd dist
rm weir
sha256sum *.tar.gz > SHA256SUMS
