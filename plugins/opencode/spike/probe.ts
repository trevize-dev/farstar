import { local, location } from "./clients.ts"
const integrations = await local.integration.list({ location })
console.log("farstar integration:", JSON.stringify(integrations.data.filter((i) => i.id === "farstar")))
const plugins = await local.plugin.list({ location })
console.log("farstar plugin:", JSON.stringify(plugins.data.filter((p) => !p.id.startsWith("opencode."))))
const tools = await local.tool?.list?.({ location }).catch((e: unknown) => String(e))
console.log("tool api:", typeof local.tool)
