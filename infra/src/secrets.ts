/**
 * The secrets a deploy needs, read with `effect/Config`.
 *
 * Alchemy resolves these from the environment of whoever runs the deploy:
 * the process environment, with a git-ignored `.env` as a fallback
 * (https://alchemy.run/environments/secret-providers). Nothing here holds a
 * value, and no value is ever written to the repository; each one is stored
 * as a Fly App secret by `role.ts`.
 *
 * Generate the keys with `farstar keygen` (docs/configuration.md).
 */
import * as Config from "effect/Config";
import * as Effect from "effect/Effect";
import * as Option from "effect/Option";
import type * as Redacted from "effect/Redacted";

/** Base64 Ed25519 private key seed (32 bytes). Signs sandbox tokens. */
export const signingKey = Config.Redacted("FARSTAR_SIGNING_KEY");

/** Base64 Ed25519 public key. Verifies sandbox tokens. */
export const verifyKey = Config.Redacted("FARSTAR_VERIFY_KEY");

/**
 * Key the relay replicas share to sign the requests they forward to each
 * other: base64, at least 32 bytes (`openssl rand -base64 32`). Read only by
 * a stage that runs more than one relay Machine, because only then is
 * `FARSTAR_RELAY_PEER_DNS` set, and the server requires the key with it.
 */
export const relayPeerKey = Config.Redacted("FARSTAR_RELAY_PEER_KEY");

/**
 * Sign-in with boat (docs/cloud-auth.md), as Fly secrets on the control
 * plane by variable name. Both are optional: without
 * `FARSTAR_BOAT_CLIENT_ID` the sign-in endpoints answer 404. The secret is
 * left out for a boat app created without one.
 */
export const boatSignInSecrets = Effect.gen(function* () {
  const id = yield* Config.option(Config.Redacted("FARSTAR_BOAT_CLIENT_ID"));
  const secret = yield* Config.option(Config.Redacted("FARSTAR_BOAT_CLIENT_SECRET"));
  const out: Record<string, Redacted.Redacted<string>> = {};
  if (Option.isSome(id)) out.FARSTAR_BOAT_CLIENT_ID = id.value;
  if (Option.isSome(id) && Option.isSome(secret)) out.FARSTAR_BOAT_CLIENT_SECRET = secret.value;
  return out;
});

/**
 * The encryption keys of the control plane and the egress proxy
 * (docs/secrets.md#the-keyring), as Fly secrets by variable name:
 *
 * - `FARSTAR_ENCRYPTION_KEYS`: `id:base64key,...`, the primary first.
 * - `FARSTAR_ENCRYPTION_KEY`: the single key of earlier releases. Alone it
 *   keeps working as before; next to the keyring it only decrypts values
 *   written before key IDs existed.
 *
 * Each is stored only when it is set; at least one must be. Dropping one
 * from the deploy's environment removes the Fly secret on the next deploy,
 * so keep the legacy key until `farstar server keys` shows nothing uses it.
 */
export const encryptionSecrets = Effect.gen(function* () {
  const keyring = yield* Config.option(Config.Redacted("FARSTAR_ENCRYPTION_KEYS"));
  const legacy = yield* Config.option(Config.Redacted("FARSTAR_ENCRYPTION_KEY"));
  if (Option.isNone(keyring) && Option.isNone(legacy)) {
    return yield* Effect.die(
      new Error("Set FARSTAR_ENCRYPTION_KEYS (or the legacy FARSTAR_ENCRYPTION_KEY) for the deploy."),
    );
  }
  const out: Record<string, Redacted.Redacted<string>> = {};
  if (Option.isSome(keyring)) out.FARSTAR_ENCRYPTION_KEYS = keyring.value;
  if (Option.isSome(legacy)) out.FARSTAR_ENCRYPTION_KEY = legacy.value;
  return out;
});
