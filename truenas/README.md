# TrueNAS

TrueNAS is a separate box, not managed by Flux or Terraform. Its cron jobs —
power to Home Assistant and the offsite backup — are applied by
`ansible/truenas.yaml` (see `ansible/README.md`). Everything else this file
describes is still a hand-made setting.

The playbook writes only to `/mnt/main0/scripts` and creates cron jobs through
the middleware (`midclt`). TrueNAS replaces the boot filesystem on every
upgrade and regenerates `/etc` from its own database, so anything written there
directly would quietly disappear.

## Power to Home Assistant

`scripts/host-power-mqtt.py` (shared with the Proxmox host) measures CPU
package power (RAPL, a 30 s average) and the GPU's power and P-state
(`nvidia-smi`), and publishes them to the nats-mqtt leaf at
`mqtt.skaal.dev:8883` as MQTT user `truenas`. HA finds them through MQTT
discovery as a device named after the hostname, with sensors
`<hostname>_cpu_power`, `_gpu_power` and `_gpu_p_state`. Pure stdlib Python,
since nothing can be pip-installed on TrueNAS.

These are components, not the wall figure: the four Exos HDDs (~5 W each at
idle), the board, fans and PSU losses are not measured.

### Setup

The `truenas_power_mqtt` role installs the script, writes the password from
`op://Secrets/MQTT Users/truenas`, and runs it every minute as root, with
output mailed. It adopts a hand-made cron job running `host-power-mqtt.py`
rather than adding a second one, and refuses to run if it finds more than one.

The `truenas` password field (letters and digits only) must exist in
`MQTT Users` **before** a nats-mqtt change that adds the user reaches the
cluster: the StatefulSet reads it through a `secretKeyRef`, so a missing field
stalls the rolling restart on the first pod.

Sensors go `unavailable` five minutes after the last publish (`expire_after`).
If the GPU is removed, the script stops publishing its fields, but the retained
discovery configs remain. Clear them with an empty retained publish to
`homeassistant/sensor/truenas/gpu_power/config` and `.../gpu_pstate/config`.

## GPU persistence mode

The GTX 1080 Ti is unused. With persistence mode off, the driver left it in P0
at 60 W. `nvidia-smi -pm 1` drops it to P8 at 20 W. That does not survive a
reboot, so it is a **Post Init** command under System → Advanced Settings →
Init/Shutdown Scripts. Software cannot get it lower: removing it from the PCI
bus leaves it powered but unmanaged. Pulling the card saves the last 20 W.

## Static routes: replies to cluster networks leave via Storage

TrueNAS has two legs: Management (10.0.0.94, default route) and Storage
(10.60.0.233). A client on another VLAN that mounts the Storage address would
otherwise get its replies out of the Management leg. The gateway then sees
Management → client-zone traffic that no automatic return rule covers, and
NFS hangs ("server 10.60.0.233 not responding", or `mount.nfs: Connection
timed out`).

So each cluster network has a static route via the Storage gateway, under
Network → Global Configuration → Static Routes:

| Destination | Gateway | For |
|---|---|---|
| `10.11.0.0/24` | `10.60.0.1` | DMZ workers |
| `10.200.0.0/24` | `10.60.0.1` | PIA workers (added 2026-11; until then a Management → PIA allow-all hid the asymmetry, and removing it broke PIA NFS) |
| `10.100.0.0/24` | `10.60.0.1` | IoT: the Brother scanner's SMB share for Paperless (`kubernetes/paperless/README.md`) |

A new VLAN that mounts NFS or SMB from 10.60.0.233 needs its own row. Check
with `ip route get <client-ip>` in the TrueNAS shell: it should say
`via 10.60.0.1`.

The general fix would be source-based routing, so anything sent from
10.60.0.233 leaves via Storage whatever the destination. TrueNAS's UI has no
option for it; it would be a Post Init script:

```bash
ip route replace default via 10.60.0.1 dev <storage-iface> table 100
ip rule add from 10.60.0.233 lookup 100 priority 100
```

## Offsite backup: AWS S3

TrueNAS's only offsite copy, and so the cluster's too: Garage on TrueNAS holds
the OpenTofu state and the nightly proxmox-csi volume backups. S3 replaced
Backblaze and Storj in Dec 2026, after both became unusable. About 27 GB, under $1 a month.

The backup is `ansible/roles/offsite_backup/files/offsite-backup.sh`, run
daily at 05:00 by cron, after the 03:00 volume backup into Garage. It backs up with restic
from a recursive ZFS snapshot, so Garage's metadata is copied as it stood at
one instant. It keeps 30 daily and 12 monthly snapshots; on Sundays it also
prunes and reads back 10% of the data to check it.

Not the TrueNAS UI: 25.04's **Cloud Backup** tasks are restic underneath but
accept only Storj credentials, and **Cloud Sync** writes a mirror rather than
snapshots. Restic is the point: the repository is portable, so leaving AWS
later is an `rclone copy`, not a re-upload from scratch.

