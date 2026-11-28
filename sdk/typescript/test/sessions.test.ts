import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { Farstar, NotFoundError } from "../src/index.js";
import { type FakeServer, type RecordedRequest, SANDBOX, connectError, json, startServer } from "./helpers.js";

let api: FakeServer;
let farstar: Farstar;

const sessionJson = {
  id: "ses_1",
  name: "fix-login",
  state: "SESSION_STATE_STOPPED",
  sandboxId: SANDBOX,
  sandboxState: "SANDBOX_STATE_STOPPED",
  tool: "opencode",
  toolConfig: { port: "4096", process: "opencode" },
  source: { repo: "github.com/acme/app", repoPath: "/home/me/app", host: "laptop", baseBranch: "main", baseCommit: "abc" },
  directory: "/home/me/app",
  branch: "main",
  environment: "app",
  autoStopAfter: "1800s",
  activity: { busy: false, reasons: [], lastActiveAt: "2026-11-27T10:00:00Z", checkedAt: "2026-11-27T10:30:00Z" },
  stopReason: "idle",
  canStop: true,
  connectionId: "con_1",
  provider: "docker",
  createdAt: "2026-11-27T09:00:00Z",
};

const environmentJson = {
  id: "env_1",
  name: "app",
  repo: "github.com/acme/app",
  snapshotId: "snp_1",
  connectionId: "con_1",
  provider: "docker",
  recipe: 'image = "node:22"\n',
  recipePath: ".farstar/environment.toml",
  recipeHash: "h1",
  image: "node:22",
  baseCommit: "abc",
  tools: { opencode: "2.4.1" },
  ports: [4096],
  autoStopAfter: "600s",
  directory: "/home/me/app",
  builtAt: "2026-11-27T08:00:00Z",
  buildDuration: "42.5s",
};

function body(req: RecordedRequest | undefined): unknown {
  return JSON.parse(req?.body.toString() ?? "null");
}

function calls(method: string): RecordedRequest[] {
  return api.requests.filter((r) => r.path === `/farstar.v1.${method.split(".")[0]}/${method.split(".")[1]}`);
}

beforeEach(async () => {
  api = await startServer((req, res) => {
    const method = req.path.split("/").pop();
    switch (method) {
      case "CreateSession":
        return json(res, 200, {
          session: { ...sessionJson, state: "SESSION_STATE_RUNNING", sandboxState: "SANDBOX_STATE_RUNNING", stopReason: "" },
          createdSandbox: { id: SANDBOX },
          token: "tok_created",
          tokenExpiresAt: "2026-11-27T11:00:00Z",
        });
      case "GetSession": {
        const b = body(req);
        if (typeof b === "object" && b !== null && "id" in b && b.id === "missing") {
          return connectError(res, 404, "not_found", 'session "missing" not found');
        }
        return json(res, 200, { session: sessionJson });
      }
      case "ListSessions":
        return json(res, 200, { sessions: [sessionJson] });
      case "UpdateSession":
        return json(res, 200, { session: { ...sessionJson, toolConfig: { port: "4096", version: "2.4.1" } } });
      case "ResumeSession":
        return json(res, 200, {
          session: { ...sessionJson, state: "SESSION_STATE_RUNNING", sandboxState: "SANDBOX_STATE_RUNNING", stopReason: "" },
          token: "tok_resumed",
          tokenExpiresAt: "2026-11-27T11:00:00Z",
          started: true,
        });
      case "EndSession":
        return json(res, 200, { session: { ...sessionJson, state: "SESSION_STATE_ENDED", endedAt: "2026-11-27T12:00:00Z" } });
      case "PutEnvironment":
      case "GetEnvironment":
        return json(res, 200, { environment: environmentJson });
      case "ListEnvironments":
        return json(res, 200, { environments: [environmentJson] });
      case "DeleteEnvironment":
        return json(res, 200, {});
    }
    return connectError(res, 404, "unimplemented", `no ${method}`);
  });
  farstar = new Farstar({ apiKey: "fs_key", baseUrl: api.url });
});

afterEach(async () => {
  await api.close();
});

