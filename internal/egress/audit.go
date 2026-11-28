package egress

import (
	"context"
	"log/slog"
	"slices"
	"time"
)

// Kinds of audit record.
const (
	// KindConnect is one proxy request: a CONNECT (accepted or refused), a
	// refused plain-HTTP request, or a request that failed authentication.
	KindConnect = "connect"
	// KindRequest is one HTTP request inside an established tunnel.
	KindRequest = "request"
)

// Error codes. They appear in Record.Error and in the X-Farstar-Egress-Error
// response header, so a sandbox can tell why the proxy refused something.
const (
	// CodeMissingToken: no usable Proxy-Authorization header (407).
	CodeMissingToken = "missing_token"
	// CodeMalformedToken: the token is not a well-formed Farstar token (407).
	CodeMalformedToken = "malformed_token"
	// CodeBadSignature: no configured public key verifies the token (407).
	CodeBadSignature = "bad_token_signature"
	// CodeTokenExpired: the token's expiry has passed (407; 502 inside a
	// tunnel that was opened while it was still valid).
	CodeTokenExpired = "token_expired"
	// CodeTokenScope: the token does not carry the egress scope (407).
	CodeTokenScope = "token_scope"
	// CodeNoGrant: the sandbox has no egress grant (403).
	CodeNoGrant = "no_grant"
	// CodeGrantRevoked: the grant disappeared while a tunnel was open (502).
	CodeGrantRevoked = "grant_revoked"
	// CodeInvalidGrant: the resolver returned a grant that fails
	// validation (503).
	CodeInvalidGrant = "invalid_grant"
	// CodeResolver: the resolver failed; the proxy fails closed (503; 502
	// inside a tunnel).
	CodeResolver = "resolver_unavailable"
	// CodeHostNotAllowed: the target host or port is not on the grant's
	// allowlist (403; 502 inside a tunnel when it was removed).
	CodeHostNotAllowed = "host_not_allowed"
	// CodeCAConstraints: the grant's CA may not vouch for an allowed host,
	// a control-plane bug (502).
	CodeCAConstraints = "host_outside_ca_constraints"
	// CodeBadRequest: the proxy request is not a CONNECT host:port or an
	// absolute-form request (400).
	CodeBadRequest = "bad_proxy_request"
	// CodePlainHTTP: a plain-HTTP request to an allowed host; the proxy
	// only forwards HTTPS (502).
	CodePlainHTTP = "plain_http_not_forwarded"
	// CodeHTTPVersion: CONNECT arrived over a protocol whose connection
	// the proxy cannot take over (HTTP/2 or later) (505).
	CodeHTTPVersion = "http_version_not_supported"
	// CodeClientTLS: the TLS handshake with the sandbox failed, typically
	// because the client does not trust the grant CA.
	CodeClientTLS = "client_tls_failed"
	// CodeMisdirected: the Host of a tunnelled request differs from the
	// CONNECT target (421).
	CodeMisdirected = "misdirected_request"
	// CodeUpgradeNotAllowed: a protocol upgrade other than WebSocket (502).
	CodeUpgradeNotAllowed = "upgrade_not_allowed"
	// CodePlaceholderInQuery: a placeholder in the URL query, where it is
	// never replaced (502).
	CodePlaceholderInQuery = "placeholder_in_query"
	// CodeUnknownPlaceholder: a placeholder this grant does not know (502).
	CodeUnknownPlaceholder = "unknown_placeholder"
	// CodePlaceholderWrongHost: a placeholder sent to a host its secret is
	// not meant for (502).
	CodePlaceholderWrongHost = "placeholder_host_not_allowed"
	// CodePlaceholderWrongHeader: a placeholder outside the one header and
	// form of its HeaderRule (502).
	CodePlaceholderWrongHeader = "placeholder_header_not_allowed"
	// CodeSecretUnavailable: a placeholder whose value could not be
	// fetched from its secret store, and no unexpired cached value was
	// left (502). Nothing is sent.
	CodeSecretUnavailable = "secret_unavailable"
	// CodeUpstreamBlocked: the host resolves to a non-public address (502).
	CodeUpstreamBlocked = "upstream_blocked"
	// CodeUpstreamTLS: the upstream's certificate is not trusted (502).
	CodeUpstreamTLS = "upstream_tls_failed"
	// CodeUpstream: the upstream could not be reached (502).
	CodeUpstream = "upstream_unreachable"
	// CodeUnscrubbedEncoding: the response uses a content coding the proxy
	// cannot decode to scrub; nothing of the body is sent (502).
	CodeUnscrubbedEncoding = "unscrubbed_encoding"
	// CodePartialContent: the upstream answered 206, which cannot be
	// scrubbed as a whole (502).
	CodePartialContent = "partial_content"
	// CodeClientGone: the sandbox stopped reading before the proxy could
	// answer its CONNECT.
	CodeClientGone = "client_gone"
	// CodeTooManyTunnels: the sandbox already has the most tunnels open
	// that the proxy allows one sandbox (429).
	CodeTooManyTunnels = "too_many_tunnels"
	// CodeAccountSuspended, CodeAccountDeleted and CodeTrafficLimit are the
	// codes of the control plane's refusals (see Refusal): the sandbox's
	// account is suspended (403) or being deleted (403), or its egress
	// traffic allowance is used up (429).
	CodeAccountSuspended = "account_suspended"
	CodeAccountDeleted   = "account_deleted"
	CodeTrafficLimit     = "traffic_limit"
)

