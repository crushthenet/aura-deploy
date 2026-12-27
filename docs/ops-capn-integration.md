# Aura Deploy — Integration Guide for Ops Capn v2

Use this document as the handoff specification when adding `aura-deploy` companion CLI support to **Ops Capn v2** (following the same companion-CLI pattern already used for `bosun`).

---

## 1. What `aura-deploy` Is (and Boundary With Ops Capn)

`aura-deploy` is a single static Linux Go binary installed on a Dokku VPS (`/usr/local/bin/aura-deploy`). It has **no background daemon, no database, no web UI, and no SSH key custody**.

- **Ops Capn** remains the everyday SSH workbench, terminal, safety gate, and AI Ops operator.
- **Git push** remains the application release mechanism.
- **`aura-deploy`** owns repeatable host preparation, drift detection, runtime permission verification, and encrypted backup/restore for declared Dokku apps using a strict YAML profile (e.g., `/etc/aura-deploy/inspector.yaml`).

Ops Capn invokes `aura-deploy` over its existing non-interactive SSH `exec` channel and consumes clean, versioned JSON from `stdout` via `--json`.

---

## 2. Host Detection & Profile Discovery

On SSH connect (alongside `bosun` detection), Ops Capn can detect `aura-deploy` and installed profiles with Tier 1 read-only commands:

```sh
# Check binary & version
command -v aura-deploy >/dev/null 2>&1 && aura-deploy version

# List installed profiles (names only; profiles never contain secrets)
ls -1 /etc/aura-deploy/*.yaml 2>/dev/null || true
```

---

## 3. Command Reference & Ops Capn 3-Tier Safety Mapping

Every command supports `--json` (clean JSON on `stdout`, human output suppressed). Secret values are never read or printed by `aura-deploy` and errors are redacted.

### Tier 1 — Read-Only (Auto-Run Safe)

| Command | Purpose | Notes |
| :--- | :--- | :--- |
| `aura-deploy version` | Print installed binary version | Always safe |
| `aura-deploy inspect --app <app> [--file <profile>] --json` | Read Dokku/Docker versions, scheduler, mounts, config key names, running container UIDs/mounts, host dir metadata | Never reads secret values or report bodies |
| `aura-deploy plan --file <profile> --json` | Compute ordered changes, checks, and blockers against profile | Zero mutations; exit `2` means drift or blockers |
| `aura-deploy doctor --file <profile> [--s3-env-file <path>] --json` | Verify host state, required config keys, running processes, live container mounts, S3 `0600` env hygiene, and latest remote backup freshness | Read-only without `--probe-write`; uses `ListObjectsV2` only |
| `aura-deploy list-backups --file <profile> [--s3-env-file <path>] --json` | List remote `.enc` backups under `backup.s3` sorted newest-first | Uses bucket-scoped `ListObjectsV2` only (never `ListBuckets`) |
| `aura-deploy verify-backup --file <profile> (--archive <local-or-s3-uri> \| --latest) --key-file <key> [--s3-env-file <path>] --json` | Verify AES-256-GCM authenticity, member SHA-256 digests, required contents, and freshness | Downloads remote `s3://` / `--latest` to a `0600` temp file cleaned up on exit |

### Tier 2 — State-Changing (Approve & Run)

