import { local, location, remote } from "./clients.ts"
const session = await local.session.create({ location, title: "local session" })
console.log("local session:", session.id)
await local.session.command({ sessionID: session.id, name: "farstar", text: "fix the flaky tests" })
await new Promise((r) => setTimeout(r, 4000))
const remoteSessions = await remote.session.list({ limit: 10 })
console.log("remote sessions:", JSON.stringify(remoteSessions.data.map((s) => ({ id: s.id, title: s.title, directory: s.location?.directory ?? s }))).slice(0, 1500))
const ctx = await local.session.context({ sessionID: session.id })
console.log("local context:", JSON.stringify(ctx).slice(0, 2000))
