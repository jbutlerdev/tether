#!/usr/bin/env bash
# scripts/gen-mtproto.sh — regenerate the Go protobuf bindings for the
# Meshtastic wire protocol (go/internal/meshtastic/mtproto).
#
# The bindings are generated from the SAME protobufs subtree the
# firmware builds against (meshtastic/protobufs pinned as a submodule
# of meshtastic/firmware), so tetherd and the node can never drift on
# message shape. This is the Go+protobuf decision from
# docs/MESHTASTIC-PTP.md: tetherd speaks the native ToRadio/FromRadio
# stream directly — no meshtastic-python, no shim process.
#
# Prereqs: protoc on PATH, and protoc-gen-go installed:
#   GOWORK=off GOBIN=/tmp/gobin go install \
#     google.golang.org/protobuf/cmd/protoc-gen-go@latest
#
# Usage: scripts/gen-mtproto.sh [PROTOBUFS_DIR]
#   PROTOBUFS_DIR defaults to /tmp/meshfw/protobufs (the firmware
#   submodule checkout: cd firmware && git submodule update --init
#   protobufs).
set -euo pipefail

PROTOBUFS="${1:-/tmp/meshfw/protobufs}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="$REPO_ROOT/go/internal/meshtastic/mtproto"

if [ ! -f "$PROTOBUFS/meshtastic/mesh.proto" ]; then
    echo "error: $PROTOBUFS/meshtastic/mesh.proto not found" >&2
    echo "hint: git submodule update --init protobufs in the firmware tree" >&2
    exit 2
fi
command -v protoc >/dev/null || { echo "error: protoc not on PATH" >&2; exit 2; }
[ -x /tmp/gobin/protoc-gen-go ] && export PATH="/tmp/gobin:$PATH"
command -v protoc-gen-go >/dev/null || { echo "error: protoc-gen-go not installed" >&2; exit 2; }

# The deviceonly* protos import nanopb option extensions and are pure
# firmware-build plumbing — excluded (their absence is why we don't
# carry a nanopb go dependency).
FILES=()
MAPPING=()
for f in admin atak channel config connection_status device_ui \
         field_metadata localonly mesh module_config portnums \
         telemetry xmodem clientonly cannedmessages remote_hardware; do
    [ -f "$PROTOBUFS/meshtastic/$f.proto" ] || continue
    FILES+=("meshtastic/$f.proto")
    MAPPING+=("--go_opt=Mmeshtastic/$f.proto=github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto")
done

rm -rf "$OUT"
mkdir -p "$OUT"

# paths=source_relative emits under <OUT>/meshtastic/ because the
# proto files live in a meshtastic/ subdir; the package name is
# `generated` (from the upstream go_package label), so consumers must
# import it with an alias: mtproto ".../internal/meshtastic/mtproto".
protoc -I="$PROTOBUFS" "${MAPPING[@]}" \
    --go_out="$OUT" --go_opt=paths=source_relative \
    "${FILES[@]}"
mv "$OUT/meshtastic/"*.go "$OUT/"
rmdir "$OUT/meshtastic"

cd "$REPO_ROOT/go"
GOWORK=off go vet ./internal/meshtastic/mtproto/
echo "OK: regenerated $(ls "$OUT" | wc -l) files in go/internal/meshtastic/mtproto"
