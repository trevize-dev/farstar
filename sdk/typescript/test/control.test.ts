import { afterEach, beforeEach, describe, expect, it } from "vitest";

import {
  AuthenticationError,
  Farstar,
  FarstarError,
  NotFoundError,
  PermissionDeniedError,
  SandboxNotConnectedError,
  TokenExpiredError,
  WaitTimeoutError,
} from "../src/index.js";
import { type FakeServer, type RecordedRequest, SANDBOX, connectError, event, fakeToken, json, startServer } from "./helpers.js";

const HOUR = 3_600_000;

let relay: FakeServer;
let api: FakeServer;
/** Tokens the fake relay accepts. */
let valid: Set<string>;
/** How many tokens the fake control plane has minted. */
let minted: number;
let farstar: Farstar;
/** Sandboxes the fake control plane returns from GetSandbox before its default one. */
let polled: { [field: string]: unknown }[];

function sandboxJson(overrides: { [field: string]: unknown } = {}) {
  return {
    id: SANDBOX,
    state: "SANDBOX_STATE_RUNNING",
    connectionId: "con_1",
    provider: "e2b",
    image: "node:22",
    resources: { cpu: 2, memoryMb: 4096 },
    labels: { team: "web" },
    createdAt: "2026-11-27T10:00:00Z",
    relayUrl: relay.url,
    previewDomain: "preview.farstar.test",
    attempts: [{ connectionId: "con_0", provider: "daytona", error: "no capacity", errorKind: "capacity", duration: "1.5s" }],
    ...overrides,
  };
}

function rpcBody(req: RecordedRequest | undefined): unknown {
  return JSON.parse(req?.body.toString() ?? "null");
}

function rpcCalls(method: string): RecordedRequest[] {
  return api.requests.filter((r) => r.path.endsWith(`/${method}`));
}

