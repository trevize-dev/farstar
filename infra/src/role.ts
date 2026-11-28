/**
 * Everything one server role needs on Fly, in one place: an App, anycast
 * addresses, certificates and DNS for its hostnames, its secrets, the
 * image, and one group of Machines per region.
 *
 * `control.ts`, `relay.ts` and `egress.ts` each describe one role and call
 * `deployRole`. This file holds only what the three have in common.
 */
import * as Cloudflare from '@alchemy.run/cloudflare'
import * as Fly from '@alchemy.run/fly'
import type { Input } from 'alchemy/Input'
import * as Output from 'alchemy/Output'
import type * as Duration from 'effect/Duration'
import * as Effect from 'effect/Effect'
import type * as Redacted from 'effect/Redacted'

import type { RoleSizing } from './config.ts'
import { serverImage } from './image.ts'

/** A hostname the role answers on. */
export interface RoleHostname {
  /** Logical-id fragment, unique within the role (`"Api"`, `"Preview"`). */
  readonly id: string
  /** The hostname. A leading `*.` makes it a wildcard. */
  readonly name: string
  /** Zone of this hostname, when it is not the role's. */
  readonly zoneId?: Input<string>
}

export interface RoleSpec {
  /** Logical-id prefix of every resource of the role (`"Control"`). */
  readonly id: string
  /** Value of `FARSTAR_MODES` (docs/configuration.md). */
  readonly mode: 'control' | 'relay' | 'egress'
  /** Port the role listens on inside the Machine. */
  readonly port: number
  /**
   * How Fly's proxy hands connections to the role.
   *
   * - `"http"`: Fly terminates TLS and speaks HTTP to the Machine. Port 80
   *   redirects to HTTPS. WebSocket upgrades pass.
   * - `"tcp"`: Fly terminates TLS on 443 and passes the bytes through as
   *   plain TCP, without parsing them as HTTP. Needed for a forward proxy,
   *   whose `CONNECT` requests an HTTP ingress would reject. Port 80 is not
   *   published.
   */
  readonly ingress: 'http' | 'tcp'
  /**
   * Environment variable to set to the App's private DNS name,
   * `<app>.internal`, which resolves to every Machine of the App on Fly's
   * private network. Set only when the role runs more than one Machine.
   */
  readonly peerDnsEnv?: string
  /**
   * Secret the replicas share, stored only when `peerDnsEnv` is set (more
   * than one Machine), so a single-Machine stage never needs its value.
   */
  readonly peerKey?: {
    readonly env: string
    readonly value: Input<Redacted.Redacted<string> | string>
  }
  readonly hostnames: readonly [RoleHostname, ...RoleHostname[]]
  readonly sizing: RoleSizing
  /** Cloudflare zone the hostnames are published in. */
  readonly zoneId: Input<string>
  /** Plain environment variables. Never put a secret here. */
  readonly env: Readonly<Record<string, string>>
  /**
   * Secrets, by the environment variable the server reads. Stored in the
   * App's secret vault and injected by Fly; they never appear in the
   * Machine config.
   */
  readonly secrets: Readonly<
    Record<string, Input<Redacted.Redacted<string> | string>>
  >
  readonly rollout: {
    /** How long a restarted Machine may take to pass its health check. */
    readonly healthTimeout: Duration.Input
    /**
     * How long a Machine gets between SIGTERM and SIGKILL to drain. Fly
     * allows at most 300 seconds.
     */
    readonly shutdownTimeout: Duration.Input
  }
}

/**
 * Time between SIGTERM and SIGKILL for roles without long-lived
 * connections. The server drains in-flight requests for up to 20 seconds
 * (docs/configuration.md); this leaves it room to finish.
 */
export const DRAIN_TIMEOUT: Duration.Input = '30 seconds'

const capitalize = (value: string): string =>
  value.length === 0
    ? value
    : `${value.charAt(0).toUpperCase()}${value.slice(1)}`

