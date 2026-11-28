/**
 * Relay: long-lived WebSocket tunnels from sandbox agents, sandbox API
 * calls, and preview URLs. `relay.<domain>` and `*.<run domain>`.
 *
 * Restarting a relay Machine interrupts whatever runs through it: on
 * SIGTERM the server finishes in-flight requests for up to 20 seconds, then
 * closes its agent tunnels, and agents reconnect to another replica within
 * a few seconds (docs/configuration.md). So the rollout is the careful one:
 *
 *   - Machines are restarted one at a time across every region (see
 *     `role.ts`), each only after the previous one is healthy again. With
 *     two per region, a deploy never closes more than one Machine's tunnels
 *     at once, and there is always a replica to reconnect to.
 *   - A Machine gets a full minute between SIGTERM and SIGKILL, three times
 *     the server's own drain.
 *   - It never stops when idle.
 *
 * A request can arrive at a replica other than the one holding the
 * sandbox's tunnel. Relays forward it to the right peer, which they find
 * through `FARSTAR_RELAY_PEER_DNS`: on Fly, the App's `<app>.internal`
 * name, which resolves to every Machine of the App in every region. They
 * sign what they forward with `FARSTAR_RELAY_PEER_KEY`, which is stored
 * only on a stage with more than one relay Machine.
 */
import type * as Redacted from "effect/Redacted";
import { LIMIT_ENV } from './limits.ts'
import type { Input } from "alchemy/Input";
import * as Effect from "effect/Effect";
import type { StageConfig } from "./config.ts";
import { deployRole } from "./role.ts";
import { relayPeerKey, verifyKey } from "./secrets.ts";

/** `FARSTAR_RELAY_ADDR` default (docs/configuration.md). */
const RELAY_PORT = 8081;

export const deployRelay = Effect.fn(function* (args: {
  readonly config: StageConfig;
  readonly zoneId: Input<string>;
  /** Zone of the domain sandbox ports are served under. */
  readonly runZoneId: Input<string>;
  /** For public ports, suspended tenants and traffic limits. */
  readonly databaseUrl: Input<Redacted.Redacted<string> | string>;
}) {
  const { config } = args;
  const { hostnames } = config;

  return yield* deployRole({
    id: "Relay",
    mode: "relay",
    port: RELAY_PORT,
    ingress: 'http',
    peerDnsEnv: 'FARSTAR_RELAY_PEER_DNS',
    // Required by the server whenever the peer DNS name is set.
    peerKey: { env: 'FARSTAR_RELAY_PEER_KEY', value: relayPeerKey },
    hostnames: [
      { id: "Tunnel", name: hostnames.relay },
      // A sandbox port is served at `<port>-<sandbox>.<previewDomain>`.
      { id: "Preview", name: hostnames.previewWildcard, zoneId: args.runZoneId },
    ],
    sizing: config.relay,
    zoneId: args.zoneId,
    env: {
      FARSTAR_LOG_LEVEL: config.logLevel,
      FARSTAR_PREVIEW_DOMAIN: hostnames.previewDomain,
      ...LIMIT_ENV,
    },
    secrets: {
      FARSTAR_VERIFY_KEY: verifyKey,
      FARSTAR_DATABASE_URL: args.databaseUrl,
    },
    rollout: { healthTimeout: '2 minutes', shutdownTimeout: '60 seconds' },
  });
});
