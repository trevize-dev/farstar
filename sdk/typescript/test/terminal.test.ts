import type { AddressInfo } from "node:net";

import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { type RawData, WebSocketServer } from "ws";

import { Farstar, FarstarError } from "../src/index.js";
import { SANDBOX } from "./helpers.js";

let wss: WebSocketServer;
let url: string;
/** What the fake agent received: the request URL, then every message. */
let received: { url: string; text: string[]; binary: string[] };

function text(data: RawData): string {
  if (Array.isArray(data)) return Buffer.concat(data).toString();
  return Buffer.from(data instanceof ArrayBuffer ? new Uint8Array(data) : data).toString();
}

beforeEach(async () => {
  received = { url: "", text: [], binary: [] };
  wss = new WebSocketServer({
    port: 0,
    host: "127.0.0.1",
    verifyClient: (info: { req: { url?: string } }) => (info.req.url ?? "").includes("token=good"),
  });
  await new Promise<void>((resolve) => wss.once("listening", resolve));
  const address = wss.address();
  if (address === null || typeof address === "string") throw new Error("no address");
  const info: AddressInfo = address;
  url = `http://127.0.0.1:${info.port}`;

  wss.on("connection", (socket, req) => {
    received.url = req.url ?? "";
    socket.send(Buffer.from("$ "), { binary: true });
    socket.on("message", (data, isBinary) => {
      if (!isBinary) {
        received.text.push(text(data));
        return;
      }
      const input = text(data);
      received.binary.push(input);
      if (input === "exit\n") {
        socket.send(Buffer.from("bye\r\n"), { binary: true });
        socket.send(JSON.stringify({ exit: 7 }));
        socket.close(1000);
      } else {
        socket.send(Buffer.from(input.toUpperCase()), { binary: true });
      }
    });
  });
});

afterEach(async () => {
  for (const client of wss.clients) client.terminate();
  await new Promise<void>((resolve) => wss.close(() => resolve()));
});

describe("terminal", () => {
  it("starts a session, exchanges data, resizes and reports the exit code", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "good" });
    const term = await sandbox.terminal({ cols: 120, rows: 40, cwd: "/work", cmd: ["bash"] });

    let output = "";
    const decoder = new TextDecoder();
    // The prompt was sent before this listener existed; it must still arrive.
    term.onData((data) => (output += decoder.decode(data, { stream: true })));
    const exits: (number | null)[] = [];
    term.onExit((code) => exits.push(code));

    term.write("ls\n");
    await expect.poll(() => output).toBe("$ LS\n");
    term.resize(100, 30);
    term.write(new TextEncoder().encode("exit\n"));

    expect(await term.wait()).toBe(7);
    expect(exits).toEqual([7]);
    expect(output).toBe("$ LS\nbye\r\n");

    expect(received.url).toBe(`/v1/sandboxes/${SANDBOX}/agent/v1/pty?token=good`);
    expect(received.text.map((t): unknown => JSON.parse(t))).toEqual([
      { cols: 120, rows: 40, cwd: "/work", cmd: ["bash"] },
      { resize: { cols: 100, rows: 30 } },
    ]);
    expect(received.binary).toEqual(["ls\n", "exit\n"]);

    // A listener added after the end still hears about it; writing now is an error.
    expect(await term.wait()).toBe(7);
    expect(() => term.write("x")).toThrow(FarstarError);
  });

  it("reports null when the connection is closed without an exit code", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "good" });
    const term = await sandbox.terminal();
    const done = term.wait();
    term.close();
    expect(await done).toBeNull();
    expect(received.text).toEqual(["{}"]);
  });

  it("rejects when the relay refuses the connection", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "bad" });
    await expect(sandbox.terminal()).rejects.toMatchObject({ code: "unavailable" });
  });

  it("retries once with a fresh token when the first one is refused", async () => {
    let refreshed = 0;
    const sandbox = Farstar.connect({
      id: SANDBOX,
      relayUrl: url,
      token: "bad",
      refreshToken: async () => {
        refreshed++;
        return "good";
      },
    });
    const term = await sandbox.terminal();
    expect(refreshed).toBe(1);
    expect(received.url).toContain("token=good");
    term.close();
  });

  it("splits large input into frames the agent accepts", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "good" });
    const term = await sandbox.terminal();
    term.write(new Uint8Array(600 * 1024).fill(97));
    await expect.poll(() => received.binary.length).toBe(3);
    expect(received.binary.map((b) => b.length)).toEqual([256 * 1024, 256 * 1024, 88 * 1024]);
    term.close();
  });

  it("rejects sizes the agent cannot take", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "good" });
    for (const cols of [0, -1, 1.5, 70000, Number.NaN]) {
      await expect(sandbox.terminal({ cols }), String(cols)).rejects.toMatchObject({ code: "invalid_argument" });
    }
    const term = await sandbox.terminal();
    expect(() => term.resize(0, 24)).toThrow(FarstarError);
    term.close();
  });

  it("keeps only the newest output for a listener that comes late", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "good" });
    const term = await sandbox.terminal();
    // The fake agent echoes input upper-cased: 3 MiB of output nobody listens to.
    for (let i = 0; i < 12; i++) term.write(new Uint8Array(256 * 1024).fill(97));
    await expect.poll(() => received.binary.length).toBe(12);
    await new Promise((resolve) => setTimeout(resolve, 100));
    let kept = 0;
    term.onData((data) => (kept += data.length));
    expect(kept).toBeLessThanOrEqual(1024 * 1024 + 256 * 1024);
    expect(kept).toBeGreaterThan(0);
    term.close();
  });

  it("keeps delivering output and the exit after a listener throws", async () => {
    const errors: unknown[] = [];
    const onError = (err: unknown): void => {
      errors.push(err);
    };
    process.on("uncaughtException", onError);
    try {
      const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: url, token: "good" });
      const term = await sandbox.terminal();
      let calls = 0;
      term.onData(() => {
        calls++;
        throw new Error("listener broke");
      });
      term.write("exit\n");
      expect(await term.wait()).toBe(7);
      expect(calls).toBeGreaterThan(1);
    } finally {
      process.off("uncaughtException", onError);
    }
  });
});