describe("sessions", () => {
  it("creates a session with its sandbox", async () => {
    const created = await farstar.sessions.create({
      name: "fix-login",
      sandbox: { image: "node:22", secrets: ["anthropic"], lifetime: "4h" },
      tool: "opencode",
      toolConfig: { port: "4096" },
      source: { repo: "github.com/acme/app", repoPath: "/home/me/app" },
      directory: "/home/me/app",
      autoStopAfter: "15m",
    });
    expect(created.session.state).toBe("running");
    expect(created.createdSandboxId).toBe(SANDBOX);
    expect(created.token.token).toBe("tok_created");
    expect(created.token.expiresAt?.toISOString()).toBe("2026-11-27T11:00:00.000Z");
    expect(body(calls("SessionService.CreateSession")[0])).toEqual({
      name: "fix-login",
      sandbox: { image: "node:22", secrets: ["anthropic"], lifetime: "14400s" },
      tool: "opencode",
      toolConfig: { port: "4096" },
      source: { repo: "github.com/acme/app", repoPath: "/home/me/app" },
      directory: "/home/me/app",
      autoStopAfter: "900s",
    });
  });

  it("maps a session", async () => {
    const s = await farstar.sessions.get("fix-login");
    expect(s).toMatchObject({
      name: "fix-login",
      state: "stopped",
      sandboxState: "stopped",
      stopReason: "idle",
      canStop: true,
      autoStopAfterSeconds: 1800,
      environment: "app",
      source: { repo: "github.com/acme/app", baseCommit: "abc" },
    });
    expect(s.activity?.busy).toBe(false);
    expect(s.activity?.lastActiveAt?.toISOString()).toBe("2026-11-27T10:00:00.000Z");
    await expect(farstar.sessions.get("missing")).rejects.toBeInstanceOf(NotFoundError);
  });

  it("lists, updates, resumes and ends", async () => {
    const list = await farstar.sessions.list({ repo: "github.com/acme/app" });
    expect(list.map((s) => s.name)).toEqual(["fix-login"]);
    expect(body(calls("SessionService.ListSessions")[0])).toEqual({ repo: "github.com/acme/app" });

    const updated = await farstar.sessions.update("fix-login", { toolConfig: { process: "", version: "2.4.1" }, autoStopAfter: 0 });
    expect(updated.toolConfig).toEqual({ port: "4096", version: "2.4.1" });
    expect(body(calls("SessionService.UpdateSession")[0])).toEqual({
      id: "fix-login",
      toolConfig: { process: "", version: "2.4.1" },
      autoStopAfter: "0s",
    });

    const resumed = await farstar.sessions.resume("fix-login");
    expect(resumed.started).toBe(true);
    expect(resumed.session.state).toBe("running");
    expect(resumed.token.token).toBe("tok_resumed");

    const ended = await farstar.sessions.end("fix-login", { keepSandbox: true });
    expect(ended.state).toBe("ended");
    expect(ended.endedAt?.toISOString()).toBe("2026-11-27T12:00:00.000Z");
    expect(body(calls("SessionService.EndSession")[0])).toEqual({ id: "fix-login", keepSandbox: true });
  });
});

describe("environments", () => {
  it("records, lists and deletes environments", async () => {
    const env = await farstar.environments.put("app", {
      repo: "github.com/acme/app",
      snapshotId: "snp_1",
      recipeHash: "h1",
      tools: { opencode: "2.4.1" },
      ports: [4096],
      buildDuration: 42.5,
    });
    expect(env).toMatchObject({ name: "app", snapshotId: "snp_1", provider: "docker", ports: [4096], autoStopAfterSeconds: 600 });
    expect(env.buildDurationSeconds).toBe(42.5);
    expect(body(calls("EnvironmentService.PutEnvironment")[0])).toEqual({
      name: "app",
      repo: "github.com/acme/app",
      snapshotId: "snp_1",
      recipeHash: "h1",
      tools: { opencode: "2.4.1" },
      ports: [4096],
      buildDuration: "42.500s",
    });
    expect((await farstar.environments.list({ repo: "github.com/acme/app" })).map((e) => e.name)).toEqual(["app"]);
    expect((await farstar.environments.get("app")).tools).toEqual({ opencode: "2.4.1" });
    await farstar.environments.delete("app");
    expect(body(calls("EnvironmentService.DeleteEnvironment")[0])).toEqual({ name: "app" });
  });
});