### What protects what

- **A leaked key can only reach the one bucket.** `s3-backup-policy.json` grants
  nothing else, so the usual AWS horror story (servers launched on your account)
  is off the table. It lives in an AWS account with nothing else in it.
- **A compromised TrueNAS cannot erase the history.** The bucket is versioned,
  and the key lacks `s3:DeleteObjectVersion` and every bucket-config action, so
  restic's deletes leave recoverable versions for 30 days.
- **A $5 budget alert** catches anything unexpected within a day. AWS has no
  hard cap.

The bucket's default storage class is Intelligent-Tiering, not Standard-IA,
whose 128 KB and 30-day minimums would hit every restic lock and index file.
**Never add an Intelligent-Tiering archive configuration**: those tiers take
hours to read back, and restic fails against them.

### Setup

1. **Account.** An existing, otherwise empty account. Root has MFA and no
   access keys, and is used only for this setup; TrueNAS gets the step 4 user.
2. **Bucket.** S3 → Create bucket, region `eu-west-2`, Block Public Access left
   on (the default), **Bucket Versioning: Enable**, default storage class
   **Intelligent-Tiering**.
3. **Lifecycle rules** from `s3-lifecycle.json`: noncurrent versions go after
   30 days, along with stale delete markers and week-old multipart uploads. With
   the CLI signed in by `aws login` (short-lived, so root never needs a key):
   ```bash
   aws s3api put-bucket-lifecycle-configuration --bucket <bucket> --lifecycle-configuration file://truenas/s3-lifecycle.json
   ```
4. **IAM user** `truenas-backup`, no console access, with an inline policy
   made from `s3-backup-policy.json` (`BUCKET` replaced). Create its key so the
   secret goes straight into the 1Password item `AWS truenas-backup`, never on
   screen:
   ```bash
   read -r KEY_ID SECRET < <(aws iam create-access-key --user-name truenas-backup --query 'AccessKey.[AccessKeyId,SecretAccessKey]' --output text) && op item create --category "API Credential" --title "AWS truenas-backup" --vault Secrets "username=$KEY_ID" "credential=$SECRET" >/dev/null; unset KEY_ID SECRET
   ```
5. **Budget** `monthly-5-usd`: $5 a month, emailing on actual spend over 85%
   and 100% and forecast spend over 100%.
6. **Repository password.** Add a generated field `restic password` to
   `AWS truenas-backup`. Lose it and the backup is unreadable, so it must never
   exist only on TrueNAS.
7. **Install.** The datasets are `offsite_backup_datasets` in
   `ansible/roles/offsite_backup/defaults/main.yaml`, **Garage's included**:
   without it the volume backups never leave the house. Then, from `ansible/`:
   ```bash
   ansible-playbook truenas.yaml --ask-become-pass
   ```
   It writes the script and a root-only env file under
   `/mnt/main0/scripts/offsite-backup/` and creates the cron job. Use the job's
   **Run Now** in the UI for the first run: the first upload takes as long as
   27 GB takes on your uplink.
8. **Restore something.** A backup nobody has restored from is a hope, not a
   backup. In the TrueNAS shell:
   ```bash
   sudo bash -c 'set -a; source /mnt/main0/scripts/offsite-backup/env; restic snapshots'
   ```
   ```bash
   sudo bash -c 'set -a; source /mnt/main0/scripts/offsite-backup/env; restic restore latest --target /mnt/main0/restore-test --include "<a path from the snapshot>"'
   ```

### Alerts

Every run, failed ones included, ends by publishing its status to
`truenas/backup` over MQTT (`scripts/mqtt-publish.py`, as user `truenas`).
energy-telemetry's Telegraf turns that into `backup_success`,
`backup_last_run_timestamp_seconds`, `backup_last_success_timestamp_seconds`
and `backup_duration_seconds`, labelled `host` and `backup`.
`kubernetes/energy-telemetry/backup-alerts.yaml` then raises:

| Alert | When |
|---|---|
| `BackupFailed` | the last run failed. Cron has also mailed root its error |
| `BackupOverdue` | no successful run for 30 hours |
| `BackupStatusMissing` | no status at all for 26 hours: the job is not running, or the path to Prometheus is broken |

The Grafana dashboard **Backups** (`backup-dashboard.yaml`, next to the alerts)
shows the last result, time since the last success, run durations and any
firing backup alert.

Telegraf forgets the gauges when it restarts, so for up to a day afterwards
only `BackupStatusMissing` is watching; the next run restores the rest.

### Recovering from deleted objects

If the repository is damaged by deletes, list the old versions with
`aws s3api list-object-versions --bucket <bucket>` and remove the delete
markers (or copy noncurrent versions back) using credentials that are **not**
the TrueNAS key; it lacks the permissions, by design. Root or an admin user
does it, within the 30-day window.
