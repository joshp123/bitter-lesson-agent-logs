# Design & Architecture (`bitter-logs`)

This document explains the system design, storage physics, durability invariants, and rejected alternatives behind the Blood `v0.0.25` primitives on the `blood-primitives` branch. It is written for both engineers and coding agents inspecting or adapting the architecture.

## 1. Problem Statement

Coding agents generate tens to hundreds of gigabytes of session logs per machine across heterogeneous harnesses (append-only JSONL, pre-compressed `.jsonl.zst`, multi-directory tool-output/media caches, and multi-gigabyte WAL-mode SQLite databases). Copying those native trees directly onto a spinning-disk NAS with `rsync` and scanning them from another host fails on three physical limits:

1. **Metadata amplification vs. spinning disks.** Walking ~200,000 unpacked files over NFSv3 generates bursts of `GETATTR` / `ACCESS` / `READDIRPLUS` RPCs (observed at ~4,400 `GETATTR`/s) against 7,200 RPM drives rated at ~168 random-read IOPS at QD16. Even a small page-cache miss rate saturates the RAID array and starves unrelated workloads such as Time Machine.
2. **Write amplification on copy-on-write filesystems.** Default `rsync` rewrites an entire file to a temporary copy and renames it. Appending <1 MB to a 1.25 GB transcript triggers >1,400x logical write amplification (>2,100x physical with RAID5 parity), fragments Btrfs extents, and causes every filesystem snapshot to pin another full copy of the rewritten file.
3. **Unbounded local disk growth without safe eviction.** Naive age-based file deletion breaks active or resumable chats, orphans forked subagents and companion directories, and cannot shrink monolithic SQLite databases.

## 2. Five Orthogonal Unix Primitives

`bitter-logs` is a single native executable written in Blood `v0.0.25` (linking system `libzstd` and `libsqlite3`, with a minimal portable C shim for SQLite backup VFS and POSIX durability syscalls). It has zero hard dependency on Nix, Tailscale, Synology, or any specific agent harness.

| Command | Single Responsibility | Composes With |
| --- | --- | --- |
| `init` | Provision an immutable repository directory (`0700`) with a unique `REPO_ID` before using it as a replication or `serve-stdio` destination (prevents unmounted NAS paths from being auto-created locally). | Any local disk, SSD hub, or mounted NAS share. |
| `capture` | Streams local files through FastCDC + BLAKE3 and snapshots live SQLite databases via zero-disk `sqlite3_backup` into write-once Zstd packfiles and hash-chained Protobuf manifests (rejecting overlapping repo/root paths). | Any local directory; schema-blind to harness JSON layouts. |
| `replicate` | Transfers only missing or damaged packs and publishes manifests last over local directories or framed Protobuf on **SSH stdio** (`serve-stdio`). Optionally prunes confirmed local spool packs (`--prune-spool`). | Local disks, always-on SSD hubs, NAS hosts, cron/systemd/launchd. |
| `read` | Lists streams/generations (`--list`) or restores verified original bytes (`--out DIR` / `--file RELPATH`) using two-phase private staging and `PRAGMA integrity_check` on SQLite snapshots. | Pipes, scripts, or future harness-specific restore adapters. |
| `verify` | Audits `HEAD` reconciliation, manifest hash chains, pack BLAKE3 envelopes, Zstd decompression, chunk digests, and reconstructed file/SQLite digests with bounded pack-cache RAM. | Timers, restore drills, alerting webhooks. |
| `project` | Zero-polling incremental projector consuming committed manifests from `.projection-cursor.pb`, masking secrets with pure-Blood `gitleaks` (v8.30.1 rules), and emitting plain `conversation/` + `tool-output-and-context/` text for `rg`. | `rg`, SSH search workflows, complete receiver/hub nodes. |

**Kept strictly outside the archive core:**
- **Harness eviction (`reclaim`) and transparent cold resume (`hydrate`)** belong in a separate, explicitly authorised harness-policy layer so archive durability never depends on upstream harness internals. Both remain **disabled** in this increment.
- **Nix modules (`nix/blood-module.nix`)** are thin declarative wiring that validate options with `lib.types` and compile them to binary Protobuf (`--config-pb`) at build time. Non-Nix users run the exact same binary via CLI flags or compiled Blood config structs.

## 3. Three Honest Losslessness Guarantees

