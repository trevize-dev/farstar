package cli

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
)

// The public route: T3 Code's server port published as a Farstar public port
// (docs/public-ports.md). The relay passes T3 Code's own Authorization
// headers and WebSockets through, so every T3 Code client pairs with it as
// with a VPS that has an HTTPS name: no T3 account in the sandbox, no T3
// Connect host limit. The pairing code is the only lock, as T3 Code intends
// for a reachable server.
//
// The links are T3 Code's own formats, read from the v0.1.13 source:
//   - pairing URL: <origin>/pair#token=<code> (packages/shared/src/remote.ts);
//   - hosted app: https://app.t3.codes/pair?host=<origin>&label=<label>#token=<code>
//     (apps/web/src/hostedPairing.ts, DEFAULT_HOSTED_APP_URL);
//   - app link: t3code://pair?pairingUrl=<pairing URL>.
//
// The server needs no CORS setting for app.t3.codes: outside development it
// answers every origin with "Access-Control-Allow-Origin: *" for its
// bearer-token API (apps/server/src/http.ts, layerBrowserApiCors), and its
// WebSocket checks no Origin.

// t3HostedAppURL is T3 Code's hosted web app.
const t3HostedAppURL = "https://app.t3.codes"

// t3PublicLinks are the pairing links of the public route.
type t3PublicLinks struct {
	URL              string `json:"url"`
	PairingURL       string `json:"pairing_url"`
	HostedPairingURL string `json:"hosted_pairing_url"`
	AppLink          string `json:"app_link"`
	PairingCode      string `json:"pairing_code"`
	ExpiresAt        string `json:"pairing_expires_at"`
}

// t3HostedPairingURL is the link that opens the hosted app and pairs it with
// the environment at origin.
func t3HostedPairingURL(origin, label, credential string) string {
	q := url.Values{"host": {origin}}
	if label != "" {
		q.Set("label", label)
	}
	return t3HostedAppURL + "/pair?" + q.Encode() + "#" + url.Values{"token": {credential}}.Encode()
}

// publish publishes the server port and records the hostname.
func (s *t3Session) publish(ctx context.Context) error {
	sess := s.oc.sess
	p, err := s.oc.a.publishPort(ctx, sess.id(), s.rec.Port)
	if err != nil {
		return fmt.Errorf("publishing T3 Code's port: %w", classify(err))
	}
	s.rec.PublicURL = strings.TrimRight(p.GetUrl(), "/")
	if err := saveT3Record(ctx, sess, s.oc.facts.home, s.rec); err != nil {
		return err
	}
	if !strings.HasPrefix(s.rec.PublicURL, "https://") {
		s.warn("the public URL %s is not HTTPS: the T3 Code apps and app.t3.codes need HTTPS (a relay behind TLS); a browser can still open it", s.rec.PublicURL)
	}
	return nil
}

// publicPairing mints a pairing code for the public route.
func (s *t3Session) publicPairing(ctx context.Context, ttl time.Duration) (t3PublicLinks, error) {
	p, err := mintT3Pairing(ctx, s.oc.sess, s.rec, s.rec.PublicURL, ttl)
	if err != nil {
		return t3PublicLinks{}, err
	}
	return t3PublicLinks{
		URL:              s.rec.PublicURL,
		PairingURL:       p.PairURL,
		HostedPairingURL: t3HostedPairingURL(s.rec.PublicURL, "Farstar "+s.oc.sess.id(), p.Credential),
		AppLink:          t3AppLink(p.PairURL),
		PairingCode:      p.Credential,
		ExpiresAt:        p.ExpiresAt,
	}, nil
}

// checkPublished forgets the recorded public URL when the port is no longer
// published (for instance after 'farstar ports unpublish').
func (s *t3Session) checkPublished(ctx context.Context) error {
	if s.rec.PublicURL == "" {
		return nil
	}
	ps, err := s.oc.a.publicPorts(ctx, s.oc.sess.id())
	if err != nil {
		return err
	}
	for _, p := range ps {
		if int(p.GetPort()) == s.rec.Port {
			s.rec.PublicURL = strings.TrimRight(p.GetUrl(), "/")
			return nil
		}
	}
	s.rec.PublicURL = ""
	return saveT3Record(ctx, s.oc.sess, s.oc.facts.home, s.rec)
}

// unpublish revokes the public hostname. Best effort.
func (s *t3Session) unpublish(ctx context.Context) {
	if s.rec.PublicURL == "" {
		return
	}
	if err := s.oc.a.unpublishPort(ctx, s.oc.sess.id(), s.rec.Port); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		s.warn("could not unpublish %s: %s (run 'farstar ports unpublish %s %d')", s.rec.PublicURL, classify(err).msg, s.oc.sess.id(), s.rec.Port)
		return
	}
	s.say("Unpublished %s.", s.rec.PublicURL)
	s.rec.PublicURL = ""
}

func (s *t3Session) printPublic(b *strings.Builder, l *t3PublicLinks) {
	fmt.Fprintf(b, `
Public route (any device, no Farstar token; T3 Code's pairing is the only lock):
  URL:          %s
  Hosted app:   %s
  Pairing URL:  %s
  App link:     %s
  Expires:      %s (one use)
  Anyone with the URL reaches T3 Code's login; only a paired client gets in.
  'farstar ports unpublish %s %d' revokes it.
`, l.URL, l.HostedPairingURL, l.PairingURL, l.AppLink, l.ExpiresAt, s.oc.sess.id(), s.rec.Port)
}