// ErrorHeader is the response header carrying the error code of a refusal.
const ErrorHeader = "X-Farstar-Egress-Error"

const maxAuditPath = 512

// Record is one audit record. It never holds secret values, placeholders,
// tokens, query strings or bodies.
type Record struct {
	// Time is when the proxy started handling the request.
	Time time.Time
	// Kind is KindConnect or KindRequest.
	Kind string
	// Sandbox and Tenant come from the verified token; both are empty
	// when authentication failed.
	Sandbox string
	Tenant  string
	// GrantID is the resolved grant's ID, when one was resolved.
	GrantID string
	// Host and Port are the upstream target.
	Host string
	Port string
	// Method and Path describe the request. Path has no query string and
	// is cut at 512 bytes.
	Method string
	Path   string
	// Status is the HTTP status the sandbox received.
	Status int
	// Swapped lists the names of the secrets sent upstream, sorted.
	Swapped []string
	// Versions holds, for each name in Swapped, the version label of the
	// value sent (Secret.Version); empty strings when the grant sets none.
	Versions []string
	// BasicAuth is true when a secret was replaced inside a decoded Basic
	// credential.
	BasicAuth bool
	// WebSocket is true for a WebSocket upgrade request. Frames after the
	// upgrade are not inspected.
	WebSocket bool
	// Error is one of the Code constants, or empty.
	Error string
	// Duration is the time until the response headers were ready.
	Duration time.Duration
}

// Auditor receives one Record per proxy request and one per request inside a
// tunnel. Audit is called on the request path, so it must not block for
// long, and it must be safe for concurrent use.
type Auditor interface {
	Audit(ctx context.Context, r Record)
}

// NewSlogAuditor returns an Auditor that writes each record as one
// info-level log line with the message "egress". A nil logger means
// slog.Default().
func NewSlogAuditor(logger *slog.Logger) Auditor {
	if logger == nil {
		logger = slog.Default()
	}
	return slogAuditor{logger: logger}
}

type slogAuditor struct{ logger *slog.Logger }

func (a slogAuditor) Audit(ctx context.Context, r Record) {
	swapped := r.Swapped
	if swapped == nil {
		swapped = []string{}
	}
	attrs := []slog.Attr{
		slog.String("kind", r.Kind),
		slog.String("sandbox", r.Sandbox),
		slog.String("tenant", r.Tenant),
		slog.String("grant", r.GrantID),
		slog.String("host", r.Host),
		slog.String("port", r.Port),
		slog.String("method", r.Method),
		slog.String("path", r.Path),
		slog.Int("status", r.Status),
		slog.Any("swapped", swapped),
		slog.Float64("durationMs", float64(r.Duration.Microseconds())/1000),
	}
	if slices.ContainsFunc(r.Versions, func(v string) bool { return v != "" }) {
		attrs = append(attrs, slog.Any("versions", r.Versions))
	}
	if r.BasicAuth {
		attrs = append(attrs, slog.Bool("basicAuth", true))
	}
	if r.WebSocket {
		attrs = append(attrs, slog.Bool("websocket", true))
	}
	if r.Error != "" {
		attrs = append(attrs, slog.String("error", r.Error))
	}
	// The record's own time is logged as well: the line's time is when
	// the response headers were ready.
	attrs = append(attrs, slog.Time("start", r.Time))
	a.logger.LogAttrs(ctx, slog.LevelInfo, "egress", attrs...)
}