Conflating archived bytes, live database mirrors, and continuous filesystem capture produces false promises. `bitter-logs` separates them explicitly:

1. **Archived regular files, symlinks, and directories: 100% byte-exact, two-way reproducible.**
   - Every regular file is stored as unmodified original bytes. Existing compressed containers (such as Codex `.jsonl.zst`) are **never** decompressed and re-encoded in the canonical store; decoding happens only in derived `project` views.
   - Manifests preserve root-relative paths, POSIX file modes (including directory modes such as `0700`), symlinks, empty directories, and generation lineage.
   - Rewrites, truncations, and compactions produce new generations; prior generations remain immutable and restorable.
2. **SQLite databases: validated standalone logical snapshots (not physical `.db` + `-wal` + `-shm` mirrors).**
   - Copying a live `.db` alongside active `-wal` and `-shm` files risks torn or inconsistent state.
   - Instead, `capture` pins a WAL read transaction (`BEGIN DEFERRED` + `SELECT` on live WAL databases) and runs official `sqlite3_backup` into a zero-disk callback VFS (`bl_capture_vfs` in `lib/native/sys.c`, destination pager `cache_size = 16`, `journal_mode = OFF`), producing a self-contained consistent page image without touching disk for a staging copy. If a concurrent `VACUUM` or shrink ever restarts `sqlite3_backup` or violates exact contiguous page coverage (`0..page_count-1`), `capture` drops the partial entry and records an explicit `UnresolvedGap` rather than poisoning the archive.
   - On restore, `read --out DIR` creates any new outer output directory as `0700` (protecting restored transcripts regardless of process `umask`, while preserving original file/directory modes inside it), refuses non-empty output directories by default (requiring explicit `--overwrite` to replace existing files), streams pages directly to a private staged file via `pwrite` + `F_FULLFSYNC`/`fsync`, runs SQLite `PRAGMA integrity_check` (falling back to `PRAGMA quick_check` with a structural-parse collation hook **only** when a database schema uses an application-defined custom collation), and atomically publishes the verified database (cleaning stale sidecars only when `--overwrite` was authorised). For valid databases that require application-defined SQL functions, virtual tables, or extensions to pass `PRAGMA integrity_check`, `read --skip-sqlite-check` provides an explicit recovery path that still verifies 100% of pack, chunk, segment, page, and `full_blake3` digests.
   - **Cryptographic archive integrity vs. database restorability:** `verify` proves that archived manifests, packs, chunks, and captured SQLite page segments match their recorded BLAKE3 digests; `read` additionally materializes the standalone database and validates SQLite B-tree/schema restorability via `PRAGMA integrity_check` / `quick_check`.
   - Sidecar files (`-wal`, `-shm`, `-journal`) are skipped during capture **only** when they are regular files beside a sibling file carrying `"SQLite format 3\0"` magic; ordinary files ending in `-journal` and directories named `*-shm` are archived byte-exact.
3. **Continuous capture: best-effort with explicit gaps (not omniscient).**
   - Filesystem watchers (FSEvents/inotify) can drop events under overflow, short-lived files can vanish before reading, and an open file descriptor cannot block an in-place rewrite.
   - Every regular file capture checks `(dev, inode, size, mtime)` before and after streaming, retries up to 3 times on concurrent mutation, cleans up any orphan packs sealed by aborted attempts, and records an explicit `UnresolvedGap` in the manifest if stability cannot be achieved, if a configured root is missing, or if any directory listing or `lstat` call fails (e.g., `EACCES` on non-searchable directories or `ENAMETOOLONG` on oversized paths).
   - `read` fails closed on generations containing unresolved gaps unless `--allow-gaps` is passed explicitly.

## 4. On-Disk Storage Layout & Compression

```text
<repo>/                                       (0700)
├── REPO_ID                                   (0600, unique 64-hex repository identity)
├── packs/<2hex>/<pack_id>.pack               (0600, write-once immutable Zstd packfile)
├── manifests/<stream>/<epoch>/<seq>.pb       (0600, write-once hash-chained CommitBatch)
├── streams/<stream>/
│   ├── .writer.lock                          (0600, POSIX flock exclusive writer lock)
│   ├── epoch                                 (0600, monotonic server-issued writer_epoch)
│   ├── HEAD                                  (0600, "<epoch>:<seq>:<manifest_blake3>")
│   ├── required_packs.txt                    (0600, all direct + indirect pack IDs for stat-only checks)
│   ├── seen/<batch_id>                       (0600, durable commit point & retry receipt)
│   └── chunks.sqlite                         (0600, rebuildable per-stream dedup index)
└── tmp/                                      (0700, staging files; never published directly)
```

