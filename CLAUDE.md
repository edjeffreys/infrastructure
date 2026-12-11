Here's the compressed version:

---

# Infrastructure Project Context

**Before writing any comment, read "Comment conventions" below.** Comments are
the one convention here that is enforced by a hook rather than by review.

Homelab IaC repo. GitOps-managed. User handles all git commits — don't commit for them.

---

## Physical Host

Single Proxmox node: `proxmox-mini-1` — 16 CPU cores, 64GB RAM.

The host and TrueNAS carry hand-made settings that no code manages — the CPU
governor, GPU persistence mode, and a cron on each publishing power to MQTT
(`scripts/host-power-mqtt.py`). See `terraform/proxmox/README.md` and
`truenas/README.md`.

---

## Kubernetes Cluster (Talos)

- **OS**: Talos Linux v1.13.0
- **Kubernetes**: v1.36.1
- **Config**: `talos/talconfig.yaml` (managed via `talhelper`)
- **Generated configs**: `talos/clusterconfig/` — apply with `talosctl apply-config --nodes <ip> --file clusterconfig/<node>.yaml`

### Node layout

| Pool | Count | CPU | RAM | Taint | Purpose |
|------|-------|-----|-----|-------|---------|
| talos-cp-{0,1,2} | 3 | 2 cores | 6GB | `control-plane:NoSchedule` | Control plane / etcd only |
| talos-worker-{0,1,2} | 3 | 8 cores | 8GB | — | General workloads |
| talos-worker-pia-{0,1} | 2 | 4 cores | 8GB | `node-type=pia:NoExecute` | arr stack + PIA exit node |

**Node IPs:**
- Control plane: `10.0.0.10-12`
- Workers: `10.11.0.10-12`
- PIA workers: `10.200.0.10-11`

**Node selectors:**
- Standard workloads: `nodeSelector: node-type: standard`
- arr/PIA workloads: `nodeSelector: node-type: pia` + toleration for `node-type=pia:NoExecute`

**Talos gotcha**: `machine.nodeTaints` does not work, and the failure is silent from the cluster side. Taints are applied by patching the Node after it registers, and the **NodeRestriction** admission plugin — on by default in Talos, not disableable — refuses to let a kubelet modify taints on its own Node (`siderolabs/talos#13443`). The controller retries forever in the node's own log and the Node comes up untainted. The PIA pool therefore uses `machine.kubelet.extraConfig.registerWithTaints`, which sets the taint at Node *creation*, where NodeRestriction permits it. This only bites when a Node object is **recreated** — a plain reboot keeps existing taints — but that is exactly what a podCIDR re-registration does, and an untainted PIA node also loses its `node-type` label, so its own workloads can no longer schedule on it. If you find a re-registered node bare, `kubectl label` and `kubectl taint` it by hand *immediately*, before anything schedules there.

### CNI: Cilium

- Routing mode: VXLAN tunnel
- **Dual-stack, Cilium included** (on since Cilium 1.20.1; see Key Gotchas for why it needed that). `clusterPodNets` is `10.52.0.0/16` + `2a0e:cb01:ca:fe80::/60` and `clusterSvcNets` is `10.53.0.0/16` + `fd53:0:0:53::/112`; Cilium runs `enable-ipv6: "true"` with `enable-ipv6-masquerade: "false"`. The v6 pod range is a **GUA** on purpose: unmasqueraded, Tailscale proxy pods advertise a direct endpoint instead of relaying every session. Pod-to-pod v6 rides the v4 VXLAN tunnel, so no node VLAN needs v6 for it. The gateway routes each non-PIA node's pod /64 to that node (static routes in `edjeffreys/firewall`, private); PIA nodes get no route and have no v6 default route, so their pods cannot send v6 outside the cluster
- IPv4 must be listed first in `clusterPodNets`, `clusterSvcNets` *and* `machine.kubelet.nodeIP.validSubnets` — Talos fails config parsing if the family order differs between them
- MTU `1450` in `cilium-config` (overrides auto-detect — `tailscale0` on nodes has MTU 1280; Cilium would use it for all pods, breaking large downloads)
- `CiliumClusterwideNetworkPolicy` `default-deny`: cluster-wide deny in both directions, excludes `kube-system`, `kube-public`, `kube-node-lease`, `cilium-secrets` — **applied**, managed by `flux/apps/cilium.yaml`
- Every namespace needs `CiliumNetworkPolicy` — see **Network Policy Conventions**
- **Pods resolve AAAA and use v6 egress.** A `coredns-custom` ConfigMap in `kube-system` holds an AAAA block, but nothing loads it: the CoreDNS Deployment mounts only `coredns`, whose Corefile has no `import`. See the Key Gotchas entry
- Hubble UI exposed via Tailscale at `hubble.tail5f17e.ts.net`

---

## Repository conventions

ArgoCD was removed in wave 14 — `argocd/`, `kubernetes/argocd/` and the two
Talos `extraManifests` that installed it are all gone. Flux is the only GitOps
controller. These conventions predate the migration and still hold.

### Adding a new application

