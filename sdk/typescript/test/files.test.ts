import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { Farstar, NotFoundError, PermissionDeniedError, type Sandbox } from "../src/index.js";
import { type FakeServer, SANDBOX, json, startServer } from "./helpers.js";

let server: FakeServer;
let sandbox: Sandbox;
const store = new Map<string, Buffer>();

beforeEach(async () => {
  store.clear();
  server = await startServer((req, res) => {
    const path = req.query.get("path") ?? "";
    const route = `${req.method} ${req.path.replace(`/v1/sandboxes/${SANDBOX}`, "")}`;
    switch (route) {
      case "PUT /agent/v1/files":
        store.set(path, req.body);
        res.writeHead(204).end();
        return;
      case "GET /agent/v1/files": {
        const data = store.get(path);
        if (path === "/root/secret") return json(res, 403, { error: "open /root/secret: permission denied" });
        if (data === undefined) return json(res, 404, { error: `open ${path}: no such file or directory` });
        res.writeHead(200, { "Content-Type": "application/octet-stream" }).end(data);
        return;
      }
      case "DELETE /agent/v1/files":
        store.delete(path);
        res.writeHead(204).end();
        return;
      case "GET /agent/v1/files/list":
        return json(res, 200, [
          { name: "a.txt", size: 5, mode: 0o644, is_dir: false, mod_time: "2026-01-02T03:04:05.5Z" },
          { name: "src", size: 96, mode: 0o755, is_dir: true, mod_time: "2026-01-02T03:04:06Z" },
        ]);
      default:
        return json(res, 404, { error: "not found" });
    }
  });
  sandbox = Farstar.connect({ id: SANDBOX, relayUrl: `${server.url}/`, token: "tok" });
});

afterEach(() => server.close());

describe("files", () => {
  it("writes text and reads it back", async () => {
    await sandbox.files.write("/work/a b/ü.txt", "héllo", { mode: 0o600 });
    const put = server.requests[0];
    expect(put?.method).toBe("PUT");
    expect(put?.path).toBe(`/v1/sandboxes/${SANDBOX}/agent/v1/files`);
    expect(put?.query.get("path")).toBe("/work/a b/ü.txt");
    expect(put?.query.get("mode")).toBe("600");
    expect(put?.headers.authorization).toBe("Bearer tok");
    expect(put?.body.toString()).toBe("héllo");

    expect(await sandbox.files.readText("/work/a b/ü.txt")).toBe("héllo");
    expect(new TextDecoder().decode(await sandbox.files.read("/work/a b/ü.txt"))).toBe("héllo");
  });

  it("round-trips binary data from a view into a larger buffer", async () => {
    const backing = new Uint8Array(256).map((_, i) => i);
    const view = backing.subarray(10, 20);
    await sandbox.files.write("/bin/data", view);
    expect(server.requests[0]?.query.has("mode")).toBe(false);
    expect([...(await sandbox.files.read("/bin/data"))]).toEqual([...view]);
  });

  it("accepts ArrayBuffer and Blob bodies and octal mode strings", async () => {
    await sandbox.files.write("/a", new Uint8Array([1, 2, 3]).buffer, { mode: "0755" });
    await sandbox.files.write("/b", new Blob(["blob"]));
    expect(server.requests[0]?.query.get("mode")).toBe("755");
    expect([...(await sandbox.files.read("/a"))]).toEqual([1, 2, 3]);
    expect(await sandbox.files.readText("/b")).toBe("blob");
  });

  it("rejects an invalid mode without sending a request", async () => {
    await expect(sandbox.files.write("/a", "x", { mode: "rwx" })).rejects.toMatchObject({ code: "invalid_argument" });
    expect(server.requests).toHaveLength(0);
  });

  it("lists a directory", async () => {
    const entries = await sandbox.files.list("/work");
    expect(server.requests[0]?.query.get("path")).toBe("/work");
    expect(entries).toEqual([
      { name: "a.txt", size: 5, mode: 0o644, isDir: false, modifiedAt: new Date("2026-01-02T03:04:05.5Z") },
      { name: "src", size: 96, mode: 0o755, isDir: true, modifiedAt: new Date("2026-01-02T03:04:06Z") },
    ]);
  });

  it("removes a file", async () => {
    await sandbox.files.write("/tmp/x", "x");
    await sandbox.files.remove("/tmp/x");
    expect(server.requests[1]?.method).toBe("DELETE");
    expect(store.has("/tmp/x")).toBe(false);
  });

  it("maps a missing file to NotFoundError and a denied one to PermissionDeniedError", async () => {
    const missing = await sandbox.files.read("/nope").catch((e: unknown) => e);
    expect(missing).toBeInstanceOf(NotFoundError);
    expect(missing).toMatchObject({ code: "not_found", status: 404, message: "open /nope: no such file or directory" });

    const denied = await sandbox.files.readText("/root/secret").catch((e: unknown) => e);
    expect(denied).toBeInstanceOf(PermissionDeniedError);
    expect(denied).toMatchObject({ code: "permission_denied", status: 403 });
  });
});
