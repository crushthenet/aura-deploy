# Aura Deploy — Build brief and PRD

**v0.1 · Internal Go CLI · First consumer: Aura Inspector**

## 1. The outcome

On a replacement Ubuntu VPS with Dokku already installed, Cal can reproduce Inspector’s storage, permissions and service wiring from versioned configuration, restore its data, deploy with the usual Git push and prove the app works. On an existing server he can safely see what differs before touching anything.

The first milestone is deliberately small. Fix the “which user owns this directory and why can’t my worker read it?” problem. The recovery milestone is complete only after a timed rebuild on a disposable host.

## 2. Product boundary

- Create a separate repository, Go module and executable named `aura-deploy`. Start with unexported Go packages under internal/. Apps consume a YAML file and the CLI. No Go dependency in deployed apps, web UI, agent runtime, background daemon or additional database.
- Ops Capn remains the everyday Dokku operator. Git push remains the release mechanism. Aura Deploy owns repeatable host preparation, drift detection, recovery and verification. Ops Capn can call its CLI later through versioned JSON output.
- Start with one Linux host and Dokku’s docker-local scheduler. Run locally on the VPS over the operator's normal SSH session. Local development uses fixtures and a fake command runner. No SSH key custody, fleet management, Kubernetes or Ansible dependency.
- No changes to unrelated apps, global Dokku settings, DNS or firewall. No scanner installation or invocation. Inspector consumes completed reports via its existing import process.

## 3. Instructions for the coding agent

Read applicable AGENTS.md, go.work, module files and relevant examples first. Inspect the actual Inspector Dockerfile, Procfile, environment configuration, importer, persistent paths, web/worker identities and health checks. Check Ops Capn for reusable Dokku output parsers or established conventions. Reuse Aura Core only where it reduces real duplication without pulling in web or database dependencies.

Write findings and any missing facts in docs/inspector-inventory.md. Do not copy secret values. If sibling repos are missing, build the generic CLI and fixture profile, mark unverified fields and block real apply until supplied. Keep the actual Inspector profile in its repository at deploy/aura-deploy.yaml. Examples below are illustrative, not claims about its implementation.

## 4. Operator experience

Run these commands on the host from a trusted admin directory. The profile can be copied independently of the app source. Provide a pinned release binary and checksums so recovery does not require Go or private source checkouts on the VPS.

~~~sh
aura-deploy inspect --app aura-inspector
aura-deploy plan --file /etc/aura-deploy/inspector.yaml
sudo aura-deploy apply --file /etc/aura-deploy/inspector.yaml
aura-deploy doctor --file /etc/aura-deploy/inspector.yaml
~~~

- **inspect** reads installed versions, scheduler, app existence, storage mappings, process identities if running and directory metadata. Never reads report bodies. Distinguish absent, unknown and permission denied.
- **plan** shows ordered changes with old and new values, restart requirements and blockers. No mutations. On an existing VPS use inspect and plan first.
- **apply** recomputes the plan under an exclusive host lock. Prints each result, stops on failure and verifies each change. A repeat with identical state performs zero writes to managed resources and no restart. Never auto-delete, detach, overwrite, recursively chown or prune resources.
- **doctor** defaults to read-only checks. Optional --probe-write creates a random empty file as the actual runtime user in each writable mount and removes it immediately. Never test write access as host root. A read-only import must reject writes in the app context. Show an actionable remedy for every failure.
- **backup**, **restore** and **verify-backup** arrive in the recovery milestone. Do not expose placeholder success responses.

All commands support --json with schema_version, app, command, status, checks, changes, blockers and next_steps. Human output goes to the terminal. Keep JSON stdout clean. Exit 0 on success, 2 for actionable drift on plan or a failed doctor check, 1 for execution/configuration errors. Warnings alone return 0. Provide examples for Ops Capn integration.

## 5. Example profile

~~~yaml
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
  - name: imports
    containerPath: /app/imports
    access: ro
    mode: "0750"
postgres:
  service: aura-inspector-db
  provision: false
requiredConfigKeys: [DATABASE_URL]
processes: [web, worker]
healthPath: /healthz
backup:
  includeStorage: [data]
  maxAgeHours: 24
~~~

Derive host paths under /var/lib/aura-deploy/apps/APP/STORAGE_NAME. For this example, the import inbox is /var/lib/aura-deploy/apps/aura-inspector/imports. Keep control files outside these directories. The sample UID, GID, process names, paths and service name must be replaced with verified values. With provision disabled, check for the existing service and link, and print missing prerequisites for Ops Capn. With provision enabled, create and link only the named service if absent and the plugin is available. Never replace a different existing database link.

## 6. Users, folders and the report handoff

1. The trusted administrator installs the binary and reviewed profile. Use root only where host provisioning requires it. Reject unsafe writable configuration files and untrusted parent directories for privileged operations.
2. Leave Dokku’s own user in place. Match the numeric UID/GID used inside the deployed image, accounting for host user namespace remapping. No duplicate login user required. If runtime identity is unknown, show a blocker. If web and worker differ, explicitly model a shared group or fail with a clear explanation.
3. New writable data directories belong to the mapped application identity. For a file-based importer, the inbox belongs to the trusted report publisher with read/traverse access for the mapped Inspector group. Default new files to 0640 and directories to 0750. No world access.
4. Confirm whether Inspector reads, moves or deletes imported files. For a read-only inbox, Inspector records consumed file hashes in its own writable store. If the current importer needs writes, support a separate app-owned processing copy or adapt it before switching. Avoid silently breaking an existing installation.
5. A publisher places a completed sanitized report atomically into the inbox. Associate each report with an explicit app and review ID. Ignore partial files and reject symlinks, oversize files and duplicates. Never associate a report by newest timestamp alone. If Inspector already has authenticated report uploads, omit the inbox entirely.
6. A one-time migration of historical files is a separate explicit operation. Never mount /root or make it traversable. Keep originals until import is verified.

