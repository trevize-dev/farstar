/**
 * Egress: the secret proxy sandboxes send outbound requests through.
 * `egress.<domain>`.
 *
 * Runs in the same regions as the relay, so a sandbox that is close to a
 * relay is close to an egress proxy too. It never stops when idle.
 */
import type { Input } from "alchemy/Input";
import * as Effect from "effect/Effect";
import type { StageConfig } from "./config.ts";
import { DRAIN_TIMEOUT, deployRole } from './role.ts'
import { encryptionKey, verifyKey } from "./secrets.ts";

/** `FARSTAR_EGRESS_ADDR` default (docs/configuration.md). */
const EGRESS_PORT = 8082;

export const deployEgress = Effect.fn(function* (args: {
  readonly config: StageConfig;
  readonly zoneId: Input<string>;
  readonly databaseUrl: Input<string>;
}) {
  const { config } = args;

  return yield* deployRole({
    id: "Egress",
    mode: "egress",
    port: EGRESS_PORT,
    // A forward proxy: sandboxes send HTTP `CONNECT`, which an HTTP
    // ingress would answer itself. Fly terminates TLS and passes the bytes
    // through (docs/configuration.md, "Network requirements").
    ingress: 'tcp',
    hostnames: [{ id: "Proxy", name: config.hostnames.egress }],
    sizing: config.egress,
    zoneId: args.zoneId,
    env: {
      FARSTAR_LOG_LEVEL: config.logLevel,
    },
    secrets: {
      FARSTAR_DATABASE_URL: args.databaseUrl,
      FARSTAR_VERIFY_KEY: verifyKey,
      FARSTAR_ENCRYPTION_KEY: encryptionKey,
    },
    rollout: { healthTimeout: '60 seconds', shutdownTimeout: DRAIN_TIMEOUT },
  });
});
