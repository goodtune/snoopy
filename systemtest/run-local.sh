#!/usr/bin/env bash
# Builds snoopy-camera from this checkout, starts it on loopback with test
# credentials and runs the system tests against it. Needs Go and ffmpeg, but
# no desktop: without a session the camera shows a message instead of a
# screen. So the motion test, which needs a screen, is left out.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
dir=$(mktemp -d)
pid=
cleanup() {
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  rm -rf "$dir"
}
trap cleanup EXIT

port=${SNOOPY_TEST_PORT:-18000}
export SNOOPY_CAMERA_USER=test SNOOPY_CAMERA_PASSWORD=test-password
unset SNOOPY_TEST_MOTION

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; }
if listening; then
  echo "port $port is in use; set SNOOPY_TEST_PORT" >&2
  exit 1
fi

(cd "$here/../server" && go build -o "$dir/snoopy-camera" ./cmd/snoopy-camera)
"$dir/snoopy-camera" -addr 127.0.0.1 -onvif-port "$port" -rtsp-port $((port + 1)) \
  -name test -socket "$dir/frames.sock" -discovery=false -video=false &
pid=$!

for _ in $(seq 60); do
  kill -0 "$pid" 2>/dev/null || { echo "snoopy-camera did not start" >&2; exit 1; }
  if listening; then
    ready=1
    break
  fi
  sleep 0.5
done
[ -n "${ready:-}" ] || { echo "snoopy-camera is not listening on port $port" >&2; exit 1; }

cd "$here"
SNOOPY_TEST_CAMERA="http://127.0.0.1:$port" go test -tags system -count=1 -v ./...
