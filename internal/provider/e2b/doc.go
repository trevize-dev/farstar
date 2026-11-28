// Package e2b is the Farstar provider driver for E2B (https://e2b.dev).
//
// The driver talks to E2B directly over HTTP. Sandbox lifecycle goes through
// the E2B control API (https://api.<domain>), and running a command or writing
// a file goes to envd, the daemon inside every E2B sandbox, reached at
// https://49983-<sandboxID>.<domain>. Commands use envd's Connect RPC
// (process.Process/Start, server streaming, JSON codec), which is implemented
// here by hand on net/http; files use envd's plain HTTP POST /files.
//
// # Credentials
//
// The driver reads these keys from provider.Credentials:
//
//   - api_key (required): the E2B team API key, sent as X-API-Key.
//   - domain (optional): the E2B domain, default "e2b.app". Set it for a
//     self-hosted E2B. Sandboxes are reached under this domain unless the API
//     returns a different one for a sandbox.
//   - api_url (optional): the control API base URL, default
//     "https://api.<domain>".
//   - timeout (optional): how long a sandbox lives when Spec.Lifetime is not
//     set, as a Go duration such as "1h". Default 1h, which every E2B plan
//     accepts; at most 24h, the E2B Pro limit.
//   - max_timeout (optional): the longest sandbox lifetime the account's plan
//     allows (1h on Hobby, 24h on Pro). Default: the timeout above. E2B has
//     no API to ask for it. It is what Capabilities().MaxLifetime reports,
//     and a Spec.Lifetime beyond it is refused with KindInvalid before E2B
//     is called. A lifetime E2B itself refuses is KindInvalid too.
//
// Spec.Lifetime, when set, is the sandbox timeout (rounded up to a second).
// The driver never extends a timeout: E2B ends the sandbox when it passes. A
// sandbox that is stopped and started again gets a fresh timeout of the same
// length.
//   - user (optional): the Linux user that commands run as and that owns
//     written files. Default "root".
//
// # Mapping
//
// E2B starts sandboxes from templates, not OCI images: Spec.Image is a
// template name or ID (default "base") and Capabilities().CustomImage is
// false. Spec.CPU and Spec.MemoryMB are sent as cpuCount and memoryMB; E2B
// only accepts values the template allows and answers 400 otherwise, which
// surfaces as provider.KindInvalid. Spec.DiskGB and Spec.AutoStopAfter have
// no E2B equivalent and are ignored. Spec.GPU and Spec.Region are refused
// with provider.KindUnsupported. See README.md for the full table and for
// what has not been verified against the live service.
//
// Stop and Start map to E2B pause and resume, which keep disk and memory.
// Snapshot maps to E2B snapshots, which include memory.
package e2b
