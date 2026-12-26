# Aura Inspector — Adoption Notes & Ops Capn Integration

## Verified Profile Location

The canonical profile lives in the Aura Inspector repository at `deploy/aura-deploy.yaml` and is installed on the VPS as a root-owned, non-group/world-writable file:

```sh
sudo install -d -o root -g root -m 0750 /etc/aura-deploy
sudo install -o root -g root -m 0640 aura-deploy.yaml /etc/aura-deploy/inspector.yaml
```

## 1. Safe Read-Only Comparison on an Existing VPS

Before modifying an existing production server, run read-only `inspect` and `plan`:

```sh
aura-deploy inspect --app aura-inspector --file /etc/aura-deploy/inspector.yaml
aura-deploy plan --file /etc/aura-deploy/inspector.yaml
```

On the existing VPS (where `/app/strix-reports` is currently mounted from `/var/lib/dokku/data/strix-results`), `plan` will safely report `STORAGE_MOUNT_CONFLICT` and refuse to auto-detach or overwrite anything.

## 2. Report Publisher & Atomic Handoff

- **Who publishes reports today:** `root` (host administrator / privileged handoff). No dedicated non-root publisher account exists yet.
- **Directory ownership & permissions:**
  - `/var/lib/aura-deploy/apps/aura-inspector/data` → `10001:10001` (`0750`, mounted `rw` at `/app/data`)
  - `/var/lib/aura-deploy/apps/aura-inspector/strix-reports` → `root:10001` (`0750`, mounted `ro` at `/app/strix-reports`)
- **Atomic publish command (no manual `docker cp` into the container):**
  ```sh
  # Stage in a sibling temp file on the same filesystem, set 0640 root:10001, then atomically rename:
  sudo install -o root -g 10001 -m 0640 /path/to/sanitized-report.md \
    /var/lib/aura-deploy/apps/aura-inspector/strix-reports/.tmp-report.md
  sudo mv /var/lib/aura-deploy/apps/aura-inspector/strix-reports/.tmp-report.md \
    /var/lib/aura-deploy/apps/aura-inspector/strix-reports/example.com-report.md
  ```
- **Optional future non-root publisher:** Create a dedicated host user (e.g., `strix`), `chown strix:10001 /var/lib/aura-deploy/apps/aura-inspector/strix-reports`, and keep mode `0750` so `strix` can write while Inspector (`10001:10001`) retains read-only access through its `:ro` mount.
- **Isolation guarantee:** Inspector runs as `10001:10001` with only `/app/data` (`rw`) and `/app/strix-reports` (`ro`) mounted. `/root`, `/var/run/docker.sock`, and unrelated app directories are never mounted or traversable.

## 3. Explicit One-Time Migration From Legacy Paths

To migrate an existing VPS from `/var/lib/dokku/data/strix-results` (keeping originals intact until verified):

1. Provision the target managed directories:
   ```sh
   sudo install -d -o root -g 10001 -m 0750 /var/lib/aura-deploy/apps/aura-inspector/strix-reports
   ```
2. Copy historical sanitized reports with safe permissions (never move/delete originals yet):
   ```sh
   sudo cp -a /var/lib/dokku/data/strix-results/. /var/lib/aura-deploy/apps/aura-inspector/strix-reports/
   sudo chown -R root:10001 /var/lib/aura-deploy/apps/aura-inspector/strix-reports
   sudo find /var/lib/aura-deploy/apps/aura-inspector/strix-reports -type d -exec chmod 0750 {} +
   sudo find /var/lib/aura-deploy/apps/aura-inspector/strix-reports -type f -exec chmod 0640 {} +
   ```
3. Explicitly unmount the legacy mount and apply the profile:
   ```sh
   dokku storage:unmount aura-inspector /var/lib/dokku/data/strix-results:/app/strix-reports:ro
   sudo aura-deploy apply --file /etc/aura-deploy/inspector.yaml
   ```
4. Deploy the pinned-UID (`10001:10001`) `aura-inspector` image via normal Git push, then verify:
   ```sh
   aura-deploy doctor --file /etc/aura-deploy/inspector.yaml --probe-write
   ```

## 4. Ops Capn Integration Examples (`--json`)

Ops Capn can run `aura-deploy` over SSH as Tier 1 (read-only) for `inspect`, `plan`, and `doctor` (without `--probe-write`), and Tier 2 (approved) for `sudo aura-deploy apply` and `doctor --probe-write`:

```sh
# Tier 1: Read-only discovery (exit 0)
aura-deploy inspect --app aura-inspector --json

# Tier 1: Drift & blocker check (exit 0 = matching, exit 2 = drift/blocked, exit 1 = error)
aura-deploy plan --file /etc/aura-deploy/inspector.yaml --json

# Tier 2: Apply under exclusive host lock (no restart unless --allow-restart is passed)
sudo aura-deploy apply --file /etc/aura-deploy/inspector.yaml --json

# Tier 2: Full runtime verification with non-root write/RO probes
aura-deploy doctor --file /etc/aura-deploy/inspector.yaml --probe-write --json
```

All commands emit a single `aura-deploy/v1` JSON object to `stdout` with `schema_version`, `app`, `command`, `status`, `checks`, `changes`, `blockers`, and `next_steps`, with secrets redacted.
