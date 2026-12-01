#!/usr/bin/env bash
# scripts/cover.sh — Go coverage gate for the Tether daemon.
#
# Usage:
#   scripts/cover.sh [PROFILE] [MIN_PERCENT]
#
#   PROFILE       path to a `go test -coverprofile` file. If absent, the
#                 script runs `go test -coverprofile=...` itself, writes
#                 the file to /tmp/cov.out, and proceeds.
#   MIN_PERCENT   minimum total statement coverage required (default 80.0).
#
# Behaviour:
#   - exits 0 if total statement coverage is ≥ MIN_PERCENT
#   - exits 1 if below
#   - exits 2 on usage / parse error
#
# Excluded from coverage (intentionally not measured):
#   - go/pkg/protocol/protocolpb/        # protobuf-generated code
#   - go/internal/meshtastic/mtproto/    # protobuf-generated Meshtastic wire messages
#   - go/tools/tether-loopback/          # CLI binary; main() is glue
#
# Mirrors plan.md §0.3 and §1.2.
set -euo pipefail

print_usage() {
    cat <<EOF
usage: scripts/cover.sh [PROFILE] [MIN_PERCENT]

  PROFILE       path to an existing \`go test -coverprofile=\` output
                (e.g. cover.out). If omitted, the script runs
                \`go test -coverprofile=/tmp/cov.out -covermode=atomic\`
                over the production packages (excluding generated
                protobuf code and CLI binaries) and uses /tmp/cov.out.
  MIN_PERCENT   numeric threshold (default 80.0). The script exits 1 when
                total statement coverage is below this value.

Examples:
  scripts/cover.sh                       # run go test, default gate 80 %
  scripts/cover.sh cover.out 85          # parse existing profile, gate 85 %
  scripts/cover.sh --help                # show this message
EOF
}

if [ "${1:-}" = "--help" ] || [ "${1:-}" = "-h" ]; then
    print_usage
    exit 0
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GO_DIR="$REPO_ROOT/go"

# PROFILE is treated as the *output* path. We always regenerate.
PROFILE="${1:-/tmp/cov.out}"
MIN="${2:-80.0}"

# If PROFILE is a relative path, resolve it against the caller CWD.
case "$PROFILE" in
  /*) ;;
  *) PROFILE="$PWD/$PROFILE" ;;
esac

if ! [[ "$MIN" =~ ^[0-9]+(\.[0-9]+)?$ ]]; then
    echo "error: MIN_PERCENT must be a number, got '$MIN'" >&2
    print_usage >&2
    exit 2
fi

# See the comment at the top of scripts/ci.sh for why we set GOWORK=off.
export GOWORK=off

# Always run go test with the filtered package list. The PROFILE
# argument is the output path; we regenerate the profile every time
# so the gate never reads a stale or wrongly-scoped profile.
echo "==> running go test -coverprofile=$PROFILE -covermode=atomic on production packages"
# Production packages only. We exclude:
#   - ./pkg/protocol/protocolpb/   (generated protobuf)
#   - ./internal/meshtastic/mtproto/ (generated protobuf — Meshtastic
#       wire messages; regenerate via scripts/gen-mtproto.sh)
#   - ./tools/...                  (CLI binaries; main() is glue)
(cd "$GO_DIR" && go test -coverprofile="$PROFILE" -covermode=atomic \
    $(go list ./internal/... ./pkg/protocol | grep -v '/internal/meshtastic/mtproto$') \
    )

if [ ! -f "$PROFILE" ]; then
    echo "error: profile $PROFILE not found" >&2
    exit 2
fi

echo "==> computing total coverage from $PROFILE"
FUNC_OUT="$(cd "$GO_DIR" && go tool cover -func="$PROFILE")"
echo "$FUNC_OUT" | tail -n 3

TOTAL="$(echo "$FUNC_OUT" | awk '/^total:/ { gsub("%", "", $3); print $3 }')"
if [ -z "$TOTAL" ]; then
    echo "error: failed to parse total coverage from 'go tool cover -func'" >&2
    exit 2
fi

# awk float compare. We exit 1 on failure so CI fails the job.
awk -v got="$TOTAL" -v need="$MIN" 'BEGIN { exit (got+0 >= need+0) ? 0 : 1 }' \
    || {
        echo "FAIL: coverage $TOTAL% is below the $MIN% gate" >&2
        exit 1
    }

echo "OK: coverage $TOTAL% ≥ gate $MIN%"
exit 0
