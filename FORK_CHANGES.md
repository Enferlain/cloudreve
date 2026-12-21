# Fork Changes

Tracks changes in `Enferlain/cloudreve` (`master`) relative to `upstream/master` (`https://github.com/Dvorinka/cloudreve.git`, base commit `4a25d6f8`, tag `v4.23.25`).

Purpose: keep a hardened, reproducible private family NAS build for NixOS behind VPN + Authelia without diverging into a large rewrite.

## Commit Log (oldest → newest)

| Commit | Summary |
| --- | --- |
| `b344496b` | `chore: pre-review NAS hardening and NixOS packaging` |
| `e642d0bf` | `fix: address local review findings in OIDC, admin settings, localfs, and Nix` |
| `2673fb15` | `chore(nix): pin flake inputs/hashes, upgrade Go to 1.27.5, and wire OptionOverwrite in master` |
| `cd287f05` | `fix(shared_with_me): enable collaborative ACL uploads/actions, owner policy loading, and breadcrumbs` |
| `8dae6100` | `fix(user): clean up SSO bindings and foreign keys on account deletion` |
| `69dba5ef` | `fix(storage): make storage accounting atomic, skip zero diffs, and use typed DB errors` |
| `49038eb2` | `fix(queue): persist task transitions before side effects, fix scheduler heap, and handle transient errors` |
| `cee6ecc8` | `fix(sqlite): default to _txlock=immediate, set busy_timeout first, and tune WAL/cache pragmas` |
| `66c792f4` | `feat(dbmigrate): add offline schema-aware SQLite-to-PostgreSQL migrator with PG18 validation` |
| `8375c350` | `fix(retention): batch hard-deletes for tasks/activity, add opt-in task cleanup, and document recovery` |

## Changes by Area