beforeEach(async () => {
  valid = new Set();
  minted = 0;
  polled = [];
  relay = await startServer((req, res) => {
    const token = (req.headers.authorization ?? "").replace("Bearer ", "");
    if (!valid.has(token)) return json(res, 401, { error: "a valid sandbox token is required" });
    if (req.path.endsWith("/status")) return json(res, 200, { connected: true, classes: ["control", "data"] });
    if (req.path.endsWith("/agent/v1/info")) {
      return json(res, 200, { version: "1.2.3", hostname: "box", os: "linux", arch: "arm64" });
    }
    if (req.path.endsWith("/agent/v1/exec")) {
      res.writeHead(200).end(event("stdout", "ok") + event("exit", 0));
      return;
    }
    if (req.query.get("path") === "/offline") {
      return json(res, 503, { error: "sandbox agent is not connected to this relay" });
    }
    if (req.query.get("path") === "/forbidden") return json(res, 403, { error: "token lacks the files scope" });
    if (req.query.get("path") === "/gateway") return json(res, 502, { error: "EOF" });
    res.writeHead(200).end("content");
  });
  api = await startServer((req, res) => {
    if (req.headers.authorization !== "Bearer fs_key") {
      return connectError(res, 401, "unauthenticated", "invalid API key");
    }
    const method = req.path.split("/").pop();
    switch (method) {
      case "CreateSandbox": {
        const token = fakeToken(SANDBOX, new Date(Date.now() + HOUR), "created");
        valid.add(token);
        return json(res, 200, {
          sandbox: sandboxJson(),
          token,
          tokenExpiresAt: new Date(Date.now() + HOUR).toISOString(),
        });
      }
      case "GetSandbox": {
        const body = rpcBody(req);
        if (typeof body === "object" && body !== null && "id" in body && body.id === "missing") {
          return connectError(res, 404, "not_found", "sandbox missing not found");
        }
        return json(res, 200, { sandbox: sandboxJson(polled.shift()) });
      }
      case "ListSandboxes": {
        const body = rpcBody(req);
        if (typeof body === "object" && body !== null && "labels" in body && JSON.stringify(body.labels) === '{"loop":"yes"}') {
          return json(res, 200, { sandboxes: [sandboxJson()], nextPageToken: "same" });
        }
        const second = typeof body === "object" && body !== null && "pageToken" in body && body.pageToken === "p2";
        return json(
          res,
          200,
          second
            ? { sandboxes: [sandboxJson({ id: "sbxthree03" })] }
            : { sandboxes: [sandboxJson(), sandboxJson({ id: "sbxtwo0002" })], nextPageToken: "p2" },
        );
      }
      case "CreateSandboxToken": {
        minted++;
        const token = fakeToken(SANDBOX, new Date(Date.now() + HOUR), `minted${minted}`);
        valid.add(token);
        return json(res, 200, { token, expiresAt: new Date(Date.now() + HOUR).toISOString() });
      }
      case "StopSandbox":
        return connectError(res, 400, "failed_precondition", "provider e2b cannot stop sandboxes");
      case "StartSandbox":
        return json(res, 200, { sandbox: sandboxJson({ state: "SANDBOX_STATE_RUNNING" }) });
      case "DeleteSandbox":
        return json(res, 200, {});
      case "CreateSnapshot":
        return json(res, 200, {
          snapshot: { id: "snap_1", name: "before-deploy", sandboxId: SANDBOX, includesMemory: true, createdAt: "2026-11-27T11:00:00Z" },
        });
      case "ListConnections":
        return json(res, 200, {
          connections: [
            {
              id: "con_1",
              name: "main",
              provider: "e2b",
              priority: 1,
              health: "CONNECTION_HEALTH_HEALTHY",
              capabilities: { customImage: true, maxLifetime: "86400s", regions: ["us"] },
            },
          ],
        });
      case "UpdateConnection":
        return json(res, 200, { connection: { id: "con_1", name: "main", provider: "e2b", priority: 5 } });
      case "PutSecret":
        return json(res, 200, { secret: { name: "GH", hosts: ["api.github.com"], env: "GH_TOKEN", placeholder: "fsp_x" } });
      case "ListSecretVersions":
        return json(res, 200, { versions: [{ version: 2, current: true }, { version: 1 }] });
      case "RollbackSecret":
        return json(res, 200, { secret: { name: "GH", placeholder: "fsp_x", version: 3 } });
      case "PutSecretStore":
        return json(res, 200, {
          store: { name: "vault", kind: "vault", vault: { address: "https://vault.example.com", authMethod: "approle" }, cacheTtl: "30s" },
        });
      case "TestSecretStore":
        return json(res, 200, { ok: false, error: "vault: the credentials were refused" });
      case "CreateConnection":
        return json(res, 200, { connection: { id: "con_2", name: "local", provider: "docker" } });
      case "GetUsage":
        return json(res, 200, {
          start: "2026-11-01T00:00:00Z",
          end: "2026-12-01T00:00:00Z",
          sandboxSeconds: "45090",
          sandboxes: 7,
          connections: [
            { connectionId: "con_1", provider: "e2b", sandboxSeconds: "45000", sandboxes: 6 },
            { connectionId: "con_2", provider: "docker", sandboxSeconds: "90", sandboxes: 1 },
          ],
        });
      case "PublishPort":
        return json(res, 200, {
          publicPort: {
            sandboxId: SANDBOX,
            port: 3000,
            label: "ppabc",
            url: "https://route.example.net/ppabc",
            createdAt: "2026-11-28T10:00:00Z",
          },
        });
      case "ListPublicPorts":
        return json(res, 200, { publicPorts: [{ sandboxId: SANDBOX, port: 3000, label: "ppabc", url: "https://x.test" }] });
      case "UnpublishPort":
        return json(res, 200, {});
      case "PutPool":
        return json(res, 200, { pool: { name: "warm", connectionId: "con_1", image: "node:22", size: 3, ready: 1, maxAge: "1800s" } });
      default:
        return connectError(res, 404, "unimplemented", `unknown method ${method}`);
    }
  });
  farstar = new Farstar({ apiKey: "fs_key", baseUrl: `${api.url}/` });
});

afterEach(async () => {
  await relay.close();
  await api.close();
});

