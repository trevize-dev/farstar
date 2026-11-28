// Package relay is the Farstar relay: the one server on the session path.
//
// Agents dial in and hold a tunnel open. Clients call the relay to reach a
// sandbox's agent (exec, files, terminals, ports), and browsers reach sandbox
// ports through preview hostnames. The relay authorizes every request with a
// signed sandbox token and needs no database, so sessions keep working when
// the control plane is down.
package relay

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/token"
	"farstar.sh/farstar/internal/tunnel"
)

const (
	classControl = "control"
	classData    = "data"

	previewCookie     = "farstar_preview"
	previewTokenParam = "farstar_token"

	// desktopCookie carries a sandbox token for the desktop stream, which a
	// browser loads as a page and cannot send an Authorization header for.
	desktopCookie = "farstar_desktop"
	// desktopStream is the stream's path below a sandbox.
	desktopStream = "agent/v1/desktop/stream"
)

// sandboxID is deliberately free of hyphens and dots so it can be embedded
// in a preview hostname label as "<port>-<sandbox>".
var sandboxID = regexp.MustCompile(`^[a-z0-9]{6,40}$`)

// ValidSandboxID reports whether id is a well-formed Farstar sandbox ID.
func ValidSandboxID(id string) bool { return sandboxID.MatchString(id) }

// Config configures a Relay.
type Config struct {
	// PublicKey verifies sandbox tokens.
	PublicKey ed25519.PublicKey
	// PreviewDomain is the wildcard domain for preview URLs. A sandbox port
	// is served at "<port>-<sandbox>.<PreviewDomain>". Empty disables
	// previews.
	PreviewDomain string
	// Peers returns the base URLs of the other relay replicas, such as
	// "http://10.0.0.7:8081". When a request arrives for a sandbox whose
	// agent is connected to another replica, the relay forwards it there.
	// Nil means this relay runs alone.
	Peers func(ctx context.Context) []string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
	// PublicPorts resolves public port labels (see public.go). Nil
	// disables public ports.
	PublicPorts PublicPortResolver
	// PublicPortTTL is how long a resolved label is trusted; it bounds how
	// long a revoked label keeps working on a relay that was not told.
	// Zero means 5 seconds.
	PublicPortTTL time.Duration
	// PeerKey is the key replicas share to sign the requests they forward
	// to each other and their discovery probes (see peers.go). Required,
	// at least MinPeerKeyBytes long, when Peers is set.
	PeerKey []byte
	// Tenants, when set, refuses suspended tenants and tenants over their
	// traffic allowance and counts the bytes each tenant's sandboxes move
	// (see tenants.go). Nil turns both off.
	Tenants TenantPolicy
	// TenantCheckEvery is how often the tenants of the tunnels this relay
	// holds are checked again. Zero means 5 seconds.
	TenantCheckEvery time.Duration
}

// Validate reports why the configuration cannot be used, or nil.
func (c Config) Validate() error {
	if len(c.PublicKey) != ed25519.PublicKeySize {
		return errors.New("relay: Config.PublicKey must be an Ed25519 public key")
	}
	if c.Peers != nil && len(c.PeerKey) < MinPeerKeyBytes {
		return fmt.Errorf("relay: Config.PeerKey of at least %d bytes is required with Peers", MinPeerKeyBytes)
	}
	return nil
}

// Relay is an http.Handler serving agents, clients and previews.
type Relay struct {
	cfg Config

	mu       sync.RWMutex
	sessions map[string]map[string]*yamux.Session // sandbox -> class -> session

	agentProxy   *httputil.ReverseProxy
	previewProxy *httputil.ReverseProxy
	publicProxy  *httputil.ReverseProxy
	public       publicState
	tenants      tenantState

	peers         *peerCache // sandbox and class -> replica holding the tunnel
	peerTransport *http.Transport
}

