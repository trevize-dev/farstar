package relay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"farstar.sh/farstar/internal/agentapi"
	"farstar.sh/farstar/internal/tunnel"
)

// Replicas forward requests to the replica that holds a sandbox's tunnel.
// Peer links are plain HTTP inside the private network and are
// authenticated with a shared key (Config.PeerKey): a forwarded request and
// a discovery probe carry a hop header signed with it. The relay that
// receives a client request checks the caller's token and scope itself
// before it asks or forwards anything, and a discovery probe carries no
// caller token.

// hopHeader marks a request another replica forwarded or a discovery probe.
// Its value is "v1.<unix seconds>.<base64url HMAC-SHA256>", the MAC
// covering the sandbox, the method, the path and the time. A replica never
// forwards a hop again, and refuses a hop header it cannot verify.
const hopHeader = "Farstar-Relay-Hop"

// MissHeader marks a 503 the relay itself answered because the sandbox's
// agent is not connected to it, as opposed to a 503 from the sandbox.
const MissHeader = "Farstar-Relay-Miss"

// MinPeerKeyBytes is the shortest accepted Config.PeerKey.
const MinPeerKeyBytes = 32

// peerStatusPrefix is how replicas ask each other which tunnels of a
// sandbox they hold: GET <prefix><sandbox>, signed with the peer key.
const peerStatusPrefix = "/v1/relay-peers/sandboxes/"

const (
	// hopMaxSkew bounds the age of a signed hop: enough for clock skew
	// between replicas, short enough to limit replays.
	hopMaxSkew   = 30 * time.Second
	peerCacheTTL = 30 * time.Second
	// peerMissTTL remembers for a short time that no replica holds a
	// sandbox's tunnel, so a stream of requests for it does not probe
	// every replica each time.
	peerMissTTL      = time.Second
	maxPeerCache     = 10_000
	peerProbeTimeout = 2 * time.Second
)

type peerEntry struct {
	url     string // "" means no replica has it
	expires time.Time
}

// peerCache is a bounded cache of which replica holds a sandbox's tunnel of
// a class, with one discovery in flight per key.
type peerCache struct {
	mu       sync.Mutex
	entries  map[string]peerEntry
	inflight map[string]*peerCall
}

type peerCall struct {
	done chan struct{}
	url  string
}

func newPeerCache() *peerCache {
	return &peerCache{entries: map[string]peerEntry{}, inflight: map[string]*peerCall{}}
}

func peerKey(sandbox, class string) string { return sandbox + "/" + class }

// lookup returns the cached answer for key, or runs discover once for all
// callers asking at the same time.
func (c *peerCache) lookup(key string, now func() time.Time, discover func() string) string {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now().Before(e.expires) {
		c.mu.Unlock()
		return e.url
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.url
	}
	call := &peerCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	call.url = discover()
	ttl := peerCacheTTL
	if call.url == "" {
		ttl = peerMissTTL
	}
	c.mu.Lock()
	delete(c.inflight, key)
	c.store(key, peerEntry{url: call.url, expires: now().Add(ttl)}, now())
	c.mu.Unlock()
	close(call.done)
	return call.url
}

// store adds an entry, keeping the cache within maxPeerCache. The caller
// holds c.mu.
func (c *peerCache) store(key string, e peerEntry, now time.Time) {
	if _, ok := c.entries[key]; !ok && len(c.entries) >= maxPeerCache {
		for k, old := range c.entries {
			if !now.Before(old.expires) {
				delete(c.entries, k)
			}
		}
		for k := range c.entries {
			if len(c.entries) < maxPeerCache {
				break
			}
			delete(c.entries, k)
		}
	}
	c.entries[key] = e
}

func (c *peerCache) forget(sandbox string) {
	c.mu.Lock()
	for _, class := range []string{"", classControl, classData} {
		delete(c.entries, peerKey(sandbox, class))
	}
	c.mu.Unlock()
}

// hopMAC is the signature of a hop.
func (r *Relay) hopMAC(ts, sandbox, method, path string) []byte {
	m := hmac.New(sha256.New, r.cfg.PeerKey)
	_, _ = io.WriteString(m, "farstar-relay-hop/v1\n"+ts+"\n"+sandbox+"\n"+method+"\n"+path)
	return m.Sum(nil)
}

// signHop returns a hop header value for a request to a peer.
func (r *Relay) signHop(sandbox, method, path string) string {
	ts := strconv.FormatInt(r.cfg.Now().Unix(), 10)
	return "v1." + ts + "." + base64.RawURLEncoding.EncodeToString(r.hopMAC(ts, sandbox, method, path))
}

// checkHop reports whether the request is a hop from another replica and
// whether it may be served: a request without the hop header is fine, one
// with it must carry a valid, fresh signature for this sandbox.
func (r *Relay) checkHop(req *http.Request, sandbox string) (hop, ok bool) {
	vals := req.Header.Values(hopHeader)
	if len(vals) == 0 {
		return false, true
	}
	if len(vals) != 1 || len(r.cfg.PeerKey) == 0 {
		return true, false
	}
	parts := strings.Split(vals[0], ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return true, false
	}
	sec, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return true, false
	}
	if d := r.cfg.Now().Sub(time.Unix(sec, 0)); d > hopMaxSkew || d < -hopMaxSkew {
		return true, false
	}
	mac, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return true, false
	}
	return true, hmac.Equal(mac, r.hopMAC(parts[1], sandbox, req.Method, req.URL.Path))
}

