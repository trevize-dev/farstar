import { local, location } from "./clients.ts"
const models = await local.model.list({ location })
console.log("models:", JSON.stringify(models.data.map((m) => `${m.providerID}/${m.id}`)))
const agents = await local.agent.list({ location })
console.log("cloud agent:", JSON.stringify(agents.data.filter((a) => a.id === "cloud")))