/** `FARSTAR_DATABASE_URL` → `DatabaseUrl`, for a readable logical id. */
const secretId = (envVar: string): string =>
  envVar
    .replace(/^FARSTAR_/, '')
    .toLowerCase()
    .split('_')
    .map(capitalize)
    .join('')

const isWildcard = (hostname: string): boolean => hostname.startsWith('*.')

/**
 * Certificate and DNS records for one hostname of an App.
 *
 * Fly issues and renews the certificate (Let's Encrypt). The hostname
 * points at the App's anycast addresses with DNS-only records: Fly's proxy
 * terminates TLS, and long-lived WebSocket tunnels should not pass through
 * a second proxy. https://alchemy.run/fly/networking#use-your-own-hostname
 */
const publishHostname = Effect.fn(function* (args: {
  readonly id: string
  readonly hostname: string
  readonly app: Fly.App
  readonly zoneId: Input<string>
  readonly ipv4: Fly.IpAssignment
  readonly ipv6: Fly.IpAssignment
}) {
  const { id, hostname, app, zoneId } = args

  const certificate = yield* Fly.Certificate(`${id}Certificate`, {
    app,
    hostname,
    kind: 'acme',
  })

  yield* Cloudflare.DNS.Record(`${id}A`, {
    zoneId,
    name: hostname,
    type: 'A',
    content: args.ipv4.ip,
    proxied: false,
    ttl: 300,
  })

  yield* Cloudflare.DNS.Record(`${id}Aaaa`, {
    zoneId,
    name: hostname,
    type: 'AAAA',
    content: args.ipv6.ip,
    proxied: false,
    ttl: 300,
  })

  if (isWildcard(hostname)) {
    // A wildcard certificate can only be validated over DNS-01: Fly asks
    // for a CNAME at `_acme-challenge.<domain>` pointing at a name it
    // controls, and lists it in the Certificate's `dnsRequirements`.
    // The record must stay in place for renewals.
    // https://alchemy.run/fly/networking#use-your-own-hostname
    const challenge = certificate.dnsRequirements.pipe(
      Output.mapEffect((requirements) => {
        const target = requirements?.acmeChallenge?.target
        return target === undefined || target.length === 0
          ? // Failing here stops the deploy before the existing record is
            // touched, which keeps renewals working.
            Effect.die(
              new Error(
                `Fly returned no ACME DNS-01 challenge for ${hostname}; ` +
                  'the wildcard certificate cannot be validated.',
              ),
            )
          : Effect.succeed(target)
      }),
    )

    yield* Cloudflare.DNS.Record(`${id}AcmeChallenge`, {
      zoneId,
      name: `_acme-challenge.${hostname.slice(2)}`,
      type: 'CNAME',
      content: challenge,
      proxied: false,
      ttl: 300,
    })
  }

  return certificate
})

/**
 * Deploy one role. Returns the App and the public URL of its first
 * hostname.
 */
