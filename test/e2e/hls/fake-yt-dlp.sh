#!/bin/sh
# Fake yt-dlp for e2e: the stream is always live and its manifest is the
# fixture server's playlist.
URL="${E2E_HLS_URL:-http://e2e-fixture:8080/live/index.m3u8}"
for a in "$@"; do
  case "$a" in
    --dump-json)
      printf '{"is_live":true,"live_status":"is_live","title":"e2e fixture stream","url":"%s"}\n' "$URL"
      exit 0 ;;
    --get-url)
      echo "$URL"
      exit 0 ;;
  esac
done
echo "fake yt-dlp: unsupported args: $*" >&2
exit 1
