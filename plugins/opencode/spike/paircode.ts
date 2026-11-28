// Pairing: the backend (which knows the password) mints a single-use code; a client trades it for a token that
// works as the HTTP Basic password (user `opencode`).
import { OpenCode } from "@opencode/client"
import { remote } from "./clients.ts"
const anon = OpenCode.make({ baseUrl: "http://127.0.0.1:47302" })
const { code } = await remote.server.pair()
const r0 = await fetch(`http://127.0.0.1:47302/auth/connect/${code}`, { redirect: "manual" })
const setCookie = r0.headers.get("set-cookie") ?? ""
console.log("raw GET:", r0.status, "set-cookie name:", setCookie.split("=")[0] || "(none)", "body keys:", Object.keys(await r0.json().catch(() => ({}))).join(","))
const { code: code2 } = await remote.server.pair()
const { token } = await anon.server.connect({ code: code2 })
for (const [name, headers] of [
  ["basic opencode:token", { authorization: `Basic ${btoa(`opencode:${token}`)}` }],
  ["x-opencode-token", { "x-opencode-token": token }],
] as const) {
  console.log(name, (await fetch("http://127.0.0.1:47302/api/info", { headers })).status)
}
