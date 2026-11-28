import { local, location } from "./clients.ts"
import { Farstar } from "../src/rpc.ts"
console.log(JSON.stringify(await local.rpc(Farstar).pull({ runID: process.argv[2] ?? "" }, { location })))
