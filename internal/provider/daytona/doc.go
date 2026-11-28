// Package daytona is the Farstar provider driver for Daytona
// (https://www.daytona.io).
//
// It talks to Daytona's REST API directly with net/http: the control API
// (https://www.daytona.io/docs/openapi.json, served at
// https://app.daytona.io/api) for the sandbox lifecycle, and the per-sandbox
// toolbox API (https://www.daytona.io/docs/toolbox-openapi.json, served at
// {toolboxProxyUrl}/{sandboxId}) for Exec and WriteFile.
//
// # Credentials
//
// The driver reads these keys from provider.Credentials:
//
//   - api_key (required): a Daytona API key. It is sent as a bearer token to
//     the control API and to the toolbox proxy URL the control API returns.
//   - api_url (optional): base URL of the control API. Defaults to
//     https://app.daytona.io/api. Set it for a self-hosted Daytona or an
//     emulator.
//   - organization_id (optional): sent as X-Daytona-Organization-ID. API keys
//     are already bound to one organization, so this is only needed for
//     tokens that span several.
//   - target (optional; "region" is accepted as an alias): the Daytona region
//     sandboxes are created in when Spec.Region is empty, such as "us" or
//     "eu". When unset the organization's default region is used.
//
// # Mapping
//
// Spec.Image becomes a one-line declarative build ("FROM <image>"),
// Spec.Snapshot a Daytona snapshot name, and neither means Daytona's default
// snapshot. Spec.Snapshot wins when both are set. Spec.CPU, Spec.MemoryMB and
// Spec.DiskGB only apply to image creates: a Daytona snapshot fixes its own
// resources. Spec.Region is the Daytona target. Spec.AutoStopAfter is rounded
// up to whole minutes; zero leaves Daytona's default of 15 minutes, which
// counts only toolbox, preview and SSH traffic as activity.
//
// The README in this directory lists the provider quirks the driver works
// around and what has not been verified against the live service.
package daytona
