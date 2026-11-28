import { OpenCode } from "@opencode/client"

const basic = (password: string) => ({ authorization: `Basic ${btoa(`opencode:${password}`)}` })
export const local = OpenCode.make({ baseUrl: "http://127.0.0.1:47301", headers: basic("spike-a-password") })
export const remote = OpenCode.make({ baseUrl: "http://127.0.0.1:47302", headers: basic("spike-b-password") })
export const project = process.env.SPIKE_PROJECT ?? ""
export const location = { directory: project }