| Command | Purpose | Guardrails Built Into `aura-deploy` |
| :--- | :--- | :--- |
| `sudo aura-deploy apply --file <profile> --json` | Provision app, managed dirs (`/var/lib/aura-deploy/apps/<app>/<name>`), mounts, and Postgres wiring | Exclusive `flock` host lock; rejects unsafe/writable profile paths; aborts on blockers; verifies every step; idempotent (0 writes on repeat); **no restart** unless `--allow-restart` is passed |
| `sudo aura-deploy apply --file <profile> --allow-restart --json` | Same as above, allowing at most one `dokku ps:restart <app>` if needed | Never auto-deletes, detaches, overwrites, or recursively chowns |
| `aura-deploy doctor --file <profile> --probe-write --json` | Live write/RO probe inside the running container | Runs strictly as declared runtime `UID:GID` (`docker exec -u uid:gid`), never as host root; removes probe file immediately; verifies `ro` mounts reject writes |
| `sudo aura-deploy backup --file <profile> --key-file <key> [--upload] [--s3-env-file <path>] [--keep-local] [--output <path>] --json` | Create consistent AES-256-GCM backup (`postgres.dump` + `includeStorage`), optionally upload to S3 and prune expired `.enc` objects | Pauses app to drain writes and **always resumes** even if backup fails; uploads via `PutObject`, prunes via `ListObjectsV2` + `DeleteObject` (never `ListBuckets`/`CreateBucket`); returns `backup.{remote_uri,size_bytes,sha256,pruned_count}` |
| `sudo aura-deploy restore --file <profile> (--archive <local-or-s3-uri> \| --latest) --key-file <key> [--s3-env-file <path>] --json` | **Preview (dry-run)** restore from local or S3 archive | Validates archive authenticity and checks that target dirs and DB are empty; makes zero changes without `--execute` |

### Tier 3 — Guardrailed / High-Impact (Explicit Confirmation Token)

| Command | Purpose | Guardrails |
| :--- | :--- | :--- |
| `sudo aura-deploy restore --file <profile> (--archive <local-or-s3-uri> \| --latest) --key-file <key> [--s3-env-file <path>] --execute --json` | Execute full storage + PostgreSQL restore | Refuses nonempty storage directories (`RESTORE_TARGET_NONEMPTY`) and nonempty Postgres databases (`RESTORE_DB_NONEMPTY`); keeps app stopped until secrets and checks are in place |

### S3 Credentials Hygiene (Important for Ops Capn)
- **Never** pass S3 keys as CLI arguments or write them into `/etc/aura-deploy/*.yaml`.
- Store credentials in a `root:root` `0600` env file (default `/etc/aura-deploy/s3.env`, overridable via `--s3-env-file`):
  ```sh
  S3_ACCESS_KEY_ID=...
  S3_SECRET_ACCESS_KEY=...
  # Optional overrides if not set in profile:
  # S3_ENDPOINT=https://nyc3.digitaloceanspaces.com
  # S3_REGION=nyc3
  ```
- `aura-deploy` rejects group/world-readable or writable `s3.env` files and only calls bucket-scoped S3 operations (`PutObject`, `ListObjectsV2`, `GetObject`, `DeleteObject`), so least-privilege bucket-scoped keys (such as DigitalOcean Spaces scoped keys) work without `ListAllMyBuckets`.

---

## 4. Exit Code Contract

Ops Capn **must not** treat exit code `2` as a crash/execution failure — it is a structured domain signal:

| Exit Code | Meaning | How Ops Capn Should Handle It |
| :---: | :--- | :--- |
| `0` | Success (`status: "ok"`, or warnings only) | Parse JSON, show green/amber card |
| `2` | Actionable drift (`plan`), blockers (`plan`/`apply`/`restore`), or failed check (`doctor`/`verify-backup`) | Parse JSON, render `changes`, `blockers`, `checks`, and `next_steps` with remedies |
| `1` | CLI usage error, invalid YAML, unsafe profile permissions, lock contention, or execution error | Parse JSON if present (`status: "error"`, `error` field) and surface error |

---

## 5. Versioned JSON Output Contract (`aura-deploy/v1`)

All commands emit a single JSON object to `stdout`. Slices (`checks`, `changes`, `blockers`, `next_steps`) are always JSON arrays (`[]`, never `null`).