### Packfile Format (`BLPACK01`)

- **Chunking:** Regular files stream in bounded 4 MiB windows (`stream_read_bytes`) through FastCDC (16 KiB min / 64 KiB avg / 256 KiB max) and BLAKE3-256.
- **Compression:** Chunks are packed sequentially and compressed as one Zstd frame via `libzstd` with configurable `--zstd-level` (default 3) and `--window-log` (collector default 23 = 8 MiB; hub/archive up to 27 = 128 MiB with Long-Distance Matching enabled for `windowLog >= 24`). Placing related session chunks inside the same 32–128 MiB Zstd window captures cross-turn and cross-file repetition that per-message deduplication misses.
- **Envelope integrity:** `[16B header: "BLPACK01" + ver + codec + windowLog + level + payload_len] [zstd payload] [Protobuf PackFooter] [4B footer_len LE] [4B reserved] [32B BLAKE3 over entire preceding file]`. The footer and full-file BLAKE3 trailer are written **before** `F_FULLFSYNC`/`fsync` and atomic no-clobber link publication.
- **Per-stream pack isolation:** Each stream owns its own rebuildable `streams/<stream>/chunks.sqlite` (32-byte binary BLOB keys, `WITHOUT ROWID`, `PRAGMA cache_size = -16384` ≈ 16 MiB RAM cap). Deduplicating strictly within a stream prevents cross-stream data disclosure when replicating a single stream and prevents pruning one stream from breaking another.

### Segmented Incremental SQLite Snapshots

A 25+ GiB database (such as a large T3 `statev2.sqlite`) has ~6.85 million 4 KiB pages. Putting `SqlitePageRef` entries directly inside `CommitBatch` would produce an ~862 MiB manifest, exceeding the 256 MiB protobuf and RPC frame cap.

Instead:
- Pages are partitioned into content-addressed **1,024-page `SqlitePageSegment` chunks** stored inside packs. A 6.85M-page database references only ~6,690 `ChunkRef`s in `CommitBatch` (~670 KiB–1 MiB manifest).
- Segments `> 0` are sealed and dropped from memory as soon as all 1,024 pages finish, keeping capture RAM bounded.
- Restore (`read`) and audit (`verify`) stream both regular files and SQLite snapshots directly chunk-by-chunk and segment-by-segment with a 2-pack bounded cache (~64 MiB max) and direct `pwrite` output so multi-gigabyte transcripts and databases never allocate a full-file buffer in RAM. `verify` checks each pack once and reuses its decompressed buffer directly from the cache.
- Unchanged SQLite databases larger than 64 KiB are skipped in milliseconds with zero page reads via a **commit fingerprint** hashing `(inode, size, mtime, ctime, mode, main DB header[0..100], WAL header[0..32], WAL ctime, SHM WAL-index header[0..136], journal size/mtime/ctime)`, catching commits even inside a pre-allocated 128 MiB WAL (`journal_size_limit`) or in-place replacements that preserve mtime. Small SQLite databases (`<= 64 KiB`) always snapshot directly. **When a SQLite database does mutate**, `sqlite3_backup` currently scans all pages in memory (zero temp-disk copy) and writes only changed pages and changed 1,024-page segments to packs (see Section 9 for the WAL-frame tailing roadmap).
- Databases larger than 1 GiB (`0x40000000` bytes) omit SQLite's reserved lock-byte page (`1,073,741,824 / page_size`), which `sqlite3_backup` deliberately skips; coverage validation accounts for that reserved page explicitly and sparse/truncated `ftruncate` restore zero-fills it as SQLite requires.
- Restored WAL-mode databases without `-wal`/`-shm` sidecars are read cleanly via SQLite URI `?immutable=1` fallback **only** when the database header carries WAL-mode version bytes `(2, 2)` and both `-wal` and `-journal` are absent or empty. Rollback-journal databases with a non-empty hot `-journal` never fall back to `?immutable=1`; they fail closed as an explicit `UnresolvedGap` rather than archiving uncommitted transactions.

## 5. DDIA Crash-Safe Commit, Fencing & Replication Protocol

