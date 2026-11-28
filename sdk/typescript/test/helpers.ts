import { type IncomingMessage, type Server, type ServerResponse, createServer } from "node:http";
import type { AddressInfo } from "node:net";

export interface RecordedRequest {
  method: string;
  path: string;
  query: URLSearchParams;
  headers: IncomingMessage["headers"];
  body: Buffer;
}

export type Handler = (req: RecordedRequest, res: ServerResponse, raw: IncomingMessage) => void | Promise<void>;

export interface FakeServer {
  url: string;
  server: Server;
  requests: RecordedRequest[];
  close(): Promise<void>;
}

/** Starts an HTTP server on a free local port that records every request. */
export async function startServer(handler: Handler): Promise<FakeServer> {
  const requests: RecordedRequest[] = [];
  const server = createServer((raw, res) => {
    const chunks: Buffer[] = [];
    raw.on("data", (chunk: Buffer) => chunks.push(chunk));
    raw.on("end", () => {
      const url = new URL(raw.url ?? "/", "http://localhost");
      const req: RecordedRequest = {
        method: raw.method ?? "",
        path: url.pathname,
        query: url.searchParams,
        headers: raw.headers,
        body: Buffer.concat(chunks),
      };
      requests.push(req);
      Promise.resolve(handler(req, res, raw)).catch((err: unknown) => {
        res.statusCode = 500;
        res.end(String(err));
      });
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const address = server.address();
  if (address === null || typeof address === "string") throw new Error("no address");
  const info: AddressInfo = address;
  return {
    url: `http://127.0.0.1:${info.port}`,
    server,
    requests,
    close: () =>
      new Promise<void>((resolve) => {
        server.closeAllConnections();
        server.close(() => resolve());
      }),
  };
}

export function json(res: ServerResponse, status: number, body: unknown): void {
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(JSON.stringify(body));
}

/** A Connect-protocol error response. */
export function connectError(res: ServerResponse, status: number, code: string, message: string): void {
  json(res, status, { code, message });
}

export function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/** One line of the agent's exec stream. */
export function event(type: "stdout" | "stderr", data: string | Uint8Array): string;
export function event(type: "exit", code: number): string;
export function event(type: "error", message: string, reason?: string): string;
export function event(type: string, value: string | number | Uint8Array, reason?: string): string {
  if (type === "exit") return `${JSON.stringify({ type, code: value })}\n`;
  // An agent older than the reason field sends none.
  if (type === "error") return `${JSON.stringify({ type, code: 0, message: value, reason })}\n`;
  const bytes = typeof value === "string" ? Buffer.from(value) : Buffer.from(String(value));
  const data = value instanceof Uint8Array ? Buffer.from(value) : bytes;
  return `${JSON.stringify({ type, data: data.toString("base64"), code: 0 })}\n`;
}

/** A token shaped like a real sandbox token, expiring at the given time. The signature is fake. */
export function fakeToken(sandbox: string, expires: Date, label = "sig"): string {
  const payload = Buffer.from(
    JSON.stringify({ sub: sandbox, scp: ["exec", "files", "ports"], exp: Math.floor(expires.getTime() / 1000) }),
  ).toString("base64url");
  return `fst1.${payload}.${label}`;
}

export const SANDBOX = "sbxtest001";
