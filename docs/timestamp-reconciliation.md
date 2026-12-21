# Timestamp Semantics, Client Capabilities & Dry-Run Reconciliation

## Filesystem Timestamp Semantics

Following Windows and Linux filesystem conventions, this fork separates five distinct timestamp concepts:

| Concept | Storage | Semantics & Invariants |
| --- | --- | --- |
| **Content modification time (`mtime`)** | `files.updated_at` | Logical file's source modification timestamp, independent per logical file even when sharing a physical entity. Preserved across **all** non-content operations: rapid/deduplicated uploads, `Copy`, `Move`, `Rename`, Trash (`SoftDelete`), `Restore`, permissions/ACL edits, tags (`tag:*`), custom properties (`props:*`), colors, icons, customization (`customize:*`), media-metadata extraction, thumbnail generation, reference-count changes, storage relocation, and DB bookkeeping. Only actual content replacement, version restoration (which restores the **selected logical version's** recorded `mtime`), or an explicit user-requested timestamp edit may alter it. |
| **Creation / birth time (`btime` / `crtime`)** | `files.props.source_created_at` (`*time.Time`) | Optional original source creation/birth timestamp supplied by clients that can retrieve it. Strictly separated from immutable server `files.created_at`. `nil` when unavailable (never fabricated from upload time, `mtime`, or media capture time). |
| **Timestamp provenance** | `files.props.last_modified_is_source` (`bool`), `files.props.version_modified_is_source` (`map[string]bool`) | Distinguishes explicit source timestamps (including Unix epoch `0` and pre-1970 negative values) from server-generated `time.Now()` timestamps. Server-generated timestamps are acceptable for newly created/edited content with no source timestamp, but are never misrepresented as original source timestamps. |
| **Per-file logical version timestamps** | `files.props.version_modified_at` (`map[string]time.Time`), `files.props.last_modified_unknown` (`bool`) | Maps entity ID (decimal string) to the modification timestamp recorded for that version **on this logical file** (never borrowed from a sibling file sharing the same physical entity). Before the first replacement or switch under this implementation, `UpgradePlaceholder` and `SetPrimaryEntity` snapshot the outgoing version's known logical timestamp (preserving legacy versions when possible). `VersionControl` restores the selected version's recorded timestamp and provenance flag. For truly unrecorded legacy historical versions, `files.updated_at` is left untouched for DB/API compatibility, `last_modified_is_source` is cleared, and `last_modified_unknown = true` so clients, version lists (`Entity.modified_unknown`), archives, and sync never present an unrelated date as that version's original timestamp. |
| **Metadata / record change time (`ctime`) & access time (`atime`)** | Not overloaded onto `files.updated_at` | Cloudreve's `ent/schema/file.go` update hook and `Entity`'s `UpdateDefault(time.Now)` have been removed so bookkeeping updates leave `mtime` and `entities.updated_at` untouched in SQL (no stale read-modify-write). `atime` is not tracked and is written as `0` in NTFS ZIP extra fields rather than fabricated. |
| **Physical entity timestamps** | `entities.created_at` (immutable), `entities.updated_at` | Physical blob/version record timestamps (`EntityCommonMixin` has no `UpdateDefault`). Never mutated by refcount changes, M2M links, relocation, recycle options, or key rotation, and never substituted for logical file timestamps in ZIP archives. |
| **Embedded media metadata** | `metadata` (`music:*`, `exif:*`, etc.), unique on `(file_id, name)` | Owned independently per logical file; never copied between sibling files sharing an entity and never silently substituted into `files.updated_at`. |