### Durability & ARIES-Style Commit Point

1. **Exclusive stream writer locking:** Every stream acquires a POSIX `flock(LOCK_EX)` lock (`streams/<stream>/.writer.lock`) across crash reconciliation, epoch issuance, capture, manifest commit, and orphan pack cleanup (and on receivers across `GetHead` reconciliation and `CommitManifest`), preventing concurrent writers from racing recovery. The kernel releases `flock` automatically on process crash or `SIGKILL`.
2. **Write-before-publish:** Pack files and manifests are written to `tmp/` (`0600`), flushed with `.Stable` (`F_FULLFSYNC` on local APFS/macOS, `fsync` on local Linux filesystems), published with atomic no-clobber hardlink (`link` + `unlink`, returning `.AlreadyExists` on collision rather than overwriting), and followed by parent-directory `fsync`. Because older NFSv3/Btrfs kernels have known directory-fsync and power-loss quirks, the always-on local-SSD hub owns live receiver state while a spinning-disk NAS holds immutable packs audited by periodic `verify` scrubs.
3. **Never ignore no-clobber collisions:** If a manifest or `seen` slot already exists, its on-disk bytes are read and compared against the expected digest; conflicting bytes fail closed (`BrokenManifestChain`).
4. **Commit point at `seen/<batch_id>`:** `store_commit_manifest` persists `epoch`, publishes the immutable manifest, writes `seen/<batch_id>`, and updates `HEAD`.
   - Crash **after** `seen/<batch_id>` and **before** `HEAD`: `reconcile_interrupted_stream_head` verifies the hash chain and rolls `HEAD` forward cleanly.
   - Crash **after** manifest write and **before** `seen/<batch_id>` (strictly one tail manifest at `HEAD + 1` with intact `epoch`): rolled back cleanly by unlinking that single uncommitted tail file.
   - Missing stream metadata (e.g., `streams/<id>` moved/deleted while manifests exist): `list_streams` unions `streams/` and `manifests/`, so both `verify` and `capture` fail closed without deleting history.
5. **Fencing, CAS, and receipt binding:**
   - Monotonic `writer_epoch` fences stale writers.
   - `expected_parent_digest` and `sequence == head.sequence + 1` prevent split-brain forks.
   - Durable `seen/<batch_id>` lookup answers retries idempotently even after `HEAD` has advanced, while strictly verifying that `seen_seq == batch.sequence`, `seen_digest == blake3(manifest)`, and the committed manifest file + all referenced packs remain intact on disk.

### Incremental Replication, Non-Destructive Repair & Spool Pruning

```text
Hub-and-spoke topology (zero NAS metadata storms, near-zero workstation staging spool):
  [Workstation / Laptop] ──SSH stdio──▶ [Always-on SSD Hub]   (full archive + projection + rg)
                                              │
                                       quiet-window batch
                                              ▼
                                        [Spinning-Disk NAS]   (write-once packs only, zero NFS walks)
```

> **Staging spool vs. original-file durability:** Dropping temporary workstation staging packs (`--prune-spool --min-targets 1`, the default) while original harness logs remain untouched on the workstation still preserves two independent physical machines (workstation originals + hub NVMe). When pruning without local originals (or evicting cold originals in Phase 2), require `--min-targets 2` so both hub and NAS hold verified copies first.

