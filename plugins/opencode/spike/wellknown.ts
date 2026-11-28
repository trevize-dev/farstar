// Question 7: can a well-known origin deliver the plugin? This is what `/connect <origin>` does.
import { local, location } from "./clients.ts"
const r = await local.experimental.integration.wellknown.add({ url: "http://127.0.0.1:47303", location }).then(() => "ok", (e: unknown) => `error: ${String(e)}`)
console.log("wellknown add:", r)
await new Promise((res) => setTimeout(res, 4000))
const commands = await local.command.list({ location })
console.log("wk-hello command present:", commands.data.some((c) => c.name === "wk-hello"))
const plugins = await local.plugin.list({ location })
console.log("plugins:", JSON.stringify(plugins.data.filter((p) => !p.id.startsWith("opencode.")).map((p) => ({ id: p.id, source: p.source, state: p.state }))))
const integrations = await local.integration.list({ location })
console.log("wellknown integration:", JSON.stringify(integrations.data.filter((i) => i.id.includes("127.0.0.1") || i.id.startsWith("http"))).slice(0, 400))
