import { local, remote } from "./clients.ts"
for (const client of [remote, local]) {
  const list = await client.session.list({ limit: 50 })
  for (const s of list.data) {
    const r = await client.session.interrupt({ sessionID: s.id, resume: false }).catch((e: unknown) => String(e))
    console.log(s.id, s.title, JSON.stringify(r))
  }
}
