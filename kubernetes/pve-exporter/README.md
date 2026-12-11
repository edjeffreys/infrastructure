# pve-exporter

[prometheus-pve-exporter](https://github.com/prometheus-pve/prometheus-pve-exporter)
scrapes the Proxmox API on `proxmox-mini-1` (`10.0.0.2:8006`) as
`prometheus@pve!exporter`, a read-only `PVEAuditor` token. Its user and ACLs are
in `terraform/proxmox/pve-exporter.tf`; the token itself is made by hand.

It exists for one alert. Every VM disk and every `proxmox-local` volume is
thin-provisioned on the `local-lvm` pool, so their sizes add up to far more than
the pool holds. If the pool fills, Proxmox pauses the VMs writing to it: the
whole cluster at once, with no in-cluster symptom beforehand. Longhorn's disk
alerts used to stand in for this; they went with it.

| Alert | Fires at |
|---|---|
| `ProxmoxThinPoolFilling` | pool data > 80% for 15m |
| `ProxmoxThinPoolNearlyFull` | pool data > 90% for 5m |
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
