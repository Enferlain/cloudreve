# Database Reliability, Stuck-Task Recovery & PostgreSQL 18 Migration Guide

This guide documents safe, operator-controlled recovery steps for the existing production SQLite database (`953.3 MiB`, Ryzen 2200G / 4 cores) and offline migration to PostgreSQL 18 using `cloudreve migrate-pg`.

> **Important:** Nothing in this build automatically *discards* or *resets* failed/error task records, and retention cleanup (`task_cleanup`) is disabled by default (`0`). However, on startup Cloudreve's resumable queues (`MediaMetadataQueue`, `EntityRecycleQueue`, `IoIntenseQueue`, `RemoteDownloadQueue`) **do automatically resume** any tasks currently in `queued`, `processing`, or `suspending` state. Review those rows (especially non-`media_meta` tasks) before starting against a production database after an unclean shutdown.

## 1. Safe Inspection & Recovery Strategy for Existing Tasks

Before modifying any rows, stop Cloudreve or take a consistent backup snapshot (`sqlite3 cloudreve.db ".backup /backup/cloudreve-pre-recovery.db"`).

### A. Read-Only Triage Queries

```sql
-- Overview by type and status
SELECT type, status, COUNT(*) AS cnt, MIN(created_at) AS oldest, MAX(created_at) AS newest
FROM tasks
GROUP BY type, status
ORDER BY type, status;

-- Inspect error reasons for failed media_meta tasks
SELECT json_extract(public_state, '$.error') AS err, COUNT(*) AS cnt
FROM tasks
WHERE type = 'media_meta' AND status = 'error'
GROUP BY err
ORDER BY cnt DESC
LIMIT 20;

-- Check if any non-media_meta tasks are stuck in processing/queued/suspending
SELECT id, type, status, created_at, updated_at, json_extract(public_state, '$.error') AS err
FROM tasks
WHERE status IN ('processing', 'queued', 'suspending')
  AND type <> 'media_meta'
ORDER BY id;
```

### B. Classifying Tasks by Safety Before Recovery

| Task Type | Side Effects | Recovery Guidance |
| --- | --- | --- |
| `media_meta` (`658` processing, `469` queued, `26` suspending, `4,836` failed) | **Idempotent metadata upsert** on existing files (skips non-latest versions). | Safe to inspect and selectively retry after upgrading to this build and lowering worker concurrency. Do **not** blindly replay all `4,836` failed rows at once—first group errors above (some may be missing files, corrupt audio tags, or unsupported formats). On startup, `MediaMetadataQueue` automatically resumes `queued`, `processing`, and `suspending` `media_meta` rows. |
| `full_text_*` | Updates search index. | Idempotent; safe to resume on startup. |
| `upload_sentinel_check` (`74,761` completed) | **Potentially destructive** if replayed on stale/incomplete uploads: calls `CancelUploadSession` or deletes the blob if `entity.upload_session_id IS NOT NULL`. | **Never** reset completed/failed sentinel rows to `queued` without first verifying the target `entity_id` still belongs to an abandoned upload. Completed rows (`74,761`) can be safely pruned once older than your retention window. |
| `explicit_entity_recycle`, `entity_recycle_routine` | **Destructive** physical blob deletion. | **Never** replay or reset blindly. Inspect individually against current `entities.reference_count` and filesystem state. Non-force recycling re-checks entity `reference_count` and `storage_policy_entities` per chunk before blob deletion and uses `RemoveUnreferencedEntitiesByID`, while `CreateFile` and `Copy` guard refcount increments with atomic `WHERE reference_count > 0` updates — **however, this is defense-in-depth, not a cross-system DB+filesystem transaction** (a true atomic guarantee would require a schema-level tombstone/outbox and async blob GC). |
| `create_archive`, `extract_archive`, `relocate`, `import`, `remote_download` | File/storage mutations. | Inspect individually before retrying; do not bulk-reset. |

### C. Why Admin Dashboard Showed `0` Processing While DB Had `658`

- Admin queue metrics (`GetQueueMetrics`) report **in-memory** worker counters (`busyWorkers`), not database `COUNT(*) WHERE status = 'processing'`.
- Prior to Stage 2, failed `processing -> completed` / `processing -> suspending` transitions silently discarded DB errors while freeing the worker, leaving hundreds of `tasks` rows permanently stuck at `processing` (or `queued` after `queued -> processing` panicked) until the next process restart.

### D. Reconciling User 4 Storage Accounting (`143.994 GiB`)

First run a **read-only** comparison against ground-truth entity sizes (do **not** mutate before reviewing):

```sql
SELECT u.id, u.email, u.storage AS recorded_bytes,
       COALESCE(SUM(e.size), 0) AS entity_bytes,
       u.storage - COALESCE(SUM(e.size), 0) AS drift_bytes
FROM users u
LEFT JOIN files f ON f.owner_id = u.id AND f.type = 0
LEFT JOIN file_entities fe ON fe.file_id = f.id
LEFT JOIN entities e ON e.id = fe.entity_id AND e.deleted_at IS NULL
WHERE u.id = 4
GROUP BY u.id;
```

Only after confirming the expected delta (and after upgrading so Stage 1 atomic accounting is active), trigger Cloudreve's Admin UI storage recalculation (`CalculateStorage`) for User 4.

