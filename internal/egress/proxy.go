package egress

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"farstar.sh/farstar/internal/token"
)

// Limits on the proxy listener: a CONNECT is a few hundred bytes, so slow or
// oversized request heads are cut off early.
const (
	proxyHeaderTimeout  = 5 * time.Second
	proxyMaxHeaderBytes = 16 << 10
)

// proxyRealm is the realm of the proxy's authentication challenges.
const proxyRealm = "farstar-egress"

// Config configures a Proxy.
type Config struct {
	// PublicKeys verify sandbox tokens. A token is accepted when any key
	// verifies it, so keys can be rotated by listing the new key next to
	// the old one. At least one is required.
	PublicKeys []ed25519.PublicKey
	// Resolver turns an authenticated sandbox into its grant. Required.
	Resolver GrantResolver
	// Auditor receives the audit records. Nil means NewSlogAuditor(Logger).
	Auditor Auditor
	// Logger receives operational messages (resolver failures, invalid
	// grants). Nil means slog.Default().
	Logger *slog.Logger
	// UpstreamRoots verify upstream servers. Nil means the system roots.
	UpstreamRoots *x509.CertPool
	// Dial dials upstreams. Nil means a guarded dialer that refuses
	// loopback, private, link-local and other non-public addresses,
	// including names that resolve to them.
	Dial DialFunc
	// AllowPrivateUpstreams turns the dial guard off when Dial is nil.
	// For local development and tests only.
	AllowPrivateUpstreams bool
	// HandshakeTimeout bounds the TLS handshake with the sandbox. Zero
	// means 10 seconds.
	HandshakeTimeout time.Duration
	// UpstreamResponseTimeout bounds the wait for an upstream's response
	// headers after the request was sent. Streaming bodies are not
	// limited. Zero means 10 minutes, which leaves room for slow
	// non-streaming API calls.
	UpstreamResponseTimeout time.Duration
	// MaxTunnelsPerSandbox bounds the CONNECT tunnels one sandbox can have
	// open at once; more are refused with 429. Zero means 256.
	MaxTunnelsPerSandbox int
	// Now is the clock used for token expiry and audit times. Nil means
	// time.Now.
	Now func() time.Time
	// Meter, when set, is told the bytes each tunnel moves, both ways, as
	// they flow, with the tenant of the sandbox's token. It must be fast:
	// it runs on every read and write of a tunnel.
	Meter func(tenant string, n int64)
}

// Validate reports why the configuration cannot be used, or nil.
func (c Config) Validate() error {
	if c.Resolver == nil {
		return errors.New("egress: Config.Resolver is required")
	}
	if len(c.PublicKeys) == 0 {
		return errors.New("egress: Config.PublicKeys needs at least one key")
	}
	for _, k := range c.PublicKeys {
		if len(k) != ed25519.PublicKeySize {
			return errors.New("egress: Config.PublicKeys holds a key that is not an Ed25519 public key")
		}
	}
	return nil
}

// Proxy is the egress secret proxy.
//
// It is an http.Handler for an HTTP/1.1 server whose connections can be
// hijacked (CONNECT takes over the connection). Either mount it yourself or
// let Serve run a server with sensible limits. Stop it with Shutdown or
// Close: a Proxy owns a background goroutine and open tunnels.
type Proxy struct {
	cfg       Config
	transport *http.Transport
	rp        *httputil.ReverseProxy
	proxySrv  *http.Server
	mitmSrv   *http.Server
	mitmLn    *chanListener
	conns     sync.Map // *tls.Conn -> connInfo
	live      liveSet
	active    atomic.Int64 // tunnelled requests being served
	wg        sync.WaitGroup
	baseCtx   context.Context
	cancel    context.CancelFunc
	draining  atomic.Bool

	tunnelsMu sync.Mutex
	tunnels   map[string]int // sandbox ID -> open CONNECT tunnels
}