describe("control plane", () => {
  it("creates a sandbox with the options mapped onto the request", async () => {
    const sandbox = await farstar.sandboxes.create({
      image: "node:22",
      resources: { cpu: 2, memoryMb: 4096 },
      env: { NODE_ENV: "test" },
      labels: { team: "web" },
      connections: ["main", "backup"],
      lifetime: "30m",
      autoStopAfter: 90,
      secrets: ["GH"],
      allowedHosts: ["registry.npmjs.org", "*.example.com"],
      pool: "warm",
      idempotencyKey: "job-42",
      wait: false,
    });
    const req = rpcCalls("CreateSandbox")[0];
    expect(req?.path).toBe("/farstar.v1.SandboxService/CreateSandbox");
    expect(req?.headers.authorization).toBe("Bearer fs_key");
    expect(rpcBody(req)).toEqual({
      image: "node:22",
      resources: { cpu: 2, memoryMb: 4096 },
      env: { NODE_ENV: "test" },
      labels: { team: "web" },
      connections: ["main", "backup"],
      lifetime: "1800s",
      autoStopAfter: "90s",
      secrets: ["GH"],
      allowedHosts: ["registry.npmjs.org", "*.example.com"],
      pool: "warm",
      idempotencyKey: "job-42",
      noWait: true,
    });

    expect(sandbox.id).toBe(SANDBOX);
    expect(sandbox.state).toBe("running");
    expect(sandbox.relayUrl).toBe(relay.url);
    expect(sandbox.info).toMatchObject({
      provider: "e2b",
      resources: { cpu: 2, memoryMb: 4096 },
      labels: { team: "web" },
      createdAt: new Date("2026-11-27T10:00:00Z"),
      expiresAt: undefined,
      previewScheme: "https",
      allowedHosts: [],
      attempts: [{ connectionId: "con_0", provider: "daytona", error: "no capacity", errorKind: "capacity", durationSeconds: 1.5 }],
    });

    // The token from the create response is used as is: nothing is minted.
    expect(await sandbox.exec("true")).toEqual({ stdout: "ok", stderr: "", exitCode: 0 });
    expect(minted).toBe(0);
  });

  it("lists sandboxes across pages and honours the limit", async () => {
    const all = await farstar.sandboxes.list({ labels: { team: "web" } });
    expect(all.map((s) => s.id)).toEqual([SANDBOX, "sbxtwo0002", "sbxthree03"]);
    expect(rpcBody(rpcCalls("ListSandboxes")[1])).toEqual({ labels: { team: "web" }, pageToken: "p2" });

    const one = await farstar.sandboxes.list({ limit: 1 });
    expect(one.map((s) => s.id)).toEqual([SANDBOX]);
    expect(rpcCalls("ListSandboxes")).toHaveLength(3);
  });

  it("validates the limit and stops on a repeated page token", async () => {
    expect(await farstar.sandboxes.list({ limit: 0 })).toEqual([]);
    expect(rpcCalls("ListSandboxes")).toHaveLength(0);
    for (const limit of [-1, 1.5, Number.NaN]) {
      await expect(farstar.sandboxes.list({ limit })).rejects.toMatchObject({ code: "invalid_argument" });
    }
    expect(await farstar.sandboxes.list({ labels: { loop: "yes" } })).toHaveLength(2);
    expect(rpcCalls("ListSandboxes")).toHaveLength(2);
  });

  it("publishes, lists and unpublishes public ports, keeping the URL as given", async () => {
    const pub = await farstar.publicPorts.publish(SANDBOX, 3000);
    expect(pub).toEqual({
      sandboxId: SANDBOX,
      port: 3000,
      label: "ppabc",
      url: "https://route.example.net/ppabc",
      createdAt: new Date("2026-11-28T10:00:00Z"),
    });
    expect(rpcBody(rpcCalls("PublishPort")[0])).toEqual({ sandboxId: SANDBOX, port: 3000 });
    const list = await farstar.publicPorts.list({ sandboxId: SANDBOX });
    expect(list.map((p) => p.url)).toEqual(["https://x.test"]);
    expect(rpcBody(rpcCalls("ListPublicPorts")[0])).toEqual({ sandboxId: SANDBOX });
    await farstar.publicPorts.list();
    expect(rpcBody(rpcCalls("ListPublicPorts")[1])).toEqual({});
    await farstar.publicPorts.unpublish(SANDBOX, 3000);
    expect(rpcBody(rpcCalls("UnpublishPort")[0])).toEqual({ sandboxId: SANDBOX, port: 3000 });
    await expect(farstar.publicPorts.publish(SANDBOX, 0)).rejects.toMatchObject({ code: "invalid_argument" });
  });

  it("rejects an empty or malformed API URL, an empty token and a bad timeout", () => {
    for (const baseUrl of ["", "   ", "api.example.com", "ftp://x"]) {
      expect(() => new Farstar({ apiKey: "k", baseUrl }), baseUrl).toThrow(FarstarError);
    }
    expect(() => new Farstar({ apiKey: "k", baseUrl: api.url, timeout: 0 })).toThrow(FarstarError);
    expect(() => Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "" })).toThrow(/token is empty/);
    expect(() => Farstar.connect({ id: "", relayUrl: relay.url, token: "t" })).toThrow(/ID is empty/);
  });

  it("runs lifecycle calls and returns plain objects", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    await sandbox.start();
    expect(await sandbox.snapshot("before-deploy")).toEqual({
      id: "snap_1",
      name: "before-deploy",
      sandboxId: SANDBOX,
      connectionId: "",
      provider: "",
      includesMemory: true,
      createdAt: new Date("2026-11-27T11:00:00Z"),
    });
    expect(rpcBody(rpcCalls("CreateSnapshot")[0])).toEqual({ sandboxId: SANDBOX, name: "before-deploy" });
    await sandbox.delete();
    expect(sandbox.state).toBe("deleted");
    expect(rpcBody(rpcCalls("DeleteSandbox")[0])).toEqual({ id: SANDBOX });
  });

  it("wraps connections, secrets and pools", async () => {
    expect(await farstar.connections.list()).toEqual([
      {
        id: "con_1",
        name: "main",
        provider: "e2b",
        priority: 1,
        health: "healthy",
        createdAt: undefined,
        capabilities: {
          customImage: true,
          stop: false,
          snapshot: false,
          memorySnapshot: false,
          fork: false,
          nativeEgressPolicy: false,
          gpu: false,
          maxLifetimeSeconds: 86400,
          regions: ["us"],
        },
      },
    ]);
    await farstar.connections.update("con_1", { priority: 0 });
    // priority is an optional field: an explicit zero must still be sent.
    expect(rpcBody(rpcCalls("UpdateConnection")[0])).toEqual({ id: "con_1", priority: 0 });

    const secret = await farstar.secrets.put("GH", { value: "ghp_x", hosts: ["api.github.com"], env: "GH_TOKEN" });
    expect(secret).toMatchObject({ name: "GH", placeholder: "fsp_x" });
    expect(rpcBody(rpcCalls("PutSecret")[0])).toEqual({ name: "GH", value: "ghp_x", hosts: ["api.github.com"], env: "GH_TOKEN" });

    const pool = await farstar.pools.put("warm", { connection: "main", image: "node:22", size: 3, maxAge: "30m" });
    expect(pool).toMatchObject({ name: "warm", size: 3, ready: 1, maxAgeSeconds: 1800 });
    expect(rpcBody(rpcCalls("PutPool")[0])).toEqual({ name: "warm", connection: "main", image: "node:22", size: 3, maxAge: "1800s" });
  });

  it("wraps secret versions, references and stores", async () => {
    await farstar.secrets.put("REF", {
      reference: { store: "vault", path: "ci/github", key: "token" },
      hosts: ["api.github.com"],
      header: { format: "bearer" },
      description: "CI token",
    });
    expect(rpcBody(rpcCalls("PutSecret")[0])).toEqual({
      name: "REF",
      hosts: ["api.github.com"],
      description: "CI token",
      reference: { store: "vault", path: "ci/github", key: "token" },
      headerFormat: "HEADER_FORMAT_BEARER",
    });
    expect(await farstar.secrets.versions("GH")).toEqual([
      { version: 2, current: true, createdAt: undefined },
      { version: 1, current: false, createdAt: undefined },
    ]);
    expect((await farstar.secrets.rollback("GH", 1)).version).toBe(3);
    expect(rpcBody(rpcCalls("RollbackSecret")[0])).toEqual({ name: "GH", version: 1 });

    const store = await farstar.secretStores.putVault("vault", {
      address: "https://vault.example.com",
      auth: { roleId: "r", secretId: "s" },
      cacheTtl: "30s",
    });
    expect(store).toMatchObject({ name: "vault", kind: "vault", cacheTtlSeconds: 30 });
    expect(rpcBody(rpcCalls("PutSecretStore")[0])).toEqual({
      name: "vault",
      vault: { address: "https://vault.example.com", authMethod: "approle" },
      vaultCredentials: { roleId: "r", secretId: "s" },
      cacheTtl: "30s",
    });
    expect(await farstar.secretStores.test("vault")).toEqual({ ok: false, error: "vault: the credentials were refused" });
  });

  it("reports the allowed hosts of a sandbox", async () => {
    polled.push({ allowedHosts: ["registry.npmjs.org", "*.example.com"] });
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    expect(sandbox.info?.allowedHosts).toEqual(["registry.npmjs.org", "*.example.com"]);
  });

  it("creates a connection without credentials", async () => {
    const connection = await farstar.connections.create({ name: "local", provider: "docker" });
    expect(connection).toMatchObject({ id: "con_2", name: "local", provider: "docker" });
    expect(rpcBody(rpcCalls("CreateConnection")[0])).toEqual({ name: "local", provider: "docker" });
  });

  it("reports usage in total and per connection", async () => {
    const usage = await farstar.usage.get({ start: new Date("2026-11-01T00:00:00Z"), end: new Date("2026-12-01T00:00:00Z") });
    const req = rpcCalls("GetUsage")[0];
    expect(req?.path).toBe("/farstar.v1.UsageService/GetUsage");
    expect(rpcBody(req)).toEqual({ start: "2026-11-01T00:00:00Z", end: "2026-12-01T00:00:00Z" });
    expect(usage).toEqual({
      start: new Date("2026-11-01T00:00:00Z"),
      end: new Date("2026-12-01T00:00:00Z"),
      sandboxSeconds: 45090,
      sandboxes: 7,
      connections: [
        { connectionId: "con_1", provider: "e2b", sandboxSeconds: 45000, sandboxes: 6 },
        { connectionId: "con_2", provider: "docker", sandboxSeconds: 90, sandboxes: 1 },
      ],
    });

    // Without options the period is left to the server.
    await farstar.usage.get();
    expect(rpcBody(rpcCalls("GetUsage")[1])).toEqual({});
  });

  it("requires an API key", () => {
    const saved = process.env.FARSTAR_API_KEY;
    delete process.env.FARSTAR_API_KEY;
    try {
      expect(() => new Farstar()).toThrow(AuthenticationError);
      process.env.FARSTAR_API_KEY = "from-env";
      expect(() => new Farstar()).not.toThrow();
    } finally {
      if (saved === undefined) delete process.env.FARSTAR_API_KEY;
      else process.env.FARSTAR_API_KEY = saved;
    }
  });
});

