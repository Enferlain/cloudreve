# Timestamp Semantics & Dry-Run Reconciliation

## Timestamp Semantics

This fork separates logical file modification timestamps from physical entity lifecycle bookkeeping without adding breaking schema migrations:

| Field | Meaning | Preserved Across |
| --- | --- | --- |
| `files.updated_at` | Logical file's modification timestamp (initialized from client `last_modified` when supplied, otherwise server `time.Now()`). Used by Explorer sorting/filtering, WebDAV `DAV:getlastmodified`, master & slave ZIP archives, parallel DEFLATE ZIP archives, viewer metadata, and desktop sync. | Rapid/deduplicated uploads, `Copy`, `Move` (`SetParent`), `Rename`, Trash (`SoftDelete`), `Restore`, media-metadata extraction, and FTS indexing. Intentionally updated by explicit content replacement (`UpgradePlaceholder`), version switch (`VersionControl`), and upstream user-metadata edits (`tag:*`, `props:*`, `customize:*`, tested by `pkg/filemanager/manager/metadata_test.go`). |
| `files.created_at` | Immutable server record creation timestamp (`Default(time.Now)`). **Not** source filesystem birth/creation time (`btime`/`crtime`). | Always immutable. |
| `entities.updated_at` | Physical blob/version timestamp. Never used as a substitute for logical file timestamps in archive workflows. | Rapid/deduplicated uploads, `Copy`, `Delete`, `DeleteNodes`, `UnlinkEntity`, `RemoveStaleEntities`, `RelocateEntity`, `UpdateEntityProps`, `CreateEntity` edge attachment, `masterkey` rotation, and migrator refcount bumps. |
| `entities.created_at` | Immutable server entity record creation timestamp. | Always immutable. |
| `metadata` (`music:*`, `exif:*`, etc.) | Independent per-file extracted or user-assigned metadata keyed uniquely on `(file_id, name)`. | Never shared across files linked to the same physical entity; rapid uploads persist caller-supplied `req.Props.Metadata` identically to normal uploads. |

### Dedicated Source Timestamp Fields (Design Decision)

Adding separate `source_modified_at` / `source_created_at` columns is **deferred** as a standalone feature request rather than bundled into these bug fixes:
- Browser `File` API exposes only `lastModified`, not OS birth time (`btime`/`crtime`).
- Introducing new columns requires schema migration, API/DTO updates, frontend/WebDAV/CLI/sync changes, and would not recover historical timestamps already overwritten in existing rows.
- Explicitly preserving `files.updated_at` and `entities.updated_at` on non-content mutations fixes the live data-loss bugs cleanly without breaking existing consumers (sorting, filtering, WebDAV, desktop sync).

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
