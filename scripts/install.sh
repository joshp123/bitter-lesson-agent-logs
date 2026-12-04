#!/usr/bin/env bash
# Plain (non-Nix) installer from this checkout.
# Usage: ./scripts/install.sh [--prefix DIR] [--shipper-only]
set -euo pipefail

prefix="${PREFIX:-$HOME/.local}"
shipper_only=0

while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) prefix="$2"; shift 2 ;;
    --shipper-only) shipper_only=1; shift ;;
    *) echo "usage: $0 [--prefix DIR] [--shipper-only]" >&2; exit 2 ;;
  esac
done

repo_root="$(CDPATH='' cd -P "$(dirname "$0")/.." && pwd)"
mkdir -p "$prefix/bin"
install -m 0755 "$repo_root/scripts/ship.sh" "$prefix/bin/bitter-lesson-agent-logs-ship"

if [ "$shipper_only" -eq 0 ]; then
  (
    cd "$repo_root"
    CGO_ENABLED=0 go build -trimpath -tags gore2regex -o "$prefix/bin/bitter-lesson-agent-logs" .
  )
fi

echo "Installed bitter-lesson-agent-logs into $prefix"