// New returns a Relay. It panics when cfg is invalid (see Config.Validate).
func New(cfg Config) *Relay {
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.PreviewDomain = strings.ToLower(strings.Trim(cfg.PreviewDomain, "."))
	r := &Relay{
		cfg:           cfg,
		sessions:      map[string]map[string]*yamux.Session{},
		peers:         newPeerCache(),
		peerTransport: &http.Transport{MaxIdleConnsPerHost: 32, IdleConnTimeout: 60 * time.Second},
	}

	onError := func(w http.ResponseWriter, _ *http.Request, err error) {
		if errors.Is(err, errNotConnected) {
			writeMiss(w, err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
	}

	// Requests to the agent's own HTTP API, one tunnel stream per connection.
	r.agentProxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			t := pr.In.Context().Value(targetKey{}).(target)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = t.sandbox + "." + t.class + ".agent"
			pr.Out.URL.Path = t.path
			pr.Out.URL.RawPath = ""
			// From the incoming query: ReverseProxy re-encodes one with ";".
			pr.Out.URL.RawQuery = dropQueryParam(pr.In.URL.RawQuery, "token")
			pr.Out.Host = "agent"
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del(hopHeader)
			// Only the relay says what a caller may do with the desktop.
			pr.Out.Header.Del(agentapi.HeaderDesktopAccess)
			if t.desktop != "" {
				pr.Out.Header.Set(agentapi.HeaderDesktopAccess, t.desktop)
			}
		},
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				parts := strings.Split(host, ".")
				if len(parts) != 3 {
					return nil, fmt.Errorf("relay: bad agent address %q", addr)
				}
				sess, err := r.session(parts[0], parts[1])
				if err != nil {
					return nil, err
				}
				st, err := sess.Open()
				if err != nil {
					return nil, err
				}
				return r.counted(parts[0], st, false), nil
			},
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     30 * time.Second,
		},
		FlushInterval: -1,
		ErrorHandler:  onError,
		ModifyResponse: func(resp *http.Response) error {
			// The agent is inside the sandbox: it may not set the relay's
			// cookies or cookies for a wider domain.
			filterSetCookie(resp.Header, resp.Request.Context().Value(targetKey{}).(target).host)
			return nil
		},
	}

	// Requests to a port inside the sandbox, carried over a raw TCP stream.
	r.previewProxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			t := pr.In.Context().Value(targetKey{}).(target)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "p" + strconv.Itoa(t.port) + "." + t.sandbox + ".port"
			// From the incoming query: ReverseProxy re-encodes one with ";".
			pr.Out.URL.RawQuery = dropQueryParam(pr.In.URL.RawQuery, previewTokenParam)
			// Keep the public hostname: dev servers build absolute URLs
			// and check the Host header against it.
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			stripFarstarCookies(pr.Out.Header)
			pr.Out.Header.Del(hopHeader)
		},
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				parts := strings.Split(host, ".")
				if len(parts) != 3 || !strings.HasPrefix(parts[0], "p") {
					return nil, fmt.Errorf("relay: bad port address %q", addr)
				}
				port, err := strconv.Atoi(parts[0][1:])
				if err != nil {
					return nil, fmt.Errorf("relay: bad port address %q", addr)
				}
				return r.DialPort(parts[1], port)
			},
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     30 * time.Second,
		},
		FlushInterval: -1,
		ErrorHandler:  onError,
		ModifyResponse: func(resp *http.Response) error {
			filterSetCookie(resp.Header, resp.Request.Context().Value(targetKey{}).(target).host)
			return nil
		},
	}
	r.publicProxy = r.newPublicProxy()
	r.public.cache = map[string]publicEntry{}
	r.public.active = map[string]map[*publicConn]struct{}{}
	r.tenants.of = map[string]string{}
	r.tenants.meters = map[string]*tenantMeter{}
	return r
}

type targetKey struct{}

type target struct {
	sandbox string
	class   string
	path    string
	port    int
	// desktop is the caller's access to the desktop, for desktop paths.
	desktop string
	// host is the host the browser addressed, which cookies a response
	// sets may be scoped to.
	host string
}

var errNotConnected = errors.New("sandbox agent is not connected to this relay")

// session returns the tunnel for a sandbox, preferring the given class and
// falling back to any other, so a sandbox with one connection still works.
func (r *Relay) session(sandbox, class string) (*yamux.Session, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	classes := r.sessions[sandbox]
	if s, ok := classes[class]; ok && !s.IsClosed() {
		return s, nil
	}
	for _, s := range classes {
		if !s.IsClosed() {
			return s, nil
		}
	}
	return nil, errNotConnected
}

