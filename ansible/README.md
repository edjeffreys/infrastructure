# Ansible: Proxmox host and TrueNAS settings

Terraform manages the VMs. This playbook manages the host underneath them,
which is everything that used to be set up by hand on `proxmox-mini-1`:

| Role | What it does | Docs |
|---|---|---|
| `cpu_powersave` | `cpu-powersave.service`: every core on the `powersave` governor at boot | `terraform/proxmox/README.md` → Host power |
| `host_power_mqtt` | `scripts/host-power-mqtt.py`, its MQTT password and the per-minute cron | → Power to Home Assistant |
| `pvc_backup` | restic, the snapshot backup script, its systemd units, env file and cluster token | → PVC backups |

`truenas.yaml` does the same for the cron jobs on TrueNAS (`nas` in the inventory):

| Role | What it does | Docs |
|---|---|---|
| `truenas_power_mqtt` | `scripts/host-power-mqtt.py`, `scripts/mqtt-publish.py`, the MQTT password and the per-minute cron | `truenas/README.md` → Power to Home Assistant |
| `offsite_backup` | the restic-to-S3 script, its env file and the daily cron, which also publishes the backup's status | → Offsite backup |
| `truenas_cron` | used by both: finds a cron job by its command and creates or updates it through `midclt` | |

TrueNAS is an appliance, so these roles never install packages and never write
outside `/mnt/main0/scripts`: the boot filesystem is replaced on every upgrade,
and `/etc/cron.d` is regenerated from the middleware's database. They use the
restic that ships with TrueNAS (0.16.4 on 25.04), not the pinned one below.

Still by hand, since getting them wrong stops the iGPU passthrough or the host
itself: the `i915` blacklist and `vfio-pci` softdep, and the BIOS.

## Running it

Run it from your laptop, not CI. It uses your SSH access as root, your `op`
session and your kubeconfig, so no credential for the hypervisor lives anywhere
new.

You need:
- `ansible-core`;
- `op`, signed in;
- `kubectl`, pointed at the cluster;
- `ssh root@proxmox-mini-1.tail5f17e.ts.net` working (over the tailnet).

```bash
cd ansible
ansible-playbook proxmox-host.yaml --check --diff   # the plan
ansible-playbook proxmox-host.yaml                   # the apply
ansible-playbook proxmox-host.yaml --list-tasks       # what it touches
```

TrueNAS is reached as `edj` over the tailnet, with your SSH key, and sudo needs
your password:

```bash
ansible-playbook truenas.yaml --check --diff --ask-become-pass
ansible-playbook truenas.yaml --ask-become-pass
```

Re-running it is safe, and it puts back anything that has drifted. `--check`
cannot unpack restic or enable a unit it has not written yet, so the first check
run reports those as skipped or failed-and-ignored.

## Secrets

The playbook reads these at run time and never writes them to the repo:

| Read from | Used for |
|---|---|
| `op://Secrets/MQTT Users/proxmox` | the MQTT password |
| `op://<op_host_vault>/Proxmox PVC backup/{RESTIC_PASSWORD,AWS_ACCESS_KEY_ID,AWS_SECRET_ACCESS_KEY}` | restic and Garage. Set by `op_host_vault` in `inventory.yaml` (`Secrets`) |
| `kubectl -n cluster-access get secret pvc-backup-token` | the read-only PV token and cluster CA |
| `op://Secrets/MQTT Users/truenas` | TrueNAS's MQTT password |
| `op://<op_host_vault>/AWS truenas-backup/{username,credential,restic password}` | the S3 key and restic password for the offsite backup |

Tasks that handle these carry `no_log`, so their values stay out of the
output, `--diff` included.

## Upgrading restic

Change `restic_version` and `restic_sha256` in
`roles/pvc_backup/defaults/main.yaml`. The checksum is in the release's
`SHA256SUMS`. The old binary stays as `/usr/local/bin/restic-<version>`, and
the `restic` symlink moves to the new one.
