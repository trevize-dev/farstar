package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Public ports are sandbox ports published on a hostname of their own,
// <label>.<preview domain>, with a random label. Unlike previews they need
// no Farstar token: the relay forwards everything to the port as it arrived,
// Authorization and cookies included, and the application there
// authenticates its users itself.
//
// The relay keeps no state of its own about them. It asks a
// PublicPortResolver (the control plane's database) which sandbox and port
// a label belongs to, and caches the answer for PublicPortTTL. A revoked
// label therefore stops working at once on a relay that is told
// (ForgetPublicPort, wired to the control plane in the same process) and
// within the TTL on every other replica. Requests in flight through a label,
// WebSockets included, are checked again at the same interval and closed
// when the label is gone.

// publicLabel is "pp" followed by 26 lowercase base32 characters (130 bits).
// It has no hyphen, so it can never be read as a "<port>-<sandbox>" preview
// label.
var publicLabel = regexp.MustCompile(`^pp[a-z2-7]{26}$`)

// ValidPublicLabel reports whether s is a well-formed public port label.
func ValidPublicLabel(s string) bool { return publicLabel.MatchString(s) }

// PublicPort is the target of a public label.
type PublicPort struct {
	Sandbox string
	Port    int
}

// ErrNoPublicPort is returned by a PublicPortResolver for a label that does
// not exist or was revoked.
var ErrNoPublicPort = errors.New("relay: no such public port")

// PublicPortResolver looks public labels up. Any error other than
// ErrNoPublicPort means "could not tell": the relay then refuses the request
// without caching the answer.
type PublicPortResolver interface {
	ResolvePublicPort(ctx context.Context, label string) (PublicPort, error)
}

// defaultPublicPortTTL bounds how long a revoked label keeps working on a
// relay that was not told about the revocation.
const defaultPublicPortTTL = 5 * time.Second

type publicEntry struct {
	port    PublicPort
	missing bool
	expires time.Time
}

// publicState is the relay's cache of resolved labels and the requests in
// flight through each.
type publicState struct {
	mu      sync.Mutex
	cache   map[string]publicEntry
	active  map[string]map[*publicConn]struct{}
	watcher bool
}

type publicConn struct {
	port   PublicPort
	cancel context.CancelFunc
}

func (r *Relay) publicTTL() time.Duration {
	if r.cfg.PublicPortTTL > 0 {
		return r.cfg.PublicPortTTL
	}
	return defaultPublicPortTTL
}

// resolvePublic returns the target of label, from the cache when fresh.
func (r *Relay) resolvePublic(ctx context.Context, label string, fresh bool) (PublicPort, error) {
	now := r.cfg.Now()
	ps := &r.public
	if !fresh {
		ps.mu.Lock()
		e, ok := ps.cache[label]
		ps.mu.Unlock()
		if ok && now.Before(e.expires) {
			if e.missing {
				return PublicPort{}, ErrNoPublicPort
			}
			return e.port, nil
		}
	}
	p, err := r.cfg.PublicPorts.ResolvePublicPort(ctx, label)
	switch {
	case errors.Is(err, ErrNoPublicPort):
		ps.mu.Lock()
		ps.cache[label] = publicEntry{missing: true, expires: now.Add(r.publicTTL())}
		ps.mu.Unlock()
		return PublicPort{}, ErrNoPublicPort
	case err != nil:
		return PublicPort{}, err
	}
	if !ValidSandboxID(p.Sandbox) || p.Port < 1 || p.Port > 65535 {
		return PublicPort{}, fmt.Errorf("relay: resolver returned a bad target for %s", label)
	}
	ps.mu.Lock()
	if len(ps.cache) > 100_000 {
		clear(ps.cache)
	}
	ps.cache[label] = publicEntry{port: p, expires: now.Add(r.publicTTL())}
	ps.mu.Unlock()
	return p, nil
}

// ForgetPublicPort drops label from the cache and closes the requests in
// flight through it. The control plane calls it when it revokes a label.
// An empty label forgets every label.
func (r *Relay) ForgetPublicPort(label string) {
	ps := &r.public
	ps.mu.Lock()
	var cancel []*publicConn
	if label == "" {
		clear(ps.cache)
		for _, set := range ps.active {
			for c := range set {
				cancel = append(cancel, c)
			}
		}
	} else {
		delete(ps.cache, label)
		for c := range ps.active[label] {
			cancel = append(cancel, c)
		}
	}
	ps.mu.Unlock()
	// The next request resolves again; requests in flight end now and the
	// client reconnects through a fresh lookup if the label still exists.
	for _, c := range cancel {
		c.cancel()
	}
}

func (r *Relay) trackPublic(label string, c *publicConn) func() {
	ps := &r.public
	ps.mu.Lock()
	set := ps.active[label]
	if set == nil {
		set = map[*publicConn]struct{}{}
		ps.active[label] = set
	}
	set[c] = struct{}{}
	if !ps.watcher {
		ps.watcher = true
		go r.watchPublic()
	}
	ps.mu.Unlock()
	return func() {
		ps.mu.Lock()
		delete(ps.active[label], c)
		if len(ps.active[label]) == 0 {
			delete(ps.active, label)
		}
		ps.mu.Unlock()
	}
}