// Status reports a sandbox's agent connection.
func (r *Relay) Status(sandbox string) agentapi.Status {
	r.mu.RLock()
	defer r.mu.RUnlock()
	st := agentapi.Status{Classes: []string{}}
	for class, s := range r.sessions[sandbox] {
		if !s.IsClosed() {
			st.Classes = append(st.Classes, class)
		}
	}
	sort.Strings(st.Classes)
	st.Connected = len(st.Classes) > 0
	return st
}

// DialPort opens a raw TCP connection to a port inside a sandbox.
func (r *Relay) DialPort(sandbox string, port int) (net.Conn, error) {
	return r.upgrade(sandbox, "/v1/dial?port="+strconv.Itoa(port))
}

// agentError is an error response from the agent, keeping its status code.
type agentError struct {
	code int
	msg  string
}

func (e *agentError) Error() string { return e.msg }

// upgrade sends an upgrade request to the agent over the data tunnel and
// returns the resulting raw connection.
func (r *Relay) upgrade(sandbox, pathAndQuery string) (net.Conn, error) {
	sess, err := r.session(sandbox, classData)
	if err != nil {
		return nil, err
	}
	raw, err := sess.Open()
	if err != nil {
		return nil, err
	}
	// Port streams carry the bulk of a tenant's traffic and live long:
	// they are cut once the tenant is over its allowance.
	st := r.counted(sandbox, raw, true)
	req, _ := http.NewRequest(http.MethodGet, "http://agent"+pathAndQuery, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", agentapi.UpgradeTCP)
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	if err := req.Write(st); err != nil {
		st.Close()
		return nil, err
	}
	// The agent runs inside the sandbox and is not trusted: bound what it
	// can make the relay buffer for the response headers and error body.
	head := &cappedReader{r: st, left: maxAgentHeaderBytes}
	br := bufio.NewReader(head)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		st.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		var eb agentapi.ErrorBody
		_ = json.NewDecoder(io.LimitReader(resp.Body, maxAgentHeaderBytes)).Decode(&eb)
		resp.Body.Close()
		st.Close()
		if eb.Error == "" {
			eb.Error = resp.Status
		}
		return nil, &agentError{code: resp.StatusCode, msg: eb.Error}
	}
	head.unlimited.Store(true)
	_ = st.SetDeadline(time.Time{})
	return &bufferedConn{Conn: st, r: br}, nil
}

// bufferedConn reads through the bufio.Reader that parsed the upgrade
// response, so bytes that arrived with it are not lost.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite ends sending on the stream and keeps it readable.
func (c *bufferedConn) CloseWrite() error {
	if tunnel.CloseWrite(c.Conn) {
		return nil
	}
	return errors.New("relay: the stream cannot be half-closed")
}