- **Delta manifests & zero-change no-ops:** When nothing changed since `HEAD`, `capture` writes zero manifests and zero packs. When 1 file out of 1,000 changes, `capture` emits a delta manifest (`is_delta = true`, `deleted_paths`) and checkpoints a full manifest every 64 generations.
- **Cursor-based replication:** `replicate` queries `GetHead` first, transfers only manifests with `sequence > dst_head.sequence`, and transfers only packs referenced by pending manifests (`INVENTORY` -> `PUT_PACK` -> `COMMIT_MANIFEST`). Note that `replicate` and `project` currently read a stream's manifest files (compact protobuf metadata) to verify the chain and select pending generations, while transferring zero already-present packs and projecting only batches past `.projection-cursor.pb`. On receiver commit and pre-prune checks, the receiver derives the authoritative required pack set directly from the stream's manifest chain (reading SQLite segment-index packs to enumerate indirect page packs, while stat-checking persisted byte sizes in `required_packs.txt` for unchanged page packs and cryptographically verifying any pack absent from the size cache). Running `replicate --repair` cryptographically verifies every direct and indirect historical pack against the authoritative manifest chain. Idle runs with zero pending manifests and zero local spool packs transfer 0 bytes and check 0 packs.
- **Non-destructive corrupt-pack repair:** `INVENTORY` verifies full-file BLAKE3 strictly read-only and never deletes a damaged destination file. `store_put_pack` atomically replaces a damaged destination pack via `rename` + `sync_dir` **only after** an intact replacement pack has been received, verified, and fsynced to `tmp/`. Periodic `verify` scrubs detect silent same-length bit-rot in untouched historical packs; `replicate --repair` checks and repairs all local packs held in the source against a destination.
- **Strict spool-pruning preconditions (`--prune-spool`):**
  1. **Independently provisioned targets required:** Both `replicate` and `serve-stdio` require every target repository to already exist with a valid `REPO_ID` (provisioned once via `bitter-logs init --repo DIR`), so an unmounted NAS mountpoint or missing path can never be auto-created on the local root filesystem and mistaken for a replica.
  2. **Configurable target quorum (`--min-targets N`):** `--prune-spool` defaults to `--min-targets 1` for workstation staging spools whose original harness logs stay on local disk, and accepts `--min-targets 2` (also enforced by a build-time Nix assertion via `minTargetsForPrune`) whenever pruning without local originals. Each target must prove a distinct `REPO_ID`, distinct host-scoped canonical `packs/` identity, and distinct underlying pack `(host, dev, inode)` (blocking symlink aliases, shared `packs/` directories, and same-host hardlinked packs).
  3. Source manifest chain verified before reading or sending anything.
  4. Every target verifies every chunk/file/SQLite `full_blake3` in new commits, confirms every direct and indirect historical pack in `required_packs.txt` exists on disk with its exact expected byte length (rebuilding and cryptographically verifying all historical packs if `required_packs.txt` is absent or damaged), and returns a commit receipt matching exact `(sequence, digest)`.
  5. Any pack still referenced by an un-replicated sibling stream in the source spool is protected from pruning.

### Formal Verification & Fault-Injecting DST (`pkg/verify`)

The commit, crash-recovery, epoch-fencing, expected-parent CAS, bit-rot repair, ENOSPC fail-closed, and dual-target spool-pruning protocol (invariants **I1–I7**) is specified as a pure deterministic state machine in [lib/protocol_model.blood](lib/protocol_model.blood) and verified in [lib/protocol_verify_tests.blood](lib/protocol_verify_tests.blood) using Blood's `pkg/verify`:

1. **Exhaustive BFS (`.Proved`):** `Spec.try_explore` exhaustively explores the dual-target state space (including aliased-target storage, volatile page cache vs. durable `F_FULLFSYNC`, crashes before and after `seen/`, dropped ACKs, epoch bumps, ENOSPC, minority bit-rot, and pruning) and asserts `.Proved` (never `.Bounded`).
2. **Mutation gates (`verify.breaks`):** Seven deliberate protocol bugs (pruning on 1 target, skipping epoch fencing, skipping parent CAS, pruning aliased targets, committing before pack durability, dropping durable `seen/` on crash, and committing/pruning under ENOSPC) must all return `.Violated`; a surviving mutant fails the build.
3. **1,000-seed swarm DST (`verify.simulate_with` + `ReachTracker`):** Runs 1,000 deterministic fault-injected seeds across multi-generation lifecycles with `ReachTracker.assert_all()` proving every fault, recovery, and prune site was actually exercised.
4. **On-disk conformance:** Replays every reachable edge of `StoreCommitModel` directly against the real on-disk `lib/store.blood` (`store_commit_manifest`, `reconcile_interrupted_stream_head`, `issue_writer_epoch`) so implementation and model cannot drift apart.

Formal protocol verification proves safety invariants of the commit/replication state machine; it does **not** catch upstream log schema drift, shell-quoting bugs, or unbounded whole-file RAM buffering. Those are covered separately by real-data differential parity checks against the v0.1 Go projector, streaming resource bounds, and end-to-end SSH transport tests.

### Offline Travel & Disk-Reserve Policy