### Missing vs. Epoch (`0`) vs. Pre-1970 Timestamps
- `service/explorer/upload.go` uses `*int64` for `last_modified` and `source_created_at`: omitted/`null` means *unavailable*, `0` means `1970-01-01T00:00:00Z`, and negative values represent pre-1970 timestamps.
- `pkg/webdav/webdav.go` parses `X-OC-Mtime` (Unix seconds integer, including `0` and negative values) on both regular and ranged `PUT`.
- `frontend/src/component/Uploader/core/uploader/base.ts` sends `last_modified` whenever `Number.isFinite(file.lastModified)` (preserving `0` and negative values).
- `desktop/crates/cloudreve-sync/src/tasks/upload.rs` converts `SystemTime` using signed `i64` arithmetic without clamping pre-1970 values to `0`, and sends `source_created_at` via `meta.created().ok()` when supported by the OS/filesystem.

### Archive ZIP Precision & Consistency
All three archive paths — sequential (`CreateHeader`), parallel DEFLATE (`CreateRaw`), and slave (`SlaveCreateArchiveTask`) — call the shared `fs.ApplyZipTimestamps` helper:
- Populates legacy MS-DOS `ModifiedDate`/`ModifiedTime` in UTC (2s fallback), clamped to `1980-01-01 00:00:00` when the year is before `1980` so readers without NTFS `0x000a` never see a wrapped future year (e.g. `2098`).
- Clears `FileHeader.Modified` before calling `CreateHeader` so Go's `archive/zip` does not append a duplicate trailing `0x5455` field.
- Emits Info-ZIP `0x5455` Extended Timestamp in UTC (signed `int32` Unix seconds `[MinInt32, MaxInt32]`, 1s precision, carrying optional `crtime` flag `0x04` when also within `[MinInt32, MaxInt32]`; omits values outside `[MinInt32, MaxInt32]` instead of wrapping).
- Emits NTFS `0x000a` Extra Field **last** with exact **100-nanosecond precision** from year 1601 onwards (handling odd seconds, sub-second ticks, epoch `0`, pre-1970, post-2038, and optional `ctime`; `atime` is always `0`).
- When `LastModifiedUnknown` is true on a legacy version, archive creation leaves DOS `ModifiedDate`/`ModifiedTime` at `0` (and omits `0x5455` and sets NTFS `mtime = 0` when `source_created_at` is present). Extraction never mistakes the default DOS zero sentinel (`1979-11-30`) for an original source timestamp (`LastModified: nil`, `LastModifiedIsSource: false`).
- Extraction (`ExtractArchiveTask` and `SlaveExtractArchiveTask`) matches both `github.com/klauspost/compress/zip.FileHeader` (used by `mholt/archives`) and stdlib `archive/zip.FileHeader` and calls `fs.ExtractZipTimestamps` (decoding `0x5455` as signed `int32` and giving NTFS `0x000a` precedence).
- **Verified third-party archive tool quirks:**
  - **Windows 7-Zip (`C:\Program Files\7-Zip\7z.exe`):** Preserves exact 100ns `mtime` and `ctime` on NTFS in **both** directions (Cloudreve → 7-Zip and 7-Zip `-mtc=on` → Cloudreve), including pre-1970 (`1969-12-31T23:59:59.5000000Z`) and epoch `0`.
  - **Windows `tar.exe` (libarchive/bsdtar):** Reads `0x5455` as unsigned `uint32` and ignores NTFS `0x000a`. Exact 1s UTC for `1970`–`2038`, but negative signed `0x5455` (`-1`) extracts as year **`2106`**. Use 7-Zip or Cloudreve extraction for pre-1970 archives.
  - **Linux Info-ZIP `unzip`:** Restores exact `0x5455` UTC for `1970`–`2038`, ignores negative `0x5455` and NTFS `0x000a` (falling back to timezone-naive DOS `1980-01-01 00:00:00` for pre-1970, no `2098` wraparound), and exits `1` with `stripped absolute path spec` for Cloudreve's leading-`/` entry names.

### Client Capabilities, Limitations & Timestamp-Preserving Downloads

