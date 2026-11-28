#!/usr/bin/env bash
# Derive the HLS e2e worker image from the real worker image: yt-dlp and
# streamlink become fakes that resolve every stream URL to the in-cluster
# fixture HLS server, and private-address checks are relaxed so the worker can
# reach in-cluster services. Never use this image outside e2e.
#
# `docker commit` is used instead of `docker build` so this works with any buildx
# builder (a docker-container builder cannot see locally loaded images).
# Usage: build-worker-image.sh [base-image] [new-image]
set -Eeuo pipefail
BASE=${1:-stream-monitor-worker:e2e}
OUT=${2:-stream-monitor-worker:e2e-fake}
HERE=$(cd "$(dirname "$0")" && pwd)

cid=$(docker create "$BASE")
trap 'docker rm -f "$cid" >/dev/null 2>&1 || true' EXIT
docker cp "$HERE/fake-yt-dlp.sh" "$cid:/usr/local/bin/yt-dlp"
docker cp "$HERE/fake-streamlink.sh" "$cid:/usr/local/bin/streamlink"
docker commit \
  --change 'ENV YTDLP_PATH=/usr/local/bin/yt-dlp' \
  --change 'ENV STREAMLINK_PATH=/usr/local/bin/streamlink' \
  --change 'ENV UNSAFE_ALLOW_PRIVATE_OUTBOUND=true' \
  --change 'ENV MANIFEST_REFRESH_INTERVAL=600s' \
  "$cid" "$OUT" >/dev/null
echo "built $OUT from $BASE"
