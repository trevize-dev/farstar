// Question 9: a child session whose agent's model is the sandbox bridge. In real use the parent agent launches it
// through the `subagent` tool; here it is created directly because no real model is available to the parent.
import { local, location, remote } from "./clients.ts"

const parent = await local.session.create({ location, title: "parent" })
const children = await Promise.all(
  ["write tests for README parsing", "update the changelog"].map((task) =>
    local.session.create({ location, parentID: parent.id, title: `cloud: ${task}`, agent: "cloud", model: { providerID: "farstar", id: "sandbox" } }).then(async (child) => {
      await local.session.prompt({ sessionID: child.id, text: task })
      return child
    }),
  ),
)
console.log("children:", children.map((c) => c.id).join(" "))
await Promise.all(children.map((c) => local.experimental.session.wait({ sessionID: c.id })))
for (const child of children) {
  const ctx = await local.session.context({ sessionID: child.id })
  const assistant = ctx.filter((m) => m.type === "assistant")
  console.log(child.id, "messages:", ctx.map((m) => m.type).join(","))
  for (const m of assistant) if (m.type === "assistant") console.log("  assistant:", JSON.stringify(m.content.map((p) => (p.type === "text" ? p.text : p.type))).slice(0, 700), "error:", JSON.stringify(m.error ?? null).slice(0, 300))
}
const remoteSessions = await remote.session.list({ limit: 5 })
console.log("remote sessions:", remoteSessions.data.map((s) => s.title).join(" | "))