// acquireTunnel counts a new tunnel of the sandbox, or reports false when it
// has the most it may have. The returned function releases it, once.
func (p *Proxy) acquireTunnel(sandbox string) (func(), bool) {
	p.tunnelsMu.Lock()
	defer p.tunnelsMu.Unlock()
	if p.tunnels[sandbox] >= p.cfg.MaxTunnelsPerSandbox {
		return nil, false
	}
	p.tunnels[sandbox]++
	var once sync.Once
	return func() {
		once.Do(func() {
			p.tunnelsMu.Lock()
			if p.tunnels[sandbox]--; p.tunnels[sandbox] <= 0 {
				delete(p.tunnels, sandbox)
			}
			p.tunnelsMu.Unlock()
		})
	}, true
}

// connInfo describes an established tunnel.
type connInfo struct {
	sandbox Sandbox
	expires int64 // token expiry, Unix seconds
	grantID string
	host    string
	port    string
}

type ctxKey int

const (
	connInfoKey ctxKey = iota
	reqStateKey
	tunnelConnKey
)

type reqState struct {
	record  Record
	secrets []Secret
}

// New builds a Proxy. It panics when cfg is invalid (see Config.Validate):
// a proxy without keys or a resolver must not start.
func New(cfg Config) *Proxy {
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Auditor == nil {
		cfg.Auditor = NewSlogAuditor(cfg.Logger)
	}
	if cfg.Dial == nil {
		if cfg.AllowPrivateUpstreams {
			d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
			cfg.Dial = d.DialContext
		} else {
			d := &guardedDialer{}
			cfg.Dial = d.DialContext
		}
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.UpstreamResponseTimeout <= 0 {
		cfg.UpstreamResponseTimeout = 10 * time.Minute
	}
	if cfg.MaxTunnelsPerSandbox <= 0 {
		cfg.MaxTunnelsPerSandbox = 256
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	p := &Proxy{cfg: cfg, mitmLn: newChanListener(), live: liveSet{m: map[*trackedConn]struct{}{}}, tunnels: map[string]int{}}
	p.baseCtx, p.cancel = context.WithCancel(context.Background())
	p.transport = &http.Transport{
		DialContext:       cfg.Dial,
		TLSClientConfig:   &tls.Config{RootCAs: cfg.UpstreamRoots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
		// Never let the transport add Accept-Encoding and decode
		// transparently: it decides by the first Content-Encoding line
		// only and then deletes them all, hiding stacked codings from
		// the scrubber. Every coding decision is made in scrubBody.
		DisableCompression:     true,
		MaxIdleConns:           200,
		MaxIdleConnsPerHost:    20,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    15 * time.Second,
		ExpectContinueTimeout:  time.Second,
		ResponseHeaderTimeout:  cfg.UpstreamResponseTimeout,
		MaxResponseHeaderBytes: 1 << 20,
	}
	errLog := log.New(&slogWriter{logger: cfg.Logger}, "", 0)
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			if info, ok := pr.In.Context().Value(connInfoKey).(connInfo); ok {
				pr.Out.URL.Scheme = "https"
				pr.Out.URL.Host = info.authority()
			}
			pr.Out.Host = pr.In.Host
		},
		Transport:      scrubTransport{base: p.transport},
		FlushInterval:  -1,
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.errorHandler,
		ErrorLog:       errLog,
	}

	h1 := new(http.Protocols)
	h1.SetHTTP1(true)
	p.proxySrv = &http.Server{
		Handler:           p,
		Protocols:         h1,
		ReadHeaderTimeout: proxyHeaderTimeout,
		MaxHeaderBytes:    proxyMaxHeaderBytes,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          errLog,
		BaseContext:       func(net.Listener) context.Context { return p.baseCtx },
	}

	both := new(http.Protocols)
	both.SetHTTP1(true)
	both.SetHTTP2(true)
	p.mitmSrv = &http.Server{
		Handler:           http.HandlerFunc(p.serveTunnel),
		Protocols:         both,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       5 * time.Minute,
		ErrorLog:          errLog,
		BaseContext:       func(net.Listener) context.Context { return p.baseCtx },
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if v, ok := p.conns.Load(c); ok {
				if info, ok := v.(connInfo); ok {
					ctx = context.WithValue(ctx, connInfoKey, info)
					return context.WithValue(ctx, tunnelConnKey, c)
				}
			}
			return ctx
		},
		ConnState: func(c net.Conn, s http.ConnState) {
			if s == http.StateClosed || s == http.StateHijacked {
				p.conns.Delete(c)
			}
		},
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		_ = p.mitmSrv.Serve(p.mitmLn)
	}()
	return p
}

