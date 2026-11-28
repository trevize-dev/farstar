// Question 5: export a session from the local server and import it into the "sandbox" server.
import { local, location, remote } from "./clients.ts"

const session = await local.session.create({ location, title: "conversation to move" })
// Shell messages need no model: they put real history into the session.
await local.session.shell({ sessionID: session.id, command: "echo 'context from the local session'" })
await local.session.shell({ sessionID: session.id, command: "git status --short" })
await new Promise((r) => setTimeout(r, 2500))

const exported = await local.experimental.session.export({ sessionID: session.id })
console.log("exported:", exported.messages.length, "messages; types:", exported.messages.map((m) => m.type).join(","))
console.log("info keys:", Object.keys(exported.info).join(","), "location:", JSON.stringify(exported.info.location))

const target = process.argv[2] ?? location.directory
for (const attempt of (process.env.ORDER === "loc" ? ["new-location", "as-is"] : ["as-is", "new-location"]) as ("as-is" | "new-location")[]) {
  try {
    const imported = await remote.experimental.session.import({
      info: exported.info,
      messages: exported.messages,
      ...(attempt === "new-location" ? { location: { directory: target } } : {}),
    })
    console.log(attempt, "imported:", JSON.stringify(imported).slice(0, 400))
    const ctx = await remote.session.context({ sessionID: exported.info.id })
    console.log(attempt, "remote context:", ctx.length, "messages:", JSON.stringify(ctx.map((m) => ({ type: m.type, ...("command" in m ? { command: m.command } : {}) }))))
    const got = await remote.session.get({ sessionID: exported.info.id })
    console.log(attempt, "remote session location:", JSON.stringify(got.location))
    break
  } catch (error) {
    console.log(attempt, "import failed:", String(error).slice(0, 600))
  }
}
