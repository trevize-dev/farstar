/**
 * Managed Postgres: one Neon project per stage, or an existing database.
 *
 * With `FARSTAR_DATABASE_URL` in the deploy's environment the stack
 * creates nothing and uses that connection string: the database was made
 * by hand, and the deploy needs no Neon API key at all. This is how `prod`
 * runs, so no deploy credential can reach other projects of the
 * organization. Use the direct connection string, not the pooled one.
 * Without the variable the stack creates a Neon project for the stage.
 *
 * Neon rather than Fly Managed Postgres, because Alchemy's Neon provider
 * covers the whole lifecycle (https://alchemy.run/neon) while
 * `Fly.Postgres` is create-only for its plan and disk and offers no
 * branching (https://alchemy.run/fly/data/postgres). See the README.
 */
import * as Neon from "@alchemy.run/neon";
import * as RemovalPolicy from "alchemy/RemovalPolicy";
import * as Config from "effect/Config";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import type { StageConfig } from "./config.ts";

export const deployDatabase = Effect.fn(function* (config: StageConfig) {
  const { database } = config;
  const existing = yield* Config.option(Config.Redacted("FARSTAR_DATABASE_URL"));
  if (Option.isSome(existing)) {
    return { projectId: undefined, url: existing.value };
  }
  // The Neon organization to create the project in. Needed when the API
  // key can reach more than one; kept out of the repository.
  const envOrg = yield* Config.option(Config.String("NEON_ORG_ID"));
  const orgId = database.orgId ?? Option.getOrUndefined(envOrg);

  const project = yield* Neon.Project("Database", {
    region: database.region,
    pgVersion: database.pgVersion,
    databaseName: "farstar",
    roleName: "farstar",
    historyRetentionSeconds: database.historyRetentionSeconds,
    ...(orgId === undefined ? {} : { orgId }),
  }).pipe(
    // `prod` keeps its database even if this resource is removed from the
    // stack or the stage is destroyed.
    // https://alchemy.run/infrastructure-as-code/stack#accessing-the-stack
    RemovalPolicy.retain(config.retainData),
  );

  return {
    projectId: project.projectId,
    /**
     * `FARSTAR_DATABASE_URL`. The direct connection, not the pooled one:
     * the server holds a small pool of its own, and PgBouncer's transaction
     * mode breaks session features such as advisory locks.
     * https://alchemy.run/neon/data/connections
     */
    url: project.connectionUri,
  };
});
