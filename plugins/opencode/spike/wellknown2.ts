import { local, location } from "./clients.ts"
const integrationID = "http://127.0.0.1:47303"
const attempt = await local.integration.command.connect({ integrationID, methodID: "login", location })
console.log("attempt:", JSON.stringify(attempt).slice(0, 300))
await new Promise((res) => setTimeout(res, 2000))
const st = await local.integration.command.status({ integrationID, attemptID: attempt.data.attemptID, location })
console.log("status:", JSON.stringify(st).slice(0, 300))
await new Promise((res) => setTimeout(res, 5000))
const commands = await local.command.list({ location })
console.log("wk-hello command present:", commands.data.some((c) => c.name === "wk-hello"))
const plugins = await local.plugin.list({ location })
console.log("plugins:", JSON.stringify(plugins.data.filter((p) => !p.id.startsWith("opencode.")).map((p) => ({ id: p.id, source: p.source, state: p.state }))))
