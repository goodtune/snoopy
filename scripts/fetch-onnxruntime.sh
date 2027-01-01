#!/usr/bin/env bash
# Downloads the ONNX Runtime library that snoopy-camera loads for activity
# classification, checks it, and puts it where .goreleaser.yaml takes it from:
#   build/onnxruntime/<amd64|arm64>/libonnxruntime.so, LICENSE, ThirdPartyNotices.txt
# Usage: scripts/fetch-onnxruntime.sh [amd64|arm64]...   (default: both)
#
# 1.28.0 is the last official release that cannot report to Microsoft: from
# 1.29 on, the Linux builds contain an uploader that is on by default. Do not
# go past it without an answer to that (a build with --no_telemetry). The
# version has to go with the one of github.com/yalue/onnxruntime_go in
# server/go.mod, which names the API version that it needs.
set -euo pipefail

version=1.28.0
declare -A name=([amd64]=x64 [arm64]=aarch64)
declare -A sum=(
  [amd64]=a3e1b79d7bb1bf09696ce675f49e4064e6c81f6202b8225624fff0e93f8d6407
  [arm64]=e15ff8b5d85afe6c144d97c6fd432254bf76a219daaf17658087d6ecb3e8f0bb
)

cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

[ $# -gt 0 ] || set -- amd64 arm64
for arch; do
  [ -n "${name[$arch]:-}" ] || { echo "unknown architecture $arch" >&2; exit 1; }
  out=build/onnxruntime/$arch
  if [ "$(cat "$out/version" 2>/dev/null)" = "$version" ]; then
    continue
  fi
  dir=onnxruntime-linux-${name[$arch]}-$version
  curl -fsSL --retry 3 -o "$tmp/$dir.tgz" \
    "https://github.com/microsoft/onnxruntime/releases/download/v$version/$dir.tgz"
  echo "${sum[$arch]}  $tmp/$dir.tgz" | sha256sum -c --quiet -
  tar -xzf "$tmp/$dir.tgz" -C "$tmp"
  if grep -qa 'events.data.microsoft.com' "$tmp/$dir/lib/libonnxruntime.so.$version"; then
    echo "this build of ONNX Runtime can send telemetry; not using it" >&2
    exit 1
  fi
  rm -rf "$out"
  mkdir -p "$out"
  install -m 0755 "$tmp/$dir/lib/libonnxruntime.so.$version" "$out/libonnxruntime.so"
  install -m 0644 "$tmp/$dir/LICENSE" "$tmp/$dir/ThirdPartyNotices.txt" "$out/"
  echo "$version" > "$out/version"
  echo "ONNX Runtime $version for $arch is in $out"
done
