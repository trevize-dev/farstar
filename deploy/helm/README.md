# Farstar on Kubernetes

The chart in [farstar/](farstar/) runs the control plane, the relay and the
egress proxy as three Deployments. Each can be turned off, scaled and given
resources on its own. Postgres is not included.

## Before you start

- A Postgres database and its connection URL.
- The Farstar image in a registry the cluster can pull from. Build it from
  the repository root: `docker build -t <registry>/farstar:<tag> .`
- An ingress controller, with DNS records for the control host, the relay
  host and, for previews, `*.<preview domain>`.
- Keys:

  ```sh
  farstar keygen            # signing key, verify key and FARSTAR_ENCRYPTION_KEYS
  openssl rand -base64 32   # relay peer key
  ```

  The relay and egress pods run apart from the control plane, so the verify
  key must be given: it cannot be derived as it is in a single process.

## Install

Create the Secrets yourself, so the keys stay out of Helm values. One Secret
per mode keeps each pod from reading keys it does not use:

```sh
kubectl create namespace farstar
kubectl -n farstar create secret generic farstar-control-keys \
  --from-literal=signing-key='<signing key>' \
  --from-literal=encryption-keys='<FARSTAR_ENCRYPTION_KEYS>' \
  --from-literal=database-url='postgres://user:password@host:5432/farstar'
kubectl -n farstar create secret generic farstar-relay-keys \
  --from-literal=verify-key='<verify key>' \
  --from-literal=relay-peer-key='<relay peer key>'
kubectl -n farstar create secret generic farstar-egress-keys \
  --from-literal=verify-key='<verify key>' \
  --from-literal=encryption-keys='<FARSTAR_ENCRYPTION_KEYS>' \
  --from-literal=database-url='postgres://user:password@host:5432/farstar'
```

An install from before the keyring keeps working with `encryption-key` (the
single `FARSTAR_ENCRYPTION_KEY`) instead of, or next to, `encryption-keys`.
One shared Secret with every key still works:
name it in `secrets.existingSecret` instead.

Write a values file:

```yaml
image:
  repository: registry.example.com/farstar
  tag: "0.1.0"

secrets:
  existingSecrets:
    control: farstar-control-keys
    relay: farstar-relay-keys
    egress: farstar-egress-keys

config:
  previewDomain: preview.example.com
  egressPublicUrl: https://egress.example.com

egress:
  service:
    type: LoadBalancer

ingress:
  enabled: true
  className: nginx
  control:
    host: api.example.com
    tlsSecretName: farstar-control-tls
  relay:
    host: relay.example.com
    tlsSecretName: farstar-relay-tls
    previewTlsSecretName: farstar-preview-tls   # wildcard certificate
    annotations:
      nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"
      nginx.ingress.kubernetes.io/proxy-send-timeout: "3600"
```

Then:

```sh
helm install farstar ./farstar -n farstar -f my-values.yaml
```

Without existing Secrets, set `secrets.signingKey`, `secrets.verifyKey`,
`secrets.encryptionKeys` (or the legacy `secrets.encryptionKey`),
`secrets.relayPeerKey` and `secrets.databaseUrl`, and the chart creates one
Secret per mode holding only the keys that mode reads; the relay gets the
verify key and the peer key and nothing else. Each mode's pods restart only
when their own Secret changes, so rotating the database URL does not drop the
relay's tunnels. Each mode also runs under its own ServiceAccount, with no
token mounted.

Upgrading from a chart version with one shared Secret replaces it with the
three per-mode Secrets, and every pod restarts once.

`config.relayPublicUrl` defaults to `https://<ingress.relay.host>`. Set
`config.egressPublicUrl` to where sandboxes reach the egress proxy.

