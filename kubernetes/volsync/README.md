# VolSync: proxmox-local volume backups

Each `proxmox-local` volume is a single LVM-thin volume on the one Proxmox
NVMe, with no replica anywhere. VolSync's restic mover copies the important ones
to Garage S3 on TrueNAS every night.

- `kubernetes/volsync/` holds the controller (chart `volsync`, namespace
  `volsync-system`) and its alerts.
- `kubernetes/volsync-sources/` holds one `ReplicationSource` and one restic
  Secret per volume, all in the app's own namespace. It is a separate Flux
  Kustomization so `postBuild` substitution only touches these files.

## What is backed up

| Namespace | Volume | Time (UTC) |
|---|---|---|
| arr | radarr, sonarr, sabnzbd, seerr config | 03:00, 03:05, 03:10, 03:15 |
| emby | emby-config | 03:20 |
| plex | plex-config (includes Plex's own caches; no per-path excludes in VolSync) | 03:25 |
| mealie | mealie-data | 03:30 |
| paperless | paperless-data (documents themselves are on NFS) | 03:35 |
| pinchflat | pinchflat-config | 03:40 |
| zigbee2mqtt | zigbee2mqtt-data | 03:45 |

Retention is 7 daily, 4 weekly and 6 monthly snapshots, pruned weekly. Not
backed up on purpose: Prometheus, Alertmanager, buildkit cache, JetStream
(replicated three ways), grafana-data and claude-agent-home. arr-postgres is
backed up by CNPG, not VolSync. NFS volumes are on TrueNAS already.

Repositories are `s3:http://10.60.0.233:30188/volsync/<namespace>/<name>`.

## How it works, and its limits

- **`copyMethod: Direct`.** VolumeSnapshots and clones need `root@pam`, which
  the CSI token cannot have, so the mover mounts the live volume. VolSync
  schedules the mover on the node where the app's pod is running, with that
  pod's tolerations, which is how an RWO volume can be mounted twice. The copy is
  not point-in-time. An app writing a SQLite file at 03:00 can leave an
  inconsistent copy in that night's snapshot, so keep several days of history
  and test restores.
- **Privileged movers.** Each source namespace carries
  `volsync.backube/privileged-movers: "true"`, so the mover runs as root and a
  restore puts files back with their original owners. Without it, the mover
  would need each app's UID set by hand.
- **Credentials.** One 1Password item, `K8s Backups` in the `Secrets` vault,
  holds `RESTIC_PASSWORD`, `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.
  `flux/apps/volsync.yaml` syncs it into `flux-system` as `volsync-restic`, and
  the `volsync-sources` Kustomization substitutes it into every `*-restic`
  Secret (`restic-credentials.yaml`). Losing `RESTIC_PASSWORD` makes every
  repository unreadable.
- **Network.** Movers carry `app.kubernetes.io/name: volsync-mover`.
  `allow-volsync-mover-garage` (cluster-wide) lets them reach 10.60.0.233:30188.
  The UniFi gateway must allow DMZ → Storage and PIA → Storage on tcp 30188
  (`edjeffreys/firewall`).
- **Cache.** Each source has a 1 GiB restic cache PVC, `volsync-<name>-cache`,
  on `proxmox-local`. It is attached only while a mover is running.
- **Alerts.** `VolSyncBackupOutOfSync` fires when a source misses its schedule
  by over an hour. `VolSyncControllerAbsent` fires when the controller's
  metrics are missing. A failing mover Job also trips `KubeJobFailed`.

## One-time setup

On TrueNAS (`g` = `sudo docker exec ix-garage-garage-1 /garage`):

```bash
g bucket create volsync
g bucket create cnpg
g key create k8s-backups
g bucket allow --read --write volsync --key k8s-backups
g bucket allow --read --write cnpg --key k8s-backups
```

Then create `K8s Backups` in the `Secrets` vault with `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` (from `key create`) and a generated
`RESTIC_PASSWORD` (letters and digits). Until the item exists,
`volsync-sources` stays NotReady and nothing else is affected. Each source runs
once as soon as it is created, which also initialises its repository.

## Checking

```bash
kubectl get replicationsource -A
kubectl -n arr get replicationsource radarr-config -o jsonpath='{.status.lastSyncTime} {.status.latestMoverStatus.result}{"\n"}'
kubectl -n arr logs job/volsync-src-radarr-config
```

## Restoring

Restore into a new PVC first, check it, then swap it in. Restoring over a live
volume races the app, and restic does not delete files that are not in the
snapshot.

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: radarr-config-restore
  namespace: arr
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: proxmox-local
  resources:
    requests:
      storage: 1536Mi
---
apiVersion: volsync.backube/v1alpha1
kind: ReplicationDestination
metadata:
  name: radarr-config-restore
  namespace: arr
spec:
  trigger:
    manual: restore-1
  restic:
    repository: radarr-config-restic
    destinationPVC: radarr-config-restore
    copyMethod: Direct
    moverPodLabels:
      app.kubernetes.io/name: volsync-mover
    # Optional: newest snapshot at or before this time. `previous: 1` skips
    # back one snapshot instead.
    # restoreAsOf: "2026-12-12T00:00:00Z"
```

`proxmox-local` is `WaitForFirstConsumer`, and the mover is the first consumer.
The restore is done when `.status.lastManualSync` equals `restore-1`. Then:

1. Suspend the app's Flux Kustomization and scale the app to zero.
2. Point the Deployment at `radarr-config-restore`, either in git (preferred)
   or temporarily by hand. Alternatively copy the files over the original
   volume with a one-off Job, as in the proxmox-csi migration.
3. Delete the `ReplicationDestination`. Delete the restore PVC once it is no
   longer used.

The `moverPodLabels` line matters: without it the mover is not covered by
`allow-volsync-mover-garage` and cannot reach Garage.

To list snapshots, run any restic client that can reach Garage (the management
network can) with the same variables as the Secret: `restic snapshots`.
