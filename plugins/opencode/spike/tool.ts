// Question 9, tool variant: run the farstar_delegate tool body (wait and no-wait) and check what the parent gets.
import { local, location } from "./clients.ts"
import { Farstar } from "../src/rpc.ts"

const tools = await local.session.create({ location, title: "tool parent" })
const farstar = local.rpc(Farstar)
const waited = await farstar.delegate({ task: "delegated with wait", sessionID: tools.id }, { location })
console.log("wait=true result:", JSON.stringify(waited).slice(0, 900))
const started = await farstar.delegate({ task: "delegated without wait", sessionID: tools.id, wait: false }, { location })
console.log("wait=false result:", JSON.stringify(started).slice(0, 400))
await new Promise((r) => setTimeout(r, 4000))
const ctx = await local.session.context({ sessionID: tools.id })
console.log("parent after async run:", JSON.stringify(ctx.map((m) => ({ type: m.type, text: "text" in m ? String(m.text).slice(0, 160) : undefined, error: m.type === "assistant" ? m.error?.message : undefined }))))