// watchPublic checks, every TTL, that the labels with requests in flight
// still resolve to the same target, and closes those requests when not. It
// stops when nothing is in flight.
func (r *Relay) watchPublic() {
	ps := &r.public
	for {
		time.Sleep(r.publicTTL())
		ps.mu.Lock()
		if len(ps.active) == 0 {
			ps.watcher = false
			ps.mu.Unlock()
			return
		}
		labels := make(map[string][]*publicConn, len(ps.active))
		for l, set := range ps.active {
			for c := range set {
				labels[l] = append(labels[l], c)
			}
		}
		ps.mu.Unlock()
		for l, conns := range labels {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			p, err := r.resolvePublic(ctx, l, true)
			cancel()
			if err != nil && !errors.Is(err, ErrNoPublicPort) {
				continue // could not tell: leave them
			}
			for _, c := range conns {
				if err != nil || p != c.port {
					c.cancel()
				}
			}
		}
	}
}

// servePublic serves a request to a public hostname.
func (r *Relay) servePublic(w http.ResponseWriter, req *http.Request, label string) {
	if r.cfg.PublicPorts == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	p, err := r.resolvePublic(req.Context(), label, false)
	if errors.Is(err, ErrNoPublicPort) {
		// Plain text: a public host never answers in Farstar's API shape.
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		r.cfg.Logger.Warn("public port lookup failed", "error", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if peer := r.peerForPublic(req, label, p.Sandbox); peer != "" {
		r.forwardToPeer(w, req, p.Sandbox, peer)
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	untrack := r.trackPublic(label, &publicConn{port: p, cancel: cancel})
	defer untrack()
	ctx = context.WithValue(ctx, targetKey{}, target{sandbox: p.Sandbox, port: p.Port})
	r.publicProxy.ServeHTTP(w, req.WithContext(ctx))
}

// newPublicProxy forwards requests to the port unchanged. Only hop-by-hop
// headers go (the HTTP spec requires that of every proxy), and the
// X-Forwarded-* headers are set from what the relay saw, so the
// application knows its public origin.
func (r *Relay) newPublicProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			t := pr.In.Context().Value(targetKey{}).(target)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "p" + strconv.Itoa(t.port) + "." + t.sandbox + ".port"
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if proto := pr.In.Header.Get("X-Forwarded-Proto"); proto != "" && pr.In.TLS == nil {
				// Behind a TLS-terminating load balancer.
				pr.Out.Header.Set("X-Forwarded-Proto", proto)
			}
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
			// Connections are not shared between requests: a revoked label
			// must not leave a kept-alive connection to its port behind.
			DisableKeepAlives: true,
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			code := http.StatusBadGateway
			msg := "the application did not answer"
			if errors.Is(err, errNotConnected) {
				code, msg = http.StatusServiceUnavailable, "the sandbox is not running"
			} else if req.Context().Err() != nil {
				return
			}
			http.Error(w, msg, code)
		},
	}
}

// publicStatusPath is how replicas ask each other which of them holds the
// tunnel of a public label's sandbox. Knowing the label already gives access
// to the port, so the answer reveals nothing more.
const publicStatusPrefix = "/v1/public-ports/"

// servePublicStatus answers a replica's question.
func (r *Relay) servePublicStatus(w http.ResponseWriter, req *http.Request, label string) {
	if r.cfg.PublicPorts == nil || !ValidPublicLabel(label) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	p, err := r.resolvePublic(req.Context(), label, false)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, publicStatus{Sandbox: p.Sandbox, Connected: r.Status(p.Sandbox).Connected})
}

type publicStatus struct {
	Sandbox   string `json:"sandbox"`
	Connected bool   `json:"connected"`
}

// peerForPublic is peerFor for a public label, which comes without a token.
func (r *Relay) peerForPublic(req *http.Request, label, sandbox string) string {
	if r.cfg.Peers == nil || req.Header.Get(hopHeader) != "" || r.Status(sandbox).Connected {
		return ""
	}
	r.peerMu.Lock()
	if e, ok := r.peerCache[sandbox]; ok && r.cfg.Now().Before(e.expires) {
		r.peerMu.Unlock()
		return e.url
	}
	r.peerMu.Unlock()
	peers := r.cfg.Peers(req.Context())
	if len(peers) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
	defer cancel()
	hc := &http.Client{Transport: hopTransport{r.peerTransport}}
	found := make(chan string, len(peers))
	for _, p := range peers {
		go func() {
			preq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p, "/")+publicStatusPrefix+label, nil)
			if err != nil {
				found <- ""
				return
			}
			resp, err := hc.Do(preq)
			if err != nil {
				found <- ""
				return
			}
			defer resp.Body.Close()
			var st publicStatus
			if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&st) == nil && st.Connected && st.Sandbox == sandbox {
				found <- p
				return
			}
			found <- ""
		}()
	}
	for range peers {
		if p := <-found; p != "" {
			r.peerMu.Lock()
			r.peerCache[sandbox] = peerEntry{url: p, expires: r.cfg.Now().Add(peerCacheTTL)}
			r.peerMu.Unlock()
			return p
		}
	}
	return ""
}
