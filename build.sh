#!/bin/sh
set -eu
cd "$(dirname "$0")"
dst=dist/.listen-together
mkdir -p "$dst"
export CGO_ENABLED=0 GOOS=linux GOARCH=mipsle GOMIPS=softfloat
go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$dst/q2-listen-together" .
cp card/run card/q2app "$dst/"
python3 -I tools/package.py "$dst" dist/listen-together.zip
