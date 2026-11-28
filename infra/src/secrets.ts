/**
 * The secrets a deploy needs, read with `effect/Config`.
 *
 * Alchemy resolves these from the environment of whoever runs the deploy:
 * the process environment, with a git-ignored `.env` as a fallback
 * (https://alchemy.run/environments/secret-providers). Nothing here holds a
 * value, and no value is ever written to the repository; each one is stored
 * as a Fly App secret by `role.ts`.
 *
 * Generate the key pair with `farstar keygen` (docs/configuration.md).
 */
import * as Config from "effect/Config";

/** Base64 Ed25519 private key seed (32 bytes). Signs sandbox tokens. */
export const signingKey = Config.Redacted("FARSTAR_SIGNING_KEY");

/** Base64 Ed25519 public key. Verifies sandbox tokens. */
export const verifyKey = Config.Redacted("FARSTAR_VERIFY_KEY");

/** Base64 32-byte key. Encrypts stored provider credentials and secrets. */
export const encryptionKey = Config.Redacted("FARSTAR_ENCRYPTION_KEY");
