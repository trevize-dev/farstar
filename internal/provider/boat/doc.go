// Package boat is the Farstar provider driver for boat (https://boat.dev).
//
// It talks to boat's REST API (https://boat.dev/api/v1, described in
// https://docs.boat.dev/openapi/boat-v1.yaml) directly with net/http.
//
// # Credentials
//
// The driver reads these keys from provider.Credentials:
//
//   - api_key: a boat API key (boat_...), sent as a bearer token. Required
//     unless the driver is built with provider.NewWithTokenSource, which
//     takes the token of a boat OAuth grant instead.
//   - api_url (optional): base URL of the API. Defaults to
//     https://boat.dev/api/v1.
//   - org (optional): the organization (id or name) whose wallet pays, sent
//     as X-Boat-Org. Needed when an OAuth grant covers several places.
//
// With a token source the driver asks it for the token before each request.
// On a 401 it asks once more, with the rejected token, and sends the request
// once more. The driver never refreshes tokens itself.
//
// RequiredScopes lists the OAuth scopes the driver uses.
//
// # Mapping
//
// boat sandboxes are Ubuntu VMs that start from boat's base or from a saved
// snapshot. Spec.Image is the name of a saved snapshot (or a share code),
// not an OCI image; Spec.Snapshot is a reference this driver's Snapshot
// returned. Resources pick the smallest boat size that fits. Spec.Lifetime
// becomes ttlSeconds; no lifetime turns auto-stop off. Every sandbox is
// created with noEnv, so the account's secrets and boat credentials stay
// out of it.
//
// The README in this directory has the details and what is not verified
// against the live service.
package boat
