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
  - A bounded `FinalizingAt` lease (`2m` default; legacy zero timestamps treated as reclaimable) on both `MarkChunkUploaded` and `MarkRangeUploaded`.
  - Retryable conflict responses (`CodeLockConflict` / HTTP `409`) when a duplicate final chunk/range arrives while finalization is still active (never a false `200`/`201`).
  - Post-commit idempotency in `dbfs.CompleteUpload` so a retry arriving after a DB commit whose HTTP response was lost (and whose lock was already unlocked) returns the committed file cleanly instead of failing with `ErrLockExpired`.
  - Deferring WebDAV `mapKey` deletion until after `m.CompleteUpload` succeeds.
- **Hard kill (`SIGKILL` / power loss) caveat:** Under `MemoStore`, in-flight chunk progress in memory is lost on an ungraceful crash; the client simply restarts the upload cleanly (server-side placeholder cleanup and stale-entity recycling handle orphaned chunks). Already-committed files remain durable in PostgreSQL/SQLite.

## Upgrade Implications

### Existing Files & Verified Hashes
- **No database schema migration is required.** `EntityProps.HashVerified` lives inside the existing JSON `recycle_options` column on `entities`.
- **Legacy entities are safe and readable:** Existing files are untouched, download identically, and retain their stored bytes and historical `hash` values.
- **Deduplication eligibility:** Legacy entities created before server-side hash verification do **not** carry `hash_verified: true` and are intentionally **excluded** from `FindEntityByHash` (rapid upload). New local unencrypted uploads are SHA-256 verified during `CompleteUpload` and marked `hash_verified: true` on exact match.
- **Backfilling verification (opt-in):** Use the resumable `EntityHashVerifyTask` (`pkg/filemanager/workflows/hash_verify.go`, task type `entity_hash_verify`) to stream existing local unencrypted entities in bounded slices (default 25 entities per slice with pause between slices, ~32 KB streaming buffer per file, zero temp SSD writes):
  - Run with `mark_verified: false` first for a read-only dry-run audit.
  - Run with `mark_verified: true` only when ready to mark exact SHA-256 + size matches as `hash_verified: true`.
  - Mismatching historical hashes and existing file bytes are **never** overwritten or modified; mismatches are logged and recorded explicitly in task state for manual investigation.
  - Note: No HTTP/UI trigger is wired for `entity_hash_verify` yet; invoke it via backend task queueing / maintenance tooling when ready.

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
