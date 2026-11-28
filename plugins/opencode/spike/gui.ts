// What OpenCode Desktop's main process does: read the plugin's GUI bundle from its own server. Then question 10's
// lazy path: `provision` creates the sandbox only when called (the GUI calls it from the entry's connect()).
import { local, location, remote } from "./clients.ts"
import { Farstar } from "../src/rpc.ts"
const bundle = await local.plugin.gui({ location, id: "farstar" }).catch((e: unknown) => `error: ${String(e)}`)
console.log("gui bundle:", typeof bundle === "string" ? bundle.slice(0, 200) : JSON.stringify(bundle).slice(0, 300))
const run = await local.rpc(Farstar).provision({}, { location })
console.log("provisioned:", JSON.stringify({ ...run, password: run.password ? "<set>" : undefined }))
const health = await fetch(`${run.url}/api/info`, { headers: { authorization: `Basic ${btoa(`opencode:${run.password}`)}` } })
console.log("entry http works with its password:", health.status)