| Surface | Status | Preserves `mtime`? | Preserves `btime`/`crtime`? | Notes & Limitations |
| --- | --- | --- | --- | --- |
| **Web browser upload** | Implemented & verified | Yes (incl. `0`/negative) | **Unsupported** (browser limit) | The browser `File` API exposes only `lastModified`, not OS birth time. `source_created_at` stays unset rather than fabricated. |
| **Web browser ordinary download** | Unsupported (browser limit) | **No** | **No** | Browsers cannot restore OS filesystem timestamps on saved downloads. **Use a timestamp-preserving download method:** (a) download as a **ZIP archive** and extract with a timestamp-aware tool, (b) use the **desktop sync client**, or (c) use the **CLI**. |
| **Desktop sync client (Rust)** | Implemented & verified (`cloudreve-api`, `cloudreve-sync` built & tested with OpenSSL 3.5.9; Windows CFAPI runtime not executed on Linux) | Yes (100ns via NTFS `FileTime` on Windows; `File::set_modified` on non-Windows; pre-1970 supported; skips `last_modified_unknown`) | Yes where OS supports `meta.created()` (`source_created_at` deserialized and stored in inventory `props`; never substitutes server `created_at`) | When both sides carry non-empty `primary_entity` ETags and they differ, `remote_change` treats it as a legitimate remote change (version restore or older-mtime replacement upload) while `plan_file_actions` still enforces conflict protection whenever `local_changed` is true. When an ETag is missing, `RemoteChange::Older` remains active. |
| **Desktop FUSE driver (`fuse_fs.rs`)** | Implemented & compiled (unit + `fuse_mount` integration tested) | Yes (uses `props` `updated_at_rfc3339`, pre-1970, restores `mtime` on hydration, skips `last_modified_unknown`) | Exposes `source_created_at_rfc3339` when present (otherwise `UNIX_EPOCH`, never server `created_at`) | `atime`/`ctime` mirror resolved `mtime`. |
| **CLI (`cli/`)** | Implemented & verified (`bun install --frozen-lockfile`, `tsc`, `build`, 348 Vitest tests incl. real `@cloudreve/sdk` v1.1.0 HTTP round-trip) | Yes: `source()` captures `mtimeMs` (floor, incl. `0`/negative) and `destination().finish()` restores `mtime` via `utimes` using `Date` objects (required on Node/libuv for pre-1970; skips `last_modified_unknown`). Real `@cloudreve/sdk` v1.1.0 serializes `last_modified` verbatim on `PUT /api/v4/file/upload` and preserves `FileSchema` extra fields via `v.looseObject`. | **Partially blocked by upstream `@cloudreve/sdk` v1.1.0**: CLI sends `source_created_at` when `birthtimeMs !== 0`, but SDK v1.1.0's hardcoded `requestSpec` in `dist/transfers/upload.js` currently drops `source_created_at` before sending the request. POSIX userspace cannot set birth time on download. | Upgrading `@cloudreve/sdk` to include `source_created_at` in `requestSpec` enables upload birth-time preservation without CLI changes. |
| **WebDAV** | Implemented & verified | Yes via `X-OC-Mtime` (`PUT` & ranged `PUT` chunk 0); `PROPFIND` exposes `getlastmodified` | Not via standard `PROPFIND` | Clients omitting `X-OC-Mtime` get server-generated `time.Now()` with `last_modified_is_source = false`. |
| **ZIP archive & extract** | Implemented & verified (Cloudreve `ExtractArchiveTask`, external Info-ZIP `zip`/`unzip`, Windows 7-Zip `7z.exe` both directions on real NTFS, Windows `tar.exe`, and Python `zipfile`; Windows Explorer GUI & WinRAR not executed) | Yes (100ns NTFS + 1s signed `0x5455` + 2s DOS clamped >=1980; zero DOS sentinel never mistaken for source date) | Yes in ZIP and recovered on Cloudreve master/slave extraction & Windows 7-Zip NTFS extraction (`0x000a` + `0x5455`) | See verified third-party quirks above (`tar.exe` treats negative `0x5455` as unsigned `2106`; `unzip` falls back to DOS `1980-01-01`). |
| **Migrations / backup / recovery** | Implemented & verified | Yes (`EntityCommonMixin` + no `File` hook) | Yes (`files.props` JSON preserved verbatim by `migrate-pg`) | `cloudreve migrate-pg` copies `files.props`, `updated_at`, and `created_at` verbatim. |