- **Zero network dependency on capture:** `capture` writes strictly to the local collector spool (`repo_dir`), so roaming laptops work offline across flights and flaky links without ever stalling agent harnesses or mounting remote filesystems. When connectivity returns, `replicate` resumes from the remote `GetHead` cursor and replays only pending manifests and missing packs.
- **Offline disk reserves, resumable bootstrap & zero-write spool backoff:** `capture` enforces configurable `--min-free-mb` (via `statvfs`, Nix default `packPolicy.minFreeMiB = 2048`) and `--max-spool-mb` (`packPolicy.maxSpoolMiB`) before sealing packs and before committing manifests so offline travel cannot fill a laptop SSD, while never relaxing the two-independent-replica durability invariant required before pruning. When a multi-file bootstrap exceeds `--max-spool-mb` after sealing at least one new file cleanly, `capture` commits the captured prefix with explicit `spool_cap_deferred` gaps so `replicate --prune-spool` drains those packs and the next `capture` resumes until `gaps == 0`. When a single incompressible file or database increment exceeds `--max-spool-mb` (so 0 new files fit), `capture` cleans up uncommitted packs, writes a backoff marker (`streams/<stream>/.spool_cap_blocked`), and skips further pack writes (0 bytes written to SSD) until `--max-spool-mb` is raised, spool space is freed, or the source tree changes. **Capacity planning:** size `--max-spool-mb` above the compressed size of the largest single file or database increment plus manifest overhead (`0` disables the spool cap while keeping `--min-free-mb` active). Both NixOS and nix-darwin runners invoke `capture`, `project`, and `replicate` with independent exit codes so hitting an offline cap never prevents `replicate --prune-spool` from draining the backlog on reconnect.
- **Self-healing dedup index & repair scrubbing:** `open_chunk_index` automatically purges stale dedup index entries referencing missing local packs that were never confirmed pruned (`packs/.confirmed_pruned`), so recapture re-packs lost local data cleanly. Running `replicate --repair` cryptographically verifies every direct and indirect historical pack on each destination (including already-pruned packs), catching same-size bit-rot before allowing pruning or reporting repair success.

## 6. Zero-Polling Search Projection & Privacy

- **Where `project` runs:** Always run `project` on an **always-on local-SSD hub** that holds the complete multi-machine archive, never on roaming collector laptops/workstations (which prune local spools) and never on a spinning-disk NAS (where `rg` walks and T3 thread updates would thrash HDDs).
- **Cursor-driven & generic extraction (`lib/record_text.blood`):** `project` advances strictly through committed manifests (`<= head.sequence`) tracked in `.projection-cursor.pb` without walking the archive tree. Rather than hardcoding per-app JSON shapes, [lib/record_text.blood](lib/record_text.blood) walks every text field except named envelope/ID metadata (matching Go `record_text.go`), covering Claude Code, Codex (`response_item`, `event_msg`, `item_completed` `CommandExecution`/`McpToolCall`/`FileChange`/`Reasoning`/`AgentMessage`/`UserMessage`, twin-echo multiset cancellation), Antigravity (`USER_INPUT`/`PLANNER_RESPONSE`/`GENERIC`/`SYSTEM_MESSAGE`/`ERROR_MESSAGE`/`CHECKPOINT` replay, `thinking`/`tool_calls`/`args`, `created_at` timestamps, `transcript_full.jsonl`-only filtering plus spilled `.system_generated/steps/*.txt` and `.system_generated/tasks/*.log`), `pi` (`toolCall`/`toolResult`/`details`), Claude Desktop (`_audit_timestamp`, `tool_use_result`), `queue-operation`, base64 `[image]` collapsing, NUL/control-byte stripping, nested JSON tool-result unpacking (`walk_json_file`), local RFC3339 timestamps (`YYYY-MM-DD HH:MM:SS±HH:MM`, configurable via `--timezone`), optional streaming Zstd compression of `tool-output-and-context/` (`--compress-tool-output`, searchable with `rg -z` while keeping `conversation/` uncompressed), and truthful `status.txt`.
- **Pure-Blood secret masking:** Vendors MIT-licensed `gitleaks-blood` (`third_party/gitleaks`, gitleaks v8.30.1 rules) upgraded to Blood `v0.0.25`. Multi-pass replacement masks content and metadata fields (`timestamp`, `role`, thread headers, lineage) plus a 16 KiB newline-aligned sliding overlap window across 256 KiB flush boundaries so multiline secrets (such as PEM private keys) are scanned whole before any byte is written.
- **O(1)-RAM streaming across `.jsonl`, `.jsonl.zst`, and T3 SQLite:**
  - Both plain `.jsonl` and compressed `.jsonl.zst` files stream directly chunk-by-chunk from archive packs (`BlZstdStream` push/pull decoder for `.zst`, zero whole-file buffer, bounded 16-byte BLAKE3 dedup hashes), verifying chunk and full-file BLAKE3 before atomic publication.
  - Before materializing any SQLite snapshot, `project` walks only the `sqlite_master` B-tree in RAM from Page 1 (typically 1–15 pages, **0 bytes written to SSD**) and immediately withholds non-T3 SQLite databases.
  - For T3 databases, `project` maintains a private materialized cache in `<repo>/tmp/sqlite-cache/` (verified by `cache_blake3`, patched in place via `pwrite` for changed pages only), then streams threads **one thread at a time** via an index-backed merge-join cursor (`BlT3Cursor`, `PRAGMA cache_size = -8192`, `ORDER BY thread_id, created_at, message_id` with zero temp B-tree and zero 512 MiB whole-DB cap). Each thread is merged monotonically by stable `message_id` (in secret-masked `<repo>/tmp/t3-state/`), masked, published atomically, and dropped from RAM before reading the next thread.