describe("error mapping", () => {
  it("maps control-plane errors to typed errors", async () => {
    const missing = await farstar.sandboxes.get("missing").catch((e: unknown) => e);
    expect(missing).toBeInstanceOf(NotFoundError);
    expect(missing).toMatchObject({ code: "not_found", status: 404, message: "sandbox missing not found" });

    const unauth = await new Farstar({ apiKey: "wrong", baseUrl: api.url }).sandboxes.get(SANDBOX).catch((e: unknown) => e);
    expect(unauth).toBeInstanceOf(AuthenticationError);
    expect(unauth).toMatchObject({ code: "unauthenticated", status: 401, message: "invalid API key" });

    const sandbox = await farstar.sandboxes.get(SANDBOX);
    const stop = await sandbox.stop().catch((e: unknown) => e);
    expect(stop).toBeInstanceOf(FarstarError);
    expect(stop).toMatchObject({ code: "failed_precondition", message: "provider e2b cannot stop sandboxes" });
  });

  it("maps an unreachable control plane to a network or unavailable error", async () => {
    const dead = new Farstar({ apiKey: "k", baseUrl: "http://127.0.0.1:1" });
    const err = await dead.sandboxes.get(SANDBOX).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(FarstarError);
    expect(err).toMatchObject({ code: expect.stringMatching(/^(unavailable|network_error|unknown)$/) });
  });

  it("maps relay statuses to typed errors", async () => {
    const sandbox = await farstar.sandboxes.create();
    const offline = await sandbox.files.read("/offline").catch((e: unknown) => e);
    expect(offline).toBeInstanceOf(SandboxNotConnectedError);
    expect(offline).toMatchObject({ code: "sandbox_not_connected", status: 503 });

    const forbidden = await sandbox.files.read("/forbidden").catch((e: unknown) => e);
    expect(forbidden).toBeInstanceOf(PermissionDeniedError);
    expect(forbidden).toMatchObject({ message: "token lacks the files scope" });

    await expect(sandbox.files.read("/gateway")).rejects.toMatchObject({ code: "unavailable", status: 502 });
  });

  it("maps an unreachable relay to a network error", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: "http://127.0.0.1:1", token: "t" });
    await expect(sandbox.status()).rejects.toMatchObject({ code: "network_error" });
  });

  it("says when a call needs an API key", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t" });
    for (const call of [() => sandbox.stop(), () => sandbox.delete(), () => sandbox.snapshot(), () => sandbox.refresh()]) {
      await expect(call()).rejects.toMatchObject({ code: "api_key_required" });
    }
    expect(() => sandbox.previewUrl(3000)).toThrow(/preview domain/);
  });
});