func (p *Proxy) now() time.Time { return p.cfg.Now() }

// Serve accepts proxy connections on ln until Shutdown or Close, using an
// HTTP/1.1-only server with short limits on the request head. The token
// travels in a request header, so in production ln must be a TLS listener
// (tls.NewListener) or sit behind something that terminates TLS and passes
// the TCP stream through unchanged.
func (p *Proxy) Serve(ln net.Listener) error {
	err := p.proxySrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Draining reports whether Shutdown or Close has started.
func (p *Proxy) Draining() bool { return p.draining.Load() }

// OpenTunnels reports how many CONNECT tunnels are open.
func (p *Proxy) OpenTunnels() int { return p.live.len() }

// Shutdown stops accepting connections and waits until open tunnels and
// in-flight requests end or ctx is done, then closes whatever is left. It
// returns ctx's error when it had to cut tunnels off.
func (p *Proxy) Shutdown(ctx context.Context) error {
	p.draining.Store(true)
	_ = p.proxySrv.Shutdown(ctx)
	_ = p.mitmSrv.Shutdown(ctx)
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	var err error
	for p.live.len() > 0 || p.active.Load() > 0 {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-t.C:
			continue
		}
		break
	}
	_ = p.Close()
	return err
}

// Close closes the Serve listener and every tunnel at once.
func (p *Proxy) Close() error {
	p.draining.Store(true)
	p.cancel()
	err := p.proxySrv.Close()
	_ = p.mitmLn.Close()
	_ = p.mitmSrv.Close()
	p.live.closeAll()
	p.transport.CloseIdleConnections()
	p.wg.Wait()
	return err
}

func (c connInfo) authority() string {
	if c.port == "443" {
		return c.host
	}
	return net.JoinHostPort(c.host, c.port)
}

// proxyToken extracts the sandbox token from a Proxy-Authorization value:
// "Bearer <token>", or "Basic <base64(user:password)>" with the token as the
// password (or as the user name when the password is empty).
func proxyToken(v string) (string, bool) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(v), " ")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	switch {
	case strings.EqualFold(scheme, "Bearer"):
		return rest, rest != ""
	case strings.EqualFold(scheme, "Basic"):
		raw, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return "", false
		}
		user, pass, _ := strings.Cut(string(raw), ":")
		if pass != "" {
			return pass, true
		}
		return user, user != ""
	}
	return "", false
}

// authenticate verifies the request's token and returns its claims, or the
// error code to refuse it with.
func (p *Proxy) authenticate(r *http.Request) (token.Claims, string) {
	tok, ok := proxyToken(r.Header.Get("Proxy-Authorization"))
	if !ok {
		return token.Claims{}, CodeMissingToken
	}
	now := p.now()
	code := CodeBadSignature
	for _, key := range p.cfg.PublicKeys {
		claims, err := token.Verify(key, tok, now)
		switch {
		case err == nil:
			if claims.Sandbox == "" {
				return token.Claims{}, CodeMalformedToken
			}
			if !claims.Has(token.ScopeEgress) {
				return token.Claims{}, CodeTokenScope
			}
			return claims, ""
		case errors.Is(err, token.ErrExpired):
			// The signature was good: no other key will do better.
			return token.Claims{}, CodeTokenExpired
		case errors.Is(err, token.ErrMalformed):
			code = CodeMalformedToken
		}
	}
	return token.Claims{}, code
}

