# NixOS Private NAS Deployment & Backup Guide

This document describes how to build, configure, run, and back up this hardened Cloudreve build on a private family NixOS NAS behind a VPN and Authelia.

## 1. Reproducible Nix Build

The Nix package is defined in [`nix/package.nix`](../nix/package.nix) and exposed by [`flake.nix`](../flake.nix):

- Pins frontend dependencies with `fetchYarnDeps` + `yarnConfigHook` against `frontend/yarn.lock` (frozen `--offline` build).
- Packs `frontend/build` into `application/statics/assets.zip` and embeds it into the Go binary.
- Pins Go dependencies via `buildGoModule` with `CGO_ENABLED=0` (pure-Go SQLite via `modernc.org/sqlite`).
- Sets `-X github.com/cloudreve/Cloudreve/v4/application/constants.DisableSelfUpdate=true` so self-update is permanently compiled out.
- Uses a Go `1.27.5` toolchain override in `nix/package.nix` (`go_1_27` >= `1.27.5`) so Go stdlib advisories (`GO-2026-7037`..`GO-2026-7052`) are resolved in the built binary.

This repository includes pinned `flake.lock`, `offlineCache.hash`, and `vendorHash`:

```bash
nix build .#frontend
nix build .#default
```

## 2. SSD vs HDD Storage Separation

Keep all metadata, configuration, SQLite WAL files, cache persistence, temp uploads, and logs on **SSD**, while storing uploaded user blobs on **HDD**:

| Component | Recommended Location | Storage Tier | How Configured |
| --- | --- | --- | --- |
| Configuration (`conf.ini`) | `/var/lib/cloudreve/conf.ini` | SSD | `-c /var/lib/cloudreve/conf.ini` |
| SQLite DB + WAL/SHM | `/var/lib/cloudreve/cloudreve.db` | SSD | `[Database] DBFile` |
| KV cache persistence | `/var/lib/cloudreve/data/cache_persist.bin` | SSD | `-w` (`--use-working-dir`) + `WorkingDirectory=/var/lib/cloudreve` |
| Temp chunks / staging | `/var/cache/cloudreve/temp` | SSD | `[OptionOverwrite] temp_path` |
| User avatars | `/var/lib/cloudreve/avatar` | SSD | `[OptionOverwrite] avatar_path` |
| Service logs | systemd journald (`journalctl -u cloudreve`) | SSD | stdout/stderr to journald |
| User file blobs | `/srv/nas/cloudreve/{uid}/{path}/{randomkey}_{filename}` | HDD | Admin UI Local Storage Policy `DirNameRule` + `ReadWritePaths` |

Important notes:
- Always pass **`-w` (`--use-working-dir`)** with **`WorkingDirectory=/var/lib/cloudreve`** so Cloudreve does not attempt to write `data/` next to the read-only `/nix/store/.../bin/cloudreve` binary.
- Configure the Local Storage Policy directory rule under `/srv/nas/cloudreve/...` cleanly using a normal directory (not a symlink) so `os.OpenRoot` containment keeps all file I/O confined inside the HDD tree.
- Do **not** point `temp_path` or SQLite files to HDD if you want the HDD to spin down cleanly when idle.

## 3. Hardened `conf.ini` Baseline (Private NAS)

Store `conf.ini` out-of-store (e.g. `/var/lib/cloudreve/conf.ini`, owned `0600 cloudreve:cloudreve`) because `[OptionOverwrite]` may include secrets such as `sso_client_secret`:

```ini
[System]
Mode = master
Listen = 127.0.0.1:5212
Debug = false
; Only trust X-Forwarded-For from your local reverse proxy on loopback/LAN
ProxyHeader = X-Forwarded-For
LogLevel = warning

[Database]
Type = sqlite
DBFile = /var/lib/cloudreve/cloudreve.db

[OptionOverwrite]
; Authorization & attack-surface hardening
disable_delegated_admin = 1
remote_download_enabled = 0
credits_enabled = 0
payment_stripe_enabled = 0
mcp_enabled = 0
self_update_enabled = 0
register_enabled = 0

; Disable unused third-party / SMS login providers
sms_enabled = 0
sms_register_enabled = 0
qq_connect_enabled = 0
qq_connect_register_enabled = 0
qq_login = 0
wechat_connect_enabled = 0
wechat_connect_register_enabled = 0

; OIDC via Authelia (subject-pinned, verified email required, no email auto-link)
sso_enabled = 1
sso_display_name = Authelia
sso_issuer = https://auth.example.internal
sso_client_id = cloudreve
sso_client_secret = <REPLACE_WITH_SECRET>
; openid profile email are always included; sso_scopes adds extra scopes:
sso_scopes = groups
sso_require_verified_email = 1
sso_auto_link_by_email = 0
sso_group_claim = groups
sso_allowed_groups = cloudreve-users
sso_register_enabled = 1
sso_auto_redirect = 0

; Keep transient writes off the Nix store and HDD
temp_path = /var/cache/cloudreve/temp
avatar_path = /var/lib/cloudreve/avatar

; Reduce periodic SSD/HDD wakeups (this fork also skips empty entity recycle writes)
cron_entity_collect = @daily
cron_trash_bin_collect = @daily
cron_oauth_cred_refresh = off
cron_grant_expire = off
; Opt-in retention cleanup for completed/canceled tasks (0 = disabled by default)
cron_task_cleanup = @daily
task_retention_days = 14
```

