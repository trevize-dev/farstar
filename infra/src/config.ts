import type * as Cloudflare from '@alchemy.run/cloudflare'
/**
 * The one place that decides what a stage looks like: domain, hostnames,
 * regions, instance counts and machine sizes.
 *
 * Everything here is plain data computed from the stage name, so it is
 * available at plan time and never depends on a cloud call. Secrets do not
 * belong in this file; they are read with `effect/Config` in `secrets.ts`.
 *
 * Stages (https://alchemy.run/environments/stages):
 *   - `prod`               production, two relay/egress regions
 *   - `pr-<number>`        pull-request preview, single region, smallest size
 *   - anything else        a developer stage (`live_<user>` is the CLI default)
 */
import type * as Fly from '@alchemy.run/fly'
import type * as Neon from '@alchemy.run/neon'

/** The Cloudflare zone every stage publishes its DNS records in. */
export const ZONE_NAME = 'farstar.sh'

/**
 * The Cloudflare zone sandbox ports are served under. It is a separate
 * registrable domain, so code running in a sandbox can never set or read
 * cookies of the site or the API.
 */
export const RUN_ZONE_NAME = 'farstar.run'

/** Stack name: the namespace of every stage's state and physical names. */
export const STACK_NAME = 'farstar'

export type StageKind = 'prod' | 'preview' | 'dev'

/** Size of one Fly Machine. */
export interface MachineSize {
  readonly cpuKind: 'shared' | 'performance'
  readonly cpus: number
  readonly memoryMb: number
}

/** Placement and sizing of one server role. */
export interface RoleSizing {
  /**
   * Fly regions the role runs in. The first one is updated first on a
   * deploy; see `role.ts` for how regions are rolled one after another.
   */
  readonly regions: readonly [Fly.Region, ...Fly.Region[]]
  /** Machines per region. */
  readonly countPerRegion: number
  readonly size: MachineSize
}

export interface Hostnames {
  /** Control-plane API, e.g. `api.farstar.sh`. */
  readonly control: string
  /** Relay: agent tunnels and sandbox API calls, e.g. `relay.farstar.sh`. */
  readonly relay: string
  /** Egress secret proxy, e.g. `egress.farstar.sh`. */
  readonly egress: string
  /** `FARSTAR_PREVIEW_DOMAIN`, e.g. `farstar.run`. */
  readonly previewDomain: string
  /** Wildcard hostname the relay serves previews on, `*.<previewDomain>`. */
  readonly previewWildcard: string
}

export interface DatabaseConfig {
  readonly region: Neon.NeonRegion
  readonly pgVersion: Neon.NeonPgVersion
  /**
   * Neon organization that owns the project. `undefined` puts it in the
   * account the API key belongs to. It cannot change once the project
   * exists (https://alchemy.run/neon/organizations-and-keys).
   */
  readonly orgId: string | undefined
  /** Seconds of history kept for point-in-time restore. */
  readonly historyRetentionSeconds: number
}

export interface SnapshotsConfig {
  readonly locationHint: Cloudflare.R2.Bucket.Location
  /** Empty the bucket on `alchemy destroy`. Never set for `prod`. */
  readonly forceDestroy: boolean
}

export interface StageConfig {
  readonly stage: string
  readonly kind: StageKind
  /**
   * Keep stateful resources (database, snapshot bucket) when they are
   * removed from the stack or the stage is destroyed.
   */
  readonly retainData: boolean
  readonly hostnames: Hostnames
  readonly control: RoleSizing
  readonly relay: RoleSizing
  readonly egress: RoleSizing
  readonly database: DatabaseConfig
  readonly snapshots: SnapshotsConfig
  readonly logLevel: 'debug' | 'info' | 'warn' | 'error'
}

/**
 * Region the control plane and the database live in. Fly `iad` and Neon
 * `aws-us-east-1` are both in Northern Virginia.
 */