- **Fail-closed privacy:**
  - All repository, staging, and projection directories are created `0700` and files `0600` (independent of process `umask`).
  - Materialized SQLite caches for T3 projection live strictly inside private `<repo>/tmp/sqlite-cache/` (never inside the searchable projection output tree) and self-heal automatically if missing or damaged.
  - Unknown binary files, unknown non-T3 SQLite schemas, and corrupt/truncated `.jsonl.zst` files stay privately archived with projection withheld (`withheld` count) so a single unreadable artifact never stalls later generations.
  - Projection walks every path segment under `output_dir` with `lstat` and refuses to follow symlinks.
  - `nix/blood-module.nix` asserts that `projection.enable` cannot be combined with `pruneSpoolAfterReplicate` on the same node, because incremental SQLite/delta projection requires a complete repository (run `project` on the receiver/hub).

## 7. Config as Code & Schema Evolution

- **No TOML configuration files.** Configure either directly in compiled Blood (`lib/config.blood`), via CLI flags, or via typed Nix modules (`nix/blood-module.nix`) that validate options at eval time and compile to binary Protobuf (`--config-pb`) using `protoc --encode` against `proto/bitter_lesson_agent_logs/v1/archive.proto`.
- **Offline Nix package:** `nix/blood-package.nix` pins Blood `v0.0.25` by SHA-256 and caches `package.lock` dependencies in a fixed-output derivation so `nix build .#bitter-logs` compiles and runs all 36 Blood tests (including `pkg/verify`) offline inside the Nix sandbox. Hub nodes leave `replicateStream = null` (default) to forward all incoming workstation streams automatically; both NixOS and nix-darwin modules support optional `projection.enable` (with `timezone`, `humanLabel`, `streams`, and `compressToolOutput`) and build-time assertions blocking `projection.enable && pruneSpoolAfterReplicate`.
- **Forward & backward compatibility:**
  - Protobuf field numbers are append-only; unknown optional fields round-trip via `proto.UnknownFields`.
  - Explicit presence (`optional bool`) ensures `false` flags survive Proto3 wire encoding.
  - **Mandatory feature bitmask (`required_features`):** Segmented SQLite manifests set `FEATURE_SQLITE_SEGMENTS` (bit 0) and delta manifests set `FEATURE_DELTA_MANIFESTS` (bit 1). Older readers that do not recognize a set bit hard-block with `UnsupportedRequiredFeatures` rather than silently restoring partial or empty data.
  - Wire `HELLO` negotiates protocol version and maximum Zstd window log across heterogeneously upgraded hosts.

## 8. Rejected Alternatives (and Why)