1. Create `kubernetes/<app>/` with manifests + `network-policy.yaml` + `<app>-values.yaml` (if Helm)
2. Create `flux/apps/<app>.yaml` — a `Kustomization`, plus a `HelmRepository`
   (in `flux-system`) and a `HelmRelease` (in the app's own namespace) if it's a chart.
   A **new** namespace for a HelmRelease is declared here, not in `kubernetes/<app>/` —
   otherwise root's dry-run fails and wedges every app (see `kubernetes/flux-system/README.md`)
3. Add `kubernetes/<app>/kustomization.yaml` if the directory holds a
   `-values.yaml`, with an explicit `resources:` list and a `configMapGenerator`
4. Push — the `root` Kustomization picks it up

### Naming convention

**Kustomization name == directory name**, always: `flux/apps/<app>.yaml` manages
`kubernetes/<app>/`. Nothing is prefixed (no `workloads-*`) and no directory
holds two apps.

**Namespaces are left at whatever upstream calls them** and are deliberately
*not* forced to match: `longhorn` → `longhorn-system`, `cnpg` → `cnpg-system`,
`onepassword` → `onepassword-operator`, and `metrics-server`/`storage` →
`kube-system`. Longhorn in particular hardcodes `longhorn-system` internally and
will not start elsewhere. `cilium` and `storage` are cluster-scoped only and own
no namespace.

### Filenames inside `kubernetes/<app>/`

| File | Rule |
|------|------|
| `network-policy.yaml` | always, never prefixed |
| `tailscale-ingress.yaml` / `traefik-ingress.yaml` | named for the ingress path it actually uses — never bare `ingress.yaml` |
| `<name>-secret.yaml` | named after the `OnePasswordItem`/Secret it declares — never bare `secret.yaml` |
| `<name>-values.yaml` | Helm values. **Do not rename to `values.yaml`** — Renovate's runner-image `regexManager` and kubeconform's `-ignore-filename-pattern` both key off this suffix |
| `<component>/` | subdirectory per **workload** once a directory holds more than one — `arr/{sonarr,radarr,…}`, `plex/postgres`. Resources shared between components stay at the top level (`arr/media-pvc.yaml`, mounted by sonarr, radarr and sabnzbd) |

`monitoring/` is deliberately flat despite holding several files: they are all
supplements to a *single* Helm release (`kube-prometheus-stack`), not separate
workloads.

> **Check for a `kustomization.yaml` before adding any file to an app.** The
> recursion trap inverted when ArgoCD went. Flux recurses by default, so
> `directory.recurse` is gone and a new subdirectory is picked up on its own —
> *unless* the directory has a `kustomization.yaml`, in which case only what its
> `resources:` list names is applied and anything else is silently ignored. Every
> Helm app has one (it is how `-values.yaml` is kept out of autodetect); the
> plain-manifest apps do not. Silently ignored is the better failure of the two
> — under ArgoCD the same mistake meant `prune: true` deleting the resources the
> dropped files declared.

`ingress.yaml` was ambiguous — it meant a Tailscale Ingress in four places, a
Traefik one in three, and a bare `IngressRoute` in three more. The two ingress
paths behave very differently (Tailscale creates a tailnet device and is subject
to Tailnet Lock; Traefik needs a cert-manager `Certificate`), so the filename
says which.

### Bootstrap secrets (not managed by Flux)

Contain `op://` refs, apply manually with `op inject`:

```bash
op inject -i kubernetes/flux-system/flux-git-auth-secret.yaml | kubectl apply -f -
```

ArgoCD needed two more — `repo-secret.yaml` for git and `oci-repos.yaml` for
ghcr.io. Both retired with it: Flux needs only the git auth Secret, because the
ARC charts it pulls from ghcr.io are public and its `HelmRepository` carries no
`secretRef`.

### Commit and PR conventions

Conventional Commits: `<type>(<scope>): <subject>`, imperative mood, lower case
after the colon. Types in use are `feat`, `fix`, `chore`, `docs`, `refactor` and
`ci`. Scope is the app or subsystem the change belongs to and matches the
directory name where there is one — `feat(cluster-access)`, `fix(kube-system)`,
`chore(flux)`. PR titles follow the same form, because a squash merge makes the
PR title the commit message.

**This is written down because the evidence for it was destroyed.** The
convention used to be self-documenting: 950 commits demonstrated it, and anyone
— human or tool — could infer it from `git log`. The repo was recreated from a
single squashed commit in Aug 2026, so `git log` now shows exactly one
`Initial commit` and teaches nothing. Renovate inferred it too, which is how the
loss first surfaced: see the `semanticCommits` note in `renovate.json`.

The old history is not gone, only moved — `edjeffreys/infrastructure-archive`,
private, and it must stay private (it carries credentials in its history).
Reach for it when you need to know *why* something is the way it is; this repo
cannot answer that question any more.

### Comment conventions

**The rule, in full:**

1. Do not write a comment unless the code is genuinely unintuitive without it.
2. A comment explains **why** — a hidden constraint, a workaround, a surprising
   consequence. Never **what**: if it restates the line below it, delete it.
3. If it earns its place, one or two lines. Prose goes in the app's README.
4. Applies to new comments only. Existing ones are load-bearing; leave them.

Why it is worth this much space: the squashed history means `git log`/`git
blame` can't explain a decision (see "Commit and PR conventions" above), so
comments are one of the few places that can — and a comment restating its own
line is noise crowding out the ones carrying real information.

`.claude/hooks/comment-guard.py` enforces it. A `PostToolUse` hook, it hands
every comment line an edit added back to the agent that wrote it, for a
delete-or-shorten pass. Whether a comment is *necessary* is a judgement no
linter can make, so it does not try — it forces the re-read that gets skipped.
It is diff-scoped for point 4: a file-level density check would flag most of
this repo, correctly-commented files included.

It watches `Bash` as well as the edit tools, because a `cat > file <<EOF`
heredoc writes a file without ever touching them — an agent told to prefer
shell for file edits bypasses the guard completely, and silently. Heredocs
redirected at a source file in the repo are read directly; writes it cannot
recover — `sed -i`, or a script fed to an interpreter — get a shorter notice
naming the file, which is still enough to force the re-read.

### Renovate

`renovate.json` at root. The `flux` manager watches `flux/**`, raises PRs for
chart bumps. Pin chart `version` to an explicit value (never `*`). The `argocd`
manager was removed in wave 14.

`semanticCommits` is pinned to `enabled` rather than left at its default of
`auto`. Auto-detection reads recent commits to decide whether to prefix PR
titles, so the squash left it nothing to detect and `chore(deps):` quietly
disappeared. Nothing broke — there is no commitlint and no release automation —
but the titles stopped matching the convention above. Pin settings that
Renovate would otherwise infer: this is the same class of silent failure as the
ARC runner image going five releases stale.

`prConcurrentLimit` (20) and `dependencyDashboard` are pinned too. The hosted
app caps open PRs at 10 by default, and the backlog sat at exactly 10, so every
new update queued silently behind unmerged ones. claude-agent's `gh` went 40
releases stale that way until `gh pr view` stopped working. If a pin seems
unmanaged, check the Dependency Dashboard issue before suspecting the manager.


---

## GitOps: Flux CD

Flux **v2.9.4**, the only GitOps controller since wave 14.
`kubernetes/flux-system/README.md` is the reference — install steps,
conventions, the per-app migration history, and the ArgoCD uninstall procedure.

```
flux/bootstrap/   GitRepository `infrastructure` + Kustomization `root`; applied by hand
flux/apps/        one Kustomization (plus HelmRelease) per app
```

APIs, all GA: `source.toolkit.fluxcd.io/v1` (GitRepository, HelmRepository,
OCIRepository), `kustomize.toolkit.fluxcd.io/v1` (Kustomization),
`helm.toolkit.fluxcd.io/v2` (HelmRelease).

### Conventions that differ from ArgoCD

| ArgoCD | Flux |
|---|---|
| `$values/kubernetes/<app>/<app>-values.yaml` | `configMapGenerator` + `valuesFrom` — there is no `$values` equivalent |
| `directory.exclude` | an explicit `resources:` list in `kustomization.yaml` |
| `directory.recurse: true` | the default; drop it |
| `ServerSideApply=true` | redundant — Flux always applies server-side |
| `CreateNamespace=true` | a `namespace.yaml`, or `install.createNamespace` on Helm-only apps |
| `destination.namespace` filling in blanks | `targetNamespace` **overrides** — so do not set it on Kustomizations |
| implicit retry until dependencies exist | explicit `dependsOn` |
| the web UI | `flux get all -A` + Grafana + a `gotk_resource_info` alert |

### Flux gotchas

- **Renovate will not infer a namespace.** Its `flux` manager requires an
  explicit `metadata.namespace` on the `HelmRelease` *and* on the
  `HelmRepository`/`OCIRepository` it references — it does not read the parent
  Kustomization. Omit it and chart updates stop arriving, silently. Same class
  of failure as the ARC runner image going five releases stale.
  `scripts/check-flux-refs.py` fails CI on this.
- **`deletionPolicy` defaults to `MirrorPrune`**, so with `prune: true`,
  deleting a Kustomization deletes the workload. Set `deletionPolicy: Orphan`
  while a migration wave is in flight, or a rollback becomes an outage.
- **Helm apps adopt without pre-annotation, but only because Flux does it.**
  ArgoCD renders charts with `helm template`, so resources carry the chart's own
  `app.kubernetes.io/managed-by: Helm` label but *not* the `meta.helm.sh/release-*`
  annotations Helm needs to claim them — a plain `helm install` refuses with
  `invalid ownership metadata`. helm-controller takes ownership by default;
  `install.disableTakeOwnership` and `upgrade.disableTakeOwnership` must stay
  `false`.
- **`storageNamespace` follows the HelmRelease's namespace, not
  `targetNamespace`** — and changing either on a live release *uninstalls and
  reinstalls* it. Get both right the first time.
- **A values change waits for the reconcile interval** unless the generated
  ConfigMap carries `reconcile.fluxcd.io/watch: Enabled`.
- **`configMapGenerator` needs `disableNameSuffixHash: true`** — a hashed name
  would not match `valuesFrom`.
- **Flux resource metrics come from kube-state-metrics, not the controllers.**
  `gotk_resource_info` is produced by the `customResourceState` config in
  `kube-prometheus-stack-values.yaml`. KSM builds its informers at startup and
  never notices a CRD added later, so **restart it after installing Flux** or
  the dashboards and `FluxResourceNotReady` stay silently empty. It does not
  crash, and it logs nothing useful — the metrics are just absent. Do not copy
  upstream's `collectors: []` / `--custom-resource-state-only=true`: that would
  switch off every `kube_pod_*` series in the cluster.
- **`kubectl rollout restart` restarts twice.** Flux strips the `restartedAt`
  annotation on its next reconcile, which changes the pod template back and
  rolls the Deployment again minutes later. To pick up a new `:latest`, delete
  the pod instead. Seen on `cups`, where the second restart wiped the spool.
- **Flux's own network policies are self-managed** (`flux/apps/flux-system.yaml`),
  deliberately unlike ArgoCD's own `kubernetes/argocd/network-policy.yaml`,
  which was referenced by no Application and drifted unreconciled from bootstrap
  until it was deleted with ArgoCD in wave 14.
  If a bad policy ever locks the controllers out of GitHub, recover with
  `kubectl -n flux-system delete cnp --all`.

---

## Secrets Management: 1Password

### In-cluster secrets (runtime)

**1Password Connect operator** in `onepassword-operator`. Use `OnePasswordItem` CRDs to create K8s secrets:

```yaml
apiVersion: onepassword.com/v1
kind: OnePasswordItem
metadata:
  name: my-secret
  namespace: my-app
spec:
  itemPath: "vaults/Secrets/items/My Item Name"
```

Resulting Secret keys match 1Password item field names.

### Bootstrap secrets (one-time apply)

For secrets needing specific labels or a type `OnePasswordItem` can't set — it
only takes `spec.itemPath` and always produces `Opaque`:

```bash
op inject -i kubernetes/flux-system/flux-git-auth-secret.yaml | kubectl apply -f -
```

### Private PKI (`homelab-ca`)

ClusterIssuer `homelab-ca` signs in-cluster mTLS certs; trust-manager copies the
root into a `homelab-ca` ConfigMap (key `ca.crt`) in every namespace. The root
key is offline in 1Password and never in the cluster. Verify peers against that
ConfigMap, not the issued Secret's `ca.crt` (the intermediate). Creation steps
and the reason `trust-manager` and `homelab-ca` are separate Flux apps — a
webhook deadlock — are in `kubernetes/homelab-ca/README.md`.

---

## Storage

Three storage classes — pick per workload:

- **`nfs`** (TrueNAS, CSI driver `csi-driver-nfs`): bulk/shared data. `ReadWriteMany`, pods
  reschedule freely (no `ReadWriteOnce` lock-in). Used for large media PVCs (`*-media-nfs`,
  10Ti) and shared/consume dirs (loki, paperless consume/export/media).
- **`longhorn`** (replicated block on worker-node local disk): app config + databases.
  Mostly `ReadWriteOnce`. Used for prometheus, grafana, alertmanager, plex-config (25Gi),
  emby-config, mealie, paperless data, and all arr-stack `-config` volumes.
- **`proxmox-local`** (CSI driver `csi.proxmox.sinextra.dev`, `kubernetes/proxmox-csi`): each PV
  is an LVM-thin volume on `local-lvm`, hot-plugged into the worker VM running the pod, so it
  follows the pod between VMs. No replication, RWO only. Replacing `longhorn`; so far it
  holds the buildkit cache and the ARC work volumes. Workers carry `ignore_changes = [disk]`
  in Terraform, or an apply would detach PVs.

**Longhorn layout/gotcha**: Longhorn data lives at `/var/lib/longhorn/` on each *worker* VM
(standard + PIA), ~62 GiB per VM, XFS, ~5.7 GiB reserved. All worker VMs sit on the **single
Proxmox physical disk**, and Longhorn keeps 2 replicas per volume across VMs → every write
hits the same physical disk ~2×. This is the main source of I/O contention under load;
keep heavy-write volumes (prometheus retention) modest. Check disk headroom via the
`longhorn.io/v1beta2 Node` CRD `.status.diskStatus` (`storageAvailable`/`storageMaximum`).

---

## Databases: CloudNativePG

CNPG operator in `cnpg-system` (`kubernetes/cnpg/`, chart `cloudnative-pg`). Runs
cluster-wide, so `Cluster` resources live **in the namespace of the workload that uses
them**, not in a central database namespace.

### Why per-namespace clusters

CNPG generates the credentials Secret `<cluster>-app` (type `kubernetes.io/basic-auth`)
in the Cluster's own namespace, so apps consume it directly via `secretKeyRef` — no
1Password plumbing. A shared cluster would need `spec.managed.roles`, whose
`passwordSecret` **must** be `kubernetes.io/basic-auth`, and the `OnePasswordItem` CRD
exposes only `spec.itemPath` and always produces `Opaque` — so every role password would
become a manual `op inject` bootstrap step. It also keeps all DB traffic inside one
namespace under the cluster-wide default-deny.

### Adding a database to an existing cluster

Declare a `postgresql.cnpg.io/v1` `Database` (see `kubernetes/arr/postgres/databases.yaml`)
with `owner` set to the role created by the Cluster's `bootstrap.initdb.owner`. Do not
create roles per app unless you are prepared to hand-manage their basic-auth secrets.

### Current clusters

| Cluster | Namespace | Nodes | Databases |
|---------|-----------|-------|-----------|
| `arr-postgres` | `arr` | pia | `sonarr-main`, `sonarr-log`, `radarr-main`, `radarr-log`, `seerr` |

Sonarr and Radarr each need **two** databases (main + log). The apps still keep their
`-config` PVC — it holds `config.xml`, logs, MediaCover and Backups.

### Migrating an app off SQLite

`scripts/cnpg-migration/` (deliberately outside `kubernetes/`, which Flux prunes).
The app must create its own schema first, the schema must then be emptied, and sequences
must be reset afterwards — see the README there. Pointing pgloader at a fresh database,
as the upstream Servarr guide says, fails on PostgreSQL 15+.

### Not migrated

sabnzbd has no database; plex, emby and pinchflat have no upstream Postgres support.
mealie, paperless and grafana all support it and are still on SQLite.

**Backups**: Longhorn `backup-daily` copies both instance volumes of each Cluster to TrueNAS
(crash-consistent, no PITR). A volume opts in through PVC labels, and **must keep the
`default` group label too**, or it drops out of the daily trim. See `kubernetes/longhorn/README.md`.
A logical `pg_dump` CronJob is still worth having for portable restores.

---

## Network Policy Conventions

Every namespace needs policies. `default-deny` is live, so a namespace without
them is fully isolated rather than fully open — the failure is loud, but it is
still a failure.

> **`default-deny` is applied** (`kubernetes/cilium/policies/default-deny.yaml`,
> managed by `flux/apps/cilium.yaml`). It denies both directions for every
> endpoint outside `kube-system`, `kube-public`, `kube-node-lease` and
> `cilium-secrets`.
>
> Turning it on changed nothing for any running workload — all 129 live pods
> were already deny-by-default in both directions. Ingress was covered
> cluster-wide by `allow-kubelet-probes` and `allow-proxy-identity`, which each
> select every pod outside the exclusions; egress was covered because every
> namespace ships at least an `allow-dns`. Its value is as the catch-all for the
> *next* namespace, not as a tightening of the current one.
>
> Two consequences worth knowing before touching any of this:
>
> - **`allow-health-checks` carries an egress rule that exists only because of
>   `default-deny`.** The Cilium health endpoint has no
>   `k8s:io.kubernetes.pod.namespace` label, and a missing label satisfies
>   `NotIn`, so `default-deny` selects it too. Remove that egress rule and
>   node-to-node `cilium-health` breaks with no workload symptom.
> - **A namespace that fetches its own policies from git cannot bootstrap under
>   `default-deny`** — it needs the policy to reach git and git to get the
>   policy. `flux-system` is that case; its `network-policy.yaml` is applied by
>   hand before `flux/bootstrap/`.
>
> Re-check coverage with `scripts/check-policy-coverage.py` before adding a
> namespace. It reads the live cluster, not the repo, and exits 1 if any pod is
> unrestricted. Note that "has a policy file" is not "is constrained": Cilium is
> deny-by-default *per direction*, so a namespace with only an egress `allow-dns`
> had unrestricted ingress until `default-deny` landed.

### Standard boilerplate

```yaml
# Always needed
- name: allow-dns              # UDP/TCP 53 to kube-system/kube-dns
- name: allow-intra-namespace  # if multiple pods in namespace talk to each other
- name: allow-kube-apiserver   # if pod talks to Kubernetes API
```

### Kube-apiserver access

Use **both** (covers node connections + ClusterIP):

```yaml
egress:
  - toEntities:
      - kube-apiserver
  - toServices:
      - k8sService:
          serviceName: kubernetes
          namespace: default
```

### Tailscale ingress

Services exposed via Tailscale need:
1. Ingress policy in target namespace from `tailscale` namespace
2. Entry in `kubernetes/tailscale/network-policy.yaml` `allow-backend-egress` for target namespace

```yaml
ingress:
  - fromEndpoints:
      - matchLabels:
          k8s:io.kubernetes.pod.namespace: tailscale
```

---

## Networking: Tailscale

- Tailscale operator in `tailscale` namespace
- All services via `tailnet: tail5f17e.ts.net` (no public internet)
- Ingress resources use `ingressClassName: tailscale` and `tailscale.com/proxy-class: "standard"`
- ProxyClasses: `standard` (standard nodes), `pia-exit` (PIA nodes, for exit node connector)
- Exit nodes: `vpn-home` (standard nodes) and `vpn-pia` (PIA nodes) via `Connector` CRDs
- Operator **not** configured with oauth in `operator-values.yaml` — reads pre-existing `operator-oauth` Secret automatically

---

## Cluster Access (kubeconfig for other devices)

The Kubernetes API is reachable only over the tailnet, at
`https://talos-cp-{0,1,2}.tail5f17e.ts.net:6443`.

`additionalApiServerCertSans` in `talconfig.yaml` puts those MagicDNS names in
the API server cert. Before that the cert had `certSANs: []` — only
`talos-cp-0` and the node/VIP IPs — so any client using a tailnet hostname had
to carry `tls-server-name: talos-cp-0` to pass verification. Older kubeconfigs
still have that field; it's harmless but no longer needed.

Second-device credentials are a ServiceAccount, not a Talos x509 admin cert: a
cert can't be revoked short of rotating the Kubernetes CA. See
`kubernetes/cluster-access/`, managed by `flux/apps/cluster-access.yaml` — SA
`remote-admin` in namespace `cluster-access`, bound to `cluster-admin`, with a
long-lived `kubernetes.io/service-account-token` Secret `remote-admin-token`.

These were live in the cluster but absent from the repo until they were adopted
into Flux; nothing reconciled them, and this file described a directory that did
not exist.

**Revoke from git**, since the Kustomization has `prune: true`:

- delete `clusterrolebinding.yaml` — the token survives but can do nothing
- delete `remote-admin-token-secret.yaml` — kills the token outright

**The token Secret must never declare `.data`.** The token controller populates
it after creation. Under ArgoCD this needed an `ignoreDifferences` block or
selfHeal wiped the token on every sync, silently killing the credential; the
manifest now carries `kustomize.toolkit.fluxcd.io/ssa: merge` so Flux cannot
take ownership of the field.

> `scripts/gen-remote-kubeconfig.sh` is referenced by older notes but is not in
> the repo. Build the kubeconfig by hand from the `remote-admin-token` Secret
> and one of the `talos-cp-{0,1,2}.tail5f17e.ts.net:6443` endpoints.

**Applying certSANs changes reboots the node.** Do the control plane one at a
time, waiting for `Ready` in between — three nodes means etcd tolerates exactly
one down.

---

## Terraform

- **Provider**: Proxmox (`bpg/proxmox`)
- **Tool**: OpenTofu, from `.github/workflows/tofu.yaml` on the management-network `tofu` runner (Terraform Cloud dropped Dec 2026 after the HCP Terraform breach)
- **State**: Garage S3 on TrueNAS (`tofu-state/proxmox/terraform.tfstate`), encrypted; shared read with `edjeffreys/firewall`
- **Auth**: Proxmox API tokens `tofu@pve!plan` (PRs) and `tofu@pve!apply` (master, `production` environment with Ed as reviewer)
- **Parallelism**: `TF_CLI_ARGS_apply=-parallelism=1` — prevents simultaneous VM changes
- An agent may run `tofu fmt` and `tofu init -backend=false` + `tofu validate` only; see `terraform/proxmox/README.md`
- VMs provisioned via cloud-init; no Packer templates

---

## GitHub Actions: ARC

See `kubernetes/arc-systems/README.md` for the full setup and a diagnosis runbook.

- Self-hosted runners via ARC in `arc-systems` / `arc-runners`
- Runner scale set: **`arc-runners`** — so `runs-on: arc-runners`
- Helm charts from `oci://ghcr.io/actions/actions-runner-controller-charts/`
  - Controller chart: `gha-runner-scale-set-controller`
  - Scale set chart: `gha-runner-scale-set`
- Runners are on standard (non-PIA) nodes, `minRunners: 0` / `maxRunners: 4`
- No registry credentials needed: the ARC charts on ghcr.io are public, so the `HelmRepository` has no `secretRef`. ArgoCD needed a `repo-ghcr-arc` bootstrap Secret; it retired in wave 14
- **Image builds go to the in-cluster `buildkitd`, not the runner** (`kubernetes/buildkit/`). `arc-runners` carries no PSA label so it inherits Talos' **baseline** default, and rootless buildkitd needs `seccompProfile: Unconfined`, which baseline forbids. Keeping the daemon in its own privileged namespace is what lets the namespace running workflow-defined code stay at baseline — don't fold it back into the job container. Replaced Kaniko, archived upstream June 2025

---

## Workloads

| App | Namespace | Nodes | Notes |
|-----|-----------|-------|-------|
| plex | plex | worker-0 only | QuickSync via passed-through iGPU (`gpu: intel`) |
| intel-gpu-plugin | intel-gpu | worker-0 only | Advertises `gpu.intel.com/i915` |
| radarr | arr | pia | Postgres (`radarr-main`/`radarr-log` on `arr-postgres`) |
| sonarr | arr | pia | Postgres (`sonarr-main`/`sonarr-log` on `arr-postgres`) |
| sabnzbd | arr | pia | CPU limit 3000m for par2/unpack |
| seerr | arr | pia | Postgres (`seerr` on `arr-postgres`) |
| arr-postgres | arr | pia | CNPG cluster for the arr stack |
| pia-egress | pia-egress | pia | blackbox-exporter DaemonSet probing internet through the router's PIA VPN; `PIAEgressDown` points at the tunnel itself — see `kubernetes/pia-egress/README.md` |
| mealie | mealie | standard | |
| paperless | paperless | standard | Helm chart, Tailscale ingress |
| nats | nats | standard | 3-node JetStream, mTLS (`verify_and_map`); adding a client is three changes — see `kubernetes/nats/README.md` |
| nats-mqtt | nats-mqtt | standard | 3-node leaf of `nats`, MQTT 3.1.1 on dual-stack VIP `10.0.0.211`/`::211` — TLS-only `mqtt.skaal.dev:8883` (Let's Encrypt) — the only NATS port on the LAN. HA 2027.1.0 drops MQTT 3.1.1, see the README's MQTT 5 deadline; see `kubernetes/nats-mqtt/README.md` |
| nack | nack | standard | NATS JetStream controller: streams are `Stream` resources in git, not `nats stream add`; see `kubernetes/nats/README.md` "Streams" |
| alert-relay | alert-relay | standard | Redpanda Connect: Alertmanager webhook → `ALERTS` stream, one message per alert on `alerts.<status>.<severity>.<alertname>`; Pushover unchanged |
| energy-telemetry | energy-telemetry | standard | Telegraf: Glow meter + ViCare (via HA `mqtt_statestream`) from NATS → Prometheus, `ENERGY` stream, Grafana "Home energy"; see `kubernetes/energy-telemetry/README.md` |
| heating-curve | heating-curve | standard | Go service (`images/heating-curve/`): replays HA statestream from `ENERGY`, stores hourly curve samples in `HEATING`, publishes slope/shift recommendations back to HA via MQTT discovery; see `kubernetes/heating-curve/README.md` |
| cups | cups | standard | Print server for the Selphy CP1500 on VIP `10.0.0.212:631`; iPhones find it via unicast DNS-SD, not mDNS — see `kubernetes/cups/README.md` |
| dns-sd | dns-sd | standard | CoreDNS on VIP `10.0.0.213`, authoritative for the DNS-SD records in `lan.skaal.lan`; UniFi Forward Domain entries send it only those names — see `kubernetes/dns-sd/README.md` |
| zigbee2mqtt | zigbee2mqtt | standard | Coordinator is the SLZB-06U (CC2652P, `zstack`) at `tcp://10.100.0.252:6638` on the IoT VLAN; publishes to `nats-mqtt`. The PVC holds the network key — see `kubernetes/zigbee2mqtt/README.md` |
| homeassistant | homeassistant | external | ExternalName proxy → `homeassistant.mng.skaal.lan:8123`, Traefik ingress only |

All workloads via Tailscale ingress. Traefik installed, internal only (+ homeassistant proxy via `home.skaal.dev`).

**Home Assistant config is in `homeassistant/`, not Flux.** HA runs on its own HAOS VM; `packages/` and `dashboards/` there are deployed with `homeassistant/deploy.sh` over `ssh homeassistant`, which replaces `/config/packages` and `/config/dashboards` wholesale. Never edit those on HA directly. See `homeassistant/README.md`.

---

## Key Gotchas

- **`talos/manifests/cilium.yaml` is generated; `cilium-values.yaml` is the input.** Re-render with the `helm template` command in `kubernetes/cilium/README.md` — never hand-edit the manifest. Hand-edits are how the Talos-specific settings (`MTU: 1450`, `kubeProxyReplacement`, `cgroup.hostRoot`, the reduced capability set, `k8sServiceHost`) went missing from the values file for months, leaving a documented `helm upgrade` command that would have broken the datapath had a release existed for it to act on. The values file is verified to reproduce the manifest exactly; keep it that way. `extraManifests` apply only at bootstrap, so re-rendering changes nothing live — updates reach a running cluster by applying the changed documents by hand.
- **Cilium IPv6 needs Cilium >= 1.20 on Talos 1.13, and the error message misdirects.** On Cilium 1.19 setting `enable-ipv6: "true"` made the agent fail its start hook with *"IPv6 is enabled, but the needed ip6tables tables are unavailable ... installing ip6tables and kernel modules"* and crashloop, taking that node's CNI with it. **Do not chase the modules.** Talos reports them `module not found` because they are compiled in, not loadable, and adding them to `machine.kernel.modules` only leaves `KernelModuleSpecController` failing on a loop. The real cause is [siderolabs/talos#13268](https://github.com/siderolabs/talos/discussions/13268): Talos 1.13 stripped tailscale from the `iptables` binaries, so the node falls back to native nft and Cilium before 1.20 could not do native nft. Fixed by the 1.20.1 upgrade; the constraint is worth remembering because a Cilium downgrade would silently reintroduce it.
- **`cilium_unreachable_nodes` should read 0.** Cilium health-checks every node at both of its node addresses (tcp 4240 and ICMP) and counts a node unreachable if *either* fails, so v6 matters as much as v4. Every node has a real v6 node address: SLAAC GUAs on Management and DMZ, a ULA on PIA (see the PIA gotcha below). The UniFi firewall (`edjeffreys/firewall`, private) allows the checks over both families between all three node VLANs. A non-zero reading is real: run `cilium-health status --probe --verbose` in a control-plane agent, which names the node, address and protocol. "Connection refused" on 4240 means that node's health responder is not running (check its agent log for `Failed to serve cilium-health API`); a timeout means the firewall. Before 2026-11 this read ~4.5 for months: earlier notes blamed "probes do not cross VLANs" and then IPv6 alone, and both were wrong.

- **Cilium socket LB is on in pods unless `socketLB.hostNamespaceOnly: true`, whatever `bpf-lb-sock` says.** With `kubeProxyReplacement: true`, Cilium 1.20 runs socket load-balancing regardless of the rendered `bpf-lb-sock: "false"` — check `cilium-dbg status --verbose`, "Socket LB Coverage". At `Full`, ClusterIPs are translated only at `connect()`, so a pod that *forwards* packets to a ClusterIP gets nothing: the SYN leaves the node's uplink still addressed to the ClusterIP and vanishes, while every test opened from inside the same pod works. That is exactly what a Tailscale L4 proxy (`loadBalancerClass: tailscale`, ProxyGroups included) does — it DNATs tailnet traffic to the ClusterIP — and it is why `nats.tail5f17e.ts.net` timed out until `hostNamespaceOnly` (coverage `Hostns-only`) landed. Do not turn it back off without a replacement for every Tailscale L4 Service.
- **Cilium MTU**: `1450` in `cilium-config`. Don't remove — `tailscale0` at MTU 1280 would be auto-detected, breaking large downloads.
- **There is no AAAA block, whatever `coredns-custom` says.** That ConfigMap (an AAAA `template` and a `skaal.lan` forward, applied by hand, in no manifest) is not mounted by CoreDNS, so pods get real AAAA answers and the arr stack has been resolving v6 all along. Its v6 cannot leak: PIA nodes have no v6 default route, so egress to the internet dies locally with `ENETUNREACH`; `deny-ipv6-egress` in `kubernetes/arr/network-policy.yaml` drops it at the pod; and the firewall blocks PIA → External IPv6. arr logs show no v6 stalls (checked 2026-11). Keep `deny-ipv6-egress` regardless: it is what holds if v6 is ever restored on the PIA VLAN. `skaal.lan` names resolve through the nodes' resolver, not that forward.
- **The PIA VLAN has no IPv6 route out, deliberately; it carries only a ULA.** Pod CIDRs are cluster-wide (kube-controller-manager carves every node's `/64` out of `clusterPodNets` whatever its VLAN), so pods on PIA workers hold a routable **GUA**. With no `::/0` on those nodes that traffic dies locally with `ENETUNREACH`, fast and structurally, instead of leaving the WAN around the VPN. The VLAN has `fd06:41f2:a8da:200::/64` (gateway `::1`, set in `edjeffreys/firewall`) with **router advertisements off**; each PIA node has a static `::10`/`::11` and a route for the site prefix `2a0e:cb01:ca::/48` only (`talconfig.yaml`). That exists because Cilium runs IPv6 and needs a v6 node address: without one it derives an address from the pod range, its health responder fails to bind it, and nothing listens on 4240. **Never add a default route or turn RA on there:** an earlier ULA-*plus-default-route* setup looked safe and was not, because a ULA source cannot reach a global destination but the pods' GUA sources would have sailed straight through. Because the prefix is a ULA with no route out, it is in `kubelet.nodeIP.validSubnets`, so the PIA nodes register it. `kubernetes/arr/network-policy.yaml` carries a `deny-ipv6-egress` CNP as the second line, and the firewall blocks PIA → External IPv6 as the third. Cilium denies beat allows, so the CNP holds regardless of the `toEntities: world` grants next to it, and its excepts keep in-cluster v6 working. Keep all three.
- **Tailscale proxy pods pin `--port=41641`**: `kubernetes/tailscale/proxy-class.yaml` injects `TS_TAILSCALED_EXTRA_ARGS` into both ProxyClasses, and `allow-tailscale-ingress` scopes `world` to that port. Without the pin tailscaled binds an ephemeral port, no policy or firewall rule can match it, and the direct path never forms — the same trap `talconfig.yaml` documents for the node-level daemon.
- **CoreDNS spread**: `kubernetes/kube-system/coredns.yaml` patches CoreDNS with topology spread + anti-affinity (excludes PIA nodes). Managed by the `kube-system` Flux Kustomization. It is a *partial* Deployment, so it carries `kustomize.toolkit.fluxcd.io/ssa: merge` plus a selector and an empty `containers: []` — without those Flux treats it as the full desired state and the Kustomization goes NotReady. `prune: false` on the Kustomization stops a removal deleting cluster DNS.
- **ARC CRDs**: `ServerSideApply=true` in `arc-systems` syncOptions — CRDs too large for client-side apply.
- **ARC `Outdated` is a terminal phase, and a stale runner image causes it.** GitHub deprecates old runner versions; an ephemeral runner can't self-update, so it exits 7, ARC marks it `Outdated`, and that propagates EphemeralRunner → EphemeralRunnerSet → AutoscalingRunnerSet. Every rebuild path in the controller is gated behind `!outdated` and nothing ever clears the phase, so the scale set deregisters itself from GitHub, re-registers, fails again — churning scale set IDs while jobs queue. Looks like a network or credentials fault; it is neither. Fix is **both** bumping `image:` in `runner-scale-set-values.yaml` *and* deleting the AutoscalingRunnerSet so Flux recreates it with an empty status.
- **Renovate can't see images in `*-values.yaml`**: the `kubernetes` manager only reads manifest-shaped files, and Helm values have no `apiVersion`/`kind`. That is how the ARC runner image went five releases stale unnoticed. `runner-scale-set-values.yaml` is the only values file in the repo with an image pin, and a `regexManager` now covers it — but check this before assuming Renovate is watching any new values file.
- **Who may trigger a workflow is a repo setting, and it is load-bearing.** The runners are self-hosted and the repo is public — the combination GitHub advises against. `validate-manifests.yaml` runs on `pull_request` and executes `scripts/check-flux-refs.py` *from the PR branch*, so anyone able to start a run gets code execution on a pod with `world` egress, kube-apiserver access and create-on-pods. Two settings stop that, neither visible from the code: **Settings → Actions → Policies → Restrict actors** (allowlist: `edjeffreys`, Renovate, dependabot — deny-by-default, and the one doing the real work) and **Settings → Actions → General → require approval for all outside collaborators** (kept as a backstop, because the Policies page is still Preview). Any new automation that opens PRs must be added to the allowlist or its runs are silently refused. If fork runs are ever wanted, add a second credential-free scale set rather than loosening either.
- **A Kubernetes-injected env var is not a GitHub secret, and fork PRs would get it.** GitHub withholds Actions secrets from fork pull requests, but anything the runner pod spec injects — `env`, `envFrom` — is put there by Kubernetes and is present for every job regardless. `arc-runners` carried a Terraform Cloud token, a Tailscale API key and the Packer Proxmox credentials this way, all vestigial after the `packer-*`/`replace-*-node` workflows were deleted. When a workflow is retired, check what its credentials were riding on: a GitHub secret decays harmlessly, a values-file injection does not.
- **An ARC step cut off mid-run can report success.** A `build-cups` run stopped partway through compiling CUPS, nothing was pushed, and the step and job both went green — so a stale `:latest` looked deployed. `set -e` cannot catch it: the script never got to fail. Both image builds now `touch` a marker as their last line and check for it in a separate step; anything that pushes artifacts should do the same.
- **ARC runner label is the Helm release name** — today `arc-runners`, pinned explicitly as `releaseName` on the HelmRelease in `flux/apps/arc-runners.yaml` for exactly this reason. Change it and every `runs-on:` in `.github/workflows/` is silently invalidated: jobs queue forever against a label nothing offers, with no error anywhere. Under ArgoCD the name came implicitly from the Application name, so a file rename was enough to break it.
- **ARC's `githubConfigSecret` resolves in the AutoscalingRunnerSet's own namespace**, not the controller's — hence the same `OnePasswordItem` declared in both `arc-systems` and `arc-runners`.
- **ARC needs all three GitHub App fields**: `github_app_id`, `github_app_installation_id`, `github_app_private_key`. `hasGitHubAppAuth()` is all-or-nothing and `FromSecret` doesn't error on an absent key, so omitting *one* reports `no credentials provided ...` as though the Secret were empty. The scale set then sits at `status.phase: Pending` with no `runner-scale-set-id` annotation, no listener pod is created, jobs queue with no explanation in the GitHub UI — **and the Flux HelmRelease still reports Ready**, because that only means the chart installed, not that the scale set registered. Check `runner-scale-set-id` first; empty means it never registered.
- **The 1Password operator does not reliably re-poll**: after editing an item, `kubectl -n onepassword-operator rollout restart deploy/onepassword-connect-operator`. Then restart the consuming controller too — ARC's reconcile backoff reaches ~16 minutes, so a fixed Secret can appear not to work for a quarter of an hour.
- **CNPG CRDs**: same — `ServerSideApply=true` in the `cnpg` app's syncOptions.
- **CNPG webhooks**: the chart installs mutating + validating webhooks with `failurePolicy: Fail`. `cnpg-system` needs a `CiliumNetworkPolicy` allowing ingress from `kube-apiserver`/`remote-node` on **9443**, or every apply of a CNPG resource is rejected with an opaque webhook timeout — including Flux's. First thing to check if the `cnpg` HelmRelease stops going Ready.
- **CNPG role secrets**: `spec.managed.roles` requires a `kubernetes.io/basic-auth` Secret, which `OnePasswordItem` cannot produce. Prefer one Cluster per namespace and reuse the auto-generated `<cluster>-app` Secret.
- **New CNPG namespace ⇒ update `kubernetes/cnpg/network-policy.yaml`**: `allow-instance-egress` lists the namespaces the operator may reach its instances in. Omit one and it fails *quietly* — Postgres serves queries normally, but the Cluster hangs at `Instance Status Extraction Error: HTTP communication issue` and never builds its replica.
- **CNPG single-instance blocks node drains**: CNPG gives every Cluster a PDB, and for `instances: 1` that PDB deliberately prevents draining the node the instance is on — there is nowhere to switch over to, so a Talos upgrade drain hangs indefinitely rather than failing. Use `instances: 2` with `podAntiAffinityType: required`, or set `enablePDB: false` and accept the outage. Applies to any new Cluster, not just `arr-postgres`.
- **Talos drains on upgrade but ignores PodDisruptionBudgets** ([siderolabs/talos#9882](https://github.com/siderolabs/talos/issues/9882)), so a PDB is not what keeps a node upgrade safe here. Nothing stops the next node going down while a Longhorn volume is still rebuilding from the last one — rebuilds run to ~90s. `scripts/upgrade-workers.sh` gates on live Longhorn and CNPG health between nodes rather than sleeping a fixed interval, which is the only thing enforcing the interval. Control planes are deliberately not in that script: different schematic, and they need an `etcd members`/`etcd alarm list` check between each.
- **Longhorn's `nodeDrainPolicy` is `always-allow`, deliberately.** The default, `block-if-contains-last-replica`, only ever blocks on the volumes created with `numberOfReplicas: 1` — the four CNPG databases and the Prometheus TSDB — where the data is either replicated at the Postgres layer or rebuildable, so the protection is redundant. It also fails opaquely: the symptom is a drain timeout (`client rate limiter Wait returned an error ... context deadline`) rather than a stated refusal, and it aborts the Talos upgrade leaving the node cordoned. Two-replica volumes only trip it when a replica is already unhealthy, which `scripts/upgrade-workers.sh` gates on between nodes. Do not "fix" this back to the default: it was changed because every node upgrade otherwise required hand-toggling the setting mid-flight.
- **arr migration to Postgres**: scale the Deployment to 0 **in git** — `kubectl scale` is reverted by `selfHeal` mid-migration. See `scripts/cnpg-migration/README.md`.
- **Seerr's `migrations` table is dialect-specific**: SQLite and Postgres have separate migration sets, so it must NOT be copied during a migration or Seerr crashloops replaying `InitialMigration...` over an existing schema. The arr apps' `VersionInfo` is dialect-neutral and *should* be copied. Handled by `EXCLUDE_TABLES` in `migrate.sh`.
- **Tailscale StatefulSets**: created by the Tailscale operator, not from git. ArgoCD needed `resourceExclusions` to stop diffing them; Flux never sees them, since they are not in any Kustomization inventory.
- **Tailscale ProxyClass**: all ingresses use `tailscale.com/proxy-class: "standard"` (not `"default"` — renamed).
- **iGPU passthrough is exclusive**: the MS-01's single Alder Lake iGPU (`8086:46a6`, `0000:00:02.0`) is passed to `talos-worker-0` alone, so `gpu: intel` labels exactly one node and plex is pinned to it. Sharing it more widely means SR-IOV (out-of-tree DKMS on the Proxmox host, breaks on kernel bumps) — don't. The host must keep `i915` blacklisted and `softdep i915 pre: vfio-pci`, or the VM won't start.
- **GPU devices are fully allocated**: the plugin advertises `gpu.intel.com/i915: 2` (`sharedDevNum`), and plex + conform's encode Jobs hold one each. Anything else requesting the resource — emby, a second conform worker — sits `Pending` until `sharedDevNum` is raised in `kubernetes/intel-gpu/daemonset.yaml`. It's an accounting limit, not a hardware one.
- **Tailnet Lock signs devices, not services**: swapping a Tailscale Ingress for an exposed Service (or vice versa) destroys one tailnet device and creates another, and the new one is **locked out** until signed — no connectivity, and nothing in the app logs explains it. Check `tailscale lock status` inside the `ts-<name>-0` pod in `tailscale`, then run the printed `tailscale lock sign ...` on a node holding a trusted signing key. Also: the old hostname served HTTPS, so browsers may hold HSTS for it and silently upgrade `http://` back to `https://`.
- **Talos extensions need `upgrade`, not `apply-config`**: adding `siderolabs/i915` to `talconfig.yaml` changes the *installer image*. Existing nodes only pick it up via `talosctl upgrade --image factory.talos.dev/metal-installer/<id>:<ver>`. The schematic hash covers list **order**, so read it from `talhelper genurl installer` rather than recomputing — and keep `talos_worker_schematic_id` in `terraform/proxmox/talos.tf` in step, or a rebuilt node comes back without extensions.
- **PIA node taint**: `node-type=pia:NoExecute` only — `NoExecute` prevents scheduling; `NoSchedule` redundant, don't add.
- **PSA privileged namespaces**: `tailscale`, `monitoring`, `loki`, `longhorn-system` need `pod-security.kubernetes.io/enforce: privileged` — enforced via namespace manifests in git.
- **Bootstrap order**: 1Password operator healthy before `OnePasswordItem` creates secrets. cert-manager healthy before issuers work.
