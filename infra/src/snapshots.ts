/**
 * The R2 bucket that holds sandbox snapshots.
 *
 * docs/configuration.md does not yet define how the server is told about
 * the bucket, so this only creates it and reports where it is; no
 * environment variable is set on any role.
 */
import * as Cloudflare from "@alchemy.run/cloudflare";
import * as Output from "alchemy/Output";
import * as RemovalPolicy from "alchemy/RemovalPolicy";
import * as Effect from "effect/Effect";
import type { StageConfig } from "./config.ts";

export const deploySnapshots = Effect.fn(function* (config: StageConfig) {
  const bucket = yield* Cloudflare.R2.Bucket("Snapshots", {
    locationHint: config.snapshots.locationHint,
    // Only disposable stages may be emptied on destroy.
    // https://alchemy.run/cloudflare/data/r2
    forceDestroy: config.snapshots.forceDestroy,
    lifecycleRules: [
      {
        id: "abort-stale-multipart-uploads",
        enabled: true,
        abortMultipartUploadsTransition: {
          condition: { type: "Age", maxAge: 7 * 24 * 60 * 60 },
        },
      },
    ],
  }).pipe(RemovalPolicy.retain(config.retainData));

  return {
    bucketName: bucket.bucketName,
    /** S3-compatible endpoint of the account that owns the bucket. */
    s3Endpoint: Output.interpolate`https://${bucket.accountId}.r2.cloudflarestorage.com`,
  };
});
