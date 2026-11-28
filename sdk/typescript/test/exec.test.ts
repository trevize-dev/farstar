import { afterEach, describe, expect, it } from "vitest";

import { readLines } from "../src/exec.js";
import { CommandTimeoutError, type ExecEvent, Farstar, FarstarError } from "../src/index.js";
import { type FakeServer, type Handler, SANDBOX, event, sleep, startServer } from "./helpers.js";

let server: FakeServer | undefined;

afterEach(async () => {
  await server?.close();
  server = undefined;
});

async function sandboxWith(handler: Handler) {
  server = await startServer(handler);
  return Farstar.connect({ id: SANDBOX, relayUrl: server.url, token: "tok" });
}

/** Serves an exec stream as the given raw chunks, flushed one at a time. */
function stream(chunks: (string | Buffer)[]): Handler {
  return async (_req, res) => {
    res.writeHead(200, { "Content-Type": "application/x-ndjson" });
    for (const chunk of chunks) {
      res.write(chunk);
      await sleep(5);
    }
    res.end();
  };
}

describe("exec", () => {
  it("collects stdout, stderr and the exit code", async () => {
    const sandbox = await sandboxWith(
      stream([event("stdout", "hello "), event("stderr", "warn\n"), event("stdout", "world\n"), event("exit", 3)]),
    );
    const result = await sandbox.exec("echo hello world");
    expect(result).toEqual({ stdout: "hello world\n", stderr: "warn\n", exitCode: 3 });
  });

  it("sends the request the agent expects", async () => {
    const sandbox = await sandboxWith(stream([event("exit", 0)]));
    await sandbox.exec("npm test", { cwd: "/work", env: { CI: "1" }, timeout: "1m", stdin: "in" });
    await sandbox.exec(["make", "-j4"], { timeout: 0.2 });

    const [first, second] = server?.requests ?? [];
    expect(first?.method).toBe("POST");
    expect(first?.path).toBe(`/v1/sandboxes/${SANDBOX}/agent/v1/exec`);
    expect(first?.headers.authorization).toBe("Bearer tok");
    expect(JSON.parse(first?.body.toString() ?? "")).toEqual({
      cmd: ["sh", "-c", "npm test"],
      cwd: "/work",
      env: { CI: "1" },
      stdin: Buffer.from("in").toString("base64"),
      timeout_seconds: 60,
    });
    // An array runs as given, and a sub-second timeout rounds up to the agent's whole seconds.
    expect(JSON.parse(second?.body.toString() ?? "")).toEqual({ cmd: ["make", "-j4"], timeout_seconds: 1 });
  });

  it("parses events split across chunk boundaries", async () => {
    const all = event("stdout", "one") + event("stderr", "two") + event("stdout", "three") + event("exit", 0);
    // Cut the stream at awkward places: inside a JSON line, and right before a newline.
    const cuts = [7, 30, all.indexOf("\n"), all.indexOf("\n") + 1, all.length - 5];
    const chunks: string[] = [];
    let from = 0;
    for (const cut of [...cuts].sort((a, b) => a - b)) {
      chunks.push(all.slice(from, cut));
      from = cut;
    }
    chunks.push(all.slice(from));
    const sandbox = await sandboxWith(stream(chunks));

    const events: ExecEvent[] = [];
    for await (const ev of sandbox.execStream(["x"])) events.push(ev);
    expect(events.map((e) => (e.type === "exit" ? `exit:${e.exitCode}` : `${e.type}:${e.text}`))).toEqual([
      "stdout:one",
      "stderr:two",
      "stdout:three",
      "exit:0",
    ]);
  });

  it("parses a stream delivered one byte at a time", async () => {
    const all = Buffer.from(event("stdout", "héllo") + event("exit", 0));
    const sandbox = await sandboxWith(async (_req, res) => {
      res.writeHead(200);
      for (const byte of all) {
        res.write(Buffer.from([byte]));
        await new Promise((resolve) => setImmediate(resolve));
      }
      res.end();
    });
    expect(await sandbox.exec(["x"])).toEqual({ stdout: "héllo", stderr: "", exitCode: 0 });
  });

  it("decodes base64 bytes, including a character split across two events", async () => {
    const euro = Buffer.from("€"); // three bytes
    const binary = new Uint8Array([0, 255, 10, 128]);
    const sandbox = await sandboxWith(
      stream([
        event("stdout", euro.subarray(0, 1)),
        event("stdout", euro.subarray(1)),
        event("stderr", binary),
        event("exit", 0),
      ]),
    );
    const events: ExecEvent[] = [];
    for await (const ev of sandbox.execStream(["x"])) events.push(ev);
    const [a, b, c] = events;
    if (a?.type !== "stdout" || b?.type !== "stdout" || c?.type !== "stderr") throw new Error("unexpected events");
    expect(a.text + b.text).toBe("€");
    expect([...a.data, ...b.data]).toEqual([...euro]);
    expect([...c.data]).toEqual([...binary]);

    const result = await sandbox.exec(["x"]);
    expect(result.stdout).toBe("€");
  });

  it("accepts an exit event that is not newline-terminated, and an output event without data", async () => {
    const sandbox = await sandboxWith(stream(['{"type":"stdout","code":0}\n', '{"type":"exit","code":-1}']));
    expect(await sandbox.exec(["x"])).toEqual({ stdout: "", stderr: "", exitCode: -1 });
  });

  it("throws CommandTimeoutError when the agent reports a timeout by reason", async () => {
    // The message is free text; only the reason says it was a timeout.
    const sandbox = await sandboxWith(stream([event("stdout", "partial"), event("error", "killed after 1s", "timeout")]));
    const err = await sandbox.exec("sleep 60", { timeout: 1 }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(CommandTimeoutError);
    expect(err).toMatchObject({ code: "command_timeout", message: "The command timed out after 1s." });
  });

  it("recognises a timeout from an agent older than the reason field by its message", async () => {
    const sandbox = await sandboxWith(stream([event("stdout", "partial"), event("error", "command timed out")]));
    const err = await sandbox.exec("sleep 60", { timeout: "2s" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(CommandTimeoutError);
    expect(err).toMatchObject({ code: "command_timeout" });
  });

  it("does not take another reason for a timeout, whatever the message says", async () => {
    const sandbox = await sandboxWith(stream([event("error", "command timed out", "start_failed")]));
    const err = await sandbox.exec(["x"]).catch((e: unknown) => e);
    expect(err).not.toBeInstanceOf(CommandTimeoutError);
    expect(err).toMatchObject({ code: "command_failed" });
  });

  it("throws a command_failed error for an error event", async () => {
    const sandbox = await sandboxWith(stream([event("error", 'exec: "nope": executable file not found in $PATH')]));
    const err = await sandbox.exec(["nope"]).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(FarstarError);
    expect(err).not.toBeInstanceOf(CommandTimeoutError);
    expect(err).toMatchObject({ code: "command_failed", message: expect.stringContaining("executable file not found") });
  });

  it("throws when the stream ends without an exit event", async () => {
    const sandbox = await sandboxWith(stream([event("stdout", "cut off")]));
    await expect(sandbox.exec(["x"])).rejects.toMatchObject({
      code: "command_failed",
      message: expect.stringContaining("without an exit event"),
    });
  });

  it("throws on a line that is not an exec event", async () => {
    const sandbox = await sandboxWith(stream(["<html>bad gateway</html>\n"]));
    await expect(sandbox.exec(["x"])).rejects.toMatchObject({ code: "command_failed" });
  });

  it("rejects an empty command before sending anything", async () => {
    const sandbox = await sandboxWith(stream([event("exit", 0)]));
    await expect(sandbox.exec([])).rejects.toMatchObject({ code: "invalid_argument" });
    expect(server?.requests).toHaveLength(0);
  });
});

describe("exec cancellation", () => {
  /** A stream that sends one event and then stays open until the client goes away. */
  function hanging(onClose: () => void): Handler {
    return (_req, res, raw) => {
      raw.socket.on("close", onClose);
      res.writeHead(200);
      res.write(event("stdout", "started\n"));
    };
  }

  it("aborting the signal rejects and closes the connection, which kills the command", async () => {
    let closed = false;
    const sandbox = await sandboxWith(hanging(() => (closed = true)));
    const controller = new AbortController();
    const seen: string[] = [];
    const run = (async () => {
      for await (const ev of sandbox.execStream(["sleep", "60"], { signal: controller.signal })) {
        if (ev.type === "stdout") {
          seen.push(ev.text);
          controller.abort();
        }
      }
    })();
    const err = await run.catch((e: unknown) => e);
    expect(err).toBeInstanceOf(DOMException);
    expect(err).toMatchObject({ name: "AbortError" });
    expect(seen).toEqual(["started\n"]);
    await expect.poll(() => closed).toBe(true);
  });

  it("rejects with the signal's own reason", async () => {
    const sandbox = await sandboxWith(hanging(() => {}));
    const controller = new AbortController();
    const reason = new Error("user pressed stop");
    setTimeout(() => controller.abort(reason), 30);
    await expect(sandbox.exec(["sleep", "60"], { signal: controller.signal })).rejects.toBe(reason);
  });

  it("does not send a request for an already aborted signal", async () => {
    const sandbox = await sandboxWith(hanging(() => {}));
    await expect(sandbox.exec(["x"], { signal: AbortSignal.abort() })).rejects.toMatchObject({ name: "AbortError" });
    expect(server?.requests).toHaveLength(0);
  });

  it("leaving the loop early closes the connection", async () => {
    let closed = false;
    const sandbox = await sandboxWith(hanging(() => (closed = true)));
    for await (const ev of sandbox.execStream(["sleep", "60"])) {
      expect(ev.type).toBe("stdout");
      break;
    }
    await expect.poll(() => closed).toBe(true);
  });

  it("flushes a codepoint cut off at the end of the output before the exit event", async () => {
    const euro = Buffer.from("€");
    const sandbox = await sandboxWith(stream([event("stdout", euro.subarray(0, 2)), event("exit", 0)]));
    const events: ExecEvent[] = [];
    for await (const ev of sandbox.execStream(["x"])) events.push(ev);
    const texts = events.flatMap((ev) => (ev.type === "stdout" ? [ev.text] : []));
    expect(texts.join("")).toBe("\uFFFD");
    expect(events.at(-1)).toEqual({ type: "exit", exitCode: 0 });
  });

  it("reports output that is not base64 as a command failure, not a network error", async () => {
    const sandbox = await sandboxWith(stream(['{"type":"stdout","data":"***"}\n', event("exit", 0)]));
    await expect(sandbox.exec(["x"])).rejects.toMatchObject({ code: "command_failed" });
  });

  it("sends a one-second limit for a timeout of zero", async () => {
    const sandbox = await sandboxWith(stream([event("exit", 0)]));
    await sandbox.exec(["x"], { timeout: 0 });
    expect(JSON.parse(server?.requests[0]?.body.toString() ?? "")).toEqual({ cmd: ["x"], timeout_seconds: 1 });
  });

  it("readLines cancels the body when the consumer stops early", async () => {
    let cancelled = false;
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode("one\ntwo\n"));
      },
      cancel() {
        cancelled = true;
      },
    });
    for await (const line of readLines(body)) {
      expect(line).toBe("one");
      break;
    }
    expect(cancelled).toBe(true);
  });
});
