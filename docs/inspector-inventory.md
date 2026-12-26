# Aura Inspector — Deployment Inventory

Verified against `github.com/crushthenet/aura-inspector` source files and operator-reported VPS state (no secret values recorded).

## Target Host Environment (Verified)

| Property | Value |
| :--- | :--- |
| OS | Ubuntu 24.04.5 LTS (kernel `6.8.0-155-generic`) |
| Dokku version | `0.38.34` |
| Scheduler | `docker-local` |
| Docker `userns-remap` | Disabled (plain host UID/GID mapping) |
| `dokku` host user | `uid=1001`, `gid=1001`, groups: `adm, users, docker` |

## Application Runtime (From `aura-inspector` Repo)

- **Build:** Multi-stage `Dockerfile` (`golang:1.26-alpine` builder → `node:24-alpine` runtime with `@earendil-works/pi-coding-agent`).
- **Processes:** Single `web` process (`ENTRYPOINT ["/usr/local/bin/aura-inspector"]`, `CMD ["serve"]`). No `Procfile` exists; the River background job dispatcher (`MaxWorkers: 1`) runs **in-process** inside `serve` when `DATABASE_URL` is configured.
- **Health check:** `CHECKS` defines `/healthz ok`, served by `aura-core/webkit` on `0.0.0.0:$PORT` (default `8080`).
- **Runtime user (`Dockerfile`):**
  - Pinned to numeric `10001:10001` via `addgroup -g 10001 -S aura && adduser -u 10001 -S -G aura aura` and run as `USER aura` (verified in `aura-inspector/Dockerfile`).
  - Note: Existing live VPS containers built before this Dockerfile change may still run with Alpine's previous dynamic system UID/GID until the pinned image is deployed.

## Persistent Storage & Report Handoff

| Logical Name | Container Path | Env Var | Access | Behavior Verified in Code |
| :--- | :--- | :--- | :--- | :--- |
| `data` | `/app/data` | `AURA_DATA_DIR=/app/data` | `rw` | `internal/storage/local.go` (`LocalStore`) creates `/app/data/reviews` (`0700`) and writes artifacts (`0600`). |
| `strix-reports` | `/app/strix-reports` | `AURA_STRIX_REPORTS_DIR=/app/strix-reports` | `ro` | `internal/engine/engine.go` calls `os.ReadFile` only; never moves, modifies, or deletes imported files. |

### Current VPS State vs. Target `aura-deploy` Layout

- **Current VPS report dir:** `/var/lib/dokku/data/strix-results` (`drwxr-xr-x root:dokku`), mounted read-only at `/app/strix-reports`. Reports are currently dropped in as `root` (`install -o root -g dokku`).
- **Authenticated uploads:** None. Report handoff is purely filesystem-based.
- **Implication / Open Decisions for Milestone C:**
  1. **Publisher identity:** No dedicated host publisher user/group exists yet. If a non-root publisher process (e.g., a Strix agent) will drop reports later, provision a dedicated host user/group (or keep root-only publishing) and set group read/traverse (`0750`) for Inspector's mapped GID.
  2. **Host path migration:** `aura-deploy` derives managed host paths under `/var/lib/aura-deploy/apps/<app>/<name>`. Adopting this for the existing VPS requires a planned, explicit migration from `/var/lib/dokku/data/strix-results` (and the existing `/app/data` mount, if any) — never auto-detached or overwritten.
  3. **Report association:** `engine.go` currently calls `runners.FindLatestStrixReport(e.StrixReportsDir, snap.Target.Hostname())`, which selects by hostname and newest timestamp. PRD Section 6.5 notes that future report handoff should associate reports with an explicit app and review ID rather than newest timestamp alone.

## Database & Configuration Keys

- **PostgreSQL:** Optional in local dev (falls back to in-memory store), required in production for persistent reviews and River job queue (`DATABASE_URL`).
  - **Unverified:** Exact Dokku Postgres service name on the VPS (assumed `aura-inspector-db` in examples; verify with `aura-deploy inspect --app aura-inspector` on the host).
- **Required config keys in `prod` (`APP_ENV=prod`):**
  - `DATABASE_URL` (required for persistence + River)
  - `AURA_ADMIN_PASSWORD_HASH` (or `AURA_ADMIN_PASSWORD`; `config.Load()` fails in `prod` if neither is set)
- **Recommended / optional config keys:**
  - `AURA_SESSION_SECRET` (ephemeral random secret generated on startup if unset)
  - `AURA_SECURE_COOKIE` (defaults to `true` in `prod`)
  - `OPENROUTER_API_KEY`, `AURA_PI_PROVIDER`, `AURA_PI_MODEL_SMART`, `AURA_PI_MODEL_FAST`, `AURA_PI_MODEL_VISION`

## Unverified Fields Blocking Real Apply

Before running `aura-deploy apply` against the production Inspector VPS:
1. Verify exact numeric `runtime.uid` and `runtime.gid` of the `aura` user in the deployed `aura-inspector` container (or pin them in `aura-inspector/Dockerfile`).
2. Verify exact Dokku app name (`aura-inspector`) and existing Postgres service name (`dokku postgres:list` / `dokku postgres:info`).
3. Verify current live storage mounts on the VPS (`aura-deploy inspect --app aura-inspector`) so migration from `/var/lib/dokku/data/strix-results` is planned explicitly.
