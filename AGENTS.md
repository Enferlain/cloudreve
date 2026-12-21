# AGENTS.md

Guide for working in this repository (`Enferlain/cloudreve`), a hardened private-NAS fork of `Dvorinka/cloudreve` (base `upstream/master` at `4a25d6f8`, tag `v4.23.25`).

- Fork divergence log: [`FORK_CHANGES.md`](FORK_CHANGES.md) — update this whenever adding, modifying, or dropping fork-specific changes.
- NixOS deployment, hardened `conf.ini`, and backup guide: [`docs/nixos-deployment.md`](docs/nixos-deployment.md).
- Permanent data-integrity & reliability invariants and upgrade guide: [`docs/reliability-invariants.md`](docs/reliability-invariants.md).

## Repository Layout

| Path | Purpose |
| --- | --- |
| `main.go`, `cmd/` | CLI entrypoint (`server`, flags such as `-w` / `--use-working-dir`, `-c <conf.ini>`). |
| `application/` | Constants (including `-ldflags` `DisableSelfUpdate`), DI (`dependency/`), migrator, embedded `statics/assets.zip` (`.gitignore`d). |
| `ent/` | Ent schemas (`ent/schema/`) and generated ORM/migration code. |
| `inventory/` | Data-access clients (`user.go`, `file.go`, `ssobinding.go`, `acl.go`, `share.go`, `setting.go`, etc.) and SQLite connection setup (`client.go`). |
| `routers/`, `middleware/` | Gin routes, auth/admin/WebDAV middleware, delegated-admin gates. |
| `service/` | Request handlers grouped by domain (`admin/`, `basic/`, `callback/`, `explorer/`, `node/`, `oauth/`, `setting/`, `share/`, `user/`). |
| `pkg/` | Core subsystems: `auth/`, `cache/`, `conf/`, `crontab/`, `filemanager/` (`driver/local`, `fs/dbfs`, `lock`, `manager`, `workflows`), `mcp/`, `request/` (SSRF guard), `setting/`, `sms/`, `updatecheck/`, `webdav/`. |
| `frontend/` | React + MUI + Redux + Vite SPA (`yarn.lock` frozen in Nix; Vitest config in `frontend/vitest.config.ts`). |
| `nix/package.nix`, `flake.nix`, `flake.lock` | Reproducible Nix package (`cloudreve`, `frontend`) and `nixosModules.default` (`services.cloudreve-hardened`). |
| `docs/` | Upstream docs plus fork-specific `docs/nixos-deployment.md`. |
| `desktop/`, `android/`, `cli/` | Upstream subprojects (excluded from the Nix server build). |
| `.beads/`, `.agents/` | Beads (`bd`) local issue DB/config and project agent skills (`beads`). |
| `openspec/` | OpenSpec (`spec-driven`) specs (`specs/`), active/archived changes (`changes/`), and `config.yaml`. |

## Available Tools & Environment Notes

Checked in this workspace:
- `go` (`go1.27.4` in PATH) — **note:** `nix/package.nix` overrides `go_1_27` to **Go `1.27.5`** to resolve Go stdlib advisories (`GO-2026-7037`..`GO-2026-7052`).
- `node` (`v24.22.3`).
- `yarn` — **caveat:** `command -v yarn` currently resolves to `/mnt/c/Program Files/nodejs/yarn` on this machine. Inside Nix builds, `fetchYarnDeps` + `yarnConfigHook` runs offline against `frontend/yarn.lock` (`packageManager` is `yarn@1.22.22`).
- `nix` (`2.35.6`) — flakes enabled (`flake.lock` pinned).
- `git`, `rg` (ripgrep).
- `bd` (Beads CLI, `/home/imi/.local/bin/bd`) and `openspec` (`/home/imi/.local/share/pnpm/openspec`).
- `govulncheck` — not installed globally in PATH; run via `nix shell` or `go run golang.org/x/vuln/cmd/govulncheck@latest -mode=binary ./result/bin/cloudreve` when auditing.
- Remotes: `origin` (`https://github.com/Enferlain/cloudreve`), `upstream` (`https://github.com/Dvorinka/cloudreve.git`).