// resolve fetches and validates the sandbox's grant. On failure it returns a
// nil grant and the error code: CodeNoGrant, CodeResolver, CodeInvalidGrant,
// or the code of a Refusal, which is then also returned.
func (p *Proxy) resolve(ctx context.Context, sb Sandbox) (g *Grant, code string, refusal *Refusal) {
	g, err := p.cfg.Resolver.Resolve(ctx, sb)
	switch {
	case errors.As(err, &refusal):
		return nil, refusal.Code, refusal
	case errors.Is(err, ErrNoGrant):
		return nil, CodeNoGrant, nil
	case err != nil:
		if ctx.Err() == nil {
			p.cfg.Logger.Error("egress: resolve failed", "sandbox", sb.ID, "error", err.Error())
		}
		return nil, CodeResolver, nil
	case g == nil:
		p.cfg.Logger.Error("egress: resolver returned neither a grant nor an error", "sandbox", sb.ID)
		return nil, CodeResolver, nil
	}
	if err := g.Validate(); err != nil {
		p.cfg.Logger.Error("egress: invalid grant", "sandbox", sb.ID, "grant", g.ID, "error", err.Error())
		return nil, CodeInvalidGrant, nil
	}
	return g, "", nil
}

// ServeHTTP handles one proxy request: a CONNECT, a plain-HTTP absolute-form
// request (always refused), or GET /healthz.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && !r.URL.IsAbs() && r.URL.Path == "/healthz" {
		p.serveHealth(w)
		return
	}
	rec := Record{Kind: KindConnect, Method: r.Method, Time: p.now()}
	isConnect := r.Method == http.MethodConnect
	if isConnect {
		if h, port, err := net.SplitHostPort(r.Host); err == nil {
			rec.Host, rec.Port = normalizeHost(h), port
		}
	} else {
		rec.Host = normalizeHost(r.URL.Hostname())
		rec.Port = r.URL.Port()
		rec.Path = requestPath(r.URL)
	}

	claims, code := p.authenticate(r)
	if code != "" {
		rec.Error = code
		w.Header().Add("Proxy-Authenticate", `Basic realm="`+proxyRealm+`"`)
		w.Header().Add("Proxy-Authenticate", `Bearer realm="`+proxyRealm+`"`)
		p.reply(w, r, rec, http.StatusProxyAuthRequired, "a valid Farstar sandbox token with the egress scope is required")
		return
	}
	sb := Sandbox{ID: claims.Sandbox, Tenant: claims.Tenant}
	rec.Sandbox, rec.Tenant = sb.ID, sb.Tenant

	g, code, refusal := p.resolve(r.Context(), sb)
	switch {
	case code == "":
	case refusal != nil:
		rec.Error = code
		status := refusal.Status
		if status < 400 || status > 599 {
			status = http.StatusForbidden
		}
		p.reply(w, r, rec, status, refusal.Reason)
		return
	case code == CodeNoGrant:
		rec.Error = code
		p.reply(w, r, rec, http.StatusForbidden, "this sandbox has no egress grant")
		return
	default:
		if r.Context().Err() != nil {
			return // the client went away while the lookup ran
		}
		rec.Error = code
		p.reply(w, r, rec, http.StatusServiceUnavailable, "the egress grant could not be verified, try again")
		return
	}
	rec.GrantID = g.ID

	if !isConnect {
		p.servePlain(w, r, g, rec)
		return
	}
	host, port, ok := parseConnectTarget(r.Host)
	if ok && r.URL.Host != "" && r.URL.Host != r.Host {
		ok = false // the request line and the Host header disagree
	}
	if !ok {
		rec.Error = CodeBadRequest
		p.reply(w, r, rec, http.StatusBadRequest, "CONNECT needs host:port")
		return
	}
	rec.Host, rec.Port = host, port
	if _, err := netip.ParseAddr(host); err == nil || port != "443" || !g.AllowsHost(host) {
		p.forbid(w, r, rec)
		return
	}
	if !g.CA.Permits(host) {
		// The control plane allowed a host its CA may not vouch for.
		p.cfg.Logger.Error("egress: allowed host outside the grant CA's name constraints", "grant", g.ID, "host", host)
		rec.Error = CodeCAConstraints
		p.reply(w, r, rec, http.StatusBadGateway, "the grant's CA does not cover "+host)
		return
	}
	release, ok := p.acquireTunnel(sb.ID)
	if !ok {
		rec.Error = CodeTooManyTunnels
		p.reply(w, r, rec, http.StatusTooManyRequests, "this sandbox has too many tunnels open")
		return
	}
	p.intercept(w, r, g, connInfo{sandbox: sb, expires: claims.Expires, grantID: g.ID, host: host, port: port}, rec, release)
}

