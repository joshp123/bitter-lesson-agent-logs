#!/usr/bin/env bash
# Every check this repo has. There is no CI: .githooks/pre-commit runs this
# before each commit, and scripts/release.sh before each release. Run it inside
# `nix develop`, which has every tool it needs.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

for tool in go gofmt buf protoc-gen-go shellcheck gitleaks rg nix; do
  command -v "$tool" >/dev/null || { echo "check: $tool not found; run inside nix develop" >&2; exit 1; }
done

echo "check: gofmt, buf lint, generated code"
mapfile -t go_files < <(git ls-files '*.go')
unformatted=$(gofmt -l "${go_files[@]}")
[ -z "$unformatted" ] || { echo "check: run gofmt -w on: $unformatted" >&2; exit 1; }
buf lint proto
generated=$(mktemp -d)
buf generate -o "$generated"
if ! diff -r gen "$generated/gen" >/dev/null; then
  rm -r "$generated"
  echo "check: gen/ does not match proto/: run buf generate" >&2
  exit 1
fi
rm -r "$generated"

echo "check: go vet, go test"
go vet -tags gore2regex ./...
CGO_ENABLED=0 go test -tags gore2regex -count=1 ./...

echo "check: shellcheck"
shellcheck scripts/*.sh .githooks/*

# The flake pins the Go modules' hash: a change to go.mod or go.sum must update it.
if ! git diff --cached --quiet -- go.mod go.sum || [ "${CHECK_NIX_BUILD:-}" = 1 ]; then
  echo "check: nix build (Go modules changed)"
  nix build .#bitter-lesson-agent-logs --no-link
fi

echo "check: gitleaks and private patterns over the staged files"
# Private for anyone: private and Tailscale addresses, *.ts.net names, home
# folders with a real user name (/Users/you, /home/user and /home/example name
# nobody). Plus your own patterns (name, hosts, addresses; one regex per line)
# from .git/info/privacy-patterns, which is never committed.
patterns=(
  -e '(^|[^0-9.])10(\.[0-9]{1,3}){3}([^0-9]|$)'
  -e '(^|[^0-9.])(192\.168|172\.(1[6-9]|2[0-9]|3[01])|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7]))(\.[0-9]{1,3}){2}([^0-9]|$)'
  -e 'fd7a:115c:a1e[0]' -e '[A-Za-z0-9-]+\.ts\.net'
  -e '/(Users|home)/(?!(you|user|example)([^A-Za-z0-9._-]|$))[A-Za-z0-9._-]+'
)
personal="$(git rev-parse --git-common-dir)/info/privacy-patterns"
[ -f "$personal" ] && while IFS= read -r pattern; do
  case "$pattern" in ''|'#'*) ;; *) patterns+=(-e "(?i)$pattern") ;; esac
done < "$personal"
snapshot=$(mktemp -d)
git checkout-index --all --prefix="$snapshot/"
leaks=0
(cd "$snapshot" && gitleaks dir --no-banner --redact --log-level warn --config .gitleaks.toml .) || leaks=1
hits=$(cd "$snapshot" && rg --pcre2 --hidden -n --color=never "${patterns[@]}" .) || [ $? -eq 1 ] || leaks=1
rm -r "$snapshot"
[ -z "$hits" ] || printf 'check: private details in staged files:\n%s\n' "$hits" >&2
[ "$leaks" -eq 0 ] && [ -z "$hits" ] || exit 1
echo "check: all passed"
