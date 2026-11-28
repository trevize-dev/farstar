import { remote } from "./clients.ts"
const directory = process.argv[2] ?? ""
const location = { directory }
console.log("status:", JSON.stringify(await remote.vcs.status({ location }).catch((e: unknown) => String(e))).slice(0, 500))
for (const mode of ["working", "branch", "committed"] as const) {
  const d = await remote.vcs.diff({ mode, location, untracked: "files" }).catch((e: unknown) => String(e))
  console.log(mode, typeof d === "string" ? d.slice(0, 300) : JSON.stringify(d.data.map((f) => ({ file: f.file, status: f.status, more: f.more, bytes: f.patch.length }))))
}