func (p *Proxy) serveHealth(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if p.Draining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "draining\n")
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

// servePlain answers absolute-form plain-HTTP requests. The proxy never
// forwards plain HTTP: secrets only travel over TLS, and a placeholder sent
// in the clear would reach the upstream unreplaced anyway.
func (p *Proxy) servePlain(w http.ResponseWriter, r *http.Request, g *Grant, rec Record) {
	if !r.URL.IsAbs() || r.URL.Host == "" {
		rec.Error = CodeBadRequest
		p.reply(w, r, rec, http.StatusBadRequest, "this is a proxy: send CONNECT host:443")
		return
	}
	if g.AllowsHost(rec.Host) {
		rec.Error = CodePlainHTTP
		p.reply(w, r, rec, http.StatusBadGateway, "plain HTTP is not forwarded; use https://"+rec.Host)
		return
	}
	p.forbid(w, r, rec)
}

func (p *Proxy) forbid(w http.ResponseWriter, r *http.Request, rec Record) {
	rec.Error = CodeHostNotAllowed
	target := rec.Host
	if rec.Port != "" {
		target = net.JoinHostPort(rec.Host, rec.Port)
	}
	p.reply(w, r, rec, http.StatusForbidden, target+" is not on this sandbox's egress allowlist")
}

// reply answers a proxy request with a one-line plain-text message, closes
// the connection afterwards and writes the audit record.
func (p *Proxy) reply(w http.ResponseWriter, r *http.Request, rec Record, status int, msg string) {
	body := "farstar-egress: " + msg + "\n"
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Connection", "close")
	if rec.Error != "" {
		h.Set(ErrorHeader, rec.Error)
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	rec.Status = status
	p.audit(r.Context(), rec)
}

func (p *Proxy) audit(ctx context.Context, rec Record) {
	if len(rec.Path) > maxAuditPath {
		rec.Path = rec.Path[:maxAuditPath]
	}
	rec.Duration = p.now().Sub(rec.Time)
	// The record outlives the request: a cancelled request context must
	// not make an auditor drop it.
	p.cfg.Auditor.Audit(context.WithoutCancel(ctx), rec)
}

const connectEstablished = "HTTP/1.1 200 Connection Established\r\n\r\n"

// intercept answers the CONNECT, terminates the sandbox's TLS with a leaf
// from the grant CA and hands the connection to the tunnel server.
func (p *Proxy) intercept(w http.ResponseWriter, r *http.Request, g *Grant, info connInfo, rec Record, release func()) {
	c, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		release()
		rec.Error = CodeHTTPVersion
		p.reply(w, r, rec, http.StatusHTTPVersionNotSupported, "CONNECT needs an HTTP/1.1 connection to the proxy")
		return
	}
	// Deadlines set by the server for the CONNECT head must not outlive
	// the hijack.
	_ = c.SetDeadline(time.Time{})
	raw := p.live.track(p.metered(withBuffered(c, brw.Reader), info.sandbox.Tenant), release)
	// A client that does not read must not hold the goroutine forever.
	_ = raw.SetWriteDeadline(time.Now().Add(p.cfg.HandshakeTimeout))
	_, err = io.WriteString(raw, connectEstablished)
	_ = raw.SetWriteDeadline(time.Time{})
	if err != nil {
		rec.Status = http.StatusOK
		rec.Error = CodeClientGone
		p.audit(p.baseCtx, rec)
		_ = raw.Close()
		return
	}
	ca := g.CA
	tc := tls.Server(raw, &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName != "" && normalizeHost(hello.ServerName) != info.host {
				return nil, errors.New("SNI does not match the CONNECT target")
			}
			return ca.Leaf(info.host)
		},
	})
	ctx, cancel := context.WithTimeout(p.baseCtx, p.cfg.HandshakeTimeout)
	err = tc.HandshakeContext(ctx)
	cancel()
	rec.Status = http.StatusOK
	if err != nil {
		// Typically the client does not trust the grant CA.
		rec.Error = CodeClientTLS
		p.audit(p.baseCtx, rec)
		_ = tc.Close()
		return
	}
	p.audit(p.baseCtx, rec)
	p.conns.Store(tc, info)
	if !p.mitmLn.push(tc) {
		p.conns.Delete(tc)
		_ = tc.Close()
	}
}

