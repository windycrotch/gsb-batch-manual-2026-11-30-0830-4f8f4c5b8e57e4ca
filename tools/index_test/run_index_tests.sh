#!/usr/bin/env bash
# Build and run the FSTPSimpleVideoIndex unit tests against the in-tree mock
# FFmpeg demuxer — no real FFmpeg installation required.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
VIDEO_DIR="$REPO/source/modules/FSTPVideoModule"

g++ -std=c++23 -Wall -Wextra -g -O1 \
    -I "$HERE/mock" \
    -I "$VIDEO_DIR" \
    "$HERE/index_test.cpp" \
    "$HERE/mock_ffmpeg.cpp" \
    "$VIDEO_DIR/FSTPSimpleVideoIndex.cpp" \
    -o "$HERE/index_test.exe"

"$HERE/index_test.exe"