describe("sandbox tokens", () => {
  it("mints a token on first use for a sandbox fetched by ID, once for concurrent calls", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    expect(minted).toBe(0);
    const [status, info, text] = await Promise.all([sandbox.status(), sandbox.agentInfo(), sandbox.files.readText("/a")]);
    expect(status).toEqual({ connected: true, classes: ["control", "data"] });
    expect(info).toEqual({ version: "1.2.3", hostname: "box", os: "linux", arch: "arm64" });
    expect(text).toBe("content");
    expect(minted).toBe(1);
    expect(rpcBody(rpcCalls("CreateSandboxToken")[0])).toEqual({ sandboxId: SANDBOX, scopes: ["exec", "files", "ports"] });
    await sandbox.status();
    expect(minted).toBe(1);
  });

  it("refreshes once when concurrent requests are all rejected", async () => {
    const sandbox = await farstar.sandboxes.create();
    valid.clear();
    const results = await Promise.all([sandbox.status(), sandbox.status(), sandbox.status(), sandbox.status()]);
    expect(results.every((r) => r.connected)).toBe(true);
    expect(minted).toBe(1);
    // A later rejection of the replaced token does not mint again either.
    await sandbox.status();
    expect(minted).toBe(1);
  });

  it("refreshes and retries when the relay rejects the token", async () => {
    const sandbox = await farstar.sandboxes.create();
    valid.clear(); // the relay no longer accepts the token from create
    expect(await sandbox.exec("true")).toMatchObject({ stdout: "ok", exitCode: 0 });
    expect(minted).toBe(1);
    const execs = relay.requests.filter((r) => r.path.endsWith("/exec"));
    expect(execs).toHaveLength(2);
    expect(execs[0]?.headers.authorization).toContain(".created");
    expect(execs[1]?.headers.authorization).toContain(".minted1");
    // The retried request carries the same body.
    expect(execs[1]?.body.toString()).toBe(execs[0]?.body.toString());
  });

  it("gives up after one refresh when the relay still rejects the token", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    await sandbox.status();
    api.requests.length = 0;
    const realAdd = valid.add.bind(valid);
    valid.add = () => valid; // freshly minted tokens are not accepted either
    valid.clear();
    const err = await sandbox.status().catch((e: unknown) => e);
    valid.add = realAdd;
    expect(err).toBeInstanceOf(AuthenticationError);
    expect(err).not.toBeInstanceOf(TokenExpiredError);
    expect(rpcCalls("CreateSandboxToken")).toHaveLength(1);
  });

  it("refreshes ahead of time when the token is about to expire", async () => {
    const soon = fakeToken(SANDBOX, new Date(Date.now() + 5_000), "soon");
    valid.add(soon);
    let calls = 0;
    const sandbox = Farstar.connect({
      id: SANDBOX,
      relayUrl: relay.url,
      token: soon,
      refreshToken: async () => {
        calls++;
        const next = fakeToken(SANDBOX, new Date(Date.now() + HOUR), "fromcallback");
        valid.add(next);
        return next;
      },
    });
    await sandbox.status();
    await sandbox.status();
    expect(calls).toBe(1);
    expect(relay.requests.map((r) => r.headers.authorization?.split(".").pop())).toEqual(["fromcallback", "fromcallback"]);
  });

  it("throws TokenExpiredError without an API key or refresh callback", async () => {
    const expired = fakeToken(SANDBOX, new Date(Date.now() - 1_000));
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: expired });
    const err = await sandbox.exec("true").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(TokenExpiredError);
    expect(err).toBeInstanceOf(AuthenticationError);
    expect(err).toMatchObject({ code: "token_expired", status: 401 });
    expect(relay.requests).toHaveLength(0);
  });

  it("uses a nearly expired token while it lasts when it cannot refresh", async () => {
    const soon = fakeToken(SANDBOX, new Date(Date.now() + 5_000));
    valid.add(soon);
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: soon });
    expect((await sandbox.status()).connected).toBe(true);
  });

  it("reports a rejected opaque token as an authentication error", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "opaque" });
    const err = await sandbox.status().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(AuthenticationError);
    expect(err).not.toBeInstanceOf(TokenExpiredError);
    expect(err).toMatchObject({ message: "a valid sandbox token is required", status: 401 });
  });

  it("mints tokens on request", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    const { token, expiresAt } = await sandbox.createToken({ scopes: ["files"], ttl: "15m" });
    expect(token).toContain("fst1.");
    expect(expiresAt).toBeInstanceOf(Date);
    expect(rpcBody(rpcCalls("CreateSandboxToken")[0])).toEqual({ sandboxId: SANDBOX, scopes: ["files"], ttl: "900s" });
  });
});