// serveTunnel handles one decrypted request inside a tunnel.
func (p *Proxy) serveTunnel(w http.ResponseWriter, r *http.Request) {
	p.active.Add(1)
	defer p.active.Add(-1)
	info, _ := r.Context().Value(connInfoKey).(connInfo)
	rec := Record{
		Kind:      KindRequest,
		Time:      p.now(),
		Sandbox:   info.sandbox.ID,
		Tenant:    info.sandbox.Tenant,
		GrantID:   info.grantID,
		Host:      info.host,
		Port:      info.port,
		Method:    r.Method,
		Path:      requestPath(r.URL),
		WebSocket: isWebSocketUpgrade(r),
	}
	if info.host == "" {
		rec.Status = http.StatusInternalServerError
		p.audit(r.Context(), rec)
		http.Error(w, "farstar-egress: unknown connection", http.StatusInternalServerError)
		return
	}
	// Token and grant are checked again for every request, so an expired
	// token or a revoked grant stops a kept-alive tunnel at its next
	// request.
	if rec.Time.Unix() >= info.expires {
		p.refuse(w, r, rec, problem{CodeTokenExpired, "the sandbox token has expired"}, true)
		return
	}
	g, code, refusal := p.resolve(r.Context(), info.sandbox)
	switch {
	case refusal != nil:
		p.refuse(w, r, rec, problem{code, refusal.Reason}, true)
		return
	case code == CodeNoGrant:
		p.refuse(w, r, rec, problem{CodeGrantRevoked, "the sandbox's egress grant was revoked or has expired"}, true)
		return
	case code != "":
		p.refuse(w, r, rec, problem{code, "the egress grant could not be verified, try again"}, true)
		return
	case !g.AllowsHost(info.host):
		p.refuse(w, r, rec, problem{CodeHostNotAllowed, "this host is no longer on the sandbox's egress allowlist"}, true)
		return
	}
	rec.GrantID = g.ID
	// The upstream is the CONNECT target; a different Host would let a
	// client address one origin while the proxy decides by another.
	if !sameAuthority(r.Host, info.host, info.port) {
		rec.Status = http.StatusMisdirectedRequest
		rec.Error = CodeMisdirected
		p.audit(r.Context(), rec)
		w.Header().Set(ErrorHeader, CodeMisdirected)
		http.Error(w, "farstar-egress: Host does not match the CONNECT target", http.StatusMisdirectedRequest)
		return
	}
	if r.Method == http.MethodConnect || (hasUpgrade(r) && !rec.WebSocket) {
		p.refuse(w, r, rec, problem{CodeUpgradeNotAllowed, "only WebSocket upgrades are supported"}, false)
		return
	}
	if pb := checkQuery(r.URL); pb != nil {
		p.refuse(w, r, rec, *pb, false)
		return
	}
	// Headers the reverse proxy drops before the upstream (Proxy-*, and
	// those Connection names) go first, so nothing is swapped into them
	// and audited as sent.
	dropHopHeaders(r.Header)
	if pb := checkHeaders(r.Header, info.host, g); pb != nil {
		p.refuse(w, r, rec, *pb, false)
		return
	}
	res := swapHeaders(r.Header, info.host, g)
	rec.Swapped = res.Swapped
	rec.Versions = res.Versions
	rec.BasicAuth = res.Basic
	filterAcceptEncoding(r.Header)
	// No range requests: each 206 is scrubbed on its own, so a value split
	// across two ranges would be reassembled by the client.
	r.Header.Del("Range")
	r.Header.Del("If-Range")
	st := &reqState{record: rec, secrets: g.Secrets}
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), reqStateKey, st)))
}

