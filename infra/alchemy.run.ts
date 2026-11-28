/**
 * The hosted Farstar deployment.
 *
 *   bun alchemy plan    --stage <stage>
 *   bun alchemy deploy  --stage <stage>
 *   bun alchemy destroy --stage <stage>
 *
 * This file only composes; each unit lives in `src/`:
 *
 *   config.ts     what a stage looks like (domain, regions, counts, sizes)
 *   secrets.ts    the secrets a deploy reads from its environment
 *   database.ts   Neon Postgres
 *   snapshots.ts  R2 bucket for sandbox snapshots
 *   control.ts    control plane   api.<domain>
 *   relay.ts      relay           relay.<domain>, *.<run domain>
 *   egress.ts     egress proxy    egress.<domain>
 *
 * See README.md for credentials, bootstrap and day-to-day commands.
 */
import * as Cloudflare from "@alchemy.run/cloudflare";
import * as Docker from "@alchemy.run/docker";
import * as Fly from "@alchemy.run/fly";
import * as Neon from "@alchemy.run/neon";
import * as Alchemy from "alchemy";
import { Stack } from "alchemy/Stack";
import * as Effect from "effect/Effect";
import * as Layer from "effect/Layer";
import { RUN_ZONE_NAME, STACK_NAME, ZONE_NAME, stageConfig } from "./src/config.ts";
import { deployControl } from "./src/control.ts";
import { deployDatabase } from "./src/database.ts";
import { deployEgress } from "./src/egress.ts";
import { deployRelay } from "./src/relay.ts";
import { deploySnapshots } from "./src/snapshots.ts";

export default Alchemy.Stack(
  STACK_NAME,
  {
    // https://alchemy.run/infrastructure-as-code/stack#multiple-providers
    providers: Layer.mergeAll(
      Cloudflare.providers(),
      Fly.providers(),
      Neon.providers(),
      Docker.providers(),
    ),
    // Shared, remote state for CI and every maintainer: a Worker with a
    // Durable Object in the Cloudflare account, encrypted at rest. It must
    // be bootstrapped once before the first CI run; see README.md.
    // https://alchemy.run/state-store#cloudflare-state-store
    state: Cloudflare.state(),
  },
  Effect.gen(function* () {
    const { stage } = yield* Stack;
    const config = stageConfig(stage);

    // The zone is shared by every stage and holds records this stack does
    // not own, so it is looked up, never created, adopted or deleted.
    // https://alchemy.run/infrastructure-as-code/references#look-up-a-resource-alchemy-doesnt-manage
    const zone = Cloudflare.Zone.Zone.lookup({ name: ZONE_NAME });
    const runZone = Cloudflare.Zone.Zone.lookup({ name: RUN_ZONE_NAME });

    const database = yield* deployDatabase(config);
    const snapshots = yield* deploySnapshots(config);

    const control = yield* deployControl({
      config,
      zoneId: zone.zoneId,
      databaseUrl: database.url,
    });
    const relay = yield* deployRelay({
      config,
      zoneId: zone.zoneId,
      runZoneId: runZone.zoneId,
      databaseUrl: database.url,
    });
    const egress = yield* deployEgress({
      config,
      zoneId: zone.zoneId,
      databaseUrl: database.url,
    });

    return {
      stage,
      controlUrl: control.url,
      relayUrl: relay.url,
      egressUrl: egress.url,
      previewDomain: config.hostnames.previewDomain,
      controlApp: control.appName,
      relayApp: relay.appName,
      egressApp: egress.appName,
      databaseProjectId: database.projectId,
      snapshotsBucket: snapshots.bucketName,
      snapshotsS3Endpoint: snapshots.s3Endpoint,
    };
  }),
);