// hasClass reports whether this replica holds the sandbox's tunnel of the
// class, or any tunnel when class is "".
func (r *Relay) hasClass(sandbox, class string) bool {
	st := r.Status(sandbox)
	if class == "" {
		return st.Connected
	}
	return slices.Contains(st.Classes, class)
}

// peerFor returns the replica to forward a request for the sandbox to, or
// "" when it is handled here: there are no peers, this replica holds the
// tunnel of the class the request uses, or no replica holds a better one.
// The caller has already authorized the request and checked that it is not
// a hop itself.
func (r *Relay) peerFor(sandbox, class string) string {
	if r.cfg.Peers == nil || r.hasClass(sandbox, class) {
		return ""
	}
	return r.peers.lookup(peerKey(sandbox, class), r.cfg.Now, func() string { return r.discover(sandbox, class) })
}

// discover asks every replica at once which tunnels of the sandbox it holds.
// A replica with the tunnel of the class wins; one with any tunnel is used
// only when this replica holds none.
func (r *Relay) discover(sandbox, class string) string {
	ctx, cancel := context.WithTimeout(context.Background(), peerProbeTimeout)
	defer cancel()
	peers := r.cfg.Peers(ctx)
	if len(peers) == 0 {
		return ""
	}
	type answer struct {
		url string
		st  agentapi.Status
	}
	answers := make(chan answer, len(peers))
	hc := &http.Client{Transport: r.peerTransport}
	path := peerStatusPrefix + sandbox
	for _, p := range peers {
		go func() {
			var a answer
			defer func() { answers <- a }()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p, "/")+path, nil)
			if err != nil {
				return
			}
			req.Header.Set(hopHeader, r.signHop(sandbox, http.MethodGet, path))
			resp, err := hc.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var st agentapi.Status
			if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&st) == nil {
				a = answer{url: p, st: st}
			}
		}()
	}
	fallback := ""
	localAny := r.hasClass(sandbox, "")
	for range peers {
		a := <-answers
		if a.url == "" || !a.st.Connected {
			continue
		}
		if class == "" || slices.Contains(a.st.Classes, class) {
			return a.url
		}
		if fallback == "" && !localAny {
			fallback = a.url
		}
	}
	return fallback
}

// servePeerStatus answers another replica's discovery probe.
func (r *Relay) servePeerStatus(w http.ResponseWriter, req *http.Request, sandbox string) {
	if len(r.cfg.PeerKey) == 0 || !ValidSandboxID(sandbox) || req.Method != http.MethodGet {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if hop, ok := r.checkHop(req, sandbox); !hop || !ok {
		writeError(w, http.StatusForbidden, "a signed relay hop is required")
		return
	}
	writeJSON(w, http.StatusOK, r.Status(sandbox))
}

// forwardToPeer proxies the request unchanged to another replica, with a
// signed hop header.
func (r *Relay) forwardToPeer(w http.ResponseWriter, req *http.Request, sandbox, peer string) {
	u, err := url.Parse(peer)
	if err != nil {
		writeError(w, http.StatusBadGateway, "bad relay peer address")
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = u.Scheme
			pr.Out.URL.Host = u.Host
			pr.Out.Host = pr.In.Host // preview routing depends on it
			pr.Out.Header.Set(hopHeader, r.signHop(sandbox, pr.In.Method, pr.In.URL.Path))
			if v := pr.In.Header.Get("X-Forwarded-Proto"); v != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", v)
			} else if pr.In.TLS != nil {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			}
		},
		Transport:     r.peerTransport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(MissHeader) != "" {
				r.peers.forget(sandbox) // the agent moved; look again next time
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			r.peers.forget(sandbox)
			writeError(w, http.StatusBadGateway, "relay peer unreachable: "+err.Error())
		},
	}
	rp.ServeHTTP(w, req)
}

// serveReverse lets a client expose a service on its own machine inside the
// sandbox. The agent listens on the sandbox port; each connection made there
// travels agent -> relay -> client, where the client dials its local service.
func (r *Relay) serveReverse(w http.ResponseWriter, req *http.Request, sandbox string) {
	port, err := strconv.Atoi(req.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be 1-65535")
		return
	}
	conn, err := r.upgrade(sandbox, "/v1/listen?port="+strconv.Itoa(port))
	if err != nil {
		if ae, ok := err.(*agentError); ok {
			writeError(w, ae.code, err.Error())
		} else if err == errNotConnected {
			writeMiss(w, err.Error())
		} else {
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	agentSide, err := tunnel.Server(conn)
	if err != nil {
		conn.Close()
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer agentSide.Close()
	clientSide, err := tunnel.Accept(w, req)
	if err != nil {
		return
	}
	defer clientSide.Close()
	go func() {
		<-clientSide.CloseChan()
		agentSide.Close() // the agent stops listening when the client leaves
	}()
	for {
		st, err := agentSide.Accept()
		if err != nil {
			return
		}
		out, err := clientSide.Open()
		if err != nil {
			st.Close()
			return
		}
		go tunnel.Pipe(st, out)
	}
}

// Close drops every agent tunnel. Agents reconnect on their own, to another
// replica if this one is going away.
func (r *Relay) Close() {
	r.mu.Lock()
	var all []io.Closer
	for _, classes := range r.sessions {
		for _, s := range classes {
			all = append(all, s)
		}
	}
	r.mu.Unlock()
	// Closing a session can block on its connection; never under r.mu.
	for _, s := range all {
		_ = s.Close()
	}
}
