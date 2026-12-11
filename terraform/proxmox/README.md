# Proxmox

Terraform here manages the VMs on `proxmox-mini-1`, not the host itself.
Host changes made by hand are listed below so they survive a reinstall.

## Host power

Measured with the package RAPL counter, 60 s averages, same workload:
`performance` 40.3 W, `powersave` 36.4 W. Proxmox defaults to `performance`.

`/etc/systemd/system/cpu-powersave.service` sets every core to `powersave` at
boot (EPP becomes `balance_performance` with it). intel_pstate still turbos on
demand; it only stops clocks sitting high between bursts.

```bash
a=$(cat /sys/class/powercap/intel-rapl:0/energy_uj); sleep 60; b=$(cat /sys/class/powercap/intel-rapl:0/energy_uj); awk "BEGIN{printf \"%.1f W\n\", ($b-$a)/60e6}"
```

Not done yet: most PCIe links have ASPM disabled by the BIOS (NVMe, both
ASM1164 SATA controllers, the I226 NICs), which keeps the package out of deep
C-states. Try NVMe and SATA first, in a maintenance window — I226 ASPM has a
history of link drops under `igc`, and this is the only node.

## Power to Home Assistant

`scripts/host-power-mqtt.py` publishes CPU package power (RAPL, a 30 s average)
to the nats-mqtt leaf as MQTT user `proxmox`; HA discovers it as
`sensor.<hostname>_cpu_power`. Setup is as in `truenas/README.md`, except:

- the 1Password field in `MQTT Users` is `proxmox`, added before the nats-mqtt
  change is pushed;
- the root filesystem persists, so the script lives in `/usr/local/bin` and the
  password in `/root/.mqtt-password` (mode 600);
- cron is a file, not a UI:
  ```bash
  echo '* * * * * root /usr/bin/python3 /usr/local/bin/host-power-mqtt.py proxmox /root/.mqtt-password' > /etc/cron.d/host-power-mqtt
  ```

There is no `nvidia-smi` here (the iGPU is passed through to `talos-worker-0`),
so the GPU fields are skipped.

## PVC backups

`scripts/pvc-backup/` backs up every bound `proxmox-local` volume nightly at
03:00, from an LVM-thin snapshot, to Garage on TrueNAS with restic. The
proxmox-csi token cannot take snapshots (that needs `root@pam`), but root on
the host can, and a thin snapshot is instant and atomic. Each volume's copy is
crash-consistent, the same as pulling the power, which ext4, SQLite and
Postgres all recover from. The copies are not consistent with each other.

For each volume, `pvc-snapshot-backup.sh`:

1. Lists PVs from the Kubernetes API, using the read-only `pvc-backup` token in
   `kubernetes/cluster-access/`, to map `vm-9999-pvc-<uid>` LVs to
   `<namespace>/<claim>`. Unbound volumes are skipped.
2. Snapshots the LV as `pvcbk-pvc-<uid>` and mounts it read-write under
   `/run/pvc-backup/<namespace>/<claim>`. Read-write lets ext4 replay its
   journal onto the snapshot.
3. Runs `restic backup`, tagged `ns=`, `claim=` and `lv=`, then unmounts and
   removes the snapshot.

Afterwards it keeps 7 daily, 4 weekly and 6 monthly snapshots per claim, and
prunes on Sundays. A deleted claim keeps its last snapshots until you forget
them by hand.

**Skipped by default:**
- Prometheus and Alertmanager (`monitoring/(prometheus|alertmanager)-*`)
- the buildkit cache

Set `EXCLUDE` in the env file to change this. Everything else, new volumes
included, is backed up without any configuration.

**Safety:**
- The script never removes an LV whose name lacks the `pvcbk-` prefix.
- It cleans up snapshots left by a crashed run before starting.
- It skips the run entirely if the thin pool is at least 85% full. A
  snapshot only grows by the blocks written during its backup, but this is the
  pool every VM depends on.

**Alerting:** a failed run mails root through Proxmox's postfix
(`pvc-backup-failed.service`). A timer that never fires sends nothing; check
`systemctl list-timers pvc-backup.timer`.

### Setup

1. On TrueNAS, with `g` meaning `sudo docker exec ix-garage-garage-1 /garage`:
   ```bash
   g bucket create pvc-backups
   g key create pvc-backup
   g bucket allow --read --write pvc-backups --key pvc-backup
   ```
2. Create the 1Password item `Proxmox PVC backup` with:
   - the key's ID and secret;
   - a generated `RESTIC_PASSWORD` (letters and digits). Without it, the
     backups cannot be read.