### Subagents

Before handoff always use a subagent of a lower tier (or medium effort) to review the finished work and address its findings before committing.

## Common Commands

### Backend (Go)
```bash
GOFLAGS="-p=2" GOMEMLIMIT="4GiB" go vet ./...
GOFLAGS="-p=2" GOMEMLIMIT="4GiB" go test -count=1 ./...
# Single package / test:
GOFLAGS="-p=2" GOMEMLIMIT="4GiB" go test -v ./inventory -run TestUserDelete
```
- **SQLite foreign-key gotcha:** `enttest.Open` does **not** enable SQLite foreign keys by default. For deletion, constraint, or migration tests, open a temp SQLite DB with `?_fk=1` and `db.SetMaxOpenConns(1)` (see `inventory/file_delete_test.go` and `inventory/user_delete_test.go`).
- `CGO_ENABLED=0` pure-Go SQLite (`modernc.org/sqlite`) is used in the Nix build.

### Frontend (`frontend/`)
```bash
cd frontend
yarn vitest run --config vitest.config.ts
NODE_OPTIONS="--max-old-space-size=4096" yarn build
```
(There is also `yarn build-prod`, `yarn lint`, `yarn format:check`, and `yarn test:markdown` in `frontend/package.json`.)

### Nix Build (from clean checkout)
```bash
nix build .#frontend
nix build .#default

# Verify nothing untracked is relied upon:
tmp=$(mktemp -d) && trap 'rm -rf "$tmp"' EXIT
git clone --depth 1 "file://$PWD" "$tmp/src"
nix build "git+file://$tmp/src#default" --no-link
```
- `application/statics/assets.zip` is `.gitignore`d and injected by `nix/package.nix` in `preBuild` and `preCheck`.
- The Nix derivation renames `$out/bin/Cloudreve` to `$out/bin/cloudreve` in `postInstall`.
- If `go.mod`/`go.sum` changes, update `vendorHash` in `nix/package.nix`.
- If `frontend/yarn.lock` changes, update `offlineCache.hash` in `nix/package.nix`.
- If `flake.nix` inputs change, regenerate and commit `flake.lock`.

## Working Conventions & Guardrails

- **Task & change tracking:**
  - Use **Beads (`bd`)** for durable issue/task tracking, blockers, dependencies, and persistent project notes (`bd ready`, `bd update <id> --claim`, `bd close <id>`, `bd remember`; see the managed Beads sections below).
  - Use **OpenSpec** (`openspec/`, `spec-driven` schema) for non-trivial changes that need a proposal, design, delta specs, and tasks before coding (`openspec/changes/` while active, archived into `openspec/specs/` once complete). Use the OpenSpec skills (`openspec`, `openspec-explore`, `openspec-propose`, `openspec-apply-change`, `openspec-update-change`, `openspec-sync-specs`, `openspec-archive-change`).
- **Track fork divergence:** Whenever you add a fork-only patch, fix a bug ahead of upstream, or drop a change after rebasing on `upstream/master`, update [`FORK_CHANGES.md`](FORK_CHANGES.md).
- **Security invariants:**
  - Never weaken backend authorization or ACL checks to work around frontend gating.
  - Keep `DisableSelfUpdate=true` in Nix builds and keep `[OptionOverwrite]` active ahead of KV/DB settings in `MasterMode` (`application/dependency/dependency.go`).
  - Keep hard-delete cleanup (`schema.SkipSoftDelete(ctx)`) consistent across `inventory/user.go`, `inventory/ssobinding.go`, and `inventory/file.go` — and never delete `Entity` rows owned by `Entity.CreatedBy` (they must rely on `ON DELETE SET NULL` to preserve files uploaded into shared folders).