Optional server settings: `config.machineProviders`
(`FARSTAR_MACHINE_PROVIDERS`; leave it empty on a cluster, see
[docs/configuration.md](../../docs/configuration.md)) and
`config.secretStoreAllowPrivate` (`FARSTAR_SECRET_STORE_ALLOW_PRIVATE`, for a
Vault on the cluster's private network).

## The relay and WebSockets

Sandbox agents keep one long-lived WebSocket tunnel open to the relay. Three
things cut such tunnels, and each has a setting.

**Ingress timeouts.** Most controllers close a proxied connection after about
a minute without traffic. Raise it on the relay Ingress through
`ingress.relay.annotations`:

| Controller | Setting |
|---|---|
| ingress-nginx | `nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"` and `nginx.ingress.kubernetes.io/proxy-send-timeout: "3600"`. WebSocket upgrades need no annotation. |
| AWS Load Balancer Controller | `alb.ingress.kubernetes.io/load-balancer-attributes: idle_timeout.timeout_seconds=3600` |
| GKE Ingress | A `BackendConfig` with `timeoutSec: 3600`, attached to the relay Service through `relay.service.annotations` (`cloud.google.com/backend-config`) |
| Others | Raise the read, write and idle timeouts for the relay host, and check that HTTP/1.1 upgrades are passed on |

A cloud load balancer in front of the ingress controller has its own idle
timeout. Raise that too.

**Pod shutdown.** `relay.terminationGracePeriodSeconds` (default 600) is how
long a stopping relay pod may keep serving open tunnels before it is killed.
`relay.preStopSleepSeconds` (default 15) delays shutdown so the load balancer
stops sending new connections first. Relay rollouts start the new pod before
stopping the old one.

**Replicas and rollouts.** A request can reach a relay pod other than the one
holding the sandbox's tunnel, including during a rolling update, when the old
and the new pod run side by side. The chart creates a headless Service,
`<release>-farstar-relay-peers`, that lists every relay pod, and sets it as
`FARSTAR_RELAY_PEER_DNS`, so relays forward such requests to each other. They
sign what they forward with `FARSTAR_RELAY_PEER_KEY` and talk plain HTTP
inside the cluster. Keep `relay.peers.enabled` on, also with one replica.

**Node drains.** Every mode has a PodDisruptionBudget, `maxUnavailable: 1` by
default. With one replica that still lets a drain evict it; set
`relay.podDisruptionBudget.maxUnavailable: 0` to block drains until you move
the relay yourself.

Wildcard preview hosts need a wildcard certificate, which ACME issuers only
give through a DNS-01 challenge.

## The egress proxy

Sandboxes reach the egress proxy from outside the cluster. It is a forward
proxy (HTTP `CONNECT`), which an HTTP Ingress answers itself instead of
passing on, so the chart has no Ingress for it. Set
`egress.service.type: LoadBalancer` (a plain TCP load balancer, or one that
terminates TLS and passes the bytes on), or route TCP to the egress Service
with a Gateway API `TCPRoute`, and point `config.egressPublicUrl` at that
address. Values that still set `ingress.egress.enabled` fail the install with
this explanation.

## Network policies

`networkPolicy.enabled: true` adds one NetworkPolicy per mode. Each mode then
accepts connections only on its own port, from the sources in
`networkPolicy.<mode>.from` (anyone when empty, as a port behind a public
load balancer needs). The relay may connect only to DNS and to the other
relay pods. Control and egress may connect anywhere unless
`networkPolicy.<mode>.egressTo` lists rules: they need the database, the
sandbox providers' APIs and, for egress, the hosts sandboxes reach.

## Resource limits

`/tmp` is the only writable path in a pod, an `emptyDir` limited to
`tmpVolume.sizeLimit` (256 MiB by default). A pod that fills it is evicted
instead of filling the node's disk.

## Running a mode elsewhere

Set `control.enabled`, `relay.enabled` or `egress.enabled` to `false` to
leave a mode out, for example to run relays in another cluster. Give that
cluster the verify key and the relay peer key only.

## Checking the chart

```sh
helm lint ./farstar -f farstar/ci/test-values.yaml
helm template farstar ./farstar -f farstar/ci/test-values.yaml
```

Every setting is described in [farstar/values.yaml](farstar/values.yaml).