> **PostgreSQL 18 note:** When migrating from SQLite to PostgreSQL 18 (see [`docs/database-recovery-and-pg-migration.md`](database-recovery-and-pg-migration.md)), replace the `[Database]` section with `Type = postgres`, `Host`, `Port`, `User`, `Password`, `Name`, and `SSLMode`, and order the systemd unit after PostgreSQL (`systemd.services.cloudreve = { after = [ "postgresql.service" ]; requires = [ "postgresql.service" ]; };`).

### Initial Administrator Provisioning & Associating Authelia (`sso_auto_link_by_email = 0`)

On a fresh database, Cloudreve elevates the **first created user (`ID == 1`)** to the `Admin` group (`GroupID == 1`):

1. **Fresh install (recommended):** Boot with `register_enabled = 0`, `sso_enabled = 1`, `sso_register_enabled = 1`, and `sso_auto_link_by_email = 0` (optionally restrict `sso_allowed_groups` to an admin group on first boot). Sign in **first** via Authelia as the administrator: Cloudreve provisions `ID == 1`, elevates it to `Admin`, and permanently binds `(issuer, subject)` in `sso_binding`. Then broaden `sso_allowed_groups` to `cloudreve-users` (or disable `sso_register_enabled = 0` once all family members have logged in).
2. **Existing local administrator (`ID == 1` already exists):** Sign in with the local admin password, let the administrator's Authelia account provision once via OIDC, and promote that Authelia-bound user to `Admin` in **Admin -> Users** (retaining `ID == 1` only for break-glass recovery or disabling local password login). Self-service OIDC linking onto an existing local account is intentionally not exposed while `sso_auto_link_by_email = 0`.

### Private CA for Internal HTTPS OIDC Issuers

If Authelia uses a certificate signed by a private internal CA, add the CA certificate to NixOS via `security.pki.certificateFiles = [ /path/to/internal-ca.pem ];` (or set `SSL_CERT_FILE` in the `cloudreve` systemd service environment). `ssoURLValidator` allowlists the `sso_issuer` hostname in SSRF validation while preserving standard Go TLS `ServerName` and CA chain verification.

## 4. Minimizing SSD Writes, Scans, and HDD Spin-Ups

This fork includes runtime changes to avoid unnecessary disk activity when the NAS is idle:
- **No idle entity-recycle SQLite task writes**: `CronTypeEntityCollect` checks `ListStaleEntitiesBatch(ctx, 0, 1)` read-only first and skips queuing a persisted `ent.Task` row when no stale entities exist.
- **Disabling unneeded crons**: Setting any `cron_*` value in `[OptionOverwrite]` to `off`, `disabled`, or `""` skips scheduling that job at startup.
- **SQLite temp storage in memory**: `PRAGMA temp_store = MEMORY;` is enabled alongside WAL mode and `PRAGMA synchronous = NORMAL;` so transient sorts/temp tables stay in RAM instead of hitting SSD.
- **No background HDD directory walks**: Cloudreve tracks file metadata in SQLite rather than polling HDD directories; during normal idle periods, HDD stays unaccessed.
- **Thumbnails**: Built-in/external thumbnail generation (`thumb_entity_suffix`) writes sidecar `._thumb` files next to blobs when thumbnails are requested. Disable unneeded external generators (`thumb_ffmpeg_enabled`, `thumb_vips_enabled`, `thumb_libreoffice_enabled`, `thumb_libraw_enabled`) via admin settings if you do not want on-demand media transcoding.

## 5. Coordinated Database + File Backup Procedure

SQLite metadata (SSD) and blob files (HDD) must remain mutually consistent. If you back up SQLite at time $T_1$ while uploads/deletions happen on HDD before time $T_2$, the backup can contain dangling database rows or orphaned blobs.

Because this is a private family NAS, a **brief service stop** combined with filesystem snapshots (ZFS/Btrfs/LVM) gives a zero-skew, crash-consistent backup with minimal downtime:

1. **Quiesce Cloudreve briefly** (flushes in-flight HTTP handlers, checkpoints SQLite WAL, persists KV cache to `data/cache_persist.bin`):
   ```bash
   systemctl stop cloudreve
   ```
2. **Create atomic snapshots of both SSD state and HDD storage immediately**:
   - Example (Btrfs):
     ```bash
     STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
     btrfs subvolume snapshot -r /var/lib/cloudreve "/var/lib/.snapshots/cloudreve-ssd-${STAMP}"
     btrfs subvolume snapshot -r /srv/nas/cloudreve "/srv/nas/.snapshots/cloudreve-hdd-${STAMP}"
     ```
   - Example (ZFS):
     ```bash
     STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
     zfs snapshot "ssdpool/cloudreve-state@${STAMP}"
     zfs snapshot "hddpool/cloudreve-files@${STAMP}"
     ```
   - If the state dataset is plain ext4/xfs without SSD snapshots, run `sqlite3 /var/lib/cloudreve/cloudreve.db ".backup '/var/backups/cloudreve/cloudreve-${STAMP}.db'"` while `cloudreve` is stopped and copy `conf.ini` + `data/` before taking the HDD snapshot.
3. **Resume Cloudreve immediately** (total service pause is typically under 2 seconds):
   ```bash
   systemctl start cloudreve
   ```
4. **Replicate from the consistent snapshots** (using `restic`, `borg`, `zfs send`, or `btrfs send`) while Cloudreve is already back online serving requests.
5. **Restore ordering**: Stop `cloudreve`, restore **both** `/var/lib/cloudreve` (SSD) and `/srv/nas/cloudreve` (HDD) from the **same** timestamped snapshot pair, verify permissions (`cloudreve:cloudreve`), and start `cloudreve`.
