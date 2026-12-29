# `bitter-logs` — Composable Lossless Agent Log Primitives (Blood v0.0.25)

`bitter-logs` is a single native Blood executable (linking system `libzstd` and `libsqlite3`, built from `workspace.blood` + `lib/` + `cli/`) in Anomaly Blood style with zero vendor, NAS, Tailscale, Nix, or harness lock-in.

## Five Orthogonal Unix Primitives

| Subcommand | Responsibility |
|---|---|
| `capture` | Streams local files in bounded 4 MiB windows through FastCDC + BLAKE3 into write-once `zstd` packfiles (`BLPACK01`, `--window-log` up to 27 = 128 MiB) and hash-chained Protobuf manifests. Preserves raw bytes (including untouched `.jsonl.zst` containers), POSIX mode, symlinks, empty directories, and generation lineage. Captures live SQLite WAL databases via pinned WAL read transactions and zero-disk `sqlite3_backup` into content-addressed 1,024-page `SqlitePageSegment` chunks (keeping manifests < 1 MiB even for 25+ GiB databases, including explicit handling of SQLite's >1 GiB lock-byte page), skips unchanged files (>64 KiB) and unchanged SQLite DBs (>64 KiB) via commit fingerprints (scanning all pages in memory when a DB mutates and writing only changed pages/segments), uses a per-stream rebuildable `streams/<stream>/chunks.sqlite` dedup index (~16 MiB RAM cap), and records explicit `UnresolvedGap` entries on missing roots, unreadable/unsearchable directories, `lstat`/path-length errors, hot rollback journals, or unstable concurrent mutations. |
| `replicate` | Transfers pending manifests and missing packs (`INVENTORY` -> `PUT_PACK` -> `COMMIT_MANIFEST`) and publishes manifests last over local directories or framed Protobuf over **SSH stdio** (`serve-stdio`), with exclusive per-stream writer locking, server-issued monotonic epoch fencing, expected-parent CAS, durable retry beyond `HEAD`, self-healing `HEAD` recovery, `HEAD`-bound `required_packs.txt` presence+size checks (rebuilding from manifests if missing/truncated/stale), explicit `--repair`, and optional `--prune-spool` (`--min-targets N`, default `1` for staging spools whose originals remain on disk; `2` when pruning without local originals) proving distinct `REPO_ID`, canonical `packs/` identity, and host-scoped pack `(dev, inode)` evidence while retaining per-stream `chunks.sqlite`. |
| `read` | Lists archived streams/generations (`--list`) or restores exact original bytes (`--out DIR` or `--file RELPATH`) by streaming regular files and SQLite snapshots directly to private staged files via `pwrite` + `F_FULLFSYNC`/`fsync` in O(1) RAM (bounded 2-pack cache), refusing non-empty output directories by default unless `--overwrite` is passed, verifying pack/chunk/full BLAKE3 and SQLite `PRAGMA integrity_check` (`PRAGMA quick_check` fallback only for app-defined custom collations). Hard-blocks on unknown `required_features` bits. |
| `verify` | Full O(1)-RAM streaming cryptographic audit of `HEAD` reconciliation, manifest hash chains, pack envelopes, decompression, chunk digests, and reconstructed file/SQLite digests with a bounded 2-pack cache, verifying each pack once (proves archive integrity; run `read` for SQLite `PRAGMA integrity_check` restorability). |
| `project` | Zero-polling, O(1)-RAM streaming cursor-driven projector consuming committed manifests past `.projection-cursor.pb` on the always-on SSD hub. Uses the generic `record_text` walker (Claude Code, Codex including `item_completed` and twin-echo multiset cancellation, Antigravity `transcript_full.jsonl` + spilled steps/tasks, `pi`, Claude Desktop, `queue-operation`, base64 `[image]`, NUL stripping, nested JSON tool results) and a streaming per-thread SQLite cursor (`BlT3Cursor`) for T3 databases, masking content and metadata secrets with pure-Blood gitleaks v8.30.1 (`third_party/gitleaks`), formatting local timestamps (`--timezone`), optional streaming Zstd compression of `tool-output-and-context/` (`--compress-tool-output`, searchable with `rg -z`), and truthful `status.txt`. Fails closed on unknown binary, unknown SQLite, and corrupt `.jsonl.zst` formats. |

## Config as Code (Zero TOML)

- **Compiled Blood:** import `bitter_logs` and construct a typed `bitter_logs.ArchiveConfig` ([lib/config.blood](../lib/config.blood)).
- **Nix Package & Typed Modules:** `packages.<system>.bitter-logs` ([nix/blood-package.nix](../nix/blood-package.nix)) builds the offline Blood binary inside Nix (`nix build .#bitter-logs`), and `nixosModules.bitter-logs` / `darwinModules.bitter-logs` ([nix/blood-module.nix](../nix/blood-module.nix)) validate options via `lib.types` and compile directly to binary Protobuf (`--config-pb`) via `protoc --encode` at build time.
- **Direct CLI Flags:** pass `--repo`, `--stream`, `--root`, `--to`, `--prune-spool`, and `--telemetry-jsonl` directly.

## Build, Lint & Test

With Nix:

```bash
nix build .#bitter-logs
```

Or locally with [Blood](https://github.com/anomalyco/blood) `v0.0.25`, `clang`, `libzstd`, and `libsqlite3`:

```bash
./scripts/build.sh
```

This runs `blood check bitter_logs cmd`, `blood lint bitter_logs cmd` (`0 findings`), all 36 Blood tests (including `pkg/verify` exhaustive BFS, 7 mutation gates, 1,000-seed swarm DST, and real on-disk conformance), and builds `target/bitter-logs`.