// refuse answers a tunnelled request with 502 "could not reach upstream
// host" plus the reason, without contacting the upstream.
func (p *Proxy) refuse(w http.ResponseWriter, r *http.Request, rec Record, pb problem, closeConn bool) {
	body := "farstar-egress: could not reach upstream host: " + rec.Host + "\r\nreason: " + pb.reason + "\r\n"
	h := w.Header()
	for k := range h {
		delete(h, k)
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set(ErrorHeader, pb.code)
	if closeConn && r.ProtoMajor == 1 {
		h.Set("Connection", "close")
	}
	w.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(w, body)
	rec.Status = http.StatusBadGateway
	rec.Error = pb.code
	p.audit(r.Context(), rec)
	if closeConn && r.ProtoMajor >= 2 {
		// HTTP/2 has no "Connection: close": the tunnel, which may carry
		// other streams of the same expired token or revoked grant, is
		// closed once this answer had time to go out.
		_ = http.NewResponseController(w).Flush()
		if c, ok := r.Context().Value(tunnelConnKey).(net.Conn); ok {
			time.AfterFunc(h2CloseDelay, func() { _ = c.Close() })
		}
	}
}

// h2CloseDelay is how long an HTTP/2 tunnel that must end stays open after
// its last answer was flushed, so the answer reaches the client first.
const h2CloseDelay = 100 * time.Millisecond

// errUnscrubbable fails a response whose content coding the proxy cannot
// decode: it could carry a real value the scrubber would miss.
var errUnscrubbable = errors.New("response content coding cannot be scrubbed")

// errPartialContent fails a 206 response (see modifyResponse).
var errPartialContent = errors.New("partial content cannot be scrubbed")

func (p *Proxy) modifyResponse(resp *http.Response) error {
	st, _ := resp.Request.Context().Value(reqStateKey).(*reqState)
	if st == nil {
		return nil
	}
	scrubHeaders(resp.Header, st.secrets)
	if resp.StatusCode == http.StatusPartialContent {
		// Range was stripped; an upstream that answers 206 anyway is
		// refused rather than risk a value split across responses.
		return errPartialContent
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		// Announced trailer names are known now; values arrive after
		// the body and are scrubbed when it ends.
		scrubTrailer(resp.Trailer, st.secrets)
		if hasBody(resp) {
			body, decoded, unsupported := scrubBody(resp.Body, resp.Header.Values("Content-Encoding"), st.secrets)
			if unsupported != "" {
				return errUnscrubbable
			}
			resp.Body = body
			// Scrubbing changes lengths, so the body is re-framed.
			resp.ContentLength = -1
			resp.Header.Del("Content-Length")
			if decoded {
				resp.Header.Del("Content-Encoding")
			}
		}
		if resp.Body != nil && resp.Body != http.NoBody {
			resp.Body = &trailerScrubber{ReadCloser: resp.Body, resp: resp, secrets: st.secrets}
		}
	}
	st.record.Status = resp.StatusCode
	p.audit(resp.Request.Context(), st.record)
	return nil
}

// trailerScrubber scrubs the response trailer once the body is done:
// ReverseProxy copies resp.Trailer to the client after draining and closing
// the body, and the transport fills the trailer just before EOF.
type trailerScrubber struct {
	io.ReadCloser
	resp    *http.Response
	secrets []Secret
}

func (t *trailerScrubber) Read(b []byte) (int, error) {
	n, err := t.ReadCloser.Read(b)
	if err == io.EOF {
		scrubTrailer(t.resp.Trailer, t.secrets)
	}
	return n, err
}

func (t *trailerScrubber) Close() error {
	err := t.ReadCloser.Close()
	scrubTrailer(t.resp.Trailer, t.secrets)
	return err
}

// scrubTransport scrubs informational (1xx) response headers. ReverseProxy
// forwards those from its own Got1xxResponse trace hook, before and outside
// ModifyResponse. A trace added here is newer than ReverseProxy's, and
// httptrace runs the newest hook first, on the same header map, so the
// values are scrubbed before ReverseProxy copies them.
type scrubTransport struct{ base http.RoundTripper }

func (t scrubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if st, ok := req.Context().Value(reqStateKey).(*reqState); ok {
		secrets := st.secrets
		trace := &httptrace.ClientTrace{
			Got1xxResponse: func(_ int, h textproto.MIMEHeader) error {
				scrubHeaders(http.Header(h), secrets)
				return nil
			},
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	}
	return t.base.RoundTrip(req)
}

func hasBody(resp *http.Response) bool {
	if resp.Body == nil || resp.Body == http.NoBody || resp.Request.Method == http.MethodHead {
		return false
	}
	return resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified && resp.StatusCode >= 200
}

func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	st, _ := r.Context().Value(reqStateKey).(*reqState)
	if st == nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	pb := problem{CodeUpstream, "the upstream connection failed"}
	var verr *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errPartialContent):
		pb = problem{CodePartialContent, "the upstream sent a partial (206) response, which the proxy cannot scrub as a whole"}
	case errors.Is(err, errUnscrubbable):
		pb = problem{CodeUnscrubbedEncoding, "the response uses a content coding the proxy cannot scrub"}
	case errors.Is(err, ErrBlockedAddress):
		pb = problem{CodeUpstreamBlocked, "the host resolves to a private or internal address"}
	case errors.As(err, &verr):
		pb = problem{CodeUpstreamTLS, "the upstream's TLS certificate is not trusted"}
	}
	p.refuse(w, r, st.record, pb, false)
}