## 2. Recommended `conf.ini` Tuning (Ryzen 2200G / 4 CPU Cores)

The upstream defaults spawn **`30` media_meta + `30` io_intense + `15` thumb = `75` concurrent workers**, overwhelming a 4-core NAS and SQLite:

```ini
[OptionOverwrite]
; Match worker counts to 4 CPU cores (and SQLite's single writer if still on SQLite)
queue_media_meta_worker_num = 4
queue_thumb_worker_num = 2
queue_io_intense_worker_num = 4
queue_recycle_worker_num = 2
queue_remote_download_worker_num = 2

; Existing activity_events retention (previously unscheduled / 0 = keep forever)
cron_audit_cleanup = @daily
audit_log_retention_days = 30

; New opt-in task retention (hard-deletes ONLY completed/canceled tasks in 1,000-row batches;
; error, processing, queued, and suspending tasks are NEVER automatically deleted)
cron_task_cleanup = @daily
task_retention_days = 14
```

## 3. Existing Retention Mechanisms & What Changed

- **`activity_events` (`533.98 MiB`, 56% of DB):** `cron_audit_cleanup` already existed (`service/admin/event_cron.go`) and defaults to `@hourly` via `settingProvider.Cron` (running as a no-op because `audit_log_retention_days` defaults to `0` = keep forever). `activityClient.DeleteBefore` now deletes in **1,000-row batches** instead of one unbounded `DELETE`.
- **`tasks` (`231.59 MiB`, 24% of DB):** No automatic retention cron existed, and manual admin `CleanupTask` (`taskClient.DeleteBy` / `DeleteByIDs`) omitted `schema.SkipSoftDelete(ctx)` — so manual cleanup only **soft-deleted** rows (`UPDATE tasks SET deleted_at = ...`) without reclaiming space. Both `DeleteBy` and `DeleteByIDs` now hard-delete (`DeleteBy` in 1,000-row batches), and opt-in `cron_task_cleanup` / `task_retention_days` (default `0`, no-op even when `@hourly`) only ever removes `completed` and `canceled` rows.

## 4. Offline Migration to PostgreSQL 18 (Non-Superuser Role)

### Step 1: Provision Dedicated Non-Superuser Role & Empty Database

As PostgreSQL admin:

```sql
CREATE ROLE cloudreve LOGIN PASSWORD '<strong-secret>' NOSUPERUSER NOCREATEDB NOCREATEROLE;
CREATE DATABASE cloudreve OWNER cloudreve ENCODING 'UTF8' TEMPLATE template0;
```

### Step 2: Stop Cloudreve & Checkpoint SQLite

Stop the Cloudreve service so no active `-wal` file remains (or take a consistent offline copy with `sqlite3 cloudreve.db ".backup /tmp/cloudreve-offline.db"`).

### Step 3: Dry-Run on a Disposable Rehearsal Database

> **Warning (non-transactional side effects):** In PostgreSQL, `cloudreve migrate-pg --dry-run` rolls back all copied rows, **but**:
> 1. `entClient.Schema.Create` runs **outside** the migration transaction, so empty tables, indexes, and sequences are created and remain on the target database.
> 2. PostgreSQL `setval()` sequence advances are **non-transactional**, so sequence high-water marks persist even after the row transaction rolls back.
>
> Always run `--dry-run` against a **disposable rehearsal database**, then execute the real migration against a freshly created empty production database.

```bash
# Prefer PGPASSWORD or ~/.pgpass instead of embedding passwords on the CLI
# (command-line arguments are visible in /proc/<pid>/cmdline and shell history).
read -rsp "PG password: " PGPASSWORD && echo && export PGPASSWORD
cloudreve migrate-pg \
  --sqlite /var/lib/cloudreve/cloudreve.db \
  --postgres-url "postgres://cloudreve@127.0.0.1:5432/cloudreve_rehearsal?sslmode=disable" \
  --dry-run
# Keep PGPASSWORD exported for Step 4, then run `unset PGPASSWORD` afterward.
```

This creates the Ent schema (if missing), verifies source/target schema compatibility, refuses non-empty targets, copies all 31 tables in FK topological order with **normal constraint enforcement** (two-pass load for self-referencing `files.file_children`), preserves all exact IDs and soft-deleted rows, resets all 28 sequences to `max(sqlite_sequence, MAX(id))`, verifies row counts / `MAX(id)` / active counts / sequence states / storage byte totals / normalized SHA-256 content checksums (`users`, `settings`, `storage_policies`, `files`, `entities`, `file_entities`), and rolls back row writes.

### Step 4: Execute Real Migration

Re-run the same command **without** `--dry-run`. Keep the original SQLite file untouched for rollback.

### Step 5: Optional Post-Migration Index (Online, Non-Blocking)

To accelerate `GetPendingTasks`, admin task filtering, and retention cleanup on PostgreSQL without altering the V4 Ent migration schema prior to cutover:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_tasks_status_type_created_at
ON tasks (status, type, created_at);
```

### Step 6: Switch `conf.ini` & Start Cloudreve

```ini
[Database]
Type = postgres
Host = 127.0.0.1
Port = 5432
User = cloudreve
Password = <strong-secret>
Name = cloudreve
SSLMode = disable
```

Start Cloudreve, verify login/files/shares/User 4 storage, and monitor logs before removing the read-only SQLite backup.