### 1. OIDC & Session Security (`b344496b`, `e642d0bf`, `2673fb15`)
- `service/user/sso.go`, `pkg/auth/oidc_consumer.go`, `inventory/ssobinding.go`, `pkg/cache/{driver,memo,redis}.go`:
  - Bind accounts permanently by `(issuer, subject)` with automatic email linking disabled by default (`sso_auto_link_by_email = 0`).
  - Require verified email by default (including UserInfo `email_verified` fallback) and exact UserInfo subject match.
  - Bind OIDC `state` to the initiating browser cookie (`cloudreve_sso_state`) checked before consuming KV state, with atomic single-use state and exchange-ticket consumption.
  - Enforce `sso_allowed_groups` across all resolution paths (provision, bound login, and email auto-link).
  - Block protocol-relative and backslash (`/\`) redirects in `sanitizeSSORedirect` and `frontend/src/component/Pages/Login/Signin/SSOCallback.tsx`.
  - Allowlist the configured `sso_issuer` hostname in SSRF checks while preserving standard Go TLS CA verification (supports private CAs via `security.pki.certificateFiles` / `SSL_CERT_FILE`).
  - Support PKCE S256.
- `pkg/auth/jwt.go`: Restrict JWT parsing to `HS256` (`jwt.WithValidMethods`) and propagate revocability on refresh (`Revocable: len(claims.StateHash) > 0`).
- `service/user/sso_test.go`: Regression tests including first-user (`ID == 1`) Admin elevation with `sso_auto_link_by_email = 0`.

### 2. Authorization & Attack-Surface Reduction (`b344496b`, `e642d0bf`, `2673fb15`)
- `application/dependency/dependency.go`, `application/dependency/setting_overwrite_test.go`: Wire `setting.NewConfSettingStore` (`[OptionOverwrite]`) into `MasterMode` ahead of KV and DB settings (`Env -> Conf -> KV -> DB`).
- `middleware/auth.go`, `routers/router.go`, `service/admin/site.go`, `pkg/setting/{provider,types}.go`:
  - Add `disable_delegated_admin` gate in `IsAdminOrDelegated` and `AdminSection`.
  - Enforce delegated-admin settings allowlist on both writes and reads (`GetSetting` in `service/admin/site.go`).
  - Fix WebDAV auth check in `WebDAVAuth()` (`if username != ""` instead of `if username == ""` when recording failed login audit for known users).
  - Add backend toggles to disable remote downloads, payments, credits, SMS, QQ/WeChat auth, MCP access, and self-update.
- `application/constants/constants.go`, `pkg/updatecheck/{selfupdate,updatecheck}.go`, `service/admin/update.go`: Add build-time `-ldflags` `DisableSelfUpdate` flag (`SelfUpdateDisabled()`).
- `pkg/request/{options,request,ssrf}.go`, `pkg/request/ssrftest/ssrf_test.go`: Connect-time SSRF protection.
- `frontend/src/component/Viewers/DrawIO/{DrawIOViewer.tsx,drawio.ts}`, `frontend/src/component/Viewers/Wopi.tsx`: Viewer `postMessage` origin/source validation.
- Tests: `middleware/adminsection_test.go`, `routers/router_test.go`, `service/admin/site_test.go`.

### 3. Upload, WebDAV & Local Storage Reliability (`b344496b`, `e642d0bf`)
- `pkg/webdav/webdav.go`, `pkg/webdav/webdav_test.go`, `pkg/filemanager/lock/memlock.go`, `pkg/filemanager/fs/dbfs/lock.go`: Ranged WebDAV PUT session handling and lock ownership fixes.
- `pkg/filemanager/manager/upload.go`, `pkg/filemanager/fs/dbfs/upload.go`, `service/explorer/upload.go`: Upload completion concurrency, chunk validation, and stale/abandoned placeholder handling.
- `pkg/filemanager/driver/local/local.go`, `pkg/filemanager/driver/local/local_test.go`: `os.OpenRoot` local storage containment and empty-ancestor cleanup inside the open root.
- `frontend/src/component/Uploader/` (`UploadProgressBanner.tsx`, `TaskListIconButton.tsx`, `Uploader.tsx`, `Popup/TaskList.tsx`, `Popup/MoreActions.tsx`, `stats.ts`, `core/index.ts`, `core/uploader/{base,chunk}.ts`, `core/utils/{helper,pool}.ts`), `frontend/src/component/Frame/NavBar/TopAppBar.tsx`, `frontend/src/redux/globalStateSlice.ts`, `frontend/src/session/index.ts`, `frontend/public/locales/en-US/application.json`:
  - Persistent, compact aggregate upload progress banner and enhanced top-bar progress ring accessible everywhere on desktop and mobile.
  - Explicit phase distinctions (`enumerating`, `preparing`, `transferring`, `finalizing`, `paused`, `completed`, `completed_with_errors`), persistent dismissible completion summary, optional opt-in browser/toast completion notification (`upload_notify_complete`), and explicit separation of upload completion from background server metadata processing.
  - Deduplication-aware network speed & ETA (`rapid_uploaded` and resumed baseline bytes excluded from `networkBytes` so logical bytes never produce fake transfer speeds/ETAs).
  - 90k–300k scale fixes: $O(1)$ FIFO `Pool` queue, $O(n)$ batched BFS directory enumeration with progress yields, `logLevel: "WARN"`, lazy `CancelToken` allocation, bounded `Virtuoso` height, single-pass stats reuse in `TaskList`, and scalar-archived finished/canceled task compaction (`MAX_RETAINED_FINISHED_TASKS = 500`, keeping all active/failed/resumable tasks).
  - Tests: `frontend/src/component/Uploader/stats.test.ts`, `frontend/src/component/Uploader/scale.test.ts`.

### 4. Collaborative `shared_with_me` ACL Fixes (`cd287f05`)
- `pkg/filemanager/fs/dbfs/sharewithme_navigator.go`: Eager-load `inventory.LoadUserGroup{}` alongside `inventory.LoadFileUser{}` in `resolveSharedRoot` and `Children` so owner group / `storage_policy` resolves properly.
- `pkg/filemanager/fs/dbfs/dbfs.go`: Fix `Capacity` to read `u.Storage` instead of `f.user.Storage`.
- `frontend/src/component/FileManager/ContextMenu/useActionDisplayOpt.ts`: Include `Filesystem.shared_with_me` for collaborative folder creation/upload/rename/delete actions while keeping owner-only and copy/move restrictions intact.
- `frontend/src/redux/fileManagerSlice.ts`, `frontend/src/component/FileManager/TopBar/BreadcrumbButton.tsx`: Cache `list.parent` in `fm.tree[parent.path].file` and display the folder name instead of the encoded ID in `shared_with_me` breadcrumbs.
- Tests: `pkg/filemanager/fs/dbfs/shared_with_me_collab_test.go`, `service/explorer/shared_with_me_collab_test.go`, `frontend/src/component/FileManager/ContextMenu/useActionDisplayOpt.test.ts`.

### 5. Account Deletion Lifecycle (`8dae6100`)
- `inventory/user.go` (`userClient.Delete`): Hard-delete (`schema.SkipSoftDelete(ctx)`) `SsoBinding`, `GroupMembership`, `UserGrant`, `CreditTxn`, `PaymentOrder`, `SharePurchase` (as buyer or on owned shares), `Share`, `FsEvent`, user-subject `AclEntry`, plus existing `DavAccount`, `Passkey`, `Task`, and `OAuthGrant` inside the deletion transaction. Keeps `Entity.CreatedBy` and `GiftCode.UsedByID` on `ON DELETE SET NULL` so files uploaded by a deleted collaborator into shared folders remain intact.
- `inventory/ssobinding.go` (`ssoBindingClient.Unbind`): Pass `schema.SkipSoftDelete(ctx)` to avoid lingering soft-deleted binding rows.
- `inventory/file.go` (`DeleteNodes`, `Delete`, `DeleteByUser`, `deleteFileBatchArtifacts`): Hard-delete `SharePurchase` before `Share` when deleting files, and apply `schema.SkipSoftDelete(ctx)` in `DeleteByUser`.
- Tests: `inventory/user_delete_test.go`, `service/admin/user_delete_test.go` (both using SQLite `?_fk=1`).

### 6. SSD/HDD NAS Efficiency, Dependencies & Licensing (`b344496b`)
- `inventory/client.go`: Enable `PRAGMA temp_store = MEMORY;` on SQLite connections.
- `pkg/crontab/crontab.go`, `pkg/crontab/crontab_test.go`: Treat `""`, `off`, and `disabled` cron specs as disabled (`isDisabledCron`).
- `pkg/filemanager/manager/recycle.go`: Skip queuing persisted recycle tasks when no stale entities exist.
- `go.mod` / `go.sum`: Bump `golang.org/x/net` (`v0.62.0` → `v0.64.0`) and `golang.org/x/crypto` (`v0.59.0` → `v0.60.0`).
- Licensing metadata: Set `license = "MIT"` in `desktop/src-tauri/Cargo.toml` and add `frontend/LICENSE` (GPLv3).

### 7. NixOS Packaging & Deployment Docs (`b344496b`, `e642d0bf`, `2673fb15`)
- `flake.nix`, `flake.lock`, `nix/package.nix`:
  - Pinned `flake.lock`, `offlineCache.hash`, and `vendorHash`.
  - Overrides `go_1_27` to Go `1.27.5` (`GO-2026-7037`..`GO-2026-7052`).
  - Builds frontend offline, embeds `application/statics/assets.zip`, compiles with `CGO_ENABLED=0` and `DisableSelfUpdate=true`, and renames `Cloudreve` → `cloudreve`.
  - Provides `nixosModules.default` (`services.cloudreve-hardened`) with systemd sandboxing, `tmpfiles.rules`, and SSD/HDD path separation (`stateDir`, `cacheDir`, `storageDirs`, `configFile`).
- `docs/nixos-deployment.md`: Deployment, hardened `conf.ini`, initial Admin Authelia onboarding, private-CA TLS, idle-disk notes, and coordinated snapshot backup procedure.

### 8. Database Reliability, Queue Safety, PG18 Migration & Retention
- **Atomic storage accounting & typed DB errors:**
  - `inventory/dberr.go`: Typed error classification (`*sqlite.Error`, `*pq.Error`, `*mysql.MySQLError`) with jittered `runWithRetry` restricted strictly to auto-commit writes (never ambiguous commits or in-tx retries).
  - `inventory/common.go`, `inventory/tx.go`, `inventory/user.go`, `inventory/file.go`, `pkg/filemanager/fs/dbfs/{manage,upload}.go`: Skip zero diffs (`RemoveStaleEntities` omits zero entries), sort multi-user updates by ascending `uid`, apply non-zero storage diffs **inside** the transaction before `Commit` (rolling back atomically and suppressing `AfterCommit` on failure), and wrap `deleteEntity` callers in `WithTx`/`CommitWithStorageDiff`.
  - `inventory/file.go`, `pkg/filemanager/manager/recycle.go`: Guard linked-entity refcount increments in both `CreateFile` and `Copy` with standalone atomic `UPDATE ... WHERE reference_count > 0` statements (keeping the predicate in PostgreSQL `UPDATE` queries); re-check `reference_count` and `policyID` immediately before blob deletion in non-force `recycleEntityBatch` (narrows, though does not eliminate, the non-transactional DB-vs-filesystem window).
  - Tests: `inventory/storage_accounting_test.go`, `inventory/sqlite_reliability_test.go`, `inventory/file_dedup_test.go`, `pkg/filemanager/manager/recycle_recovery_test.go`.
- **Queue state persistence & scheduler fixes:**
  - `inventory/task.go`: Mutate in-memory `ent.Task` only after `Exec` succeeds; apply `args.PrivateState`/`args.Status`; store `uuid.Nil` instead of SQL `NULL` for `correlation_id`; fix update error message.
  - `pkg/queue/{queue,task,scheduler}.go`: Persist transitions before mutating metrics/registry/`Cleanup()`; retry idempotent persistence on typed transient errors; preserve terminal/suspend persistence across graceful shutdown (`context.WithoutCancel` + 10s timeout); stop panicking on transient `queued -> processing` errors; replace LIFO slice with `container/heap` min-heap ordered by `(ResumeTime, seq)`.
  - `pkg/filemanager/manager/mediameta.go`: Do not wrap transient `PatchMetadata` DB errors in `queue.CriticalErr`; fix `defer source.Close()` order and nil `err` formatting.
  - Tests: `pkg/queue/reliability_test.go`.
- **SQLite transaction strategy:**
  - `inventory/client.go`: Default to `_txlock=immediate` (`BEGIN IMMEDIATE` for non-read-only transactions), move `PRAGMA busy_timeout = 10000` before `PRAGMA journal_mode = WAL`, and tune `wal_autocheckpoint = 4000` and `cache_size = -16384`.
  - Tests/benchmark: `inventory/sqlite_pool_test.go` (`BenchmarkSQLiteContention`).
- **Offline SQLite-to-PostgreSQL migrator:**
  - `pkg/dbmigrate/`, `cmd/migrate_pg.go`: Schema-aware `cloudreve migrate-pg` supporting dedicated non-superuser roles with normal FK/unique enforcement (two-pass self-ref load for `files.file_children`), raw SQL copy preserving exact IDs and soft-deleted rows, strict type conversions, `sqlite_sequence` high-water mark preservation, full pre-commit verification, and `--dry-run`. Validated against PostgreSQL 18.7 with 200k tasks / 250k activity events / 5k files.
- **Retention & I/O efficiency:**
  - `inventory/activity.go`, `inventory/task.go`: Batched hard-deletes (`1,000` rows per batch with `schema.SkipSoftDelete(ctx)`) in `DeleteBefore`, `DeleteBy`, and `DeleteByIDs`.
  - `pkg/setting/{types,provider}.go`, `service/admin/event_cron.go`: Opt-in `cron_task_cleanup` / `task_retention_days` (default `0` = disabled) removing only `completed` and `canceled` tasks.
  - `pkg/filemanager/driver/local/local.go`: Pooled 1 MiB `io.CopyBuffer` in `Put`.
  - Docs: `docs/database-recovery-and-pg-migration.md`.
  - Tests: `inventory/retention_test.go`.

### 9. Localization (uncommitted / `cloudreve-94h`)
- `frontend/src/i18n.ts`: Register `{ code: "hu-HU", displayName: "Magyar" }` in the `languages` array.
- `frontend/public/locales/hu-HU/`: Add informal Hungarian (`tegezés`) translations matching `en-US` across all 5 namespaces (`common.json`, `application.json`, `dashboard.json`, `image_editor.json`, `markdown_editor.json`).
  - Preserves all keys, key order, array lengths, `{{placeholders}}`, `<N>...</N>` / HTML tags, `$t(...)` nesting, and single-brace template variables.
  - Uses Hungarian CLDR numeral conventions (singular noun after counts), dayjs duration bracketed labels (`s [másodperc]`, `m [perc] s [másodperc]`, `H [óra] m [perc]`, `{{d}} nap`), and locale codes (`hu_HU` / `hu`).
  - PDF.js already ships Hungarian at `frontend/public/assets/pdfjs/locale/hu/viewer.ftl`. No backend changes needed.

### 10. Final Production-Readiness Audit Fixes
- `pkg/queue/queue.go`, `pkg/queue/reliability_test.go`: Register tasks in `q.registry` before calling `q.scheduler.Queue(t)` (removing the entry on enqueue failure) so fast worker completion cannot race ahead of `registry.Set` and leak finished task objects.
- `frontend/src/component/Uploader/{stats.ts,stats.test.ts,UploadProgressBanner.tsx,TaskListIconButton.tsx,Uploader.tsx,Popup/TaskList.tsx}`:
  - Compute partial zero-byte batch percentages from `finishedFiles / nonCanceled` instead of returning `0%`.
  - Cap displayed progress below `100%` (`99%` banner / `99.9%` expanded & tooltip) whenever `phase !== "completed"` and non-canceled files remain unfinished.
  - Localize elapsed duration strings (`elapsedLessThanSecond`, `elapsedSec`, `elapsedMinSec`, `elapsedHourMin`, `elapsedHourMinSec`) and pass `i18n.language` to `.toLocaleString(locale)`.
  - Fix hardcoded `aria-label="Close"` and missing `t`/`locale` memo deps in `TaskList.tsx`.
- `frontend/public/locales/hu-HU/application.json`: Refine `fileManager.auto` (`"Automatikus"`).
- `docs/database-recovery-and-pg-migration.md`, `docs/nixos-deployment.md`: Recommend `PGPASSWORD`/`~/.pgpass` for `migrate-pg` and document PostgreSQL 18 systemd ordering and `task_retention_days` defaults.
- `pkg/mediameta/music.go`, `pkg/mediameta/music_test.go`, `pkg/filemanager/manager/mediameta.go`: Add `SanitizeText` to ensure extracted media metadata is valid UTF-8 and NUL-free before persistence (preserving valid UTF-8 unchanged and using `U+FFFD` replacement when legacy encoding is unspecified, such as ID3v1, or malformed in ID3v2/Vorbis/MP4).
- `pkg/dbmigrate/{migrate.go,types.go,verify.go,migrate_test.go}`, `cmd/migrate_pg.go`: Add opt-in `--repair-media-metadata` flag (default remains strict) restricting `U+FFFD` / NUL repair strictly to recognized `music:*` free-text keys (`title`, `album`, `artist`, `album_artists`, `composer`, `genre`) in `metadata.value`, preserving valid values and all rows, verifying every repaired `(id, name)` in PostgreSQL, and reporting IDs/keys/counts without exposing user metadata values.

### 11. Rapid/Deduplicated Upload Timestamp Preservation & UI Clarification (`636bb46c`)
- `inventory/file.go` (`CreateFile`, `LinkedEntityID != 0`): Apply `args.EntityParameters.ModifiedAt` via `SetUpdatedAt` on the follow-up `File.UpdateOne` call (preventing `ent/schema/file.go`'s update hook from replacing it with `time.Now()`), attach the M2M link from the `File` side (`AddEntityIDs(linked.ID)` instead of a second `Entity.UpdateOneID`), and pass `SetUpdatedAt(linked.UpdatedAt)` on the standalone guarded `Entity.Update()` refcount bump so `CommonMixin`'s `UpdateDefault(time.Now)` never alters the shared entity's timestamp. Return the saved `*ent.File` so callers see final `PrimaryEntity`, `Size`, and `UpdatedAt`.
- `pkg/filemanager/fs/dbfs/upload.go` (`PrepareUpload`): Propagate `LastModified: req.Props.LastModified` on the rapid-upload `UploadSession.Props` return path for consistency with normal uploads.
- `frontend/src/component/Uploader/UploadProgressBanner.tsx`, `frontend/public/locales/{en-US,hu-HU}/{application,dashboard}.json`: Wrap the banner's deduplication labels (both in-progress and completed states, including mixed batches) in the existing `deduplicatedTooltip` and clarify that deduplication saves storage space and network traffic without removing logical file entries.
- Tests: `inventory/file_dedup_test.go` (`TestCreateFileLinkedEntityPreservesTimestamps`), `pkg/filemanager/fs/dbfs/upload_dedup_test.go` (`TestPrepareUploadRapidPreservesLastModifiedAndIndependentDelete`).

### 12. Metadata, Deduplication, Archive & Lifecycle Audit Remediations
- `20773945` — **Encryption boundary & rapid-upload metadata preservation:**
  - `inventory/file.go` (`FindEntityByHash`): Skip entities carrying `Props.EncryptMetadata` (paginated Go-side filter, portable across SQLite/PostgreSQL/MySQL).
  - `pkg/filemanager/fs/dbfs/upload.go` (`PrepareUpload`): Gate dedup lookup on `!policy.Settings.Encryption`, and persist `req.Props.Metadata` via `fc.UpsertMetadata` inside the rapid-upload transaction before commit.
  - Tests: `inventory/file_dedup_test.go`, `pkg/filemanager/fs/dbfs/upload_dedup_test.go`.
- `b002f2fb` — **Archive ZIP timestamp preservation (parallel & slave):**
  - `pkg/filemanager/manager/archive.go` (`spoolEntry`): Call `res.header.SetModTime(job.file.UpdatedAt())` so `zipWriter.CreateRaw` writes DOS `ModifiedTime`/`ModifiedDate` instead of zeroing entries to `1979-11-30`.
  - `pkg/filemanager/fs/fs.go`, `pkg/filemanager/manager/archive.go`, `pkg/filemanager/workflows/archive.go`: Add `WithDryRunFile` and `SlaveCreateArchiveEntity.Modified` so slave archives preserve logical `file.UpdatedAt()` (falling back to `entity.UpdatedAt()` only for legacy queued payloads).
  - Tests: `pkg/filemanager/workflows/archive_timestamp_test.go`.
- `80f692b9` — **Transaction correctness & physical policy capacity ordering:**
  - `pkg/filemanager/fs/dbfs/dbfs.go` (`pickPolicy`, `pickByFreeCapacity`): Inherit active transaction via `inventory.InheritTx` to eliminate single-connection SQLite deadlocks during chained folder creation inside `PrepareUpload`.
  - `pkg/filemanager/fs/dbfs/upload.go`, `pkg/filemanager/fs/dbfs/manage.go`: Run rapid-upload lookup before physical policy overflow/capacity checks (keeping user logical quota and file-rule validation intact), and remove physical destination policy capacity checks from `copyFiles` (zero new physical bytes).
  - Tests: `pkg/filemanager/fs/dbfs/upload_dedup_test.go` (`TestPrepareUploadRapidSkipsFullPolicyCapacity` and missing-parent `SetMaxOpenConns(1)` coverage).
- `9d44f432` — **Preserve entity & logical file timestamps on non-content mutations:**
  - `inventory/file.go`, `cmd/masterkey.go`, `application/migrator/file.go`: Preserve `entities.updated_at` across `Copy`, `Delete`, `DeleteNodes`, `UnlinkEntity`, `RemoveStaleEntities`, `RelocateEntity`, `UpdateEntityProps`, `CreateEntity` (via `File.AddEntityIDs`), `masterkey` rotation, and migrator refcount bumps; preserve `files.updated_at` across `Copy`, `Rename`, `SetParent` (move/restore), and `SoftDelete` (trash). Deliberately retains upstream `UpdateModifiedAt = true` semantics on `tag:*`, `props:*`, and `customize:*` edits (`metadata_test.go`) and explicit content switches (`UpgradePlaceholder`, `VersionControl`).
- **PostgreSQL 18.7 regression tests & dry-run reconciliation guide:**
  - `pkg/filemanager/workflows/lifecycle_pg_test.go` (`CLOUDREVE_TEST_PG_URL`-gated): Strictly asserts rapid metadata preservation, encrypted-policy dedup block, actual downloaded bytes, sequential & parallel ZIP entry bytes and `Modified` timestamps, `WithDryRunFile` logical timestamps, Trash/Restore/Delete timestamp preservation, concurrent rapid-upload/`Copy`/`Delete` refcount invariants, and concurrent transactional stale-entity rollback.
  - `docs/timestamp-reconciliation.md`: Explicit timestamp semantics, owner-scope authorization boundary, and read-only dry-run reconciliation procedure.

### 13. Mandatory Original Timestamp Preservation Guarantees (`cloudreve-cpo`, `ca30b48f`..`7433ecf0`)
- `ent/schema/{common,entity,file}.go` + regenerated `ent/`: Add `EntityCommonMixin` (no `UpdateDefault(time.Now)` on `entities.updated_at`) and remove `File`'s blind `OpUpdate|OpUpdateOne` `updated_at` hook. Restores fast batched `WHERE id IN (...)` updates in `inventory/file.go` (`DeleteNodes`, `Delete`, `Copy`, `RemoveStaleEntities`, `SetParent`) and removes all stale `SetUpdatedAt(loaded.UpdatedAt)` read-modify-write workarounds across `inventory/file.go`, `cmd/masterkey.go`, and `application/migrator/file.go`.
- `inventory/types/types.go`, `inventory/file_timestamps.go`, `inventory/file.go`, `pkg/filemanager/fs/{fs.go,dbfs/file.go,dbfs/dbfs.go,dbfs/upload.go}`, `service/explorer/{upload.go,response.go}`:
  - Add optional `SourceCreatedAt`, `LastModifiedIsSource`, `VersionModifiedAt`, and `VersionModifiedIsSource` on `types.FileProps` (zero schema migration), copied across same- and cross-owner `Copy`, exposed via `fs.FileTimestampInfo` and `FileResponse`.
  - Distinguish missing/`null` `last_modified` and `source_created_at` from epoch (`0`) and negative pre-1970 values via `*int64` on `CreateUploadSessionService`.
  - Restore the selected logical version's own recorded modification timestamp and provenance in `SetPrimaryEntity` (`VersionControl`).
- `pkg/filemanager/manager/{metadata.go,metadata_test.go}`: Remove all `UpdateModifiedAt = true` assignments from Cloudreve-only metadata validators (`tag:*`, `props:*`, `customize:*`, `sys:*`) and update `metadata_test.go`.
- `pkg/filemanager/fs/zip_timestamp.go`, `pkg/filemanager/manager/archive.go`, `pkg/filemanager/workflows/archive.go`, `pkg/filemanager/fs/zip_timestamp_test.go`: Shared `fs.ApplyZipTimestamps` emitting identical DOS UTC + Info-ZIP `0x5455` (1s UTC + optional `crtime`) + NTFS `0x000a` (100ns UTC from 1601, optional `ctime`, zero `atime`) across sequential, parallel DEFLATE, and slave ZIP paths.
- `pkg/webdav/{webdav.go,mtime_test.go}`: Parse `X-OC-Mtime` (including `0` and negative values) on both regular and ranged `PUT`.
- `frontend/src/component/Uploader/core/uploader/base.ts`, `frontend/src/api/explorer.ts`: Send `last_modified` whenever `Number.isFinite(...)` (preserving `0` and negative values) and add optional DTO fields.
- `desktop/crates/cloudreve-api/src/models/explorer.rs`, `desktop/crates/cloudreve-sync/src/{uploader/mod.rs,tasks/upload.rs}`: Signed pre-1970 `last_modified` conversion (no clamp to `0`) and `source_created_at` via `meta.created().ok()`.
- `pkg/filemanager/workflows/lifecycle_pg_test.go`: Expanded with odd-second, 100ns NTFS tick, non-UTC timezone, pre-1970, epoch `0`, missing-timestamp provenance, `source_created_at`, Cloudreve-only metadata non-mutation, version restoration, same-mtime/same-size replacement ETag uniqueness, and real filesystem `os.Chtimes` + `os.Stat` round-trip assertions.

### 14. End-to-End Timestamp Gaps (`b0ec814a`)
- **Legacy version preservation & unknown provenance:**
  - `inventory/types/types.go`, `inventory/file_timestamps.go`, `inventory/file.go`, `pkg/filemanager/fs/{fs.go,dbfs/file.go}`, `service/explorer/response.go`: Add `LastModifiedUnknown` on `FileProps`/`FileResponse`, `FileVersionTimestampInfo`, and `ModifiedAt`/`ModifiedIsSource`/`ModifiedUnknown` on `explorer.Entity`. `UpgradePlaceholder` and `SetPrimaryEntity` snapshot the outgoing version's known logical timestamp before moving `primary_entity` (never snapshotting a stale date when already marked `LastModifiedUnknown`).
  - `pkg/filemanager/manager/archive.go`, `pkg/filemanager/workflows/archive.go`: Avoid writing stale `files.updated_at` (or falling back to `entity.UpdatedAt()`) into ZIPs when `LastModifiedUnknown` is true (`SlaveCreateArchiveEntity.ModifiedUnknown`).
- **ZIP extraction recovery & pre-1980 DOS clamp:**
  - `pkg/filemanager/fs/zip_timestamp.go`: Add `ExtractZipTimestamps` (NTFS `0x000a` 100ns precedence over Info-ZIP `0x5455` 1s UTC, returns `nil` when absent) and clamp only the legacy DOS fallback field to `1980-01-01 00:00:00 UTC` so pre-1970 dates do not wrap to year `2098` in Info-ZIP `unzip`.
  - `pkg/filemanager/workflows/extract.go`: Recover `LastModified` and `SourceCreatedAt` on both master and slave extraction paths from `klauspost/compress/zip.FileHeader` (used by `mholt/archives`) and stdlib `archive/zip.FileHeader`.
- **Desktop sync & FUSE timestamp restoration + entity-ID change detection:**
  - `desktop/crates/cloudreve-api/src/models/explorer.rs`: Deserialize `source_created_at`, `last_modified_is_source`, and `last_modified_unknown` on `FileResponse`.
  - `desktop/crates/cloudreve-sync/src/drive/{sync.rs,placeholder.rs,placeholder_non_windows.rs,fuse_fs.rs}`: Preserve 100ns RFC3339 timestamps (incl. epoch `0`/pre-1970) and provenance in inventory `props`, stop substituting server `created_at` for unavailable birth time, restore `mtime` on non-Windows (`File::open` + `set_modified`) and FUSE hydration (skipping `last_modified_unknown`), and treat differing non-empty `primary_entity` ETags as legitimate remote changes in `remote_change` (preserving conflict protection when `local_changed` is true).
- **CLI timestamp forwarding/restoration:**
  - `cli/src/platform/files.ts`, `cli/src/commands/transfers.ts`: Capture `mtimeMs` (floor, incl. `0`/negative) and non-zero `birthtimeMs`, persist across transfer checkpoints, forward `last_modified`/`source_created_at` on `uploads.create`, and restore `mtime` via `utimes` on download finish (skipping `last_modified_unknown`).
- **Tests:** `inventory/file_dedup_test.go` (`TestLegacyVersionTimestampSnapshotAndUnknownDistinction`), `pkg/filemanager/fs/zip_timestamp_test.go` (`TestExtractZipTimestampsInfoZipOnlyAndExternalUnzip` incl. real `unzip` + `python3` NTFS `0x000a`), `pkg/filemanager/workflows/archive_timestamp_test.go` (`TestExtractUploadPropsRecoversSourceCreatedAnd100nsModified`), `pkg/filemanager/workflows/lifecycle_pg_test.go` (real `CreateArchive` → `unzip` + `ExtractArchiveTask` round-trip incl. `source_created_at` and pre-1970), desktop Rust unit & `fuse_mount` tests (verified with Nix OpenSSL 3.5.9), and CLI unit tests in `cli/tests/{commands/transfers.test.ts,platform/files.test.ts}`.

### 15. Signed `0x5455`, Unknown-DOS Extraction, CLI SDK & Windows Verification
- `pkg/filemanager/fs/zip_timestamp.go`, `pkg/filemanager/fs/zip_timestamp_test.go`: Encode and decode Info-ZIP `0x5455` as signed `int32` Unix seconds (`[MinInt32, MaxInt32]`), supporting representable pre-1970 dates and omitting out-of-range values (pre-1901, post-2038). Added external Info-ZIP `zip` archive interoperability test.
- `pkg/filemanager/workflows/extract.go`, `pkg/filemanager/workflows/archive_timestamp_test.go`: Do not fall back to `f.FileInfo.ModTime()` when a ZIP header has zero DOS date/time (`ModifiedDate == 0 && ModifiedTime == 0`), so `LastModifiedUnknown` entries archived by Cloudreve never mistake the `1979-11-30` DOS sentinel for an original source timestamp.
- `cli/src/platform/files.ts`: Pass `Date` objects to `fs/promises.utimes()` because Node.js/libuv treats negative numeric seconds as current time instead of pre-1970 dates.
- `cli/tests/{commands/context.ts,commands/transfers.test.ts,platform/files.test.ts,contract/sdk-http.test.ts}`: Verified with `bun install --frozen-lockfile` + real `@cloudreve/sdk` v1.1.0 (`last_modified` serialized verbatim; `source_created_at` currently dropped by SDK v1.1.0's hardcoded `requestSpec`; `files.info()` preserves provenance via `v.looseObject`).
- Verified real Windows 11 NTFS timestamp APIs (`SetLastWriteTimeUtc`/`SetCreationTimeUtc`), Windows 7-Zip (`7z.exe` both directions at 100ns precision incl. pre-1970), and Windows `tar.exe` (libarchive unsigned-`0x5455` year-`2106` quirk on pre-1970 documented in `docs/timestamp-reconciliation.md`).

### 16. Everyday-Use Reliability Remediation (Workstreams 1–4)
- **Workstream 1 — Destructive operation safety (`cloudreve-sdk`):**
  - `inventory/tx.go`, `pkg/filemanager/fs/fs.go`, `pkg/filemanager/fs/dbfs/manage.go`, `pkg/filemanager/manager/operation.go`: Move conflict resolution inside `acquireByPath` + `inventory.WithTx` (`resolveMoveConflictsTx`), deduplicate lock targets, forbid same-file overwrite (`existing.ID == target.ID()`), abort & roll back immediately if transactional `deleteFiles` fails (no partial descendant deletion commit), refresh owner storage from DB in `copyFiles` netting `PendingStorageDiff`, key `aggregatedError` by caller URI (cross-FS `share`/`shared_with_me` parity), and defer physical blob recycling (`IndexDiff.StaleEntityIDs`) and FTS updates until after commit.
- **Workstream 2 — Upload integrity & recovery (`cloudreve-d66`, `cloudreve-vs3`, `cloudreve-wjk`):**
  - `inventory/types/types.go`, `inventory/file_timestamps.go`, `inventory/file.go`: Add `EntityProps.HashVerified`, require it in `FindEntityByHash` (excluding legacy unverified client-asserted hashes by default), and make `UpgradePlaceholder` idempotent on already-upgraded entities.
  - `pkg/filemanager/fs/fs.go`, `pkg/filemanager/manager/upload.go`, `pkg/filemanager/fs/dbfs/upload.go`: Lowercase `req.Props.Hash` in `PrepareUpload`, stream-verify SHA-256 of local unencrypted uploads in `manager.CompleteUpload` (rejecting mismatches loudly before completion), track `Finalizing`/`Completed` with `releaseUploadFinalization` so retries after failed `CompleteUpload` re-attempt finalization instead of returning a false `200 OK`, and guard `CancelUploadSession` metadata removal to match `sessionID`.
  - `frontend/src/component/Uploader/core/{types.ts,uploader/base.ts}`: Compute full content SHA-256 for dedup and resumable uploads (kept local-only for encrypted policies) and discard cached resume sessions on missing/mismatched `sourceSha256`.
- **Workstream 3 — Truthful batch reporting (`cloudreve-gek`, `cloudreve-2b5`):**
  - `frontend/src/component/Uploader/core/{utils/helper.ts,index.ts}`: Propagate `readEntries`/`entry.file` errors alongside discovered entries (`getAllFileEntriesDetailed`), preserve `emptyDirs` via folder creation, and surface incomplete folder enumeration errors loudly via toast.
  - `frontend/src/redux/thunks/file.ts`: Handle `AppError.aggregatedError` in `moveFile` and `restoreFile`, refreshing succeeded items only, guarding against spurious `refreshFileList` on failed/canceled copies, and distinguishing succeeded / skipped / failed counts.
- **Workstream 4 — Permanent regression & family isolation tests (`cloudreve-2bb`):**
  - `pkg/filemanager/workflows/reliability_pg_test.go`: Live PG 18.7 + local storage tests for same-file overwrite refusal, quota rollback, competing-lock nested folder preservation, trash restore conflict, hash mismatch rejection, legacy unverified entity exclusion, and retryable `Finalizing` recovery.
  - `service/explorer/family_isolation_test.go`: Service-level multi-user isolation across listing, stat, thumbnail, download URL, copy, direct link creation, private/revoked shares, and owner-scoped dedup.
  - `frontend/src/component/Uploader/reliability.test.ts`: Tests for `getAllFileEntriesDetailed` error propagation (first-page, mid-stream, file read) and empty directory preservation.
  - Updated existing test fixtures (`inventory/file_dedup_test.go`, `pkg/filemanager/fs/dbfs/upload_dedup_test.go`, `pkg/filemanager/workflows/lifecycle_pg_test.go`) to mark seeded entities `HashVerified: true` and assert unverified entity exclusion.

### 17. Reliability Hardening Follow-Up (Crash Recovery, Concurrent Quota, Hash Verification & Invariants)
- **Upload finalization lease & crash recovery:**
  - `pkg/filemanager/fs/fs.go`, `pkg/filemanager/manager/upload.go`, `pkg/filemanager/fs/dbfs/upload.go`: Added `FinalizingAt` timestamp + `uploadFinalizationLease` (2m, legacy zero treated as stale) in both `MarkChunkUploaded` and `MarkRangeUploaded` so a crashed/restarted process cannot strand uploads; added post-commit idempotency in `dbfs.CompleteUpload` before `ConfirmLock` so retries after lost HTTP responses return the committed file cleanly instead of `ErrLockExpired`.
  - `service/explorer/upload.go`, `pkg/webdav/webdav.go`: Return retryable `CodeLockConflict` / HTTP `409 Conflict` when duplicate final chunks/ranges arrive while finalization is still active (never false `200`/`201`); delete WebDAV `mapKey` only after `m.CompleteUpload` succeeds.
- **Atomic concurrent copy quota:**
  - `inventory/user.go`, `pkg/filemanager/fs/dbfs/manage.go`: Added `LockStorage` (zero-delta `UPDATE users`) acquired as the first write of copy transactions (matching `PrepareUpload` lock order) and enforced per-batch quota atomically via `tx.ReserveStorage` netting `PendingStorageDiff`, flushing `fc.Copy`'s positive diff immediately into `tx` inside `Walk` so multi-page overwrite copies stay exact under PostgreSQL `READ COMMITTED`.
- **Resumable local hash verification:**
  - `pkg/queue/task.go`, `pkg/filemanager/workflows/hash_verify.go`: Added opt-in `EntityHashVerifyTask` (`entity_hash_verify`) streaming local unencrypted version entities in bounded resumable batches (~32 KB buffer, zero SSD temp writes), with dry-run default (`mark_verified: false`), explicit mismatch reporting, and strict refusal to rewrite mismatching hashes or modify file bytes.
- **Everyday backlog reliability fixes (`cloudreve-es8`, `cloudreve-5ur`, `cloudreve-cwg`, `cloudreve-k4q`):**
  - `pkg/filemanager/fs/dbfs/upload.go`: Blocked owner-scoped rapid-upload lookup when `f.user.ID != ancestor.Owner().ID` so collaborators uploading into shared folders cannot probe the owner's hashes.
  - `pkg/filemanager/workflows/relocate.go`: Best-effort delete of partial destination blob if `dstDriver.Put` fails mid-stream.
  - `inventory/file.go`: Updated in-memory `entity.ReferenceCount--` in `UnlinkEntity` and `RemoveStaleEntities` after successful DB decrement.
  - `pkg/filemanager/manager/upload.go`: Bounded ctx-aware retry on transient DB errors in `postProcessRapidUpload` and escalated persistent post-process failures to error logs.
- **Tests & Docs:** Expanded `pkg/filemanager/workflows/reliability_pg_test.go` (concurrent copy quota, overwrite recycle + disk delete, stale `Finalizing` lease + post-commit idempotency for chunk & range uploads, cancelled overwrite quota release, `EntityHashVerifyTask`, shared-folder dedup oracle, `UnlinkEntity` refcount), `frontend/src/component/Uploader/reliability.test.ts` (`Base.run` SHA-256 resume rejection/failure/missing-identity), added `frontend/src/redux/thunks/file.test.ts` (partial `moveFiles`/`restoreFile`, cancel, failed copy), and added `docs/reliability-invariants.md`.

### 18. Release-Readiness Pass (Lease Heartbeat, `LocalUpload` Tombstone, Reverification Demotion, `verify-hashes` CLI & TS/Scale Fixes)
- **Finalization lease heartbeat & ownership guard (`pkg/filemanager/manager/upload.go`):** Added `uploadFinalizationHeartbeatInterval` (40s default) renewing `FinalizingAt` during legitimate slow SHA-256 verification, `ctxReader` cancellation check inside `verifyLocalEntityHash`, `ownsUploadFinalizationLease` abort before entering `dbfs.CompleteUpload`, and `CanClaimUploadFinalization` export.
- **`LocalUpload` lost-response recovery (`pkg/filemanager/manager/upload.go`, `service/explorer/upload.go`, `pkg/webdav/webdav.go`):** Retained compact `Completed: true` KV tombstone (`uploadCompletedTombstoneTTL`, 5m) so retries after lost HTTP responses verify the committed entity in DB and return `200 OK` without overwriting disk bytes (while still rejecting other users and deleted files). Guarded `LocalUpload` against active `Finalizing` leases *before* `m.Upload` so duplicate final chunks never mutate bytes mid-hash.
- **Reverification demotion & CAS (`pkg/filemanager/workflows/hash_verify.go`):** Demotes previously verified entities to `hash_verified: false` on mismatch in non-dry-run mode (preserving historical hash and physical bytes, ineligible for dedup), reports `DemotedCount`/`WouldDemote`, and protects updates with conditional CAS `UPDATE` matching `(id, hash, size, source, storage_policy_entities, upload_session_id IS NULL)`.
- **Maintenance CLI (`cmd/verify_hashes.go`):** Added administrator-only offline `cloudreve verify-hashes` command requiring explicit `--policy-id`, defaulting to dry-run, supporting `--apply`, `--reverify`, `--batch-size`, `--pause-ms`, `--cursor`, `--max-batches`, `--json`, and clean `SIGINT`/`SIGTERM` resume cursor reporting.
- **Frontend scale benchmark & TypeScript cleanup:** Stubbed `sha256File` and `store` in `frontend/src/component/Uploader/scale.test.ts` (keeping production `Base.run()` hashing intact); resolved all 20 remaining `tsc --noEmit` errors in `encrypt/blob.ts`, `Artplayer.tsx`, `VideoViewer.tsx`, `fileManagerSlice.ts`, and `useActionDisplayOpt.test.ts`.
- **Tests:** Added `pkg/filemanager/manager/upload_lease_test.go`, `service/explorer/upload_retry_test.go`, `cmd/verify_hashes_test.go`, and reverification demotion + CAS assertions in `pkg/filemanager/workflows/reliability_pg_test.go`.

### 19. Finalization Conflict (`40073`), Chunk Acknowledgement & Cancel Safety
- **Frontend retry & acknowledgement (`frontend/src/component/Uploader/core/errors/index.ts`, `chunk.ts`, `base.ts`):**
  - Exported `LOCK_CONFLICT_ERROR_CODE = 40073`, added it to `RETRY_CODE_LIST`, added `APIError.IsFinalizationConflict()` / `Code()`, set `skipLockConflict: true` on `sendUploadChunk`/`sendDeleteUploadSession` (`frontend/src/api/api.ts`), and wrapped non-canceled `AxiosError`s in `localUploadChunk` (`frontend/src/component/Uploader/core/api/index.ts`) into `HTTPError` so `40073` and lost responses preserve the upload session and resume context instead of auto-cancelling after `500ms`.
  - Added `ChunkProgress.acknowledged?: boolean` set only after `uploadChunk` resolves (HTTP `200 OK`), serialized before `updateLocalCache()`; `uploadChunksWithDynamicPool` skips only server-acknowledged chunks (legacy sessions lacking `acknowledged` safely re-send), and `initBeforeUploadChunks` resets `loaded` on unacknowledged chunks so transferred socket bytes never skip completion.
  - Distinguished `40073` finalization conflicts (`MAX_FINALIZATION_RETRIES = 10`, capped exponential backoff up to `15s`, cancellation-aware), normal transient errors / third-party chunk errors (`MAX_RETRIES = 3`), and permanent `APIError` integrity/validation errors (fail immediately without retrying).
  - Flushed unacknowledged chunk state to resume cache on failure and guarded `Base.cancel()` against duplicate calls.
- **Backend cancel safety (`pkg/filemanager/fs/fs.go`, `pkg/filemanager/manager/upload.go`):** Added `UploadSession.Canceling` and `claimCancelUploadSession` / `releaseCancelUploadSession` under `lockUploadSession(sessionID)` so `CancelUploadSession` atomically blocks concurrent `MarkChunkUploaded`/`MarkRangeUploaded` from claiming `Finalizing`, refuses cancellation with `CodeLockConflict` (`40073`) while an unexpired `Finalizing` lease is active, releases `Canceling` on teardown errors, and no-ops on `Completed: true` tombstones.
- **Tests:** Added `frontend/src/component/Uploader/finalization.test.ts` (7 tests) and `service/explorer/upload_finalization_e2e_test.go` (slow finalization, duplicate chunk `40073`, active-finalization cancel `40073`, overwrite `v1`→`v2` safety, post-commit late cancel, lost-response retry, bytes, `mtime`, `hash_verified`, refcount, and quota).

## Rebase Notes

When updating from `upstream/master`:
1. Check whether upstream fixed any items in sections 4–5 (collaborative `shared_with_me`, account deletion FK cleanup) or bumped `golang.org/x/{net,crypto}` before keeping duplicate hunks.
2. Refresh `nix/package.nix` (`offlineCache.hash` if `frontend/yarn.lock` changed; `vendorHash` if `go.mod`/`go.sum` changed) and re-check whether the Go `1.27.5` override is still needed for the pinned `nixpkgs` revision.
3. Update this file with the new base commit and any dropped/adjusted changes.