## 7. Implementation rules

Use a strict YAML decoder and validate the complete profile before any change. Restrict resource names, require absolute normalized container paths, reject traversal, overlapping mounts, unexpected links and sensitive host paths. Do not accept raw shell, arbitrary command hooks, Docker options or plugins from YAML. Use explicit executable paths and argument arrays with timeouts. Never expose the Docker socket to the app or Pi.

Separate discovery, desired state, planning, action execution and verification. Use one planner for plan and apply. Capability-check the installed Dokku and plugin commands. Prefer structured output where available. Treat failed discovery as unknown. If read-only mounts cannot be enforced, stop and explain. Never silently downgrade to writable. For existing mismatched ownership or mount destinations, report the exact discrepancy and require a separately reviewed repair. Allow a restart only via an explicit flag and at most once if needed. Verify actual container mounts after deployment.

Private config comes from a separate secret store or operator-managed Dokku configuration. Only reference key names in profiles. Never log values, command output containing secrets, complete process environments or report contents. Redact errors in human and JSON modes.

## 8. Recovery milestone

Keep a root-owned recovery kit off the VPS with the approved profile, CLI release and checksum, app release commit or image digest, Dokku/plugin versions, restore instructions, secret references and encrypted backup location. Keep recovery keys separately accessible. A backup stored only on the VPS fails the recovery requirement.

- Use existing backup tooling where possible. Detect Dokku backup support on the installed version. Document precisely what each artifact contains. Verify PostgreSQL data separately with a restorable database dump. Explicitly include required persistent files. Exclude temporary workspaces, cookies, raw imports and disposable caches by default. Avoid restoring the same database or mount twice.
- Coordinate a consistent backup across the database and files by pausing new jobs and draining active writes. Resume normal service even if backup fails. Store an encrypted offsite bundle with an authenticated manifest, timestamps, versions, checksums and included paths. Reuse an established encrypted backup tool. Align retention with Inspector’s deletion policy.
- Verify-backup checks access, integrity, freshness and required contents. Doctor reports the last successful backup and last tested restore separately. A checksum alone cannot demonstrate recoverability.
- Restore defaults to preview. Verify authenticity and compatibility before extracting. Refuse a nonempty target in v1. Restore only the declared app. Keep web and workers stopped until data, secret configuration and permissions are in place. Prevent stale queued work from running twice. Record missing credentials or external prerequisites explicitly.

### Fresh-host runbook to deliver

1. Provision Ubuntu with Dokku and administrator access. Install the pinned CLI and approved profile. Verify checksums.
2. Run inspect and plan. Resolve missing plugins using Ops Capn or the documented administrator steps.
3. Apply the profile to prepare the app, storage and service wiring. Restore secrets from the separate store.
4. For a recovery, verify the offsite backup and restore into empty provisioned resources. For a new installation, skip restore.
5. Deploy the selected revision through normal Git push. Document how to keep workers paused until migrations and data checks pass.
6. Run doctor with the explicit access probe. Confirm application health, web and worker state, database access, expected mounts and report ingestion using a harmless Markdown fixture. Open a historical finding and its evidence after a recovery.
7. Resume jobs, verify backup scheduling and record elapsed time. Aim for under 30 minutes from a Dokku-ready host. Record actual time and manual steps.

## 9. Build sequence and release tests

**Milestone A — local development.** Implement inspect, plan and strict validation using fixtures. Include clean, matching, drifted, permission-denied and unsupported-version states. Run Go tests with no root access or production server.

**Milestone B — disposable Dokku VPS.** Implement scoped apply and doctor. Start from empty, deploy the fixture app, verify read/write separation, redeploy and verify persistence. Run apply twice. Second run must make no changes. Simulate interruption halfway and confirm rerun converges. Verify an unrelated Dokku app is untouched.

**Milestone C — Inspector adoption.** Generate the profile from verified repository details. Compare against the existing VPS read-only. Prove a completed test report appears once, with no manual move into the container. Document who publishes the report. Confirm the worker cannot read unrelated private folders. Test secret redaction, wrong UID, mount conflicts and a missing database plugin.

**Milestone D — recovery drill.** Restore a backup to a second disposable host. Compare record counts and sample evidence hashes. Test an invalid archive and a nonempty destination. Both must fail before any destructive change. Publish exact tested commands in docs/recovery.md.

Deliver the CLI, example profile, schema reference, tests, release build instructions, Inspector adoption notes and recovery runbook. Keep Inspector-specific behavior in its profile or adapter. Extract a public Go library only after a second consumer needs an in-process API.

## References

- [Dokku persistent storage](https://dokku.com/docs/advanced-usage/persistent-storage/)
- [Dokku backup and recovery](https://dokku.com/docs/advanced-usage/backup-recovery/)
- [Dokku PostgreSQL plugin](https://github.com/dokku/dokku-postgres)
