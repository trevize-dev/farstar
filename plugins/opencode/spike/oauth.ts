import { local, location } from "./clients.ts"
// What /connect does in the TUI or Desktop: start an attempt, show attempt.url to the user, poll status.
const attempt = await local.integration.oauth.connect({ integrationID: "farstar", methodID: "browser", location })
console.log("attempt:", JSON.stringify(attempt))
const url = (attempt as { data?: { url?: string } }).data?.url ?? (attempt as { url?: string }).url
// Simulate the user's browser following the authorize URL (stub IdP redirects to the loopback callback).
const page = await fetch(String(url), { redirect: "follow" })
console.log("browser landed on:", page.url, page.status, await page.text())
await new Promise((r) => setTimeout(r, 500))
const attemptID = (attempt as { data?: { attemptID?: string } }).data?.attemptID ?? (attempt as { attemptID?: string }).attemptID
const status = await local.integration.oauth.status({ integrationID: "farstar", attemptID: String(attemptID), location })
console.log("status:", JSON.stringify(status))
const integration = await local.integration.get({ integrationID: "farstar", location })
console.log("after:", JSON.stringify(integration))
