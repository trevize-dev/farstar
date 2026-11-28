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
  farstar keygen            # signing key and verify key
  openssl rand -base64 32   # encryption key
  ```

  The relay and egress pods run apart from the control plane, so the verify
  key must be given: it cannot be derived as it is in a single process.

## Install

Create the Secret yourself, so the keys stay out of Helm values:

```sh
kubectl create namespace farstar
kubectl -n farstar create secret generic farstar-keys \
  --from-literal=signing-key='<signing key>' \
  --from-literal=verify-key='<verify key>' \
  --from-literal=encryption-key='<encryption key>' \
  --from-literal=database-url='postgres://user:password@host:5432/farstar'
```

Add `--from-literal=clickhouse-url=...` to use ClickHouse for usage data.

Write a values file:

```yaml
image:
  repository: registry.example.com/farstar
  tag: "0.1.0"

secrets:
  existingSecret: farstar-keys

config:
  previewDomain: preview.example.com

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
  egress:
    enabled: true
    host: egress.example.com
    tlsSecretName: farstar-egress-tls
```

Then:

```sh
helm install farstar ./farstar -n farstar -f my-values.yaml
```

Without `existingSecret`, set `secrets.signingKey`, `secrets.verifyKey`,
`secrets.encryptionKey` and `secrets.databaseUrl`, and the chart creates the
Secret. Each pod only receives the keys its mode reads; the relay gets the
verify key and nothing else.

`config.relayPublicUrl` defaults to `https://<ingress.relay.host>`, and
`config.egressPublicUrl` to `https://<ingress.egress.host>`. Set them yourself
when you expose those services another way.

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

**Node drains.** The relay has a PodDisruptionBudget, `maxUnavailable: 1` by
default. With one replica that still lets a drain evict it; set
`relay.podDisruptionBudget.maxUnavailable: 0` to block drains until you move
the relay yourself.

Wildcard preview hosts need a wildcard certificate, which ACME issuers only
give through a DNS-01 challenge.

## The egress proxy

Sandboxes reach the egress proxy from outside the cluster. Either enable
`ingress.egress`, or set `egress.service.type: LoadBalancer` and point
`config.egressPublicUrl` at it.

## Running a mode elsewhere

Set `control.enabled`, `relay.enabled` or `egress.enabled` to `false` to
leave a mode out, for example to run relays in another cluster. Give that
cluster the verify key only.

## Checking the chart

```sh
helm lint ./farstar -f farstar/ci/test-values.yaml
helm template farstar ./farstar -f farstar/ci/test-values.yaml
```

Every setting is described in [farstar/values.yaml](farstar/values.yaml).
