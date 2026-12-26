# Aura Deploy — Backup & Fresh-Host Recovery Runbook

## Off-Host Recovery Kit Checklist

Keep these items **off the VPS** (never store the only backup or key on the VPS itself):

1. Approved app profile (`deploy/aura-deploy.yaml` from the app repo)
2. Pinned `aura-deploy` release binary (`dist/aura-deploy-linux-amd64`) and `dist/SHA256SUMS.txt`
3. App release commit SHA / Git tag to deploy
4. Verified Dokku & plugin versions (Ubuntu `24.04 LTS`, Dokku `0.38.34`, `dokku-postgres`)
5. Encrypted offsite backup bundle (`<app>-<date>.tar.gz.enc`)
6. Recovery encryption key (`recovery.key`, stored **separately** from the backup bundle, `0600`)
7. Secret store access for application environment keys (`AURA_ADMIN_PASSWORD_HASH`, `AURA_SESSION_SECRET`, `OPENROUTER_API_KEY`, etc.)

## Backup Artifact Contents

Each `.tar.gz.enc` bundle is encrypted with **AES-256-GCM** (magic header `AURABKP1` + random 16-byte salt + random 12-byte nonce + authenticated ciphertext) and contains:

- `manifest.json` (`schema_version: aura-deploy-backup/v1`, app name, UTC timestamp, Dokku version, Postgres service name, included storage names, and SHA-256 digests + byte sizes of every member)
- `postgres.dump` — Restorable `dokku postgres:export` database dump
- `storage/<name>.tar.gz` — Only directories declared in `backup.includeStorage` (e.g., `data`), automatically excluding `tmp/`, `raw/`, `.cache/`, `*.tmp`, and `cookies*`. Read-only import directories (`strix-reports` / `imports`) are excluded by default.

During `aura-deploy backup`, if the app is running, it is paused (`dokku ps:stop`) to drain active writes and **always resumed** (`dokku ps:start`) even if backup fails.

## Creating & Verifying a Backup

```sh
# Create consistent encrypted backup (requires 0600 key file)
sudo aura-deploy backup \
  --file /etc/aura-deploy/inspector.yaml \
  --output /var/backups/aura-inspector-$(date -u +%Y%m%dT%H%M%SZ).tar.gz.enc \
  --key-file /root/recovery.key

# Copy the encrypted bundle off-host immediately (e.g. rclone / aws s3 cp / scp)

# Verify access, AEAD authenticity, checksums, required contents, and freshness
sudo aura-deploy verify-backup \
  --file /etc/aura-deploy/inspector.yaml \
  --archive /var/backups/aura-inspector-latest.tar.gz.enc \
  --key-file /root/recovery.key
```

## Fresh-Host Recovery Runbook (Target: < 30 Minutes From Dokku-Ready Host)

### 1. Provision Ubuntu + Dokku and Install Pinned CLI

```sh
# On a fresh Ubuntu 24.04 host with Dokku 0.38.34 + dokku-postgres installed:
grep aura-deploy-linux-amd64 SHA256SUMS.txt | sha256sum -c -
sudo install -o root -g root -m 0755 aura-deploy-linux-amd64 /usr/local/bin/aura-deploy
sudo install -d -o root -g root -m 0750 /etc/aura-deploy
sudo install -o root -g root -m 0640 aura-deploy.yaml /etc/aura-deploy/inspector.yaml
```

### 2. Inspect & Plan

```sh
aura-deploy inspect --app aura-inspector --file /etc/aura-deploy/inspector.yaml
aura-deploy plan --file /etc/aura-deploy/inspector.yaml
```

Resolve any missing plugins or prerequisites (e.g., install `dokku-postgres`, or create `aura-inspector-db` via Ops Capn if `postgres.provision: false`).

### 3. Apply Host Preparation & Restore Secrets

```sh
sudo aura-deploy apply --file /etc/aura-deploy/inspector.yaml

# Restore secret config keys from your separate secret store (without starting/restarting yet):
dokku config:set --no-restart aura-inspector \
  AURA_ADMIN_PASSWORD_HASH='<from-secret-store>' \
  AURA_SESSION_SECRET='<from-secret-store>'
```

### 4. Verify Offsite Backup & Restore Into Empty Provisioned Resources

```sh
# 4a. Verify authenticity, checksums, and freshness
sudo aura-deploy verify-backup \
  --file /etc/aura-deploy/inspector.yaml \
  --archive /root/aura-inspector-backup.tar.gz.enc \
  --key-file /root/recovery.key

# 4b. Preview restore (default read-only dry-run; refuses nonempty storage or DB targets)
sudo aura-deploy restore \
  --file /etc/aura-deploy/inspector.yaml \
  --archive /root/aura-inspector-backup.tar.gz.enc \
  --key-file /root/recovery.key

# 4c. Execute restore (keeps web/workers stopped until deploy & checks pass)
sudo aura-deploy restore \
  --file /etc/aura-deploy/inspector.yaml \
  --archive /root/aura-inspector-backup.tar.gz.enc \
  --key-file /root/recovery.key \
  --execute
```

### 5. Deploy Selected Revision & Verify

```sh
# Deploy pinned revision via normal Git push from your workstation:
git push dokku <selected-commit>:main

# Verify host, config keys, running processes, live container mounts, and runtime-user write/RO probes:
aura-deploy doctor --file /etc/aura-deploy/inspector.yaml --probe-write
```

Confirm a harmless test report dropped atomically into `/var/lib/aura-deploy/apps/aura-inspector/strix-reports/` (`root:10001`, `0640`) is readable by the app, open a historical finding and its evidence, and verify scheduled backups are enabled.

## Recorded Disposable VPS Recovery Drill (2026-12-26)

Executed on a fresh disposable DigitalOcean Ubuntu `24.04` droplet (`s-2vcpu-2gb`, Dokku `0.38.34`, Docker `29.10.2`, `dokku-postgres` `2.8.0`):

| Check | Result |
| :--- | :--- |
| Binary SHA-256 verification (`aura-deploy` `v0.1.0`) | Pass |
| Seeded PostgreSQL rows (`findings`) before backup | `3` rows (`SEC-001`, `UX-001`, `A11Y-001`) |
| Seeded evidence file SHA-256 (`reviews/rev_drill_01/summary.md`) | `132dc7c77dc1d72d64f8bc417dbeb859edde66167ae364cf0eb5b665350082f2` |
| Encrypted backup + `verify-backup` | Pass (AES-256-GCM authenticated, 2 member digests verified) |
| Tampered archive (1-byte flip) | Rejected (`exit 2`, AEAD authentication failed before extraction) |
| Nonempty storage + nonempty Postgres restore attempt | Blocked (`exit 2`, `RESTORE_TARGET_NONEMPTY` + `RESTORE_DB_NONEMPTY`) |
| Fresh-host `apply` + `verify-backup` + `restore` (preview + `--execute`) | **20 seconds** elapsed |
| Restored PostgreSQL row count & contents | Exact match (`3` rows: `SEC-001`, `UX-001`, `A11Y-001`) |
| Restored evidence file SHA-256 | Exact match (`132dc7c77dc1d72d64f8bc417dbeb859edde66167ae364cf0eb5b665350082f2`) |
| Excluded `tmp/should-exclude.txt` | Confirmed omitted from backup & restore |
| Disposable droplet & ephemeral SSH key cleanup | Deleted immediately after drill |
