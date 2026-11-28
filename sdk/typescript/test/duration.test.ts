import { describe, expect, it } from "vitest";

import { durationSeconds, fromProtoDuration, toProtoDuration } from "../src/duration.js";
import { FarstarError } from "../src/index.js";

describe("durations", () => {
  it("accepts seconds as a number", () => {
    expect(durationSeconds(90)).toBe(90);
    expect(durationSeconds(0)).toBe(0);
    expect(durationSeconds(1.5)).toBe(1.5);
  });

  it("parses unit strings", () => {
    expect(durationSeconds("30m")).toBe(1800);
    expect(durationSeconds("1h30m")).toBe(5400);
    expect(durationSeconds("90s")).toBe(90);
    expect(durationSeconds("500ms")).toBe(0.5);
    expect(durationSeconds("2d")).toBe(172800);
    expect(durationSeconds("1.5h")).toBe(5400);
    expect(durationSeconds(" 1H ")).toBe(3600);
    expect(durationSeconds("45")).toBe(45);
  });

  it("rejects what it cannot read", () => {
    for (const bad of ["", "soon", "10x", "m", "5m!", "1h 30m", "-5s"]) {
      expect(() => durationSeconds(bad), bad).toThrow(FarstarError);
    }
    for (const bad of [-1, Number.NaN, Number.POSITIVE_INFINITY]) {
      expect(() => durationSeconds(bad), String(bad)).toThrow(FarstarError);
    }
  });

  it("converts to and from protobuf durations", () => {
    expect(toProtoDuration("30m")).toEqual({ seconds: 1800n, nanos: 0 });
    expect(toProtoDuration(1.25)).toEqual({ seconds: 1n, nanos: 250_000_000 });
    expect(fromProtoDuration({ seconds: 2n, nanos: 500_000_000 })).toBe(2.5);
    expect(fromProtoDuration(undefined)).toBeUndefined();
  });
});
