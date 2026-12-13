# paperless

## Scanning from the Brother (MFC-L3740CDW)

The printer saves scans over SMB straight into Paperless's consume folder, and
Paperless polls the folder every 10s (`PAPERLESS_CONSUMER_POLLING`). Paperless
needs polling here: the files are written by another host, so inotify never
sees them.

```
Brother (IoT VLAN) --SMB 445--> truenas.storage.skaal.lan  /mnt/main0/paperless-consume
                                        ^
paperless pod --NFS---------------------+   (PV paperless-consume-nfs)
```

The consume folder is a static PV on its own dataset (`paperless-consume-pv.yaml`).
Before this it was a dynamic `nfs` PVC at `/mnt/main0/k3s/pvc-<uuid>`, and an SMB
share can't sensibly point at a path that changes whenever the PVC is recreated.

### TrueNAS (by hand)

Do this **before** merging the PV. If the export doesn't exist, the paperless pod
sticks in `ContainerCreating`.

1. A user `scanner` with **UID/GID 1000**, which is Paperless's `USERMAP_UID`. NFS
   AUTH_SYS matches on numeric UID, so the files the printer writes over SMB are
   ones Paperless can read and then delete. Check first that UID 1000 is free.
2. A dataset `main0/paperless-consume`: POSIX ACL, owner `scanner:scanner`, mode `770`.
3. An NFS export of `/mnt/main0/paperless-consume` to the worker networks
   (`10.11.0.0/24`), the same as `/mnt/main0/k3s`.
4. An SMB share `paperless-consume` on the same path. Only `scanner` gets access,
   and **Hosts Allow** is the printer's IP alone.
5. A static route `10.100.0.0/24 via 10.60.0.1`. See `truenas/README.md`.

### Firewall (`edjeffreys/firewall`)

Allow IoT → `10.60.0.233` on TCP 445, from the printer's IP only. Don't open
it to the whole VLAN.

### Printer (web UI → Scan → Scan to Network)

- Protocol: Network (SMB). Host: `truenas.storage.skaal.lan`. Path: `paperless-consume`
- Username: `scanner`. Auth: Auto (NTLMv2)
- File type: PDF, 300 dpi, colour or greyscale. Long-edge duplex if you use it
- **Date/time must be correct** (Administrator → Date & Time → SNTP). NTLMv2 rejects
  a clock that has drifted, and the printer reports it only as an authentication error.
- If it can't connect, update the firmware. TrueNAS has no SMB1, and older Brother
  firmware is SMB1-only.

Then assign the profile to a Scan-to-Network shortcut on the touchscreen.
