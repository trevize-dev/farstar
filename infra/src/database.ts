/**
 * Managed Postgres: one Neon project per stage.
 *
 * Neon rather than Fly Managed Postgres, because Alchemy's Neon provider
 * covers the whole lifecycle (https://alchemy.run/neon) while
 * `Fly.Postgres` is create-only for its plan and disk and offers no
 * branching (https://alchemy.run/fly/data/postgres). See the README.
 */
import * as Neon from "@alchemy.run/neon";
import * as RemovalPolicy from "alchemy/RemovalPolicy";
import * as Effect from "effect/Effect";
import type { StageConfig } from "./config.ts";

export const deployDatabase = Effect.fn(function* (config: StageConfig) {
  const { database } = config;

  const project = yield* Neon.Project("Database", {
    region: database.region,
    pgVersion: database.pgVersion,
    databaseName: "farstar",
    roleName: "farstar",
    historyRetentionSeconds: database.historyRetentionSeconds,
    ...(database.orgId === undefined ? {} : { orgId: database.orgId }),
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
