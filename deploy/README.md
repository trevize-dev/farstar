# Self-hosting Farstar

Farstar is one server binary, `farstar`, that runs three modes: the control
plane, the relay and the egress secret proxy. You need Postgres and a way to
serve the relay over HTTPS. Every setting is an environment variable, listed
in [docs/configuration.md](../docs/configuration.md).

| Option | Use it for | Where |
|---|---|---|
| Docker Compose | One machine. Postgres and a single `farstar` container that runs all three modes. | [compose/](compose/README.md) |
| Helm | Kubernetes. The three modes run as separate Deployments that scale on their own; you bring Postgres. | [helm/](helm/README.md) |

Both run the image built from the [Dockerfile](../Dockerfile) at the
repository root:

```sh
docker build -t farstar:local .
```

The image holds the `farstar` server and, in
`/usr/local/share/farstar/agents/`, the `farstar-agent` builds for
linux/amd64 and linux/arm64 that the control plane uploads into sandboxes. It
runs as the non-root user `65532` and listens on 8080 (control), 8081 (relay)
and 8082 (egress).

## What every install needs

- **Keys.** A signing key pair from `farstar keygen` and a base64 32-byte
  encryption key. Back up the encryption key: stored provider credentials and
  secrets cannot be read without it.
- **A public HTTPS URL for the relay** that both sandboxes and clients can
  reach, with WebSocket upgrades passing and no short connection timeout.
- **A public URL for the egress proxy** that sandboxes can reach.
- **For preview URLs:** a wildcard DNS record and certificate for
  `*.<FARSTAR_PREVIEW_DOMAIN>`, both leading to the relay.

Sandboxes only make outbound connections. Nothing connects in to them.
