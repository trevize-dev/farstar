import { isArray, isObject } from "./encoding.js";
import { FarstarError } from "./errors.js";
import type { RelayClient } from "./relay.js";

export interface FileEntry {
  name: string;
  /** Size in bytes. */
  size: number;
  /** Permission bits, such as 0o644. */
  mode: number;
  isDir: boolean;
  modifiedAt: Date;
}

export interface FileRequestOptions {
  signal?: AbortSignal;
}

export interface WriteFileOptions extends FileRequestOptions {
  /** Permission bits as a number (0o755) or an octal string ("755"). Defaults to 0o644. */
  mode?: number | string;
}

function octalMode(mode: number | string): string {
  const text = typeof mode === "number" ? mode.toString(8) : mode.replace(/^0o?/, "");
  if (!/^[0-7]{1,4}$/.test(text)) {
    throw new FarstarError("invalid_argument", `Invalid file mode: ${String(mode)}. Use a number like 0o644 or a string like "644".`);
  }
  return text;
}

function toFileEntry(value: unknown): FileEntry | undefined {
  if (!isObject(value)) return undefined;
  const { name, size, mode, is_dir: isDir, mod_time: modTime } = value;
  if (typeof name !== "string") return undefined;
  return {
    name,
    size: typeof size === "number" ? size : 0,
    mode: typeof mode === "number" ? mode : 0,
    isDir: isDir === true,
    modifiedAt: new Date(typeof modTime === "string" ? modTime : 0),
  };
}

/** Files inside a sandbox. Paths must be absolute. */
export class SandboxFiles {
  /** @internal */
  constructor(private readonly relay: RelayClient) {}

  /** Reads a file as bytes. */
  async read(path: string, options: FileRequestOptions = {}): Promise<Uint8Array> {
    const res = await this.relay.request("GET", "/agent/v1/files", { query: { path }, signal: options.signal });
    return new Uint8Array(await res.arrayBuffer());
  }

  /** Reads a file as UTF-8 text. */
  async readText(path: string, options: FileRequestOptions = {}): Promise<string> {
    const res = await this.relay.request("GET", "/agent/v1/files", { query: { path }, signal: options.signal });
    return res.text();
  }

  /** Writes a file, creating parent directories. The write is atomic: readers never see a partial file. */
  async write(
    path: string,
    data: string | Uint8Array | ArrayBuffer | Blob,
    options: WriteFileOptions = {},
  ): Promise<void> {
    const query: { [name: string]: string } = { path };
    if (options.mode !== undefined) query.mode = octalMode(options.mode);
    const res = await this.relay.request("PUT", "/agent/v1/files", {
      query,
      body: data,
      contentType: "application/octet-stream",
      signal: options.signal,
    });
    await res.body?.cancel();
  }

  /** Lists a directory. */
  async list(path: string, options: FileRequestOptions = {}): Promise<FileEntry[]> {
    const body = await this.relay.json("/agent/v1/files/list", { query: { path }, signal: options.signal });
    if (!isArray(body)) {
      throw new FarstarError("internal", "The agent returned an unexpected file listing.");
    }
    const entries: FileEntry[] = [];
    for (const item of body) {
      const entry = toFileEntry(item);
      if (entry !== undefined) entries.push(entry);
    }
    return entries;
  }

  /** Removes a file or a whole directory tree. Removing a missing path is not an error. */
  async remove(path: string, options: FileRequestOptions = {}): Promise<void> {
    const res = await this.relay.request("DELETE", "/agent/v1/files", { query: { path }, signal: options.signal });
    await res.body?.cancel();
  }
}