```json
{
  "schema_version": "aura-deploy/v1",
  "app": "aura-inspector",
  "command": "plan",
  "status": "drift",
  "observed": {
    "app": "aura-inspector",
    "dokku_presence": "present",
    "dokku_version": { "major": 0, "minor": 38, "patch": 34, "raw": "0.38.34" },
    "docker_presence": "present",
    "docker_version": "29.10.2",
    "userns_remap": false,
    "scheduler": "docker-local",
    "app_presence": "present",
    "storage_mounts": [
      {
        "host_path": "/var/lib/aura-deploy/apps/aura-inspector/data",
        "container_path": "/app/data",
        "access": "rw"
      }
    ],
    "config_keys": ["DATABASE_URL", "AURA_ADMIN_PASSWORD_HASH"],
    "postgres_plugin_presence": "present",
    "postgres_linked_services": ["aura-inspector-db"]
  },
  "checks": [
    {
      "id": "dokku.version",
      "status": "pass",
      "message": "Dokku 0.38.34 is supported"
    },
    {
      "id": "config.keys",
      "status": "warn",
      "message": "Missing required config key(s): AURA_ADMIN_PASSWORD_HASH",
      "remedy": "Set via Ops Capn or secret store: dokku config:set --no-restart aura-inspector AURA_ADMIN_PASSWORD_HASH=<from-secret-store>"
    }
  ],
  "changes": [
    {
      "order": 1,
      "resource": "dir:/var/lib/aura-deploy/apps/aura-inspector/data",
      "action": "create_dir",
      "before": "absent",
      "after": "dir owner=10001:10001 mode=0750",
      "restart_required": false,
      "summary": "Create managed storage directory /var/lib/aura-deploy/apps/aura-inspector/data (rw)"
    }
  ],
  "blockers": [
    {
      "code": "STORAGE_MOUNT_CONFLICT",
      "resource": "mount:/app/strix-reports",
      "message": "Conflicting existing mount /var/lib/dokku/data/strix-results -> /app/strix-reports (aura-deploy never auto-detaches)",
      "remedy": "Plan an explicit data migration from /var/lib/dokku/data/strix-results to /var/lib/aura-deploy/apps/aura-inspector/strix-reports"
    }
  ],
  "next_steps": [
    "Resolve all blockers above before running apply"
  ]
}
```

### Status Values
- `"ok"` — Clean/matching or command succeeded
- `"drift"` — `plan` found ordered changes with zero blockers
- `"blocked"` — One or more `blockers` prevent automated `apply` or `restore`
- `"fail"` — `doctor` or `verify-backup` has one or more failed checks
- `"error"` — Execution/configuration error (check `error` field)

---

## 6. Recommended Ops Capn v2 Upgrade Checklist

1. **Safety Classifier (`internal/safety`):**
   - Add `aura-deploy` rules matching Section 3 (Tier 1 for `inspect`/`plan`/`doctor` read-only/`list-backups`/`verify-backup`/`version`; Tier 2 for `apply`, `doctor --probe-write`, `backup`, `restore` preview; Tier 3 for `restore --execute`).
2. **Host Discovery & Telemetry (`internal/sshman` / `internal/service`):**
   - Detect `aura-deploy` binary + `/etc/aura-deploy/*.yaml` profiles on connect (same hook as `bosun`).
   - Optionally run Tier 1 `aura-deploy plan --file <profile> --json` and `aura-deploy doctor --file <profile> --json` per detected profile to show drift/health badges in the Dokku Apps sidebar.
3. **UI Cards & Command Palette (`frontend/`):**
   - Add quick actions: **Inspect App**, **Plan Drift**, **Apply Profile**, **Run Doctor (`--probe-write`)**, and **Backup / Verify**.
   - Render `checks` (grouped by `pass`/`warn`/`fail`), `changes` (ordered diff `before -> after` + restart badge), `blockers` (highlighted with `remedy`), and `next_steps`.
4. **AI Ops Agent Prompt (`internal/agent`):**
   - Teach the AI Ops Agent that when `aura-deploy` is installed on a host, it should prefer `aura-deploy inspect --json`, `plan --json`, and `doctor --json` over ad-hoc `ls`/`chown`/`dokku storage:mount` commands, and surface `blockers[].remedy` directly to the operator instead of bypassing guardrails.
5. **Installation Helper (Optional):**
   - Offer a one-click install action (like `bosun`) that uploads the pinned `aura-deploy-linux-amd64` release binary + verifies `SHA256SUMS.txt` into `/usr/local/bin/aura-deploy`.
