# paperless

## Scanning from the Brother (MFC-L3740CDW)

The printer saves scans over SMB straight into Paperless's consume folder, and
Paperless polls the folder every 10s (`PAPERLESS_CONSUMER_POLLING_INTERVAL`). Paperless
needs polling here: the files are written by another host, so inotify never
sees them.

```
Brother (IoT VLAN) --SMB 445--> truenas.storage.skaal.lan  /mnt/main0/paperless-consume
                                        ^
paperless pod --NFS---------------------+   (PV paperless-consume-nfs)
```

**One folder, two shares.** TrueNAS needs both an **SMB share** (for the
printer) and an **NFS export** (for the paperless pod) on the same path. The
SMB share alone leaves the pod stuck in `ContainerCreating` with
`mount.nfs: ... No such file or directory`.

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

## Scan profiles → tags

`PAPERLESS_CONSUMER_RECURSIVE` + `PAPERLESS_CONSUMER_SUBDIRS_AS_TAGS` mean a
file in `consume/bills/` is consumed with the tag `Bills`. The folder name
matches an existing tag case-insensitively; a tag is only created if none matches.
Each subfolder gets its own Brother Scan-to-Network profile with path
`paperless-consume\<folder>`, and its own touchscreen shortcut. The root of
the share stays as the untagged default.

The printer does not create folders, so make them first, writable by the SMB
`scanner` user.

## Email import (Gmail)

Paperless's mail fetcher polls Gmail over IMAP and consumes PDF attachments.
`allow-gmail-imap-egress` opens `imap.gmail.com:993`; nothing else is needed in
the cluster. The account and rules are stored in Paperless's database, not
here, so set them up in the UI (Settings → Mail):

- **Address:** mail sent to `<you>+paperless@<domain>` gets the Gmail label
  `Paperless` from a filter. Supplier emails can be labelled by sender too.
- **Account:** IMAP server `imap.gmail.com`, port 993, SSL, with a Google **app
  password**. This needs 2-Step Verification on the account. In the Workspace
  admin console, IMAP must be allowed under Apps → Gmail → End User Access.
  The app password gives access to the whole mailbox. Revoke it at
  myaccount.google.com → App passwords.
- **Rule:** folder `Paperless`. Attachments only, filename filter `*.pdf`.
  After import, move to `Paperless/Done`. Gmail IMAP treats the move as a label
  change, so the email stays in All Mail.

Suppliers that email a portal link instead of a PDF can't be imported this way.
Paperless can't log in to fetch the file.

## Upgrading

The gabe565 chart is abandoned (last release `0.24.1`, app 2.14.7), so the image
is pinned in `paperless-values.yaml` under `image.tag`, and a `regexManagers`
entry in `renovate.json` keeps it current. Read the upstream release notes
before merging a major bump: v3 renamed consumer settings and required passing
through exactly 2.20.15.

## AI suggestions

v3's built-in AI suggests title, tags, correspondent and type, through
OpenRouter (`openai-like` backend) to `anthropic/claude-opus-5.5`.

- **Key:** `PAPERLESS_AI_LLM_API_KEY` on the `paperless` 1Password item, reaching the
  pod via `paperless-secret`. After editing the item, restart the 1Password operator.
- **Egress:** `allow-openrouter-egress` allows only `openrouter.ai:443`.
- **`tool_choice: auto`:** Paperless forces its tool call, and Opus 5.5 / Sonnet 5.5
  reject forced tool use with a 400. If suggestions fail after a model change, check
  this first.
- **No embeddings:** suggestions work without them; document chat needs them.
- Document text is sent to OpenRouter and Anthropic. That is the trade-off chosen
  over a local model.

## Vision OCR (paperless-gpt)

Tesseract cannot read handwriting. `paperless-gpt/` runs
[paperless-gpt](https://github.com/icereed/paperless-gpt), which renders each
page to an image and transcribes it with `anthropic/claude-sonnet-5.5` through
OpenRouter (`OPENROUTER_ENFORCE_ZDR`, zero data retention). It replaces only the
document's **content**; the original file and archive PDF are untouched, and the
previous text is in the document's history.

- **Trigger:** the `Vision OCR` tag, added to every new document by a workflow
  in `paperless/config.yaml`, which also chains the AI metadata step after it.
- **Credentials:** the OpenRouter key from the `paperless` item, and the
  `Paperless API token` item for the API, both via `OnePasswordItem`.
- **Its own metadata generation is unused** (`LLM_*` are set only because it
  refuses to start without them); titles and tags stay with Paperless's AI.
- **No web UI is exposed.** Add a Tailscale ingress if the OCR playground or
  its undo history is ever wanted.
- **Cost:** roughly 1-2p a page.
- **Render DPI is capped at 200** (`IMAGE_MAX_RENDER_DPI`). At the default 600
  an A4 page is ~140MB of RGBA, every page of a document is encoded
  concurrently, and a multi-page PDF overran the 1Gi limit, OOMKilled on start
  and retried the same document on every restart. The API downscales larger
  images anyway, so the extra resolution bought nothing.