const HOME_REGION: Fly.Region = 'iad'
const HOME_DATABASE_REGION: Neon.NeonRegion = 'aws-us-east-1'

/**
 * Regions the relay and the egress proxy run in for `prod`: one in the US,
 * one in the EU. To add a region, append its Fly code here; see the README
 * ("Add a relay region").
 */
const EDGE_REGIONS: readonly [Fly.Region, ...Fly.Region[]] = [
  HOME_REGION,
  'ams',
]

const SMALL: MachineSize = { cpuKind: 'shared', cpus: 1, memoryMb: 512 }
const MEDIUM: MachineSize = { cpuKind: 'shared', cpus: 2, memoryMb: 1024 }
const RELAY: MachineSize = { cpuKind: 'performance', cpus: 1, memoryMb: 2048 }

/**
 * Turn a stage name into a DNS label. Stage names match
 * `[a-z0-9][-_a-z0-9]*`; DNS labels cannot contain `_`, and cannot start
 * or end with `-`.
 */
export const stageLabel = (stage: string): string => {
  const label = stage
    .toLowerCase()
    .replace(/[^a-z0-9-]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 40)
    .replace(/-+$/g, '')
  if (label.length === 0) {
    throw new Error(`Stage "${stage}" has no characters usable in a hostname.`)
  }
  return label
}

export const stageKind = (stage: string): StageKind => {
  if (stage === 'prod') return 'prod'
  if (/^pr-\d+$/.test(stage)) return 'preview'
  return 'dev'
}

/**
 * `prod` owns the names directly under the zone. Every other stage gets
 * its own subdomain, `<stage>.stage.farstar.sh`, so stages never share a
 * hostname or a certificate.
 */
const hostnamesFor = (stage: string, kind: StageKind): Hostnames => {
  const base =
    kind === 'prod' ? ZONE_NAME : `${stageLabel(stage)}.stage.${ZONE_NAME}`
  const previewDomain =
    kind === 'prod' ? RUN_ZONE_NAME : `${stageLabel(stage)}.stage.${RUN_ZONE_NAME}`
  return {
    control: `api.${base}`,
    relay: `relay.${base}`,
    egress: `egress.${base}`,
    previewDomain,
    previewWildcard: `*.${previewDomain}`,
  }
}

const single = (size: MachineSize): RoleSizing => ({
  regions: [HOME_REGION],
  countPerRegion: 1,
  size,
})

/** Resolve the configuration of a stage from its name. */
export const stageConfig = (stage: string): StageConfig => {
  const kind = stageKind(stage)
  const hostnames = hostnamesFor(stage, kind)

  if (kind === 'prod') {
    return {
      stage,
      kind,
      retainData: true,
      hostnames,
      // The first shape of prod: one region, one Machine per role. A deploy
      // restarts each role once and drops open tunnels for a moment. Grow
      // it when there are users: two control instances next to the
      // database, and two relay and egress Machines in each of
      // EDGE_REGIONS (a relay stage with more than one Machine also needs
      // FARSTAR_RELAY_PEER_KEY).
      control: single(MEDIUM),
      relay: single(RELAY),
      egress: single(MEDIUM),
      database: {
        region: HOME_DATABASE_REGION,
        pgVersion: 17,
        orgId: undefined,
        historyRetentionSeconds: 7 * 24 * 60 * 60,
      },
      snapshots: { locationHint: 'enam', forceDestroy: false },
      logLevel: 'info',
    }
  }

  // Preview and developer stages: one region, one small Machine per role,
  // disposable data.
  return {
    stage,
    kind,
    retainData: false,
    hostnames,
    control: single(SMALL),
    relay: single(SMALL),
    egress: single(SMALL),
    database: {
      region: HOME_DATABASE_REGION,
      pgVersion: 17,
      orgId: undefined,
      historyRetentionSeconds: 6 * 60 * 60,
    },
    snapshots: { locationHint: 'enam', forceDestroy: true },
    logLevel: kind === 'preview' ? 'info' : 'debug',
  }
}
