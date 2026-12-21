# Reliability Invariants & Upgrade Guide

This document records the permanent data-integrity invariants for this Cloudreve fork and the operational implications of upgrading an existing deployment.

## Permanent Project Invariants

Future changes, upstream rebases, and bug fixes MUST uphold these guarantees:

1. **Never silently corrupt, omit, or destroy user data.** Failed directory enumerations, partial batches, hash mismatches, and storage errors must surface explicitly.
2. **Preserve original file timestamps and metadata.** Non-content operations (rename, move, copy, trash, restore, permissions, tags, metadata extraction, thumbnails, refcount updates, relocation) must never alter logical source modification or creation timestamps.
3. **Never report success for incomplete operations.** Upload finalization, batch moves/copies/restores, and folder uploads must distinguish complete success, in-progress/retryable states, skipped items, failures, and cancellations.
4. **Failed replacements must preserve existing files.** Move/copy overwrites, version replacements, and cancellations must be transactional so quota failures, competing locks, or DB errors leave original source and destination intact.
5. **Deduplication must preserve content integrity and authorization boundaries.** Only server-verified unencrypted hashes (`EntityProps.HashVerified == true`) are eligible for dedup. Owner-scoped deduplication is the default; collaborators uploading into shared folders must not probe the owner's hashes.
6. **Failure paths require regression coverage alongside successful operations.** Every data-integrity or reliability fix ships with targeted tests exercising failure, rollback, concurrency, or recovery paths (using live PostgreSQL and local physical storage where relevant).

## Upload Finalization & `MemoStore` vs Redis

- **Deployment recommendation:** For our single-node private NixOS NAS deployment, **keep `MemoStore` (default, persisted to `data/cache_persist.bin` on clean shutdown)** — adding a separate Redis service is unnecessary operational surface for single-node family use.
- **Why Redis alone does not solve crash recovery:** Even with Redis, a persisted `Finalizing=true` flag without a lease permanently strands an upload after a process kill/restart. This fork adds:
  - A bounded `FinalizingAt` lease (`2m` default; legacy zero timestamps treated as reclaimable) renewed by an active heartbeat (`40s` default) during `CompleteUpload` (including slow SHA-256 verification on multi-GB files) on both `MarkChunkUploaded` and `MarkRangeUploaded`, plus an ownership check (`ownsUploadFinalizationLease`) before entering `dbfs.CompleteUpload`.
  - Retryable conflict responses (`CodeLockConflict` / HTTP `409`) when a duplicate final chunk/range arrives while finalization is still active (checked in `LocalUpload` **before** `m.Upload` so active verification bytes are never overwritten mid-hash, and never returning a false `200`/`201`).
  - A compact `Completed: true` KV tombstone (`5m` TTL) plus DB verification in `LocalUpload` and post-commit idempotency in `dbfs.CompleteUpload`, so retries arriving after a DB commit whose HTTP response was lost return `200 OK` without touching the committed blob or returning `CodeUploadSessionExpired` (and still reject other users or deleted files).
  - Deferring WebDAV `mapKey` deletion until after `m.CompleteUpload` succeeds.
- **Hard kill (`SIGKILL` / power loss) caveat:** Under `MemoStore`, in-flight chunk progress in memory is lost on an ungraceful crash; the client simply restarts the upload cleanly (server-side placeholder cleanup and stale-entity recycling handle orphaned chunks). Already-committed files remain durable in PostgreSQL/SQLite.

## Upgrade Implications

### Existing Files & Verified Hashes
- **No database schema migration is required.** `EntityProps.HashVerified` lives inside the existing JSON `recycle_options` column on `entities`.
- **Legacy entities are safe and readable:** Existing files are untouched, download identically, and retain their stored bytes and historical `hash` values.
- **Deduplication eligibility:** Legacy entities created before server-side hash verification do **not** carry `hash_verified: true` and are intentionally **excluded** from `FindEntityByHash` (rapid upload). New local unencrypted uploads are SHA-256 verified during `CompleteUpload` and marked `hash_verified: true` on exact match.
- **Backfilling & reverification (administrator maintenance CLI):** Use `cloudreve verify-hashes -c /var/lib/cloudreve/conf.ini --policy-id <ID>` (dry-run by default; streams local unencrypted entities in bounded slices, default `25`, max `100`, ~32 KB buffer, zero temp SSD writes):
  - Default dry-run: `cloudreve verify-hashes -c /var/lib/cloudreve/conf.ini --policy-id <ID>`
  - Opt-in verification backfill: add `--apply` (sets `hash_verified: true` on exact SHA-256 + size matches via conditional CAS `UPDATE` matching `hash`, `size`, `source`, `storage_policy_entities`, and `upload_session_id IS NULL`).
  - Re-verify previously verified entities: add `--apply --reverify`. Any mismatching previously verified entity is **demoted** to `hash_verified: false` (ineligible for dedup), while its historical `hash` and physical bytes are **never** overwritten or modified.
  - Resuming after interruption (`SIGINT`/`SIGTERM` or `--max-batches`): pass `--cursor <ID>` printed on exit.
  - Exits non-zero (`1`) when any `mismatch_count > 0` or `error_count > 0`.
  - Note: No HTTP/UI trigger is wired for `entity_hash_verify` yet; run it as an administrator-only CLI maintenance command with access to `conf.ini` and the database.

### Database Compatibility & Concurrency
- Both SQLite (single-writer) and PostgreSQL 18 (under `READ COMMITTED`) are supported.
- `copyFiles` acquires an owner row lock (`LockStorage` via zero-delta `UPDATE users SET storage = storage + 0`) as the first write of the transaction (matching `PrepareUpload`'s lock order) and reserves each walk batch atomically via `Tx.ReserveStorage`. This prevents concurrent copies and uploads from exceeding quota without introducing deadlocks.
- Compatible with existing Ent migrations (`v4.23.25` schema).

### Rollback
- **Binary rollback is safe with respect to schema:** Because no tables or columns were added/removed, an older binary can still read the database.
- **Behavioral caveats on rollback:**
  - Older binaries ignore `hash_verified` in `recycle_options` JSON and would revert to treating unverified client-asserted hashes as dedup-eligible.
  - Older binaries ignore `FinalizingAt` and could re-introduce non-transactional overwrite deletion, `copyFiles` quota races, and non-reclaimable `Finalizing` states.
  - **Recommended:** Take a normal DB snapshot before upgrading; avoid downgrading across upload-integrity fixes unless rolling back immediately for an outage.
