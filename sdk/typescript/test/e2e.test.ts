/**
 * End-to-end test against a real relay and agent. Skipped unless these are set:
 *
 *   FARSTAR_E2E_RELAY_URL  base URL of the relay
 *   FARSTAR_E2E_SANDBOX    sandbox ID whose agent is connected to it
 *   FARSTAR_E2E_TOKEN      sandbox token with the exec and files scopes
 */
import { beforeAll, describe, expect, it } from "vitest";

import { CommandTimeoutError, Farstar, NotFoundError, type Sandbox } from "../src/index.js";

const relayUrl = process.env.FARSTAR_E2E_RELAY_URL ?? "";
const id = process.env.FARSTAR_E2E_SANDBOX ?? "";
const token = process.env.FARSTAR_E2E_TOKEN ?? "";
const enabled = relayUrl !== "" && id !== "" && token !== "";

describe.skipIf(!enabled)("end to end against a real relay", () => {
  let sandbox: Sandbox;
  beforeAll(() => {
    sandbox = Farstar.connect({ id, relayUrl, token });
  });
  const dir = `/tmp/farstar-sdk-e2e-${Date.now()}`;

  it("sees the agent connected", async () => {
    expect((await sandbox.status()).connected).toBe(true);
    const info = await sandbox.agentInfo();
    expect(info.os).not.toBe("");
    expect(info.arch).not.toBe("");
  });

  it("runs a command", async () => {
    const result = await sandbox.exec("echo out; echo err >&2; exit 3", { env: { IGNORED: "1" } });
    expect(result).toEqual({ stdout: "out\n", stderr: "err\n", exitCode: 3 });

    const argv = await sandbox.exec(["sh", "-c", 'printf "%s" "$GREETING"; pwd; cat'], {
      env: { GREETING: "héllo " },
      cwd: "/tmp",
      stdin: "from stdin",
    });
    expect(argv.exitCode).toBe(0);
    expect(argv.stdout).toMatch(/^héllo .*tmp\nfrom stdin$/);
  });

  it("streams output and ends with an exit event", async () => {
    const seen: string[] = [];
    for await (const ev of sandbox.execStream("echo one; sleep 0.2; echo two")) {
      seen.push(ev.type === "exit" ? `exit:${ev.exitCode}` : `${ev.type}:${ev.text}`);
    }
    expect(seen.join("")).toBe("stdout:one\nstdout:two\nexit:0");
  });

  it("times out and aborts commands", async () => {
    await expect(sandbox.exec("sleep 30", { timeout: 1 })).rejects.toBeInstanceOf(CommandTimeoutError);

    const controller = new AbortController();
    setTimeout(() => controller.abort(), 200);
    const started = Date.now();
    await expect(sandbox.exec("sleep 30", { signal: controller.signal })).rejects.toMatchObject({ name: "AbortError" });
    expect(Date.now() - started).toBeLessThan(5_000);
  });

  it("round-trips a file", async () => {
    const path = `${dir}/nested/data.bin`;
    const data = new Uint8Array(70_000).map((_, i) => (i * 31) % 256);
    await sandbox.files.write(path, data, { mode: 0o640 });
    expect(Buffer.from(await sandbox.files.read(path)).equals(Buffer.from(data))).toBe(true);

    await sandbox.files.write(`${dir}/nested/note.txt`, "héllo\n");
    expect(await sandbox.files.readText(`${dir}/nested/note.txt`)).toBe("héllo\n");
    expect((await sandbox.exec(["cat", `${dir}/nested/note.txt`])).stdout).toBe("héllo\n");

    const entries = await sandbox.files.list(`${dir}/nested`);
    expect(entries.map((e) => e.name).sort()).toEqual(["data.bin", "note.txt"]);
    const entry = entries.find((e) => e.name === "data.bin");
    expect(entry).toMatchObject({ size: 70_000, mode: 0o640, isDir: false });
    expect(Math.abs((entry?.modifiedAt.getTime() ?? 0) - Date.now())).toBeLessThan(120_000);

    await sandbox.files.remove(dir);
    await expect(sandbox.files.read(path)).rejects.toBeInstanceOf(NotFoundError);
  });

  it("drives a terminal", async () => {
    const term = await sandbox.terminal({ cmd: ["sh"], cols: 100, rows: 30 });
    let output = "";
    const decoder = new TextDecoder();
    term.onData((data) => (output += decoder.decode(data, { stream: true })));
    term.write("stty size\n");
    await expect.poll(() => output, { timeout: 5_000 }).toContain("30 100");
    term.resize(90, 20);
    term.write("stty size\n");
    await expect.poll(() => output, { timeout: 5_000 }).toContain("20 90");
    term.write("exit 5\n");
    expect(await term.wait()).toBe(5);
  });
});
