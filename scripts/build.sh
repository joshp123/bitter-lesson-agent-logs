#!/usr/bin/env bash
set -euo pipefail

# Build, lint, and test the Blood workspace (`bitter_logs` + `cmd`).
# Locates libzstd and libsqlite3 via pkg-config, Homebrew, or Nix store.

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

EXTRA_CFLAGS=""
EXTRA_LDFLAGS=""

if command -v pkg-config >/dev/null 2>&1 && pkg-config --exists libzstd; then
  EXTRA_CFLAGS="$EXTRA_CFLAGS $(pkg-config --cflags libzstd)"
  EXTRA_LDFLAGS="$EXTRA_LDFLAGS $(pkg-config --libs-only-L libzstd)"
elif [ -d /opt/homebrew/opt/zstd ]; then
  EXTRA_CFLAGS="$EXTRA_CFLAGS -I/opt/homebrew/opt/zstd/include"
  EXTRA_LDFLAGS="$EXTRA_LDFLAGS -L/opt/homebrew/opt/zstd/lib -Wl,-rpath,/opt/homebrew/opt/zstd/lib"
elif [ -d /usr/local/opt/zstd ]; then
  EXTRA_CFLAGS="$EXTRA_CFLAGS -I/usr/local/opt/zstd/include"
  EXTRA_LDFLAGS="$EXTRA_LDFLAGS -L/usr/local/opt/zstd/lib -Wl,-rpath,/usr/local/opt/zstd/lib"
elif [ -d /nix/store ]; then
  ZSTD_DEV="$(find /nix/store -maxdepth 1 -type d -name '*-zstd-*-dev' 2>/dev/null | head -n 1 || true)"
  ZSTD_LIB_FILE="$(find /nix/store -maxdepth 3 \( -name 'libzstd.dylib' -o -name 'libzstd.so' \) 2>/dev/null | head -n 1 || true)"
  if [ -n "$ZSTD_DEV" ] && [ -n "$ZSTD_LIB_FILE" ]; then
    ZSTD_LIB_DIR="$(dirname "$ZSTD_LIB_FILE")"
    EXTRA_CFLAGS="$EXTRA_CFLAGS -I${ZSTD_DEV}/include"
    EXTRA_LDFLAGS="$EXTRA_LDFLAGS -L${ZSTD_LIB_DIR} -Wl,-rpath,${ZSTD_LIB_DIR}"
  fi
fi

if command -v pkg-config >/dev/null 2>&1 && pkg-config --exists sqlite3; then
  EXTRA_CFLAGS="$EXTRA_CFLAGS $(pkg-config --cflags sqlite3)"
  EXTRA_LDFLAGS="$EXTRA_LDFLAGS $(pkg-config --libs-only-L sqlite3)"
elif [ -d /nix/store ] && [ "$(uname -s)" = "Linux" ]; then
  SQL_DEV="$(find /nix/store -maxdepth 1 -type d -name '*-sqlite-*-dev' 2>/dev/null | head -n 1 || true)"
  SQL_LIB_FILE="$(find /nix/store -maxdepth 3 -name 'libsqlite3.so' 2>/dev/null | head -n 1 || true)"
  if [ -n "$SQL_DEV" ] && [ -n "$SQL_LIB_FILE" ]; then
    SQL_LIB_DIR="$(dirname "$SQL_LIB_FILE")"
    EXTRA_CFLAGS="$EXTRA_CFLAGS -I${SQL_DEV}/include"
    EXTRA_LDFLAGS="$EXTRA_LDFLAGS -L${SQL_LIB_DIR} -Wl,-rpath,${SQL_LIB_DIR}"
  fi
fi

CC_BIN="${CC:-clang}"
WRAP="$(mktemp)"
trap 'rm -f "$WRAP"' EXIT
cat > "$WRAP" <<EOF
#!/bin/sh
exec "$CC_BIN" $EXTRA_CFLAGS $EXTRA_LDFLAGS "\$@"
EOF
chmod +x "$WRAP"

cd "$REPO_ROOT"
export BLOOD_CC="$WRAP"
mkdir -p target

blood check bitter_logs cmd
blood lint bitter_logs cmd
blood test bitter_logs --show-output
blood build cmd.main --release -o target/bitter-logs
echo "Built: $REPO_ROOT/target/bitter-logs"