3. On the host, install jq and restic. Debian's restic is too old for
   `restore --delete`, so use the release binary:
   ```bash
   apt install jq
   curl -fsSL https://github.com/restic/restic/releases/download/v0.20.0/restic_0.20.0_linux_amd64.bz2 | bunzip2 > /usr/local/bin/restic
   chmod 755 /usr/local/bin/restic
   ```
4. Copy `scripts/pvc-backup/` to the host (scp), then install it from there:
   ```bash
   install -m 755 pvc-snapshot-backup.sh /usr/local/bin/
   install -m 644 pvc-backup.service pvc-backup.timer pvc-backup-failed.service /etc/systemd/system/
   ```
5. From a machine with kubectl, put the token and CA on the host in
   `/etc/pvc-backup/` (mode 700). Then write `env` from `env.example`, mode 600.
   ```bash
   kubectl -n cluster-access get secret pvc-backup-token -o jsonpath='{.data.token}' | base64 -d
   ```
   ```bash
   kubectl -n cluster-access get secret pvc-backup-token -o jsonpath='{.data.ca\.crt}' | base64 -d
   ```
6. Check the API is reachable from the host over the management network:
   ```bash
   curl -s --cacert /etc/pvc-backup/ca.crt -H "Authorization: Bearer $(cat /etc/pvc-backup/token)" https://10.0.0.200:6443/api/v1/persistentvolumes | jq '.items | length'
   ```
7. Do a first run, test the failure mail, then enable the timer:
   ```bash
   systemctl daemon-reload
   systemctl start pvc-backup.service; journalctl -u pvc-backup -n 50
   systemctl start pvc-backup-failed.service
   systemctl enable --now pvc-backup.timer
   ```

### Browsing and restoring

Load the env file first: `set -a; . /etc/pvc-backup/env; set +a`. Then:

```bash
restic snapshots --tag claim=radarr-config-local
restic ls latest --tag claim=radarr-config-local
```

To restore over an existing volume:

1. Suspend the app's Flux Kustomization and scale the app to zero. Wait until
   its `VolumeAttachment` has gone, so the disk is detached from its VM. Never
   mount an LV that a running VM is using.
2. On the host:
   ```bash
   lvchange -ay pve/vm-9999-pvc-<uid>
   mount /dev/pve/vm-9999-pvc-<uid> /mnt
   restic restore <snapshot>:/run/pvc-backup/<namespace>/<claim> --target /mnt --delete
   umount /mnt
   ```
   `--delete` removes files that are not in the snapshot. Drop it to keep them.
3. Resume the Kustomization.

If the volume itself is gone, let the app create a fresh PVC and start once,
so the LV exists. Then restore into it the same way. The claim name can differ
from the one in the snapshot.

Test a restore now and then. A backup that has never been restored is a hope,
not a backup.

## Changing control-plane VM hardware

The three `talos-cp-*` VMs set `reboot_after_update = false`. Without it, an
apply that changes memory or CPU restarts all three VMs one after another, and
doesn't wait for etcd to rejoin before moving to the next. With three members,
etcd can only lose one at a time.

After applying, Proxmox shows the change as pending. It only takes effect on a
**Proxmox-level** restart (UI → Reboot, or `qm reboot <vmid>`). `talosctl
reboot` won't do it: it restarts the guest without restarting the QEMU process.
Go one node at a time:

1. Reboot `talos-cp-0` (630) in Proxmox.
2. Wait for `kubectl get node talos-cp-0` to show `Ready`, and for
   `talosctl -n 10.0.0.10 etcd status` to list all three members healthy.
3. Repeat for `talos-cp-1` (633, `10.0.0.11`), then `talos-cp-2` (634,
   `10.0.0.12`).

Memory budget on the 64 GB host: the control planes take 3 × 6 GB and the
workers 5 × 8 GB, 58 GB in total.

## OpenTofu

Terraform Cloud was dropped in December 2026 after HashiCorp's HCP Terraform
breach (HCSEC-2026-64). This module now runs on OpenTofu from
`.github/workflows/tofu.yaml`.

- **State**: Garage (S3) on TrueNAS, bucket `tofu-state`, key
  `proxmox/terraform.tfstate`, endpoint `http://10.60.0.233:30188`. Encrypted
  with a passphrase (`backend.tf`). `edjeffreys/firewall` reads it for the
  Talos MACs, using the same passphrase. A daily ZFS snapshot of
  `main0/garage` covers deletion. There's no state lock: applies run one at a
  time, and plans use `-lock=false`.
