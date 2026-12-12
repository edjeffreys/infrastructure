# nats

3-node NATS cluster with JetStream, mTLS on every port. Message bus for the
homelab: MQTT devices and Home Assistant via the `nats-mqtt` leaf,
Alertmanager via `alert-relay`, and energy readings out to Prometheus via
`energy-telemetry`.

| Port | Listener | TLS |
|---|---|---|
| 4222 | clients | `verify_and_map` — the client cert *is* the identity |
| 6222 | cluster routes | `verify` against `homelab-ca` |
| 7422 | leafnodes | `verify_and_map`; only `nats-mqtt` may connect (policy) |
| 8222 | monitoring | plain HTTP, pod-local only (probes, exporter) |
| 7777 | prometheus-nats-exporter | scraped via PodMonitor |

Certificates come from the `homelab-ca` ClusterIssuer and the root from the
`homelab-ca` ConfigMap trust-manager puts in every namespace — see
`kubernetes/homelab-ca/README.md`. The config-reloader sidecar picks up
renewed server certs without a restart.

## Adding a client

Three changes, all required. Miss the policy and the connection times out
with nothing in the server log; miss the user and the server logs
`authorization violation`.

1. A `Certificate` in the client's namespace, `commonName` only and **no
   SANs** — `verify_and_map` matches email SANs, then DNS SANs, before the
   subject, so a SAN would become the identity instead:

   ```yaml
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata:
     name: my-app-nats
     namespace: my-app
   spec:
     secretName: my-app-nats
     duration: 2160h
     renewBefore: 720h
     issuerRef:
       kind: ClusterIssuer
       name: homelab-ca
     commonName: my-app.my-app
     usages: [client auth]
   ```

2. A user under `config.merge.accounts.APP.users` in `nats-values.yaml`,
   `user: "CN=my-app.my-app"`, with `permissions` scoped to its subjects.
3. The namespace in `allow-client-ingress` here, plus an egress policy in the
   client's namespace to `nats` on 4222.

The client verifies the server against the `homelab-ca` ConfigMap and connects
to `tls://nats.nats.svc:4222`. Most client libraries load their cert once, at
connect time, so give the Deployment a Reloader annotation or it fails when
cert-manager renews.

**Widening an existing client's `subscribe` races its own rollout.** If the
same push changes the client too (a new Telegraf subject, say), its pod can
restart before the config reloader applies the new permission. The server logs
`Subscription Violation` once, the client does not retry, and the subject stays
silently unsubscribed. After both have rolled out, check the server log and
delete the client's pod if the violation is there. Seen with energy-telemetry's
`truenas.backup` in Dec 2026.

## Streams

Streams are declared as NACK `Stream` resources (`jetstream.nats.io/v1beta2`)
next to the app that publishes to them — `kubernetes/alert-relay/stream.yaml`
is the example. nats-server's config cannot declare streams; NACK
(`kubernetes/nack/`) creates them over the API as `CN=nack.nack` in `APP`, and
puts them back if they drift. A directory holding a `Stream` needs
`dependsOn: nack` on its Kustomization, or the CRD may not exist yet.

Set `preventDelete: true` on anything worth keeping: without it, deleting the
resource from git deletes the stream and its messages.

## Operating

nats-box carries two contexts — `default` (account `APP`) and `sys` (system
account):

```bash
kubectl -n nats exec -it deploy/nats-box -- nats --context sys server report jetstream
```

```bash
kubectl -n nats exec -it deploy/nats-box -- nats stream ls
```

Health, including whether every stream has caught up:

```bash
kubectl -n nats exec nats-0 -c nats -- wget -qO- http://localhost:8222/healthz
```

`scripts/upgrade-workers.sh` gates on that for all six NATS pods — these three
and `nats-mqtt`'s — between nodes.
Talos ignores PodDisruptionBudgets on drain, so it is the only thing stopping
a second node going down while JetStream is still re-syncing from the first —
which, at R3, loses quorum.

## From your Mac, over Tailscale

The client port is on the tailnet as `nats.tail5f17e.ts.net:4222` — an L4
passthrough Service (`tailscale-ingress.yaml`), so mTLS is still end to end and
a device without a mapped cert gets `certificate required`. It is the only way
onto the hub from outside the cluster; the hub is never on a LAN VIP.

Two personal identities: `CN=ed.nats` (account `APP`) and `CN=ed-sys.nats`
(system account). They are 90-day certs that cert-manager rotates at 60 days,
key included, so the Mac's copies in `~/.config/nats/homelab/` are kept current
by `scripts/refresh-nats-mac-certs.sh`. Install it once:

```bash
scripts/refresh-nats-mac-certs.sh install
```

That adds the launchd agent `dev.skaal.nats-certs`, which runs at login and
daily at 09:15, pulls via your kubeconfig, and only replaces a pair once the
cert and key match and the cert is unexpired — off the tailnet it just fails and
leaves the old pair. Log: `~/.config/nats/homelab/refresh.log`. It runs the
script from this checkout, so re-run `install` if the repo moves. Run the script
without arguments to pull immediately.

Short certs are deliberate: expiry bounds a stolen laptop key, while revocation
is removing the user line from `nats-values.yaml`.

```bash
nats context save homelab --server tls://nats.tail5f17e.ts.net:4222 \
  --tlsca ~/.config/nats/homelab/ca.crt \
  --tlscert ~/.config/nats/homelab/ed-nats.crt --tlskey ~/.config/nats/homelab/ed-nats.key --select
nats context save homelab-sys --server tls://nats.tail5f17e.ts.net:4222 \
  --tlsca ~/.config/nats/homelab/ca.crt \
  --tlscert ~/.config/nats/homelab/ed-sys-nats.crt --tlskey ~/.config/nats/homelab/ed-sys-nats.key
```

Then `nats sub 'shellies.>'`, or `nats --context homelab-sys server report jetstream`.

The tailnet device `nats` is subject to Tailnet Lock: on first deploy it has no
connectivity until signed (`tailscale lock status` in the `ts-nats-tailscale-…`
pod in `tailscale`, then the printed `tailscale lock sign …` on a trusted node).

## Gotchas

- **Route TLS trusts the CA, not a specific cert.** Any `homelab-ca` cert with
  `client auth` would be accepted on 6222 as a route. `allow-cluster-routes` is
  the control: only NATS server pods reach that port. Do not loosen it.
- **JetStream storage is `proxmox-local`.** One copy per volume, and JetStream
  replicates at R3 across the three. A replacement pod with an empty PVC re-syncs
  its streams from the other two; wait for full `/healthz` before the next one.
