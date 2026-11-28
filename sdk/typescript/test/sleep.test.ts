import { describe, expect, it } from "vitest";

import { sleep } from "../src/sandbox.js";
import { tokenExpiry } from "../src/relay.js";

describe("sleep", () => {
  it("rejects at once with the reason of a signal that already aborted", async () => {
    const controller = new AbortController();
    const reason = new Error("stop");
    controller.abort(reason);
    const started = performance.now();
    await expect(sleep(10_000, controller.signal)).rejects.toBe(reason);
    expect(performance.now() - started).toBeLessThan(1000);
  });
});

describe("tokenExpiry", () => {
  const token = (claims: object): string => `fst1.${Buffer.from(JSON.stringify(claims)).toString("base64url")}.sig`;

  it("reads the expiry", () => {
    expect(tokenExpiry(token({ exp: 2_000_000_000 }))).toEqual(new Date(2_000_000_000_000));
  });

  it("treats an expiry a Date cannot hold as unknown", () => {
    expect(tokenExpiry(token({ exp: 1e300 }))).toBeUndefined();
    expect(tokenExpiry(token({ exp: -5 }))).toBeUndefined();
    expect(tokenExpiry("fst1.%%%.sig")).toBeUndefined();
  });
});