// parseConnectTarget splits a CONNECT authority into a host and a port. The
// host is a concrete DNS host name, the name the proxy signs a certificate
// for, or an IP address, which no grant allows: wildcards ("*.example.com"
// would get a wildcard leaf), a name in brackets, empty labels and
// characters outside DNS labels are refused.
func parseConnectTarget(authority string) (host, port string, ok bool) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return "", "", false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		// Brackets around IPv6 only, and no zone.
		if ip.Zone() != "" || ip.Is6() != strings.HasPrefix(authority, "[") {
			return "", "", false
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", "", false
		}
		return ip.String(), port, true
	}
	if strings.HasPrefix(authority, "[") {
		return "", "", false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", "", false
	}
	host = normalizeHost(host)
	if !validHostName(host) {
		return "", "", false
	}
	return host, port, true
}

// validHostName reports whether host (lowercase, without its trailing dot)
// is a concrete DNS host name: no wildcard, not an IP address, labels of
// letters, digits, "_" and inner "-", at most 253 characters.
func validHostName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !validLabel(label) {
			return false
		}
	}
	return true
}

// sameAuthority reports whether a Host header inside a tunnel names the
// CONNECT target. Brackets (an IP literal's form) and anything that is not
// the target name itself, such as a second trailing dot, never match.
func sameAuthority(hostHeader, host, port string) bool {
	if strings.ContainsAny(hostHeader, "[]") {
		return false
	}
	h := hostHeader
	if hh, pp, err := net.SplitHostPort(hostHeader); err == nil {
		if pp != port {
			return false
		}
		h = hh
	}
	h = normalizeHost(h)
	return validHostName(h) && h == host
}

// dropHopHeaders removes what the reverse proxy would not forward anyway:
// the Proxy-* headers, Keep-Alive and every header the Connection header
// names, except Upgrade, which a WebSocket handshake needs.
func dropHopHeaders(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if n := textproto.TrimString(tok); n != "" && !strings.EqualFold(n, "upgrade") && !strings.EqualFold(n, "connection") {
				h.Del(n)
			}
		}
	}
	for _, n := range []string{"Proxy-Authorization", "Proxy-Authenticate", "Proxy-Connection", "Keep-Alive"} {
		h.Del(n)
	}
}

// requestPath is the path of a request for the audit record: the opaque
// form when the request line used one.
func requestPath(u *url.URL) string {
	if u.Opaque != "" {
		return u.Opaque
	}
	return u.Path
}

func connectionHasUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

// hasUpgrade reports whether r asks for any protocol upgrade.
func hasUpgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" || connectionHasUpgrade(r)
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && connectionHasUpgrade(r)
}