export const deployRole = Effect.fn(function* (spec: RoleSpec) {
  const { id } = spec

  const app = yield* Fly.App(`${id}App`)

  // Anycast addresses: clients and sandboxes reach the nearest region that
  // runs the role. Both are free; a dedicated IPv4 (`type: "v4"`) is billed
  // and is not needed for TLS traffic.
  // https://alchemy.run/fly/networking#addresses-for-a-shared-app
  const ipv4 = yield* Fly.IpAssignment(`${id}Ipv4`, { app, type: 'shared_v4' })
  const ipv6 = yield* Fly.IpAssignment(`${id}Ipv6`, { app, type: 'v6' })

  for (const hostname of spec.hostnames) {
    yield* publishHostname({
      id: `${id}${hostname.id}`,
      hostname: hostname.name,
      app,
      zoneId: hostname.zoneId ?? spec.zoneId,
      ipv4,
      ipv6,
    })
  }

  // `Fly.Secret` writes to the App's vault; Fly injects every secret of
  // the App as an environment variable on its Machines.
  // https://alchemy.run/fly/data/secrets#when-fly-should-own-the-secret
  const machineCount = spec.sizing.regions.length * spec.sizing.countPerRegion
  const peered = spec.peerDnsEnv !== undefined && machineCount > 1
  const secrets =
    peered && spec.peerKey !== undefined
      ? { ...spec.secrets, [spec.peerKey.env]: spec.peerKey.value }
      : spec.secrets
  const digests: Output.Output<string | undefined>[] = []
  for (const [name, value] of Object.entries(secrets)) {
    const secret = yield* Fly.Secret(`${id}Secret${secretId(name)}`, {
      app,
      name,
      value,
    })
    digests.push(secret.digest)
  }

  // A Machine does not notice a secret changing on its own
  // (https://alchemy.run/fly/compute/machines#env-restart-metadata), so
  // the secrets' digests go into the Machine metadata: rotating a secret
  // changes the metadata, which rolls the Machines, and the Machines are
  // never created before their secrets exist.
  const secretsRevision = Output.map(Output.all(...digests), (values) =>
    values.map((digest) => digest ?? 'unset').join('.'),
  )

  const image = yield* serverImage(id, app)

  // One `Fly.Machine` resource per region; `count` replicas inside it.
  // Replicas of one resource are updated one after another, each waiting
  // for its health check before the next starts
  // (https://alchemy.run/fly/compute/machines#lifecycle). Separate
  // resources do not share that order, so each region also waits for the
  // previous one through `farstar.rolled-after`: a deploy restarts one
  // Machine at a time across the whole role.
  const peerEnv =
    peered && spec.peerDnsEnv !== undefined
      ? { [spec.peerDnsEnv]: Output.interpolate`${app.appName}.internal` }
      : {}

  const ports: Fly.MachinePort[] =
    spec.ingress === 'http'
      ? [
          { port: 80, handlers: ['http'], forceHttps: true },
          { port: 443, handlers: ['tls', 'http'] },
        ]
      : // TLS is terminated by Fly, selected by SNI, so the shared IPv4
        // still works; what reaches the Machine is the raw byte stream.
        [{ port: 443, handlers: ['tls'] }]

  let previous: Fly.Machine | undefined
  for (const region of spec.sizing.regions) {
    const machine: Fly.Machine = yield* Fly.Machine(
      `${id}Machine${capitalize(region)}`,
      {
        app,
        region,
        count: spec.sizing.countPerRegion,
        image,
        guest: spec.sizing.size,
        env: {
          ...spec.env,
          ...peerEnv,
          FARSTAR_MODES: spec.mode,
        },
        metadata: {
          'farstar.role': spec.mode,
          'farstar.secrets': secretsRevision,
          ...(previous === undefined
            ? {}
            : { 'farstar.rolled-after': previous.machineId }),
        },
        restart: { policy: 'always' },
        // In-place, one replica at a time. Blue/green would replace every
        // Machine of a region in one step, which is what the relay must
        // avoid. https://alchemy.run/fly/compute/deployments
        deploy: {
          strategy: 'rolling',
          healthTimeout: spec.rollout.healthTimeout,
        },
        shutdown: { signal: 'SIGTERM', timeout: spec.rollout.shutdownTimeout },
        services: [
          {
            protocol: 'tcp',
            internalPort: spec.port,
            ports,
            // Always on: an agent tunnel or an in-flight proxied request
            // does not count as "idle" in any way Fly could safely act on.
            autostart: true,
            autostop: 'off',
            minMachinesRunning: spec.sizing.countPerRegion,
            checks: [
              {
                // Every listener answers `GET /healthz` with 200 when ready
                // (docs/configuration.md). Fly runs the check against the
                // Machine directly, so it is HTTP for both kinds of ingress.
                type: 'http',
                port: spec.port,
                method: 'GET',
                path: '/healthz',
                protocol: 'http',
                interval: '15s',
                timeout: '5s',
                gracePeriod: '10s',
              },
            ],
          },
        ],
      },
    )
    previous = machine
  }

  return {
    app,
    appName: app.appName,
    url: `https://${spec.hostnames[0].name}`,
  }
})
