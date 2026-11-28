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
});