- **Plans** run on PRs from Ed, Renovate or Dependabot on same-repo branches,
  using the read-only token. They're posted as a PR comment.
- **Applies** run on merge to `master`, in the `production` environment, after
  Ed approves the deployment.

Secrets (Settings → Secrets and variables). The names are the same in both
places, and the environment's values take precedence for the apply job:

| Name | Repository and Dependabot secrets (plan) | `production` environment secrets (apply) |
|---|---|---|
| `PROXMOX_VE_API_TOKEN` | `tofu@pve!plan=<uuid>`, role PVEAuditor | `tofu@pve!apply=<uuid>`, role Administrator |
| `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` | Garage key `tofu` | same |
| `STATE_PASSPHRASE` | 1Password `OpenTofu – state passphrase` | same |

The apply token is Administrator because this module also manages Proxmox
users, roles and ACLs (`csi.tf`).

**The CSI token `kubernetes-csi@pve!csi` is made by hand, not by tofu.** The
user, role and both ACLs are in `csi.tf`, but Proxmox only lets a caller read
another user's token with `User.Modify`. A PVEAuditor plan token therefore
cannot refresh it, and every PR plan failed while it was in state. Giving the
plan token `User.Modify` would let PR code mint tokens for that user, so the
token was dropped from state (`removed`, not destroyed) instead. To rotate it,
on the host:

```bash
pveum user token remove kubernetes-csi@pve csi
pveum user token add kubernetes-csi@pve csi --privsep 1
```

Then put the new uuid in the 1Password item `Proxmox CSI` (field
`token_secret`) and restart the proxmox-csi controller. Removing the token
also drops its ACL; the next apply recreates it.

The read-only `prometheus@pve!exporter` token (`pve-exporter.tf`) works the
same way: see `kubernetes/pve-exporter/README.md`.

**The plan token also holds `Sys.AccessNetwork` on the node** (`tofu-plan.tf`).
`proxmox_download_file` checks the Talos ISO URL for upstream changes by
asking the *host* to fetch its metadata (`query-url-metadata`), which
PVEAuditor cannot do. Without it every PR plan warned "Could not read the file
metadata from URL" while applies, as Administrator, checked fine. An ACL on a
path replaces what the token inherits from `/` there rather than adding to it,
so the same file restates PVEAuditor on the node; without that the token held
*only* `Sys.AccessNetwork` on the node. The privilege returns only a URL's
name, size and type: downloading also needs
`Datastore.AllocateTemplate`, which the plan token does not have. The runner
already sits on the management network, so it adds no reach PR code lacked.

PR plans still warn `error waiting for network interfaces from QEMU agent`
(403, `VM.Monitor`). That one is left: `VM.Monitor` also opens the QEMU monitor,
which is far more than the IP readout it would buy.

**Raw PCI passthrough needs root@pam.** talos-worker-0's `hostpci` uses a
raw `id`, and Proxmox lets only root@pam set those, never a token. Any change
that rewrites that block fails at apply. The fix is a Datacenter → Resource
Mappings → PCI entry for the iGPU, referenced as `mapping` instead of `id`.

### The runner

The jobs run on a self-hosted runner labelled `tofu`. It's an LXC on the
management network, set up by hand like the Terraform Cloud agent it replaces
(LXC 900, stopped after the breach). Not `arc-runners`: an apply restarts the
VMs those pods run on. The LXC carries two runner services, one registered to
this repo and one to `edjeffreys/firewall`, both labelled `tofu`. GitHub has
no user-level runners.

This repo is public, so its runner can be reached by any workflow a PR edits.
The repository's **Restrict actors** policy (see "Who may trigger a workflow"
in CLAUDE.md) is what keeps that to Ed, Renovate and Dependabot. The plan
job's author check is defence in depth only, because a PR can edit it.

The management network reaches Garage through the firewall policy **Mng to
TrueNAS Garage S3** (tcp 30188). It was created by hand, because no runner
could apply it before this move.

### Moving off Terraform Cloud

The Terraform Cloud state could not be exported, so the state in Garage was
built fresh: an `imports.tf` adopted the existing VMs and ISO in the first apply.
The PR was merged only when its plan showed imports and no changes, and the
file was deleted after that apply. Further `import` blocks use the IDs
`proxmox-mini-1/<vm_id>` for VMs and `proxmox-mini-1/local:iso/<file>` for
downloads.
