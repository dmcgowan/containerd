#!/usr/bin/env bash
#
# fetch.sh — populate a directory with alpine and debian layer tars
# suitable for use as EROFS_LAYERS_DIR by the real-image fsview tests at
# internal/fsview/erofs_real_image_test.go.
#
# The output layout is:
#
#   $OUT/alpine.layer.tar.gz
#   $OUT/debian.layer.tar.gz
#
# Usage:
#   contrib/erofs-test-layers/fetch.sh /tmp/erofs-layers
#   EROFS_LAYERS_DIR=/tmp/erofs-layers go test \
#       -run TestRealImage ./internal/fsview/
#
# Requires: docker (for pull + save) and tar.

set -euo pipefail

OUT="${1:-./erofs-test-layers}"
ALPINE_REF="${ALPINE_REF:-alpine:latest}"
DEBIAN_REF="${DEBIAN_REF:-debian:stable-slim}"

mkdir -p "$OUT"

extract_largest_layer() {
    local image="$1" out_path="$2" work
    work="$(mktemp -d)"
    trap 'rm -rf "$work"' RETURN

    echo "fetch: docker pull $image"
    docker pull -q "$image" >/dev/null

    echo "fetch: docker save $image"
    docker save -o "$work/image.tar" "$image"

    tar -xf "$work/image.tar" -C "$work"

    # The largest blob is the filesystem layer; manifest.json has the order
    # but the heuristic by size is simpler and robust to single-layer images
    # (alpine, debian:slim).
    local largest
    largest="$(find "$work/blobs/sha256" -maxdepth 1 -type f -printf '%s %p\n' \
        | sort -nr | head -1 | awk '{print $2}')"

    if [ -z "$largest" ]; then
        echo "fetch: ERROR: no blobs found for $image" >&2
        return 1
    fi

    cp "$largest" "$out_path"
    echo "fetch: wrote $out_path ($(du -h "$out_path" | cut -f1))"
}

extract_largest_layer "$ALPINE_REF" "$OUT/alpine.layer.tar.gz"
extract_largest_layer "$DEBIAN_REF" "$OUT/debian.layer.tar.gz"

echo "fetch: done. Run tests with:"
echo "  EROFS_LAYERS_DIR=$OUT go test -run TestRealImage ./internal/fsview/"