- **Targeted exploration:** Prefer the `codebase-memory` graph tools when exploring repository structure/call chains; use `rg` and `read_file` for exact text lookups.
- **No unapproved pushes or production changes:** Run tests against disposable local/in-memory databases only. Do not push or deploy without user approval.
- **Upstream sync workflow:** Keep fork changes minimal, focused, and paired with targeted regression tests to simplify future rebases against `upstream/master`.

<!-- BEGIN BEADS INTEGRATION v:1 profile:minimal hash:46cd31e7 -->
## Beads Issue Tracker

This project uses **bd (beads)** for issue tracking. Run `bd prime` to see full workflow context and commands.

### Quick Reference

```bash
bd ready              # Find available work
bd show <id>          # View issue details
bd update <id> --claim  # Claim work
bd close <id>         # Complete work
```

### Rules

- Use `bd` for ALL task tracking — do NOT use TodoWrite, TaskCreate, or markdown TODO lists
- Run `bd prime` for detailed command reference and session close protocol
- Use `bd remember` for persistent knowledge — do NOT use MEMORY.md files

**Architecture in one line:** issues live in a local Dolt DB; sync uses `refs/dolt/data` on your git remote; `.beads/issues.jsonl` is a passive export. See https://github.com/gastownhall/beads/blob/main/docs/core-concepts/sync-concepts.md for details and anti-patterns.

## Agent Context Profiles

The managed Beads block is task-tracking guidance, not permission to override repository, user, or orchestrator instructions.

- **Conservative (default)**: Use `bd` for task tracking. Do not run git commits, git pushes, or Dolt remote sync unless explicitly asked. At handoff, report changed files, validation, and suggested next commands.
- **Minimal**: Keep tool instruction files as pointers to `bd prime`; use the same conservative git policy unless active instructions say otherwise.
- **Team-maintainer**: Only when the repository explicitly opts in, agents may close beads, run quality gates, commit, and push as part of session close. A current "do not commit" or "do not push" instruction still wins.

## Session Completion

This protocol applies when ending a Beads implementation workflow. It is subordinate to explicit user, repository, and orchestrator instructions.

1. **File issues for remaining work** - Create beads for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **Handle git/sync by active profile**:
   ```bash
   # Conservative/minimal/default: report status and proposed commands; wait for approval.
   git status

   # Team-maintainer opt-in only, unless current instructions forbid it:
   git pull --rebase
   bd dolt push
   git push
   git status
   ```
5. **Hand off** - Summarize changes, validation, issue status, and any blocked sync/commit/push step

**Critical rules:**
- Explicit user or orchestrator instructions override this Beads block.
- Do not commit or push without clear authority from the active profile or the current user request.
- If a required sync or push is blocked, stop and report the exact command and error.
<!-- END BEADS INTEGRATION -->

<!-- BEGIN BEADS CODEX SETUP: generated by bd setup codex -->
## Beads Issue Tracker

Use Beads (`bd`) for durable task tracking in repositories that include it. Use the `beads` skill at `.agents/skills/beads/SKILL.md` (project install) or `~/.agents/skills/beads/SKILL.md` (global install) for Beads workflow guidance, then use the `bd` CLI for issue operations.

### Quick Reference

```bash
bd ready                # Find available work
bd show <id>            # View issue details
bd update <id> --claim  # Claim work
bd close <id>           # Complete work
bd prime                # Refresh Beads context
```

### Rules

- Use `bd` for all task tracking; do not create markdown TODO lists.
- Run `bd prime` when Beads context is missing or stale. Codex 0.129.0+ can load Beads context automatically through native hooks; use `/hooks` to inspect or toggle them.
- Keep persistent project memory in Beads via `bd remember`; do not create ad hoc memory files.

**Architecture in one line:** issues live in a local Dolt DB; sync uses `refs/dolt/data` on your git remote; `.beads/issues.jsonl` is a passive export. See https://github.com/gastownhall/beads/blob/main/docs/core-concepts/sync-concepts.md for details and anti-patterns.
<!-- END BEADS CODEX SETUP -->
