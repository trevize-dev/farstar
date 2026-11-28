// Question 5 through the plugin: the RPC `start` with continueSessionID moves the conversation to the sandbox.
import { local, location, remote } from "./clients.ts"
import { Farstar } from "../src/rpc.ts"

const session = await local.session.create({ location, title: "conversation to continue remotely" })
await local.session.shell({ sessionID: session.id, command: "echo 'earlier work in the local session'" })
await new Promise((r) => setTimeout(r, 2000))
const exported = await local.experimental.session.export({ sessionID: session.id })
console.log("export endpoint:", exported.messages.length, "messages")
const run = await local.rpc(Farstar).start({ task: "carry on from here", continueSessionID: session.id }, { location })
console.log("run:", JSON.stringify({ ...run, password: run.password ? "<set>" : undefined }))
const ctx = await remote.session.context({ sessionID: String(run.remoteSessionID) })
console.log("remote has:", ctx.map((m) => m.type).join(","), "same id:", run.remoteSessionID === session.id)