// ServeHTTP routes agent connections, sandbox API calls and previews.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	host := strings.ToLower(req.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if d := r.cfg.PreviewDomain; d != "" && strings.HasSuffix(host, "."+d) {
		label := strings.TrimSuffix(host, "."+d)
		if ValidPublicLabel(label) {
			r.servePublic(w, req, label)
			return
		}
		r.servePreview(w, req, label)
		return
	}
	switch p := req.URL.Path; {
	case p == "/healthz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case p == "/agent/connect":
		r.serveAgentConnect(w, req)
	case strings.HasPrefix(p, peerStatusPrefix):
		r.servePeerStatus(w, req, strings.TrimPrefix(p, peerStatusPrefix))
	case strings.HasPrefix(p, "/v1/sandboxes/"):
		r.serveSandbox(w, req, strings.TrimPrefix(p, "/v1/sandboxes/"))
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (r *Relay) verify(tok string) (token.Claims, error) {
	return token.Verify(r.cfg.PublicKey, tok, r.cfg.Now())
}

func (r *Relay) serveAgentConnect(w http.ResponseWriter, req *http.Request) {
	claims, err := r.verify(bearer(req))
	if err != nil || !claims.Has(token.ScopeAgent) || !ValidSandboxID(claims.Sandbox) {
		writeError(w, http.StatusUnauthorized, "a valid agent token is required")
		return
	}
	class := req.URL.Query().Get("class")
	if class != classControl && class != classData {
		writeError(w, http.StatusBadRequest, "class must be control or data")
		return
	}
	if rf := r.checkTenant(req.Context(), claims.Sandbox, claims.Tenant); rf != nil && rf.Blocked {
		r.cfg.Logger.Info("agent of a refused tenant turned away", "sandbox", claims.Sandbox)
		writeError(w, http.StatusForbidden, rf.Reason)
		return
	}
	sess, err := tunnel.Accept(w, req)
	if err != nil {
		r.cfg.Logger.Warn("agent tunnel upgrade failed", "sandbox", claims.Sandbox, "error", err)
		return
	}
	r.setTenant(claims.Sandbox, claims.Tenant)
	r.register(claims.Sandbox, class, sess)
	r.cfg.Logger.Info("agent connected", "sandbox", claims.Sandbox, "class", class)

	// The token bounds the tunnel's lifetime. An agent that is handed a new
	// token re-authenticates the live tunnel with it (see serveReauth),
	// which moves the deadline; one that is not reconnects with a fresh
	// token after the tunnel is closed here.
	extend := make(chan time.Time, 1)
	go r.acceptReauth(sess, claims.Sandbox, class, extend)
	deadline := time.Unix(claims.Expires, 0)
	expiry := time.NewTimer(time.Until(deadline))
	defer expiry.Stop()
wait:
	for {
		select {
		case <-sess.CloseChan():
			break wait
		case <-expiry.C:
			break wait
		case until := <-extend:
			if until.After(deadline) {
				deadline = until
				expiry.Reset(time.Until(deadline))
			}
		}
	}
	_ = sess.Close()
	r.unregister(claims.Sandbox, class, sess)
	r.cfg.Logger.Info("agent disconnected", "sandbox", claims.Sandbox, "class", class)
}

// reauthPath is the request an agent sends on a stream it opens on its
// tunnel to re-authenticate it with a new token. It mirrors agent.ReauthPath.
const reauthPath = "/v1/reauth"

// maxAgentHeaderBytes bounds what the relay reads from an agent before it
// knows the message is well formed.
const maxAgentHeaderBytes = 64 << 10

// maxReauthStreams bounds the re-authentications one tunnel can have in
// flight; a legitimate agent only ever needs one.
const maxReauthStreams = 2

// cappedReader fails once more than left bytes were read, until unlimited
// is set. It bounds an HTTP header read on a stream that later carries
// arbitrary amounts of data.
type cappedReader struct {
	r         io.Reader
	left      int64
	unlimited atomic.Bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.unlimited.Load() {
		return c.r.Read(p)
	}
	if c.left <= 0 {
		return 0, errors.New("relay: agent message too large")
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// acceptReauth serves the streams the agent opens on its tunnel. The only
// thing an agent can ask for is to re-authenticate the tunnel.
func (r *Relay) acceptReauth(sess *yamux.Session, sandbox, class string, extend chan<- time.Time) {
	slots := make(chan struct{}, maxReauthStreams)
	for {
		st, err := sess.Accept()
		if err != nil {
			return // the tunnel is closed
		}
		select {
		case slots <- struct{}{}:
		default:
			st.Close() // too many at once; the agent retries
			continue
		}
		go func() {
			defer func() { <-slots }()
			r.serveReauth(sess, st, sandbox, class, extend)
		}()
	}
}

// serveReauth handles one re-authentication: the agent presents a new token
// and, when it is a valid agent token for the same sandbox, the tunnel stays
// open until that token expires. Nothing else about the tunnel changes, so
// commands, terminals and port forwards in flight are not disturbed.
func (r *Relay) serveReauth(sess *yamux.Session, st net.Conn, sandbox, class string, extend chan<- time.Time) {
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	req, err := http.ReadRequest(bufio.NewReader(io.LimitReader(st, maxAgentHeaderBytes)))
	if err != nil {
		return
	}
	reply := func(code int) {
		resp := http.Response{StatusCode: code, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Length": {"0"}}}
		_ = resp.Write(st)
	}
	if req.Method != http.MethodPost || req.URL.Path != reauthPath {
		reply(http.StatusNotFound)
		return
	}
	claims, err := r.verify(bearer(req))
	if err != nil || !claims.Has(token.ScopeAgent) || claims.Sandbox != sandbox {
		r.cfg.Logger.Warn("agent tunnel re-authentication refused", "sandbox", sandbox, "class", class)
		reply(http.StatusUnauthorized)
		return
	}
	select {
	case extend <- time.Unix(claims.Expires, 0):
	case <-sess.CloseChan():
		return
	}
	r.cfg.Logger.Info("agent tunnel re-authenticated", "sandbox", sandbox, "class", class, "until", time.Unix(claims.Expires, 0).UTC())
	reply(http.StatusNoContent)
}

func (r *Relay) register(sandbox, class string, sess *yamux.Session) {
	r.mu.Lock()
	classes := r.sessions[sandbox]
	if classes == nil {
		classes = map[string]*yamux.Session{}
		r.sessions[sandbox] = classes
	}
	old := classes[class]
	classes[class] = sess
	r.mu.Unlock()
	if old != nil {
		// A reconnect replaces the stale tunnel. Closing it can block on its
		// connection, so never under r.mu. Logged because a replacement
		// nobody expected can mean a stolen agent token.
		r.cfg.Logger.Warn("agent tunnel replaced", "sandbox", sandbox, "class", class)
		_ = old.Close()
	}
}

func (r *Relay) unregister(sandbox, class string, sess *yamux.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	classes := r.sessions[sandbox]
	if classes[class] == sess {
		delete(classes, class)
	}
	if len(classes) == 0 {
		delete(r.sessions, sandbox)
		r.dropTenant(sandbox)
	}
}

// scopeFor maps an agent API path to the scope a caller needs. The empty
// string means any valid token for the sandbox is enough.
func scopeFor(path string) (scope, class string, ok bool) {
	switch {
	case path == "/v1/info":
		return "", classControl, true
	case path == "/v1/token":
		// Replacing the agent's token is for the agent's own issuer: only
		// a caller holding an agent-scope token for the sandbox gets here.
		return token.ScopeAgent, classControl, true
	case path == "/v1/exec", path == "/v1/pty":
		return token.ScopeExec, classControl, true
	case path == "/v1/activity":
		// What is going on in the sandbox, without detail that needs a
		// scope: the control plane asks with a token that has none.
		return "", classControl, true
	case strings.HasPrefix(path, "/v1/activity/holds/"):
		return token.ScopeExec, classControl, true
	case path == "/v1/processes", strings.HasPrefix(path, "/v1/processes/"):
		// Starting a process is running a command.
		return token.ScopeExec, classControl, true
	case path == "/v1/files", path == "/v1/files/list":
		return token.ScopeFiles, classData, true
	case path == "/v1/dial":
		return token.ScopePorts, classData, true
	case strings.HasPrefix(path, "/v1/desktop/"):
		// Video goes over the data tunnel so it never delays commands and
		// terminals. desktopAccess refines the scope check: a token with
		// only desktop:view may watch.
		return token.ScopeDesktop, classData, true
	}
	return "", "", false
}

// desktopAccess returns what the claims allow on a desktop path: control,
// view, or "" for nothing. A view-only token may read the status and the
// stream; the agent limits what it can do on the stream to watching.
func desktopAccess(claims token.Claims, method, path string) string {
	if claims.Has(token.ScopeDesktop) {
		return agentapi.DesktopAccessControl
	}
	if !claims.Has(token.ScopeDesktopView) || (method != http.MethodGet && method != http.MethodHead) {
		return ""
	}
	if path == "/v1/desktop/status" || strings.HasPrefix(path, "/v1/desktop/stream/") {
		return agentapi.DesktopAccessView
	}
	return ""
}

// serveDesktopLink handles the two requests on the desktop stream that are
// answered with a redirect, and reports whether it did. A link carrying the
// token sets a cookie and redirects, so the token does not stay in the
// address bar or leak through Referer headers; the cookie is scoped to this
// sandbox's desktop stream. And the stream's root needs its trailing slash,
// because the streamer's page loads its scripts and its socket by relative
// URL.
func (r *Relay) serveDesktopLink(w http.ResponseWriter, req *http.Request, id, sub string) bool {
	if req.Method != http.MethodGet || isWebSocket(req) {
		return false
	}
	qt := req.URL.Query().Get("token")
	if qt == "" && sub != desktopStream {
		return false
	}
	raw := req.URL.RawQuery
	if qt != "" {
		claims, err := r.verify(qt)
		if err != nil || !ValidSandboxID(id) || claims.Sandbox != id || desktopAccess(claims, http.MethodGet, "/v1/desktop/stream/") == "" {
			writeError(w, http.StatusUnauthorized, "desktop token is not valid for this sandbox")
			return true
		}
		http.SetCookie(w, &http.Cookie{
			Name:     desktopCookieName(req, id),
			Value:    qt,
			Path:     desktopCookiePath(req, id),
			Expires:  time.Unix(claims.Expires, 0),
			HttpOnly: true,
			Secure:   secureRequest(req),
			SameSite: http.SameSiteLaxMode,
		})
		raw = dropQueryParam(raw, "token")
	}
	target := req.URL.EscapedPath()
	if sub == desktopStream {
		target += "/"
	}
	if raw != "" {
		target += "?" + raw
	}
	http.Redirect(w, req, target, http.StatusFound)
	return true
}

// queryTokenAllowed reports whether a request may carry its token as the
// "token" query parameter: only WebSockets a browser opens, which cannot
// carry an Authorization header, to a terminal or the desktop stream.
func queryTokenAllowed(req *http.Request, agentPath string) bool {
	return isWebSocket(req) && (agentPath == "/v1/pty" || strings.HasPrefix(agentPath, "/v1/desktop/stream/"))
}

func (r *Relay) serveSandbox(w http.ResponseWriter, req *http.Request, rest string) {
	// Scopes are decided by path prefix: refuse paths a later hop would
	// resolve differently.
	if hasDotSegment(req.URL.Path) {
		writeError(w, http.StatusBadRequest, "the path has a . or .. segment")
		return
	}
	id, sub, _ := strings.Cut(rest, "/")
	stream := sub == desktopStream || strings.HasPrefix(sub, desktopStream+"/")
	if stream && r.serveDesktopLink(w, req, id, sub) {
		return
	}
	hop, ok := r.checkHop(req, id)
	if !ok {
		writeError(w, http.StatusForbidden, "the relay hop header is not valid")
		return
	}
	agentPath, isAgent := strings.CutPrefix(sub, "agent")
	tok := bearer(req)
	if tok == "" && isAgent && queryTokenAllowed(req, agentPath) {
		tok = req.URL.Query().Get("token")
	}
	fromCookie := false
	if tok == "" && stream {
		if c, err := req.Cookie(desktopCookieName(req, id)); err == nil {
			tok, fromCookie = c.Value, true
		}
	}
	claims, err := r.verify(tok)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "a valid sandbox token is required")
		return
	}
	if !ValidSandboxID(id) || claims.Sandbox != id {
		writeError(w, http.StatusForbidden, "token is not valid for this sandbox")
		return
	}
	// A browser attaches the cookie by itself, also to a WebSocket opened
	// by a page on a sibling host such as a sandbox preview. Only the
	// stream's own page may use it.
	if fromCookie && !cookieRequestAllowed(req) {
		writeError(w, http.StatusForbidden, "the desktop cookie cannot be used from another origin")
		return
	}

	// Route and authorize the request completely before it is forwarded
	// anywhere: a peer is only asked about requests this relay would serve.
	var serve func()
	class := ""
	// What the control plane needs to manage a sandbox keeps working when
	// its tenant is over a traffic allowance.
	exempt := false
	switch {
	case sub == "reverse" && req.Method == http.MethodGet:
		if !claims.Has(token.ScopePorts) {
			writeError(w, http.StatusForbidden, "token lacks the "+token.ScopePorts+" scope")
			return
		}
		class = classData
		serve = func() { r.serveReverse(w, req, id) }
	case sub == "status" && req.Method == http.MethodGet:
		exempt = true
		serve = func() { writeJSON(w, http.StatusOK, r.Status(id)) }
	default:
		scope, c, known := scopeFor(agentPath)
		if !isAgent || !known {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		access := ""
		if scope == token.ScopeDesktop {
			if access = desktopAccess(claims, req.Method, agentPath); access == "" {
				writeError(w, http.StatusForbidden, "token lacks the "+token.ScopeDesktop+" scope")
				return
			}
			scope = "" // checked just now
		}
		if scope != "" && !claims.Has(scope) {
			writeError(w, http.StatusForbidden, "token lacks the "+scope+" scope")
			return
		}
		class = c
		exempt = agentPath == "/v1/info" || agentPath == "/v1/activity" || agentPath == "/v1/token"
		serve = func() {
			ctx := context.WithValue(req.Context(), targetKey{}, target{sandbox: id, class: c, path: agentPath, desktop: access, host: req.Host})
			r.agentProxy.ServeHTTP(w, req.WithContext(ctx))
		}
	}
	if r.refuseTenant(w, req, id, claims.Tenant, exempt, false) {
		return
	}
	if !hop {
		if peer := r.peerFor(id, class); peer != "" {
			r.forwardToPeer(w, req, id, peer)
			return
		}
	}
	serve()
}

func (r *Relay) servePreview(w http.ResponseWriter, req *http.Request, label string) {
	portStr, id, ok := strings.Cut(label, "-")
	port, err := strconv.Atoi(portStr)
	if !ok || err != nil || port < 1 || port > 65535 || !ValidSandboxID(id) {
		writeError(w, http.StatusNotFound, "unknown preview host")
		return
	}

	// A link carrying the token sets a cookie and redirects, so the token
	// does not stay in the address bar or leak through Referer headers.
	if qt := req.URL.Query().Get(previewTokenParam); qt != "" && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
		claims, err := r.verify(qt)
		if err != nil || claims.Sandbox != id || !claims.Has(token.ScopePorts) {
			writeError(w, http.StatusUnauthorized, "preview token is not valid for this sandbox")
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     previewCookieName(req),
			Value:    qt,
			Path:     "/",
			Expires:  time.Unix(claims.Expires, 0),
			HttpOnly: true,
			Secure:   secureRequest(req),
			SameSite: http.SameSiteLaxMode,
		})
		// Redirect to a path on this host only: "//host" and "/\\host" would
		// send the browser elsewhere.
		target := "/" + strings.TrimLeft(req.URL.EscapedPath(), "/\\")
		if q := dropQueryParam(req.URL.RawQuery, previewTokenParam); q != "" {
			target += "?" + q
		}
		http.Redirect(w, req, target, http.StatusFound)
		return
	}

	hop, ok := r.checkHop(req, id)
	if !ok {
		writeError(w, http.StatusForbidden, "the relay hop header is not valid")
		return
	}
	tok := bearer(req)
	fromCookie := false
	if tok == "" {
		if c, err := req.Cookie(previewCookieName(req)); err == nil {
			tok, fromCookie = c.Value, true
		}
	}
	claims, err := r.verify(tok)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "this preview needs a valid token")
		return
	}
	if claims.Sandbox != id || !claims.Has(token.ScopePorts) {
		writeError(w, http.StatusForbidden, "token is not valid for this preview")
		return
	}
	// Other preview hosts are the same site and their pages can make the
	// browser send the cookie here (cross-site request forgery, WebSocket
	// hijacking): a cookie is only good for requests from this host, or
	// from another port of the same sandbox, which is the same app (a
	// frontend on one port calling its API on another).
	if fromCookie && !cookieRequestAllowed(req) && !sameSandboxOrigin(req, id) {
		writeError(w, http.StatusForbidden, "the preview cookie cannot be used from another origin")
		return
	}
	if r.refuseTenant(w, req, id, claims.Tenant, false, false) {
		return
	}
	if !hop {
		if peer := r.peerFor(id, classData); peer != "" {
			r.forwardToPeer(w, req, id, peer)
			return
		}
	}
	ctx := context.WithValue(req.Context(), targetKey{}, target{sandbox: id, port: port, host: req.Host})
	r.previewProxy.ServeHTTP(w, req.WithContext(ctx))
}

func bearer(req *http.Request) string {
	const p = "Bearer "
	if h := req.Header.Get("Authorization"); len(h) > len(p) && strings.EqualFold(h[:len(p)], p) {
		return strings.TrimSpace(h[len(p):])
	}
	return ""
}

// writeMiss answers that the sandbox's agent is not connected here, marked
// so a replica that forwarded the request looks for the tunnel again.
func writeMiss(w http.ResponseWriter, msg string) {
	w.Header().Set(MissHeader, "1")
	writeError(w, http.StatusServiceUnavailable, msg)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, agentapi.ErrorBody{Error: msg})
}