| Alternative | Why Rejected |
| --- | --- |
| Raw unpacked files on NAS via `rsync` | Triggers 197k-file `GETATTR` storms on spinning HDDs and >1,400x Btrfs/RAID5 rewrite amplification. |
| Re-encoding existing `.jsonl.zst` in canonical store | Destroys byte-exact losslessness of original containers. Keep original bytes; decode only in derived `project`. |
| Transparent virtual filesystems (macOS File Provider, FSKit, FUSE-T) | File Provider breaks SQLite WAL (~16 s/write) and wedges at >150k files; FSKit requires signed system extensions with fsync caveats; FUSE-T bypasses advisory locks and hangs under concurrent readers. |
| Symlinking live harness dirs to NFS/SMB | `mount_nfs` hangs uninterruptibly (state-U) on travel/sleep; SQLite does not support WAL over network filesystems. |
| Naive age-based local file deletion | Breaks open/pinned threads, companion directories (`subagents/`, `file-history/`, `generated_images/`), and forked subagent lineage. |
| Enabling T3 `deleteOldToolCalls` before archive-gated retention | `StepRetention.ts` permanently deletes entire items, positions, file changes, and searches; periodic snapshots cannot cover pruning during offline outages. |
| Litestream as the primary archive engine | Designed for rolling point-in-time recovery (24h default retention), injects `_litestream_*` tables into live app DBs, raises `journal_size_limit`, and stages multi-GB boundary snapshots locally. |
| Full Lean/TLA+ proofs or per-block blockchain ledgers | Proof porn that costs more complexity than the code it guards; prefer pure core + executable invariants + adversarial crash/corruption tests. |

## 9. Known Limitations & Next Phase

This increment (`blood-primitives`) delivers and verifies the lossless archive, replication, verification, restore, and masked projection primitives. The following remain explicitly out of scope until the next phase:

1. **Live local source reclamation & native chat resume remain disabled (explicit resume failure modes).** `--prune-spool` reclaims only local archive staging packs after multi-target verification; it does **not** delete original harness files under `~/.claude`, `~/.codex`, or `~/.t3`. Deleting live originals safely without breaking chat resume must solve five concrete failure modes first:
   - *Active writer races:* Codex uses a two-lock rollout protocol (`writer_lock.rs`), and pure open-fd/stat checks cannot prevent a TOCTOU reopen milliseconds after unlink without a verified hydrator or cooperative harness lease.
   - *Hidden companion dependencies:* Resuming a session can depend on `<id>/subagents/`, `file-history/<id>`, `session-env/<id>`, Codex `generated_images/<id>/` and `rollout-images/images_1.sqlite`, T3 `attachments/<id>.*`, and Antigravity `conversations/*.db` + `brain/<id>/` bundles.
   - *Open/pinned & cross-machine lineage:* Open/unsettled T3 threads and forked subagent ancestors must stay locally pinned until explicitly settled and backed by a verified hydrator.
   - *Offline cold-resume failures:* Once a session is evicted locally, attempting to resume it offline must fail fast with a clear hydrator state rather than silently creating a blank session or hanging on a network mount.
   - *Monolithic SQLite databases:* Multi-gigabyte `statev2.sqlite` and `thread_history_1.sqlite` databases cannot be reclaimed by file-age eviction at all; shrinking them requires harness-native retention coordinated with verified archive receipts.
2. **SQLite mutation read amplification & receiver incremental verification.** Unchanged SQLite databases (>64 KiB) read 0 pages, mutated databases write only changed pages/segments, non-T3 SQLite databases are withheld purely in RAM with 0 bytes written to disk, and `read`, `verify`, and `project` now all stream regular files, `.jsonl.zst`, and T3 SQLite threads in bounded O(1) RAM (measured on a real 409 MiB Codex `.jsonl`: `verify` 137.5 MiB RSS, `read --out` 140.2 MiB RSS, `project` 225.7 MiB RSS; real 1,000-thread / 97 MiB live T3 slice: `project` 110.0 MiB cold / 63.2 MiB incremental RSS). However, when a SQLite database mutates, `sqlite3_backup` currently scans all pages in memory (zero temp-disk copy), receiver `CommitManifest` verification rereads unchanged historical SQLite page packs referenced by the mutated database entry to validate `full_blake3`, and `replicate` / `project` load stream manifest metadata before filtering by cursor. Default Nix timer intervals are set conservatively to 15 minutes (`"15min"` / `900s`); WAL-frame incremental capture tailing and incremental receiver verification remain future optimizations.
3. **Offsite copy.** Current replication targets local directories and SSH stdio hosts. An optional third encrypted offsite replica (e.g., client-side `age`-encrypted copy of immutable packs to a Storage Box or object bucket) layers directly on top of the write-once `packs/` + `manifests/` tree with zero format changes.
