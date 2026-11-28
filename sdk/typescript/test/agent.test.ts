import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { Farstar, type Sandbox } from "../src/index.js";
import { type FakeServer, SANDBOX, json, startServer } from "./helpers.js";

let server: FakeServer;
let sandbox: Sandbox;

beforeEach(async () => {
  server = await startServer((req, res) => {
    const route = `${req.method} ${req.path.replace(`/v1/sandboxes/${SANDBOX}`, "")}`;
    switch (route) {
      case "PUT /agent/v1/processes/opencode":
        return json(res, 200, {
          name: "opencode",
          state: "running",
          pid: 42,
          cmd: ["opencode", "serve"],
          cwd: "/work",
          restart: "always",
          env_keys: ["OPENCODE_PASSWORD"],
          restarts: 0,
          log: "/tmp/.farstar/processes/opencode.log",
        });
      case "GET /agent/v1/processes/opencode":
        return json(res, 200, { name: "opencode", state: "backoff", cmd: [], restart: "always", restarts: 3, exit_code: 1, log: "" });
      case "GET /agent/v1/processes":
        return json(res, 200, [{ name: "a", state: "running", cmd: [], restart: "never", restarts: 0, log: "" }]);
      case "GET /agent/v1/processes/opencode/logs":
        res.writeHead(200, { "Content-Type": "text/plain" }).end("line 1\nline 2\n");
        return;
      case "DELETE /agent/v1/processes/opencode":
      case "PUT /agent/v1/activity/holds/attached-me":
      case "DELETE /agent/v1/activity/holds/attached-me":
        res.writeHead(204).end();
        return;
      case "GET /agent/v1/activity":
        return json(res, 200, { busy: true, reasons: ["hold:attached-me"], last_active_at: "2026-01-02T03:04:05Z", idle_seconds: 0 });
      default:
        return json(res, 404, { error: "not found" });
    }
  });
  sandbox = Farstar.connect({ id: SANDBOX, relayUrl: server.url, token: "tok" });
});

afterEach(() => server.close());

describe("processes", () => {
  it("puts a spec with the agent's field names", async () => {
    const st = await sandbox.processes.put("opencode", {
      cmd: ["opencode", "serve"],
      cwd: "/work",
      env: { OPENCODE_PASSWORD: "pw" },
      restart: "always",
      keepAwake: false,
      activity: { kind: "opencode", url: "http://127.0.0.1:4096", username: "opencode", password: "pw" },
    });
    expect(st.state).toBe("running");
    expect(st.pid).toBe(42);
    expect(st.envKeys).toEqual(["OPENCODE_PASSWORD"]);
    const put = server.requests[0];
    expect(put?.headers["content-type"]).toBe("application/json");
    expect(put?.headers.authorization).toBe("Bearer tok");
    expect(JSON.parse(put?.body.toString() ?? "")).toEqual({
      cmd: ["opencode", "serve"],
      cwd: "/work",
      env: { OPENCODE_PASSWORD: "pw" },
      restart: "always",
      keep_awake: false,
      activity: { kind: "opencode", url: "http://127.0.0.1:4096", username: "opencode", password: "pw" },
    });
  });

  it("reads status, lists, reads logs and removes", async () => {
    const st = await sandbox.processes.get("opencode");
    expect(st).toMatchObject({ state: "backoff", restarts: 3, exitCode: 1 });
    expect((await sandbox.processes.list()).map((p) => p.name)).toEqual(["a"]);
    expect(await sandbox.processes.logs("opencode", { tail: 15 })).toBe("line 1\nline 2\n");
    expect(server.requests.at(-1)?.query.get("tail")).toBe("15");
    await sandbox.processes.remove("opencode");
    expect(server.requests.at(-1)?.method).toBe("DELETE");
  });

  it("refuses names that are not process names", async () => {
    await expect(sandbox.processes.get("../x")).rejects.toMatchObject({ code: "invalid_argument" });
    expect(server.requests).toHaveLength(0);
  });
});

describe("activity", () => {
  it("holds, reports and releases", async () => {
    await sandbox.activity.hold("attached-me", 180);
    expect(JSON.parse(server.requests[0]?.body.toString() ?? "")).toEqual({ ttl_seconds: 180 });
    const act = await sandbox.activity.get();
    expect(act.busy).toBe(true);
    expect(act.reasons).toEqual(["hold:attached-me"]);
    expect(act.lastActiveAt?.toISOString()).toBe("2026-01-02T03:04:05.000Z");
    await sandbox.activity.release("attached-me");
    expect(server.requests.at(-1)?.method).toBe("DELETE");
  });

  it("refuses a hold without a whole number of seconds", async () => {
    await expect(sandbox.activity.hold("x", 0.5)).rejects.toMatchObject({ code: "invalid_argument" });
  });
});

describe("relayToken", () => {
  it("returns the current token", async () => {
    expect(await sandbox.relayToken()).toBe("tok");
  });
});
