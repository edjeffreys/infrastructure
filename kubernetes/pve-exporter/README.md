# pve-exporter

[prometheus-pve-exporter](https://github.com/prometheus-pve/prometheus-pve-exporter)
scrapes the Proxmox API on `proxmox-mini-1` (`10.0.0.2:8006`) as
`prometheus@pve!exporter`, a read-only `PVEAuditor` token. Its user and ACLs are
in `terraform/proxmox/pve-exporter.tf`; the token itself is made by hand.

It exists for two resources nothing else watches: the host's disk pool and its
RAM.

**Disk.** Every VM disk and every `proxmox-local` volume is thin-provisioned on
the `local-lvm` pool. Their sizes fit today (638 GiB provisioned of 794, Dec
2026), but nothing stops a new PVC or a resize taking them past the pool, and a
thin volume claims space only as it is written. If the pool fills, Proxmox
pauses the VMs writing to it: the whole cluster at once, with no in-cluster
symptom beforehand. Longhorn's disk alerts used to stand in for this; they went
with it.

**RAM.** The running guests are allocated 64 GiB on a 63 GiB host (Dec 2026),
and the host runs at ~88% used. It works because guests rarely touch all of
their memory. If they do, the host's OOM killer kills a whole VM, a control
plane or worker, not a pod. Headroom, cheapest first: shrink the control-plane
VMs (6 GB each, ~3 GB used), or turn on ballooning.

| Alert | Fires at |
|---|---|
| `ProxmoxThinPoolFilling` | pool data > 80% for 15m |
| `ProxmoxThinPoolNearlyFull` | pool data > 90% for 5m |
| `ProxmoxHostMemoryHigh` | host RAM > 93% for 15m |
| `ProxmoxExporterDown` | no pool metrics for 15m |

It also exports per-VM CPU, memory, disk and network, and the host's own.

## Setup (one-off)

The token's ACL cannot be created before the token exists, and the token
cannot be created before tofu has made the user. So the first apply fails
with `no such token 'exporter'` after creating the user; then, on the host:

```bash
pveum user token add prometheus@pve exporter --privsep 1
```

Put the printed uuid in a 1Password item `Proxmox Exporter` in the `Secrets`
vault, field `token_value`. The pod sits in `CreateContainerConfigError` until it
exists. Re-run the failed apply to create the token's ACL.

Rotate the same way, after `pveum user token remove prometheus@pve exporter`
(removal drops the token's ACL; the next apply recreates it).

## Limits

- **Data space only.** The API reports the pool's data usage, not its metadata.
  Metadata exhaustion is the worse failure, but Proxmox sizes it at ~1% of the
  pool, far more than these few dozen volumes need. Check it on the host with
  `lvs -o lv_name,data_percent,metadata_percent pve/data`.
- **When it fires:** `proxmox-local` sets `ssd: "true"`, so blocks freed inside a
  volume return to the pool. The VMs' own disks set no `discard` in tofu, so
  space they once used stays allocated. Look for large, unused PVCs first:
  `kubectl get pvc -A`.
