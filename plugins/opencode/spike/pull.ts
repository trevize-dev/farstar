// Question 8: the sandbox agent changed files; bring them back as a local branch.
import { appendFileSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { local, location } from "./clients.ts"
import { Farstar } from "../src/rpc.ts"
const farstar = local.rpc(Farstar)
const run = await farstar.provision({}, { location })
// Stand-in for the agent's work inside the sandbox checkout.
appendFileSync(join(String(run.directory), "README.md"), "changed in the sandbox\n")
writeFileSync(join(String(run.directory), "NEW_FROM_SANDBOX.md"), "new file\n")
const pulled = await farstar.pull({ runID: run.id }, { location })
console.log("pulled:", JSON.stringify(pulled))
