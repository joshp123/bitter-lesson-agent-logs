# Bitter Lesson Agent Logs (`blood-primitives`)

Composable, lossless Unix primitives in [Blood](https://github.com/anomalyco/blood) `v0.0.25` for archiving, replicating, verifying, restoring, and secret-masked searching of AI coding agent logs across machines.

[Design & Architecture](DESIGN.md) · [CLI & Primitive Reference](docs/blood-primitives.md) · [Wire Schema](proto/bitter_lesson_agent_logs/v1/archive.proto) · [Nix Module](nix/blood-module.nix)

> [!WARNING]
> **Active proof-of-concept branch (`blood-primitives`).**
> Built on pre-alpha Blood `v0.0.25`. Live deletion of original harness logs and transparent cold chat resume remain **disabled** until the harness reclaim/hydrate gate is built and verified. The stable v0.1 Go shipper and projector remain on `main` (and continue to pass `scripts/check.sh` here).

## Why this exists

Memory features, compaction summaries, and wikis drop detail and go stale. The raw transcript is ground truth: keep the original bytes losslessly in write-once compressed packs, replicate them incrementally over SSH, and project a disposable, secret-masked plain-text view that coding agents search with `rg`.

For the full engineering rationale — spinning-disk Btrfs physics, FastCDC + long-window Zstd packing, segmented SQLite snapshots, DDIA crash-safe fencing and ARIES commit points, config-as-code in Blood/Nix Protobuf, and why File Provider/FUSE/NFS symlinks and naive age eviction were rejected — read **[DESIGN.md](DESIGN.md)**.

## Five orthogonal primitives

`bitter-logs` compiles to one ~2.2 MB native executable with zero lock-in to Nix, Tailscale, Synology, or any specific agent harness:

| Primitive | What it does |
| --- | --- |
| `bitter-logs capture` | Streams files and single-file roots in 4 MiB windows through FastCDC + BLAKE3 and snapshots live WAL SQLite databases via zero-disk `sqlite3_backup` into immutable `zstd` packfiles (`BLPACK01`) and hash-chained Protobuf delta manifests. |
| `bitter-logs replicate` | Transfers only missing or damaged packs and commits manifests last over local directories or framed Protobuf on **SSH stdio** (`serve-stdio`), with monotonic epoch fencing, non-destructive repair, and optional `--prune-spool` (`--min-targets N`, default `1` for staging spools whose originals remain on disk; `2` when pruning without local originals). |
| `bitter-logs read` | Lists streams/generations (`--list`) or restores verified original bytes (`--out DIR` / `--file RELPATH`) by streaming regular files and SQLite snapshots directly to private staged files (`pwrite` + `F_FULLFSYNC`/`fsync`, bounded 2-pack cache) with `PRAGMA integrity_check` on SQLite snapshots. |
| `bitter-logs verify` | Full O(1)-RAM streaming cryptographic audit of `HEAD`, manifest chains, pack BLAKE3 envelopes, Zstd decompression, chunk digests, and reconstructed file/SQLite digests (verifying each pack once). |
| `bitter-logs project` | Cursor-driven, O(1)-RAM streaming projector with generic `record_text` extraction (Claude Code, Codex `item_completed`, Antigravity `transcript_full.jsonl` + spilled steps/tasks, pi, Claude Desktop, T3 SQLite per-thread cursor), pure-Blood `gitleaks` masking (v8.30.1 rules), local timestamps (`--timezone`), optional Zstd cold compression for `tool-output-and-context/` (`--compress-tool-output`, searchable with `rg -z`), and truthful `status.txt`. |

## Quickstart

### Build with Nix (offline sandbox + full Blood test suite)

```sh
nix build .#bitter-logs
./result/bin/bitter-logs --help
```

### Build locally with Blood `v0.0.25`

Requires [Blood](https://github.com/anomalyco/blood) `v0.0.25`, `clang`, `libzstd`, and `libsqlite3`:

```sh
blood pkg fetch
./scripts/build.sh
./target/bitter-logs --help
```

`./scripts/build.sh` runs `blood check`, `blood lint` (`0 findings`), all 36 Blood tests (including `pkg/verify` exhaustive BFS, 7 mutation gates, 1,000-seed swarm DST, and on-disk conformance), and builds `target/bitter-logs`.

### Run an isolated round-trip

```sh
# 1. Provision destination repositories once (so unmounted paths fail closed instead of auto-creating)
bitter-logs init --repo /tmp/demo-hub
bitter-logs init --repo /tmp/demo-nas

# 2. Capture local harness directories into a private (0700/0600) local spool
bitter-logs capture \
  --stream workstation \
  --repo /tmp/demo-spool \
  --root claude=/path/to/claude-projects \
  --root codex=/path/to/codex-sessions

# 3. Replicate to an always-on hub (or >=2 targets with --min-targets 2) and prune local staging packs
bitter-logs replicate \
  --from /tmp/demo-spool \
  --to /tmp/demo-hub \
  --prune-spool

# 4. Forward hub archive to NAS (write-once packs only)
bitter-logs replicate \
  --from /tmp/demo-hub \
  --to /tmp/demo-nas

# 5. Verify every manifest, pack, chunk, and SQLite snapshot cryptographically
bitter-logs verify --repo /tmp/demo-nas

# 6. Project masked plain text on the hub for rg (uncompressed conversation/, optional zstd tool outputs)
bitter-logs project --repo /tmp/demo-hub --out /tmp/demo-history --compress-tool-output
rg "flaky test" /tmp/demo-history/conversation
rg -z "exit status" /tmp/demo-history/tool-output-and-context

# 7. Restore an exact generation (refuses non-empty --out by default; pass --overwrite if intended)
bitter-logs read --repo /tmp/demo-nas --stream workstation --out /tmp/restored
```

## Config as code (zero TOML)

- **Compiled Blood:** construct a typed `bitter_logs.ArchiveConfig` ([lib/config.blood](lib/config.blood)).
- **Typed Nix modules:** `darwinModules.bitter-logs` and `nixosModules.bitter-logs` ([nix/blood-module.nix](nix/blood-module.nix)) validate options via `lib.types` and compile directly to binary Protobuf (`--config-pb`) with `protoc --encode` at build time:

```nix
{ inputs, ... }:
{
  imports = [ inputs.bitter-lesson-agent-logs.nixosModules.bitter-logs ];

  services.bitter-logs = {
    enable = true;
    user = "archive";
    streamId = "hub";
    repoDir = "/var/lib/bitter-logs/archive";
    projection = {
      enable = true;
      outputDir = "/var/lib/agent-history";
    };
  };
}
```

## Repository layout

| Path | Contents |
| --- | --- |
| [DESIGN.md](DESIGN.md) | Full architecture, storage physics, durability protocol, rejected alternatives, and known limitations. |
| [workspace.blood](workspace.blood), [blood-lint.json](blood-lint.json) | Blood `v0.0.25` workspace manifest and strict lint config (`lexicon: true`). |
| [lib/](lib/) | Core Blood library (`capture`, `store`, `pack`, `cdc`, `replicate`, `read_verify`, `project`, `record_text`, `protocol_model`, `protocol_verify_tests`, `proto_codec`, `telemetry`, `config`, `archive_tests.blood`, and minimal C shim `native/sys.c`). |
| [cli/](cli/) | Thin Unix CLI (`bitter-logs`) dispatching to `bitter_logs`. |
| [proto/](proto/bitter_lesson_agent_logs/v1/archive.proto) | Canonical Protobuf 3 schemas (`ArchiveConfig`, `CommitBatch`, `SqlitePageSegment`, `PackFooter`, SSH RPC). |
| [third_party/](third_party/) | Vendored MIT pure-Blood `gitleaks` + `goregexp` (v8.30.1 ruleset, upgraded to Blood `v0.0.25`). |
| [nix/](nix/) | Offline Blood package derivation ([blood-package.nix](nix/blood-package.nix)), typed NixOS/nix-darwin modules ([blood-module.nix](nix/blood-module.nix)), and v0.1 Go modules. |
| [scripts/](scripts/) | `build.sh` (Blood check/lint/test/release) and `check.sh` (Go/buf/shellcheck/gitleaks/privacy pre-commit gate). |

## Verification

Run both verification suites before pushing:

```sh
./scripts/build.sh                 # Blood check, lint (0 findings), 36 native + pkg/verify tests, release binary
nix build .#bitter-logs            # Offline Nix sandbox build + full checkPhase
nix develop -c ./scripts/check.sh  # gofmt, buf lint/gen, go vet/test, shellcheck, gitleaks, privacy scan
```

## License

MIT. See [LICENSE](LICENSE).
