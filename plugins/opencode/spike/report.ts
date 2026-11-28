// Question 9: what the parent receives when a cloud child finishes.
import { local, location } from "./clients.ts"
const parent = await local.session.create({ location, title: "parent" })
const child = await local.session.create({ location, parentID: parent.id, agent: "cloud", model: { providerID: "farstar", id: "sandbox" } })
await local.session.prompt({ sessionID: child.id, text: "report test" })
await local.experimental.session.wait({ sessionID: child.id })
await new Promise((r) => setTimeout(r, 1500))
const inbox = await local.session.inbox.list({ sessionID: parent.id })
const pctx = await local.session.context({ sessionID: parent.id })
console.log("parent context:", JSON.stringify(pctx).slice(0, 1200))
console.log("parent inbox:", JSON.stringify(inbox).slice(0, 800))
