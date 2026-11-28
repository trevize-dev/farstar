import { local, remote } from "./clients.ts"
const pair = await remote.server.pair().catch((e: unknown) => `error: ${String(e)}`)
console.log("remote pair:", JSON.stringify(pair).replace(/connect\/[^"\\]+/g, "connect/<token>").slice(0, 600))
const machines = await local.experimental.machine.list().catch((e: unknown) => `error: ${String(e)}`)
console.log("machine list:", JSON.stringify(machines).slice(0, 600))
const added = await local.experimental.machine
  .add({ name: "farstar-spike", reach: [{ type: "url", url: "http://127.0.0.1:47302" }] })
  .catch((e: unknown) => `error: ${String(e)}`)
console.log("machine add:", JSON.stringify(added).replace(/"join":"[^"]+"/, '"join":"<redacted>"').slice(0, 600))
