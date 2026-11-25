#!/bin/sh
set -eu
export CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off
if [ "$#" -gt 1 ]; then
    echo "usage: sh scripts/verify.sh [output-binary]" >&2
    exit 2
fi
temporary=""
if [ "$#" -eq 0 ]; then
    temporary="$(mktemp -d)"
    trap 'rm -f -- "$temporary/quillspan"; rmdir -- "$temporary"' EXIT
    binary="$temporary/quillspan"
else
    binary="$1"
fi
go version
python3 --version
go vet -mod=readonly ./...
go test -mod=readonly -count=1 ./...
go build -mod=readonly -trimpath -o "$binary" ./cmd/quillspan
python3 -B scripts/smoke.py --binary "$binary"
