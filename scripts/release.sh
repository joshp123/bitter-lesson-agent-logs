#!/usr/bin/env bash
# Builds a release on this machine; there is no CI. Runs every check, builds
# binaries for macOS and Linux on arm64 and amd64 without cgo, packs each with the
# shipper script and the skill, and writes SHA256SUMS, all under dist/<version>/.
# With --publish it then tags HEAD, pushes the tag and creates the GitHub
# release. Without it, it stops before anything leaves this machine.
#
#   scripts/release.sh v0.1.0 [--publish]
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

version=${1:-}
publish=0
[ "${2:-}" = "--publish" ] && publish=1
if ! [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || [ $# -gt 2 ] || { [ $# -eq 2 ] && [ "$publish" -eq 0 ]; }; then
  echo "usage: scripts/release.sh vMAJOR.MINOR.PATCH [--publish]" >&2
  exit 2
fi
for tool in go gh tar sha256sum; do
  command -v "$tool" >/dev/null || { echo "release: $tool not found; run inside nix develop" >&2; exit 1; }
done
if [ -n "$(git status --porcelain)" ]; then
  echo "release: commit or stash your changes first; a release is built from HEAD" >&2
  exit 1
fi
if git rev-parse -q --verify "refs/tags/$version" >/dev/null; then
  echo "release: tag $version already exists" >&2
  exit 1
fi

CHECK_NIX_BUILD=1 scripts/check.sh

# One renderer for the skill: the flake's, at the default local paths.
skill="$(nix build --no-link --print-out-paths .#skill)/SKILL.md"
if grep -n '@[A-Z_]*@' "$skill"; then
  echo "release: the rendered skill still has placeholders" >&2
  exit 1
fi

name=bitter-lesson-agent-logs
out="dist/$version"
if [ -e "$out" ]; then
  rm -r "$out"
fi
mkdir -p "$out"
# Archives carry the commit's time, so the same commit packs the same bytes.
commit_time=$(git log -1 --format=%ct)
native="$(go env GOOS)/$(go env GOARCH)"

for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  goos=${target%/*}
  goarch=${target#*/}
  stage="$out/${name}_${version}_${goos}_${goarch}"
  mkdir -p "$stage/skills/$name"
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -tags gore2regex \
    -ldflags "-s -w -X main.version=$version" -o "$stage/$name" .
  build_info=$(go version -m "$stage/$name")
  for setting in "CGO_ENABLED=0" "-tags=gore2regex" "GOOS=$goos" "GOARCH=$goarch"; do
    grep -q -- "$setting" <<< "$build_info" || { echo "release: $target binary lacks $setting" >&2; exit 1; }
  done
  if [ "$target" = "$native" ] && [ "$("$stage/$name" -version)" != "$version" ]; then
    echo "release: $target binary does not report $version" >&2
    exit 1
  fi
  install -m 0755 scripts/ship.sh "$stage/$name-ship"
  install -m 0644 "$skill" "$stage/skills/$name/SKILL.md"
  for doc in README.md LICENSE; do
    [ -f "$doc" ] && install -m 0644 "$doc" "$stage/$doc"
  done
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$commit_time" \
    -C "$out" -czf "$stage.tar.gz" "$(basename "$stage")"
  rm -r "$stage"
done
(cd "$out" && sha256sum ./*.tar.gz > SHA256SUMS)

echo "release: built $out:"
ls -l "$out"
if [ "$publish" -eq 0 ]; then
  echo "release: stopped before publishing. To publish: scripts/release.sh $version --publish"
  exit 0
fi

git tag -a "$version" -m "$name $version"
git push origin "$version"
gh release create "$version" --verify-tag --title "$name $version" --generate-notes "$out"/*.tar.gz "$out/SHA256SUMS"
