/**
 * Control plane: the API clients talk to. `api.<domain>`.
 *
 * Runs next to the database, in one region. It applies its own database
 * migrations on start, under a lock, so there is no migration step here and
 * replicas may start together. With two instances a rolling deploy has no
 * downtime.
 *
 * `FARSTAR_BOOTSTRAP_API_KEY` is deliberately not set: the hosted
 * deployment does not want a default tenant.
 */
import type { Input } from "alchemy/Input";
import * as Effect from "effect/Effect";
import type { StageConfig } from "./config.ts";
import { DRAIN_TIMEOUT, deployRole } from './role.ts'
import { encryptionKey, signingKey } from "./secrets.ts";

/** `FARSTAR_CONTROL_ADDR` default (docs/configuration.md). */
const CONTROL_PORT = 8080;

export const deployControl = Effect.fn(function* (args: {
  readonly config: StageConfig;
  readonly zoneId: Input<string>;
  readonly databaseUrl: Input<string>;
}) {
  const { config } = args;
  const { hostnames } = config;

  return yield* deployRole({
    id: "Control",
    mode: "control",
    port: CONTROL_PORT,
    ingress: 'http',
    hostnames: [{ id: "Api", name: hostnames.control }],
    sizing: config.control,
    zoneId: args.zoneId,
    env: {
      FARSTAR_LOG_LEVEL: config.logLevel,
      FARSTAR_RELAY_PUBLIC_URL: `https://${hostnames.relay}`,
      FARSTAR_EGRESS_PUBLIC_URL: `https://${hostnames.egress}`,
      FARSTAR_PREVIEW_DOMAIN: hostnames.previewDomain,
    },
    secrets: {
      FARSTAR_DATABASE_URL: args.databaseUrl,
      FARSTAR_SIGNING_KEY: signingKey,
      FARSTAR_ENCRYPTION_KEY: encryptionKey,
    },
    rollout: { healthTimeout: '60 seconds', shutdownTimeout: DRAIN_TIMEOUT },
  });
});
