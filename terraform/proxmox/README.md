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

### Migrating from Terraform Cloud

From a machine that can reach Garage (the runner LXC):

1. Download the `proxmox` workspace's latest state from Terraform Cloud, as
   `terraform.tfstate` in this directory.
2. Export `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and
   `TF_VAR_state_passphrase`, then run `tofu init -migrate-state`. OpenTofu
   moves the local state into Garage.
3. Plan with the apply token: `PROXMOX_VE_API_TOKEN=... tofu plan`. Expect no
   changes, or only #317's resources if that has merged.
4. Apply once, so the state is re-encrypted, then remove the `unencrypted`
   fallback from `backend.tf`.

If the state can't be exported, rebuild it with `import` blocks: the VMs
import as `<node>/<vm_id>`, and the IDs are in `talos.tf`.