describe("waitUntilRunning", () => {
  it("polls until the sandbox is running and keeps what it learned", async () => {
    const sandbox = await farstar.sandboxes.create({ image: "node:22", wait: false });
    polled.push(
      { state: "SANDBOX_STATE_PENDING", relayUrl: "" },
      { state: "SANDBOX_STATE_PROVISIONING", relayUrl: "" },
      { state: "SANDBOX_STATE_RUNNING", previewScheme: "http" },
    );
    const info = await sandbox.waitUntilRunning({ interval: 0.001 });
    expect(info.state).toBe("running");
    expect(sandbox.state).toBe("running");
    expect(rpcCalls("GetSandbox")).toHaveLength(3);
    expect(sandbox.previewUrl(3000)).toBe(`http://3000-${SANDBOX}.preview.farstar.test`);
  });

  it("returns at once for a sandbox that is already running", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    await sandbox.waitUntilRunning();
    expect(rpcCalls("GetSandbox")).toHaveLength(2);
  });

  it("throws when the sandbox failed or was deleted", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    polled.push({ state: "SANDBOX_STATE_PENDING" }, { state: "SANDBOX_STATE_FAILED", error: "no capacity anywhere" });
    const err = await sandbox.waitUntilRunning({ interval: 0.001 }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(FarstarError);
    expect(err).not.toBeInstanceOf(WaitTimeoutError);
    expect(err).toMatchObject({ code: "failed_precondition", message: `Sandbox ${SANDBOX} is failed: no capacity anywhere` });
    expect(sandbox.state).toBe("failed");

    polled.push({ state: "SANDBOX_STATE_DELETED" });
    await expect(sandbox.waitUntilRunning()).rejects.toMatchObject({ message: `Sandbox ${SANDBOX} is deleted` });
  });

  it("throws WaitTimeoutError when the timeout passes first", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    for (let i = 0; i < 100; i++) polled.push({ state: "SANDBOX_STATE_PENDING" });
    const err = await sandbox.waitUntilRunning({ timeout: 0.02, interval: 0.005 }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(WaitTimeoutError);
    expect(err).toMatchObject({ code: "wait_timeout", message: `Sandbox ${SANDBOX} is still pending after 0.02s.` });
    expect(polled.length).toBeGreaterThan(90);
  });

  it("checks once more at the deadline when the interval is longer than what is left", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    polled.push({ state: "SANDBOX_STATE_PENDING" });
    const started = performance.now();
    const info = await sandbox.waitUntilRunning({ timeout: 0.05, interval: 10 });
    expect(info.state).toBe("running");
    expect(performance.now() - started).toBeLessThan(2000);
  });

  it("rejects an interval of zero or less", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    polled.push({ state: "SANDBOX_STATE_PENDING" });
    await expect(sandbox.waitUntilRunning({ interval: 0 })).rejects.toMatchObject({ code: "invalid_argument" });
  });

  it("stops when the signal is aborted", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    for (let i = 0; i < 100; i++) polled.push({ state: "SANDBOX_STATE_PENDING" });
    const controller = new AbortController();
    const reason = new Error("gave up");
    setTimeout(() => controller.abort(reason), 20);
    await expect(sandbox.waitUntilRunning({ interval: 10, signal: controller.signal })).rejects.toBe(reason);
  });

  it("needs an API key", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t" });
    await expect(sandbox.waitUntilRunning()).rejects.toMatchObject({ code: "api_key_required" });
  });
});

