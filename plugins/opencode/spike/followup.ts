// Question 9: the user opens the child session and talks to it; the follow-up goes to the same sandbox session.
import { local, location, remote } from "./clients.ts"
const parent = await local.session.create({ location, title: "parent" })
const child = await local.session.create({ location, parentID: parent.id, agent: "cloud", model: { providerID: "farstar", id: "sandbox" } })
await local.session.prompt({ sessionID: child.id, text: "first task" })
await local.experimental.session.wait({ sessionID: child.id })
await local.session.prompt({ sessionID: child.id, text: "and a follow-up from the user" })
await local.experimental.session.wait({ sessionID: child.id })
const info = await local.session.get({ sessionID: child.id })
console.log("child title:", info.title)
const ctx = await local.session.context({ sessionID: child.id })
console.log("child:", ctx.map((m) => m.type).join(","))
const runs = await remote.session.list({ limit: 3 })
const latest = runs.data[0]
if (latest) {
  const rctx = await remote.session.context({ sessionID: latest.id })
  console.log("remote", latest.title, "user messages:", JSON.stringify(rctx.filter((m) => m.type === "user").map((m) => ("text" in m ? m.text : ""))))
}