---

## Dry-Run Reconciliation for Historically Affected Rows

> **Important:** Lost `files.updated_at` values from pre-`636bb46c` rapid uploads or pre-fix `Copy`/`Move`/`Rename`/`Trash`/`Restore` operations **cannot** be recovered from the Cloudreve database alone. Never invent dates or silently substitute `exif:DateTimeOriginal` (media capture time != filesystem mtime) into `files.updated_at`.

### 1. Read-Only Candidate Inspection (PostgreSQL)

Identify logical files sharing a physical entity whose `updated_at` differs from the entity or was written near upload/server time (possible pre-`636bb46c` rapid-upload resets):

```sql
SELECT
    f.id          AS file_id,
    f.owner_id,
    f.name,
    f.size,
    f.created_at  AS file_created_at,
    f.updated_at  AS file_updated_at,
    e.id          AS entity_id,
    e.reference_count,
    e.hash,
    e.updated_at  AS entity_updated_at
FROM files f
JOIN entities e ON e.id = f.primary_entity
WHERE f.type = 0
  AND e.reference_count > 1
  AND ABS(EXTRACT(EPOCH FROM (f.updated_at - f.created_at))) < 5
ORDER BY e.id, f.id;
```

Inspect **possible** matches against your local intact source tree only as candidates—never auto-apply from `entity.updated_at` alone, because identical content uploaded from different sources or times may legitimately have different mtimes.

### 2. Local Source-Tree Dry-Run Inventory

On the machine holding the intact original files, export a read-only manifest of `(relative_path, name, size, sha256, mtime_iso)`:

```bash
python3 - <<'PY' > /tmp/local_manifest.tsv
import hashlib, os, datetime
root = "/path/to/intact/source"
for dirpath, _, filenames in os.walk(root):
    for fn in sorted(filenames):
        p = os.path.join(dirpath, fn)
        if not os.path.isfile(p):
            continue
        st = os.stat(p)
        h = hashlib.sha256()
        with open(p, "rb") as f:
            for chunk in iter(lambda: f.read(1 << 20), b""):
                h.update(chunk)
        mtime = datetime.datetime.fromtimestamp(st.st_mtime, tz=datetime.timezone.utc).isoformat()
        rel = os.path.relpath(p, root)
        print(f"{rel}\t{fn}\t{st.st_size}\t{h.hexdigest()}\t{mtime}")
PY
```

### 3. Read-Only Comparison & Approval Gate

Compare the database export with `/tmp/local_manifest.tsv` using **strict triple match**:
1. Same logical owner and relative path (or unique `(name, size, sha256)` match within the same owner scope).
2. Exact `size` and exact `sha256` match against `entities.hash` (re-verifying the blob on disk if `entities.hash` is empty or untrusted).
3. Exclude any ambiguous multi-match rows (report them for manual review instead of guessing).

Generate a **review-only report** (CSV/SQL preview wrapped in `BEGIN; ... ROLLBACK;`) showing:
`file_id | logical_path | current_updated_at | source_mtime | match_basis | confidence`

Only after manual review of the diff report—and a verified database backup—apply approved rows explicitly in a single transaction, leaving unmatched/ambiguous rows untouched.

---

## Deduplication Authorization Boundary

- Default and recommended setting: **`upload_dedup_scope = "owner"`** (same-owner deduplication only).
- **Do not** rely on server-side hash verification alone as authorization for cross-user (`global`) deduplication: matching a hash proves knowledge of a digest, not independent possession or authorization to access another user's file.
- Encrypted storage policies and entities carrying `EncryptMetadata` are excluded from deduplication at both the frontend and backend layers.