describe("preview URLs", () => {
  it("builds the URL from the port, sandbox ID and preview domain", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    expect(sandbox.previewUrl(3000)).toBe(`https://3000-${SANDBOX}.preview.farstar.test`);
    expect(sandbox.previewUrl(8080, { token: false })).toBe(`https://8080-${SANDBOX}.preview.farstar.test`);
    expect(minted).toBe(0);
  });

  it("mints a ports-only token for a shareable link", async () => {
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    const link = new URL(await sandbox.previewUrl(3000, { token: true, ttl: "10m" }));
    expect(link.origin).toBe(`https://3000-${SANDBOX}.preview.farstar.test`);
    expect(link.pathname).toBe("/");
    expect(link.searchParams.get("farstar_token")).toContain(".minted1");
    expect(rpcBody(rpcCalls("CreateSandboxToken")[0])).toEqual({ sandboxId: SANDBOX, scopes: ["ports"], ttl: "600s" });
  });

  it("uses the preview scheme the sandbox reports", async () => {
    polled.push({ previewScheme: "http", previewDomain: "preview.localhost:8080" });
    const sandbox = await farstar.sandboxes.get(SANDBOX);
    expect(sandbox.info?.previewScheme).toBe("http");
    expect(sandbox.previewUrl(3000)).toBe(`http://3000-${SANDBOX}.preview.localhost:8080`);
    const link = new URL(await sandbox.previewUrl(3000, { token: true }));
    expect(link.protocol).toBe("http:");
    expect(link.searchParams.get("farstar_token")).toContain(".minted1");

    // refresh() picks up a change; an older server sends no scheme, which means https.
    await sandbox.refresh();
    expect(sandbox.info?.previewScheme).toBe("https");
    expect(sandbox.previewUrl(3000)).toBe(`https://3000-${SANDBOX}.preview.farstar.test`);
  });

  it("takes the preview scheme of a sandbox attached with a token", () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t", previewDomain: "preview.localhost", previewScheme: "http" });
    expect(sandbox.previewUrl(5173)).toBe(`http://5173-${SANDBOX}.preview.localhost`);
  });

  it("honours an explicit scheme and port in the preview domain", () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t", previewDomain: "http://preview.localhost:8080/" });
    expect(sandbox.previewUrl(5173)).toBe(`http://5173-${SANDBOX}.preview.localhost:8080`);
  });

  it("refuses a preview domain or sandbox ID that would point the link elsewhere", () => {
    const bad = [
      "evil.test?x=",
      "evil.test#",
      "user@evil.test",
      "p.test@evil.test",
      "p.test/evil",
      "https://evil.test/x",
      "p.test:99999",
      "p.test:",
      "p..test",
      "-p.test",
      "p_test.example",
    ];
    for (const previewDomain of bad) {
      const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t", previewDomain });
      expect(() => sandbox.previewUrl(3000), previewDomain).toThrow(/Invalid preview domain/);
    }
    for (const id of ["evil.test#", "abc", "UPPERCASE1", "a@b.example"]) {
      const sandbox = Farstar.connect({ id, relayUrl: relay.url, token: "t", previewDomain: "p.test" });
      expect(() => sandbox.previewUrl(3000), id).toThrow(/Invalid sandbox ID/);
    }
    const ok = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t", previewDomain: "HTTPS://P.Test." });
    expect(ok.previewUrl(3000)).toBe(`https://3000-${SANDBOX}.p.test`);
  });

  it("rejects invalid ports", () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t", previewDomain: "p.test" });
    for (const port of [0, 65536, 3000.5, Number.NaN]) {
      expect(() => sandbox.previewUrl(port)).toThrow(FarstarError);
    }
  });

  it("cannot mint a link without an API key", async () => {
    const sandbox = Farstar.connect({ id: SANDBOX, relayUrl: relay.url, token: "t", previewDomain: "p.test" });
    await expect(sandbox.previewUrl(3000, { token: true })).rejects.toMatchObject({ code: "api_key_required" });
  });
});
