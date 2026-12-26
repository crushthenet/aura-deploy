# Aura Deploy — Profile & JSON Output Schema (`aura-deploy/v1`)

## Profile YAML Schema

Profiles are decoded with strict field checking (`KnownFields(true)`). Unknown keys, raw shell commands, arbitrary hooks, Docker options, or plugin declarations are rejected.

```yaml
apiVersion: aura-deploy/v1
app: aura-inspector
scheduler: docker-local
createAppIfMissing: true
runtime:
  uid: 10001
  gid: 10001
storage:
  - name: data
    containerPath: /app/data
    access: rw
    mode: "0750"
  - name: strix-reports
    containerPath: /app/strix-reports
    access: ro
    mode: "0750"
postgres:
  service: aura-inspector-db
  provision: false
requiredConfigKeys:
  - DATABASE_URL
  - AURA_ADMIN_PASSWORD_HASH
processes:
  - web
healthPath: /healthz
backup:
  includeStorage:
    - data
  maxAgeHours: 24
```

### Validation Rules

- `apiVersion`: Must be `aura-deploy/v1`.
- `app`: Required; lowercase DNS/Dokku-safe name (`^[a-z][a-z0-9-]{0,62}$`).
- `scheduler`: Required; v1 supports `docker-local` only.
- `runtime.uid` / `runtime.gid`: Required; positive integers (`1..65534`, root `0` rejected).
- `storage[]`:
  - `name`: Unique per profile; `^[a-z][a-z0-9-]{0,62}$`.
  - Host path is always derived as `/var/lib/aura-deploy/apps/<app>/<name>` (not configurable from YAML).
  - `containerPath`: Absolute, normalized POSIX path, no `..`, no sensitive system paths (`/`, `/etc`, `/root`, `/proc`, `/sys`, `/dev`, `/var/run`, `/run`, `/boot`, `/usr`, `/bin`, `/sbin`, `/lib`), no duplicate or overlapping/nested mounts.
  - `access`: `rw` or `ro`.
  - `mode`: 4-digit octal string (e.g., `"0750"`, `"0700"`). World access bits (`o+rwx`, i.e. `mode & 0007 != 0`) and special bits (`setuid`/`setgid`/`sticky`, `mode & 07000 != 0`) are rejected; owner must have `rwx` (`0700`).
- `postgres`: Optional. If set, `service` must match `^[a-z][a-z0-9_-]{0,62}$`.
- `requiredConfigKeys[]`: Valid environment variable names (`^[A-Z][A-Z0-9_]*$`), unique. Keys only — never values.
- `processes[]`: Non-empty list of valid Dokku process types (`^[a-z][a-z0-9_-]{0,31}$`), unique.
- `healthPath`: Optional; if set must start with `/` and contain no whitespace or `..`.
- `backup`: Optional. `includeStorage[]` entries must reference declared `storage[].name` values; `maxAgeHours` must be `>= 0`.

## Versioned JSON Output Contract (`--json`)

Every command supports `--json`, writing a single clean JSON object to `stdout`. All human-readable output is suppressed when `--json` is set. Secret values are redacted in both human and JSON modes.

### Exit Codes

| Code | Meaning |
| :--- | :--- |
| `0` | Success (clean / matching state, or warnings only) |
| `2` | Actionable drift detected on `plan`, blockers present, or failed `doctor` check |
| `1` | Configuration error, invalid flags/YAML, or execution error |

### JSON Envelope (Ops Capn Integration)

```json
{
  "schema_version": "aura-deploy/v1",
  "app": "aura-inspector",
  "command": "plan",
  "status": "drift",
  "observed": {
    "dokku_version": "0.38.34",
    "scheduler": "docker-local",
    "app_exists": "absent"
  },
  "checks": [
    {
      "id": "dokku.version",
      "status": "pass",
      "message": "Dokku 0.38.34 is supported"
    },
    {
      "id": "postgres.plugin",
      "status": "fail",
      "message": "Dokku postgres plugin is not installed",
      "remedy": "Install dokku-postgres via Ops Capn or administrator runbook"
    }
  ],
  "changes": [
    {
      "order": 1,
      "resource": "app:aura-inspector",
      "action": "create",
      "before": "absent",
      "after": "present",
      "restart_required": false,
      "summary": "Create Dokku app aura-inspector"
    }
  ],
  "blockers": [
    {
      "code": "POSTGRES_SERVICE_MISSING",
      "resource": "postgres:aura-inspector-db",
      "message": "Postgres service aura-inspector-db does not exist and provision is false",
      "remedy": "Create service via Ops Capn: dokku postgres:create aura-inspector-db && dokku postgres:link aura-inspector-db aura-inspector"
    }
  ],
  "next_steps": [
    "Resolve blockers above before running apply",
    "Run: sudo aura-deploy apply --file /etc/aura-deploy/inspector.yaml"
  ]
}
```
