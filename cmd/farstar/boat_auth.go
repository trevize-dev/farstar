package main

import (
	"os"
	"strings"

	"farstar.sh/farstar/internal/control"
	"farstar.sh/farstar/internal/provider/boat"
)

// boatConfig reads the sign-in with boat settings. Sign-in stays off
// without FARSTAR_BOAT_CLIENT_ID.
func boatConfig() control.BoatConfig {
	get := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	return control.BoatConfig{
		ClientID:     get("FARSTAR_BOAT_CLIENT_ID"),
		ClientSecret: get("FARSTAR_BOAT_CLIENT_SECRET"),
		AuthorizeURL: get("FARSTAR_BOAT_AUTHORIZE_URL"),
		TokenURL:     get("FARSTAR_BOAT_TOKEN_URL"),
		RevokeURL:    get("FARSTAR_BOAT_REVOKE_URL"),
		APIURL:       get("FARSTAR_BOAT_API_URL"),
		DriverScopes: boat.RequiredScopes,
	}
}
