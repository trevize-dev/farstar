import { FarstarError } from "./errors.js";

/**
 * A length of time: a number of seconds, or a string of one or more
 * `<number><unit>` parts such as `"30m"`, `"1h30m"`, `"90s"`, `"500ms"` or
 * `"2d"`. Units are `ms`, `s`, `m`, `h` and `d`.
 */
export type Duration = number | string;

type Unit = "ms" | "s" | "m" | "h" | "d";

const unitSeconds: { readonly [U in Unit]: number } = { ms: 0.001, s: 1, m: 60, h: 3600, d: 86400 };

function isUnit(unit: string): unit is Unit {
  return unit in unitSeconds;
}

const part = /(\d+(?:\.\d+)?)(ms|s|m|h|d)/gy;

/** Converts a {@link Duration} to seconds. */
export function durationSeconds(value: Duration): number {
  if (typeof value === "number") {
    if (!Number.isFinite(value) || value < 0) {
      throw new FarstarError("invalid_argument", `Invalid duration: ${value}. Use a non-negative number of seconds.`);
    }
    return value;
  }
  const text = value.trim().toLowerCase();
  if (/^\d+(?:\.\d+)?$/.test(text)) return finite(Number(text), value);
  let total = 0;
  let end = 0;
  part.lastIndex = 0;
  for (let m = part.exec(text); m !== null; m = part.exec(text)) {
    const [, amount, unit] = m;
    if (amount === undefined || unit === undefined || !isUnit(unit)) break;
    total += Number(amount) * unitSeconds[unit];
    end = part.lastIndex;
  }
  if (end === 0 || end !== text.length) {
    throw new FarstarError("invalid_argument", `Invalid duration: "${value}". Use seconds or a string like "30m", "1h30m" or "90s".`);
  }
  return finite(total, value);
}

/** Refuses a parsed duration that overflowed to Infinity, such as a 400-digit string. */
function finite(seconds: number, value: string): number {
  if (!Number.isFinite(seconds)) {
    throw new FarstarError("invalid_argument", `Invalid duration: "${value}". The number is too large.`);
  }
  return seconds;
}

/** The shape of a google.protobuf.Duration. */
export interface ProtoDuration {
  seconds: bigint;
  nanos: number;
}

/** The largest google.protobuf.Duration: about 10,000 years. */
const MAX_PROTO_SECONDS = 315_576_000_000;

export function toProtoDuration(value: Duration): ProtoDuration {
  const total = durationSeconds(value);
  if (!Number.isFinite(total) || total > MAX_PROTO_SECONDS) {
    throw new FarstarError("invalid_argument", `Invalid duration: ${String(value)}. It is longer than 10,000 years.`);
  }
  let seconds = Math.floor(total);
  let nanos = Math.round((total - seconds) * 1e9);
  // Rounding can reach a whole second (0.9999999999 s); nanos must stay below 1e9.
  if (nanos >= 1e9) {
    seconds += 1;
    nanos -= 1e9;
  }
  return { seconds: BigInt(seconds), nanos };
}

export function fromProtoDuration(value: ProtoDuration | undefined): number | undefined {
  return value === undefined ? undefined : Number(value.seconds) + value.nanos / 1e9;
}
